package relayer

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/Ethernal-Tech/bn256"
	"github.com/Ethernal-Tech/cardano-infrastructure/secrets"
	secretsHelper "github.com/Ethernal-Tech/cardano-infrastructure/secrets/helper"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

func TestEVMChainOperations(t *testing.T) {
	const chainID = "nexus"

	testDir, err := os.MkdirTemp("", "relayer-www")
	require.NoError(t, err)

	secretsDir := filepath.Join(testDir, "stp")

	defer os.RemoveAll(testDir)

	secretsMngr, err := secretsHelper.CreateSecretsManager(&secrets.SecretsManagerConfig{
		Path: secretsDir,
		Type: secrets.Local,
	})
	require.NoError(t, err)

	t.Run("NewEVMChainOperations", func(t *testing.T) {
		const (
			nodeURL = "localhost:5000"
		)

		_, err = eth.CreateAndSaveRelayerEVMPrivateKey(secretsMngr, chainID, true)
		require.NoError(t, err)

		configRaw := json.RawMessage([]byte(fmt.Sprintf(`{
			"dataDir": "%s",
			"nodeUrl": "%s"
		}`, secretsDir, nodeURL)))

		ops, err := NewEVMChainOperations(configRaw, chainID, "0x0ff", hclog.NewNullLogger())
		require.NoError(t, err)

		require.Equal(t, chainID, ops.chainID)
		require.Equal(t, nodeURL, ops.config.NodeURL)
		require.False(t, ops.ReportsGatewayWallet())

		_, err = ops.IsGatewayWalletAuthorized(context.Background())
		require.ErrorContains(t, err, "does not report the gateway wallet")
	})

	t.Run("fee token chain reports the fee token balance in wei", func(t *testing.T) {
		wallet, err := eth.CreateAndSaveRelayerEVMPrivateKey(secretsMngr, chainID, true)
		require.NoError(t, err)

		token := ethcommon.HexToAddress("0x20c0000000000000000000006a37da5c996874be")
		nodeURL := newFeeTokenNode(t, map[string][]byte{
			"userTokens": ethcommon.LeftPadBytes(token.Bytes(), 32),
			"balanceOf":  ethcommon.LeftPadBytes(big.NewInt(2_500_000).Bytes(), 32),
			"decimals":   ethcommon.LeftPadBytes([]byte{6}, 32),
		})

		configRaw := json.RawMessage([]byte(fmt.Sprintf(`{
			"dataDir": "%s",
			"nodeUrl": "%s",
			"feeTokenGas": true
		}`, secretsDir, nodeURL)))

		ops, err := NewEVMChainOperations(configRaw, chainID, "0x0ff", hclog.NewNullLogger())
		require.NoError(t, err)
		require.Equal(t, wallet.GetAddress(), ops.walletAddr)
		require.True(t, ops.ReportsGatewayWallet())

		balance, err := ops.GetRelayerBalance(context.Background())
		require.NoError(t, err)
		require.Equal(t, "2500000000000000000", balance.String()) // 2.5 tokens
	})

	t.Run("SendTx", func(t *testing.T) {
		ctx := context.Background()
		scMock := &eth.EVMGatewaySmartContractMock{}
		batch := &eth.ConfirmedBatch{
			RawTransaction: []byte{1, 2, 3},
			Bitmap:         new(big.Int).SetBytes([]byte{1, 7, 4}),
		}
		domain := []byte("domain")
		message := [32]byte{1, 2, 89, 100, 245, 78, 3, 0, 8}

		pk1, err := eth.CreateAndSaveBatcherEVMPrivateKey(secretsMngr, chainID, true)
		require.NoError(t, err)

		pk2, err := eth.CreateAndSaveBatcherEVMPrivateKey(secretsMngr, chainID, true)
		require.NoError(t, err)

		signature1, err := pk1.Sign(message[:], domain)
		require.NoError(t, err)

		signature2, err := pk2.Sign(message[:], domain)
		require.NoError(t, err)

		sigBytes1, err := signature1.Marshal()
		require.NoError(t, err)

		sigBytes2, err := signature2.Marshal()
		require.NoError(t, err)

		batch.Signatures = [][]byte{
			sigBytes1, sigBytes2,
		}

		finalSigBytes, err := bn256.Signatures{signature1, signature2}.Aggregate().Marshal()
		require.NoError(t, err)

		scMock.On("Deposit", ctx, finalSigBytes, batch.Bitmap, batch.RawTransaction).Return(errors.New("hello")).Once()
		scMock.On("Deposit", ctx, finalSigBytes, batch.Bitmap, batch.RawTransaction).Return(error(nil)).Once()

		ops := &EVMChainOperations{
			evmSmartContract: scMock,
			logger:           hclog.NewNullLogger(),
		}

		require.Error(t, ops.SendTx(ctx, nil, batch))
		require.NoError(t, ops.SendTx(ctx, nil, batch))

		scMock.AssertExpectations(t)
	})
}

// newFeeTokenNode answers eth_chainId and the eth_calls named in results by their selector.
func newFeeTokenNode(t *testing.T, results map[string][]byte) string {
	t.Helper()

	selectors := map[string]string{
		"userTokens": "userTokens(address)",
		"balanceOf":  "balanceOf(address)",
		"decimals":   "decimals()",
	}
	bySelector := map[string][]byte{}

	for name, output := range results {
		bySelector[hex.EncodeToString(crypto.Keccak256([]byte(selectors[name]))[:4])] = output
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}

		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))

		resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}

		switch req.Method {
		case "eth_chainId":
			resp["result"] = "0xa5bf"
		case "eth_call":
			var msg struct {
				Input hexutil.Bytes `json:"input"`
			}

			require.NoError(t, json.Unmarshal(req.Params[0], &msg))

			resp["result"] = hexutil.Bytes(bySelector[hex.EncodeToString(msg.Input[:4])])
		default:
			resp["error"] = map[string]any{"code": -32000, "message": "unsupported"}
		}

		require.NoError(t, json.NewEncoder(w).Encode(resp))
	}))

	t.Cleanup(server.Close)

	return server.URL
}
