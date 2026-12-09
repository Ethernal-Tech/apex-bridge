package eth

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/contractbinding"
	ethtxhelper "github.com/Ethernal-Tech/apex-bridge/eth/txhelper"
	"github.com/ethereum/go-ethereum/accounts/abi"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

// fakeTempoNode answers eth_call from a map keyed by the called address and the full calldata,
// and accepts transactions so a send can be inspected.
type fakeTempoNode struct {
	t       *testing.T
	lock    sync.Mutex
	calls   map[string][]byte
	sentTxs []*types.Transaction
}

func newFakeTempoNode(t *testing.T) (*fakeTempoNode, string) {
	t.Helper()

	node := &fakeTempoNode{t: t, calls: map[string][]byte{}}
	server := httptest.NewServer(node)

	t.Cleanup(server.Close)

	return node, server.URL
}

func (n *fakeTempoNode) setCall(to ethcommon.Address, input []byte, output []byte) {
	n.calls[callKey(to, input)] = output
}

func callKey(to ethcommon.Address, input []byte) string {
	return strings.ToLower(to.Hex()) + hex.EncodeToString(input)
}

func (n *fakeTempoNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     json.RawMessage   `json:"id"`
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}

	require.NoError(n.t, json.NewDecoder(r.Body).Decode(&req))

	result, rpcErr := n.handle(req.Method, req.Params)

	resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
	if rpcErr != "" {
		resp["error"] = map[string]any{"code": -32000, "message": rpcErr}
	} else {
		resp["result"] = result
	}

	w.Header().Set("Content-Type", "application/json")
	require.NoError(n.t, json.NewEncoder(w).Encode(resp))
}

func (n *fakeTempoNode) handle(method string, params []json.RawMessage) (any, string) {
	n.lock.Lock()
	defer n.lock.Unlock()

	switch method {
	case "eth_call":
		var msg struct {
			To    ethcommon.Address `json:"to"`
			Input hexutil.Bytes     `json:"input"`
			Data  hexutil.Bytes     `json:"data"`
		}

		require.NoError(n.t, json.Unmarshal(params[0], &msg))

		input := msg.Input
		if len(input) == 0 {
			input = msg.Data
		}

		output, exists := n.calls[callKey(msg.To, input)]
		if !exists {
			return nil, "execution reverted"
		}

		return hexutil.Bytes(output), ""
	case "eth_chainId":
		return hexutil.Uint64(42431), ""
	case "eth_estimateGas":
		return hexutil.Uint64(100_000), ""
	case "eth_getTransactionCount":
		return hexutil.Uint64(len(n.sentTxs)), ""
	case "eth_maxPriorityFeePerGas":
		return hexutil.Uint64(1), ""
	case "eth_feeHistory":
		return map[string]any{
			"oldestBlock":   "0x1",
			"baseFeePerGas": []string{"0x23c34600", "0x23c34600"},
			"gasUsedRatio":  []float64{0.1},
		}, ""
	case "eth_sendRawTransaction":
		var raw hexutil.Bytes

		require.NoError(n.t, json.Unmarshal(params[0], &raw))

		tx := new(types.Transaction)
		require.NoError(n.t, tx.UnmarshalBinary(raw))

		n.sentTxs = append(n.sentTxs, tx)

		return tx.Hash(), ""
	case "eth_getTransactionReceipt":
		var hash ethcommon.Hash

		require.NoError(n.t, json.Unmarshal(params[0], &hash))

		return map[string]any{
			"transactionHash":   hash,
			"transactionIndex":  "0x0",
			"blockHash":         ethcommon.Hash{1},
			"blockNumber":       "0x10",
			"cumulativeGasUsed": "0x5208",
			"gasUsed":           "0x5208",
			"status":            "0x1",
			"logs":              []any{},
			"logsBloom":         hexutil.Bytes(make([]byte, 256)),
			"type":              "0x2",
		}, ""
	default:
		return nil, "method not supported: " + method
	}
}

func packTempo(t *testing.T, method string, args ...any) []byte {
	t.Helper()

	parsed, err := abi.JSON(strings.NewReader(tempoABI))
	require.NoError(t, err)

	input, err := parsed.Pack(method, args...)
	require.NoError(t, err)

	return input
}

func packTempoOutput(t *testing.T, method string, values ...any) []byte {
	t.Helper()

	parsed, err := abi.JSON(strings.NewReader(tempoABI))
	require.NoError(t, err)

	output, err := parsed.Methods[method].Outputs.Pack(values...)
	require.NoError(t, err)

	return output
}

func packGateway(t *testing.T, method string) (input []byte, outputOf func(values ...any) []byte) {
	t.Helper()

	parsed, err := contractbinding.GatewayMetaData.GetAbi()
	require.NoError(t, err)

	input, err = parsed.Pack(method)
	require.NoError(t, err)

	return input, func(values ...any) []byte {
		output, err := parsed.Methods[method].Outputs.Pack(values...)
		require.NoError(t, err)

		return output
	}
}

func newTestTempoChain(t *testing.T, nodeURL string, wallet ethtxhelper.IEthTxWallet) *TempoChain {
	t.Helper()

	opts := []ethtxhelper.TxRelayerOption{ethtxhelper.WithNodeURL(nodeURL), ethtxhelper.WithDynamicTx(true)}

	var helper *EthHelperWrapper
	if wallet != nil {
		helper = NewEthHelperWrapperWithWallet(wallet, hclog.NewNullLogger(), opts...)
	} else {
		helper = NewEthHelperWrapper(hclog.NewNullLogger(), opts...)
	}

	tempoChain, err := NewTempoChain(helper)
	require.NoError(t, err)

	return tempoChain
}

func TestTempoChain_FeeTokenBalance(t *testing.T) {
	var (
		ctx     = context.Background()
		account = ethcommon.HexToAddress("0x1111")
		token   = ethcommon.HexToAddress("0x20c0000000000000000000000000000000000001")
	)

	t.Run("returns the preferred token balance in its own units", func(t *testing.T) {
		node, url := newFakeTempoNode(t)
		node.setCall(TempoFeeManagerAddress, packTempo(t, "userTokens", account), packTempoOutput(t, "userTokens", token))
		node.setCall(token, packTempo(t, "balanceOf", account), packTempoOutput(t, "balanceOf", big.NewInt(2_500_000)))
		node.setCall(token, packTempo(t, "decimals"), packTempoOutput(t, "decimals", uint8(6)))

		gotToken, balance, decimals, err := newTestTempoChain(t, url, nil).FeeTokenBalance(ctx, account)
		require.NoError(t, err)
		require.Equal(t, token, gotToken)
		require.Equal(t, big.NewInt(2_500_000), balance)
		require.Equal(t, uint8(6), decimals)
	})

	t.Run("no fee token set", func(t *testing.T) {
		node, url := newFakeTempoNode(t)
		node.setCall(TempoFeeManagerAddress, packTempo(t, "userTokens", account),
			packTempoOutput(t, "userTokens", ethcommon.Address{}))

		_, _, _, err := newTestTempoChain(t, url, nil).FeeTokenBalance(ctx, account)
		require.ErrorContains(t, err, "has no fee token set")
	})

	t.Run("rpc error", func(t *testing.T) {
		_, url := newFakeTempoNode(t)

		_, _, _, err := newTestTempoChain(t, url, nil).FeeTokenBalance(ctx, account)
		require.ErrorContains(t, err, "userTokens")
	})
}

func TestTempoChain_IsGatewayWalletAuthorized(t *testing.T) {
	var (
		ctx       = context.Background()
		gateway   = ethcommon.HexToAddress("0xaaaa")
		predicate = ethcommon.HexToAddress("0xbbbb")
		wallet    = ethcommon.HexToAddress("0xcccc")
		currency  = ethcommon.HexToAddress("0x20c0000000000000000000006a37da5c996874be")
		policyID  = uint64(1255228)
	)

	setup := func(t *testing.T, authorized bool) string {
		t.Helper()

		node, url := newFakeTempoNode(t)

		currencyInput, currencyOutput := packGateway(t, "currencyToken")
		predicateInput, predicateOutput := packGateway(t, "nativeTokenPredicate")

		node.setCall(gateway, currencyInput, currencyOutput(currency))
		node.setCall(gateway, predicateInput, predicateOutput(predicate))
		node.setCall(predicate, packTempo(t, "getNativeTokenWalletAddress"),
			packTempoOutput(t, "getNativeTokenWalletAddress", wallet))
		node.setCall(currency, packTempo(t, "transferPolicyId"), packTempoOutput(t, "transferPolicyId", policyID))
		node.setCall(TempoTIP403RegistryAddress, packTempo(t, "isAuthorizedSender", policyID, wallet),
			packTempoOutput(t, "isAuthorizedSender", authorized))

		return url
	}

	t.Run("authorized", func(t *testing.T) {
		authorized, err := newTestTempoChain(t, setup(t, true), nil).IsGatewayWalletAuthorized(ctx, gateway)
		require.NoError(t, err)
		require.True(t, authorized)
	})

	t.Run("blocked by the currency policy", func(t *testing.T) {
		authorized, err := newTestTempoChain(t, setup(t, false), nil).IsGatewayWalletAuthorized(ctx, gateway)
		require.NoError(t, err)
		require.False(t, authorized)
	})

	t.Run("rpc error", func(t *testing.T) {
		_, url := newFakeTempoNode(t)

		_, err := newTestTempoChain(t, url, nil).IsGatewayWalletAuthorized(ctx, gateway)
		require.ErrorContains(t, err, "currencyToken")
	})
}

func TestTempoChain_SetUserToken(t *testing.T) {
	token := ethcommon.HexToAddress("0x20c0000000000000000000006a37da5c996874be")

	wallet, err := ethtxhelper.GenerateNewEthTxWallet()
	require.NoError(t, err)

	node, url := newFakeTempoNode(t)

	receipt, err := newTestTempoChain(t, url, wallet).SetUserToken(context.Background(), token)
	require.NoError(t, err)
	require.Len(t, node.sentTxs, 1)

	tx := node.sentTxs[0]

	require.Equal(t, receipt.TxHash, tx.Hash())
	require.Equal(t, TempoFeeManagerAddress, *tx.To())
	require.Equal(t, packTempo(t, "setUserToken", token), tx.Data())
	require.Equal(t, uint64(130_000), tx.Gas()) // estimate × 1.3
	require.Equal(t, uint8(types.DynamicFeeTxType), tx.Type())
	require.Zero(t, tx.Value().Sign())
}
