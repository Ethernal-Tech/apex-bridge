package controllers

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/api/model/response"
	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/core"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

const (
	btcChain = "bitcoin"
	// a txid in display order, and the same txid as the oracle keeps it (byte-reversed)
	depositDisplay = "4a5e1e4baab89f3a32518a88c31bc87f618f76673e2cc77ab2127b7afdeda33b"
	depositWire    = "3ba3edfd7a7b12b27ac72c3e67768f617fc81bc3888a51323a9fb8aa4b1e5e4a"
)

func btcConverter() *common.ChainIDConverter {
	return (&common.ChainIDsConfigFile{ChainIDConfig: []common.ChainIDConfig{
		{ChainID: btcChain, ChainIDNum: 13, ChainType: common.ChainTypeBitcoinStr, BitcoinNetwork: "regtest"},
		{ChainID: common.ChainIDStrPrime, ChainIDNum: 1, ChainType: common.ChainTypeCardanoStr},
	}}).ToChainIDConverter()
}

func mustHash(t *testing.T, s string) indexer.Hash {
	t.Helper()

	h, err := chainhash.NewHashFromStr(s)
	require.NoError(t, err)

	return *h
}

type fakeStates struct {
	core.BridgingRequestStateManager
	states map[string]*common.BridgingRequestState
}

func (f *fakeStates) Get(chainID string, hash []byte) (*common.BridgingRequestState, error) {
	return f.states[chainID+string(hash)], nil
}

func (f *fakeStates) GetMultiple(chainID string, hashes [][]byte) ([]*common.BridgingRequestState, error) {
	var result []*common.BridgingRequestState

	for _, h := range hashes {
		if st := f.states[chainID+string(h)]; st != nil {
			result = append(result, st)
		}
	}

	return result, nil
}

type fakeStore struct {
	indexer.StorageHandler
	txs map[indexer.Hash]*indexer.Tx
}

func (f *fakeStore) GetTx(txid indexer.Hash) (*indexer.Tx, error) {
	if tx, ok := f.txs[txid]; ok {
		return tx, nil
	}

	return nil, indexer.ErrNotFound
}

type fakeConflicts struct {
	inputs   []indexer.Outpoint
	outputs  []indexer.TxOutput
	spenders map[indexer.Outpoint]*indexer.Tx
	err      error
}

func (f *fakeConflicts) Deposit(txid indexer.Hash) (*BitcoinDeposit, error) {
	if f.err != nil || len(f.inputs) == 0 {
		return nil, f.err
	}

	deposit := &BitcoinDeposit{Tx: &indexer.Tx{TxID: txid, Outputs: f.outputs}}

	for _, in := range f.inputs {
		if spender := f.spenders[in]; spender != nil {
			deposit.Spenders = append(deposit.Spenders, spender)
		}
	}

	return deposit, nil
}

func get(t *testing.T, handler http.HandlerFunc, query url.Values) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, "/x?"+query.Encode(), nil)
	rec := httptest.NewRecorder()
	handler(rec, req)

	return rec
}

// bridgeScript is a taproot script standing in for the bridging address.
var bridgeScript = append([]byte{0x51, 0x20}, make([]byte, 32)...)

func otherScript() []byte {
	s := append([]byte{0x51, 0x20}, make([]byte, 32)...)
	s[2] = 0x01

	return s
}

func noteScript(t *testing.T) []byte {
	t.Helper()

	// a valid SKY note toward the destination chain 1 with one receiver
	script, err := sendtx.NoteScript(&sendtx.Note{
		Type: sendtx.TypeBridge, DestChainID: 3,
		Receiver: sendtx.Receiver{Encoding: sendtx.EncodingEVM, Bytes: make([]byte, 20)},
	})
	require.NoError(t, err)

	return script
}

func newOracleStateController(
	states map[string]*common.BridgingRequestState, chain *BitcoinChainAPI,
) *OracleStateControllerImpl {
	return NewOracleStateController(
		&core.AppConfig{
			BitcoinChains: map[string]*oCore.BitcoinChainConfig{btcChain: {}},
			CardanoChains: map[string]*oCore.CardanoChainConfig{common.ChainIDStrPrime: {}},
		},
		&fakeStates{states: states}, nil, nil, nil,
		map[string]*BitcoinChainAPI{btcChain: chain}, nil, hclog.NewNullLogger())
}

func hasFailed(t *testing.T, c *OracleStateControllerImpl, txHash string) (bool, int) {
	t.Helper()

	rec := get(t, c.getHasTxFailed, url.Values{"chainId": {btcChain}, "txHash": {txHash}, "ttl": {"1"}})
	if rec.Code != http.StatusOK {
		return false, rec.Code
	}

	var resp response.HasTxFailedResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

	return resp.Failed, rec.Code
}

func TestGetHasTxFailedBitcoin(t *testing.T) {
	t.Parallel()

	txid := mustHash(t, depositDisplay)
	in1 := indexer.Outpoint{TxID: mustHash(t, strings.Repeat("11", 32)), Vout: 0}
	in2 := indexer.Outpoint{TxID: mustHash(t, strings.Repeat("22", 32)), Vout: 1}

	sweep := &indexer.Tx{ // spends an input and pays elsewhere: a conflict without a bridge output
		TxID:    mustHash(t, strings.Repeat("33", 32)),
		Inputs:  []indexer.TxInput{{TxID: in1.TxID, Vout: in1.Vout}},
		Outputs: []indexer.TxOutput{{Value: 1000, PkScript: otherScript()}},
	}
	sweep2 := &indexer.Tx{
		TxID:    mustHash(t, strings.Repeat("44", 32)),
		Inputs:  []indexer.TxInput{{TxID: in2.TxID, Vout: in2.Vout}},
		Outputs: []indexer.TxOutput{{Value: 1000, PkScript: otherScript()}},
	}
	// a bridge output without a note is not a bridging replacement
	noNote := &indexer.Tx{
		TxID:    mustHash(t, strings.Repeat("55", 32)),
		Inputs:  []indexer.TxInput{{TxID: in2.TxID, Vout: in2.Vout}},
		Outputs: []indexer.TxOutput{{Value: 1000, PkScript: bridgeScript}},
	}

	chainWith := func(src BitcoinConflictSource, confirmed ...*indexer.Tx) *BitcoinChainAPI {
		store := &fakeStore{txs: map[indexer.Hash]*indexer.Tx{}}
		for _, tx := range confirmed {
			store.txs[tx.TxID] = tx
		}

		return &BitcoinChainAPI{DB: store, BridgeScripts: [][]byte{bridgeScript}, Conflicts: src}
	}

	t.Run("AD-1310: no conflict source, an unknown tx is 501, never false", func(t *testing.T) {
		t.Parallel()

		failed, code := hasFailed(t, newOracleStateController(nil, chainWith(nil)), depositDisplay)
		require.Equal(t, http.StatusNotImplemented, code)
		require.False(t, failed)
	})

	t.Run("no conflict source: a known or confirmed tx is still false", func(t *testing.T) {
		t.Parallel()

		states := map[string]*common.BridgingRequestState{btcChain + string(txid[:]): {}}
		failed, code := hasFailed(t, newOracleStateController(states, chainWith(nil)), depositDisplay)
		require.Equal(t, http.StatusOK, code)
		require.False(t, failed)

		failed, code = hasFailed(t, newOracleStateController(nil, chainWith(nil, &indexer.Tx{TxID: txid})), "0x"+depositDisplay)
		require.Equal(t, http.StatusOK, code)
		require.False(t, failed)
	})

	t.Run("a known bridging request is not failed, even when every input is conflicted", func(t *testing.T) {
		t.Parallel()

		src := &fakeConflicts{inputs: []indexer.Outpoint{in1}, spenders: map[indexer.Outpoint]*indexer.Tx{in1: sweep}}
		states := map[string]*common.BridgingRequestState{btcChain + string(txid[:]): {}}

		failed, _ := hasFailed(t, newOracleStateController(states, chainWith(src)), depositDisplay)
		require.False(t, failed)
	})

	t.Run("confirmed in the indexer is not failed", func(t *testing.T) {
		t.Parallel()

		src := &fakeConflicts{inputs: []indexer.Outpoint{in1}, spenders: map[indexer.Outpoint]*indexer.Tx{in1: sweep}}
		deposit := &indexer.Tx{TxID: txid}

		failed, _ := hasFailed(t, newOracleStateController(nil, chainWith(src, deposit)), depositDisplay)
		require.False(t, failed)
	})

	t.Run("every input spent by a conflicting tx is failed", func(t *testing.T) {
		t.Parallel()

		src := &fakeConflicts{
			inputs:   []indexer.Outpoint{in1, in2},
			spenders: map[indexer.Outpoint]*indexer.Tx{in1: sweep, in2: sweep2},
		}

		failed, _ := hasFailed(t, newOracleStateController(nil, chainWith(src)), depositDisplay)
		require.True(t, failed)
	})

	t.Run("one conflicting input is enough, the other still unspent", func(t *testing.T) {
		t.Parallel()

		src := &fakeConflicts{
			inputs:   []indexer.Outpoint{in1, in2},
			spenders: map[indexer.Outpoint]*indexer.Tx{in1: sweep},
		}

		failed, _ := hasFailed(t, newOracleStateController(nil, chainWith(src)), depositDisplay)
		require.True(t, failed)
	})

	t.Run("no input conflicted is pending", func(t *testing.T) {
		t.Parallel()

		src := &fakeConflicts{inputs: []indexer.Outpoint{in1, in2}}

		failed, code := hasFailed(t, newOracleStateController(nil, chainWith(src)), depositDisplay)
		require.Equal(t, http.StatusOK, code)
		require.False(t, failed)
	})

	t.Run("a spender with a bridge output but no SKY note is a conflict", func(t *testing.T) {
		t.Parallel()

		src := &fakeConflicts{
			inputs:   []indexer.Outpoint{in1, in2},
			spenders: map[indexer.Outpoint]*indexer.Tx{in1: sweep, in2: noNote},
		}

		failed, _ := hasFailed(t, newOracleStateController(nil, chainWith(src)), depositDisplay)
		require.True(t, failed)
	})

	t.Run("a replacement with a bridge output and a SKY note is not failed", func(t *testing.T) {
		t.Parallel()

		replacement := &indexer.Tx{
			TxID:   mustHash(t, strings.Repeat("66", 32)),
			Inputs: []indexer.TxInput{{TxID: in2.TxID, Vout: in2.Vout}},
			Outputs: []indexer.TxOutput{
				{Value: 100_000, PkScript: bridgeScript}, {PkScript: noteScript(t)},
			},
		}
		src := &fakeConflicts{
			inputs:   []indexer.Outpoint{in2},
			spenders: map[indexer.Outpoint]*indexer.Tx{in2: replacement},
		}

		failed, _ := hasFailed(t, newOracleStateController(nil, chainWith(src)), depositDisplay)
		require.False(t, failed)

		// but a conflicting spend of another input still fails the deposit
		src.inputs = []indexer.Outpoint{in1, in2}
		src.spenders[in1] = sweep

		failed, _ = hasFailed(t, newOracleStateController(nil, chainWith(src)), depositDisplay)
		require.True(t, failed)
	})

	t.Run("AD-1310: replacedBy is the replacement with the note of the deposit", func(t *testing.T) {
		t.Parallel()

		replacement := &indexer.Tx{
			TxID:   mustHash(t, strings.Repeat("66", 32)),
			Inputs: []indexer.TxInput{{TxID: in1.TxID, Vout: in1.Vout}},
			Outputs: []indexer.TxOutput{
				{Value: 100_000, PkScript: bridgeScript}, {PkScript: noteScript(t)},
			},
		}
		otherNote, err := sendtx.NoteScript(&sendtx.Note{
			Type: sendtx.TypeBridge, DestChainID: 3,
			Receiver: sendtx.Receiver{Encoding: sendtx.EncodingEVM, Bytes: bytes.Repeat([]byte{1}, 20)},
		})
		require.NoError(t, err)

		ask := func(outputs []indexer.TxOutput, spenders ...*indexer.Tx) response.HasTxFailedResponse {
			src := &fakeConflicts{outputs: outputs, spenders: map[indexer.Outpoint]*indexer.Tx{}}

			for i, spender := range spenders {
				op := []indexer.Outpoint{in1, in2}[i]
				src.inputs = append(src.inputs, op)
				src.spenders[op] = spender
			}

			rec := get(t, newOracleStateController(nil, chainWith(src)).getHasTxFailed,
				url.Values{"chainId": {btcChain}, "txHash": {depositDisplay}, "ttl": {"1"}})
			require.Equal(t, http.StatusOK, rec.Code)

			var resp response.HasTxFailedResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

			return resp
		}

		// another amount, the same request
		same := []indexer.TxOutput{{Value: 50_000, PkScript: bridgeScript}, {PkScript: noteScript(t)}}
		require.Equal(t, response.HasTxFailedResponse{ReplacedBy: strings.Repeat("66", 32)}, ask(same, replacement))

		// another request, or no note in the deposit: bridged anyway, but not the same request
		other := []indexer.TxOutput{{Value: 50_000, PkScript: bridgeScript}, {PkScript: otherNote}}
		require.Equal(t, response.HasTxFailedResponse{}, ask(other, replacement))
		require.Equal(t, response.HasTxFailedResponse{}, ask(same[:1], replacement))

		// a conflict on another input wins
		require.Equal(t, response.HasTxFailedResponse{Failed: true}, ask(same, replacement, sweep2))
	})

	t.Run("a deposit that spends its own inputs is not conflicted with itself", func(t *testing.T) {
		t.Parallel()

		self := &indexer.Tx{TxID: txid}
		src := &fakeConflicts{inputs: []indexer.Outpoint{in1}, spenders: map[indexer.Outpoint]*indexer.Tx{in1: self}}

		failed, _ := hasFailed(t, newOracleStateController(nil, chainWith(src)), depositDisplay)
		require.False(t, failed)
	})

	t.Run("a source that knows no inputs of the tx: pending", func(t *testing.T) {
		t.Parallel()

		failed, _ := hasFailed(t, newOracleStateController(nil, chainWith(&fakeConflicts{})), depositDisplay)
		require.False(t, failed)
	})

	t.Run("a source error is a bad request, never a failed verdict", func(t *testing.T) {
		t.Parallel()

		src := &fakeConflicts{err: errors.New("boom")}

		failed, code := hasFailed(t, newOracleStateController(nil, chainWith(src)), depositDisplay)
		require.Equal(t, http.StatusBadRequest, code)
		require.False(t, failed)
	})

	t.Run("a malformed txid is a bad request", func(t *testing.T) {
		t.Parallel()

		for _, bad := range []string{"", "zz", depositDisplay[:62], depositDisplay + "00", strings.Repeat("g", 64)} {
			_, code := hasFailed(t, newOracleStateController(nil, chainWith(nil)), bad)
			require.Equal(t, http.StatusBadRequest, code, bad)
		}
	})
}

func TestBridgingRequestStateControllerBitcoin(t *testing.T) {
	t.Parallel()

	conv := btcConverter()
	wire, err := chainhash.NewHashFromStr(depositDisplay)
	require.NoError(t, err)

	state := common.NewBridgingRequestState(btcChain, wire[:], false)
	state.DestinationChainID = common.ChainIDStrPrime

	c := NewBridgingRequestStateController(
		&fakeStates{states: map[string]*common.BridgingRequestState{btcChain + string(wire[:]): state}},
		conv, hclog.NewNullLogger())

	t.Run("get by the displayed txid, answers with the displayed txid", func(t *testing.T) {
		t.Parallel()

		rec := get(t, c.get, url.Values{"chainId": {btcChain}, "txHash": {depositDisplay}})
		require.Equal(t, http.StatusOK, rec.Code)

		var resp response.BridgingRequestStateResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Equal(t, depositDisplay, resp.SourceTxHash)
		require.NotEqual(t, depositWire, resp.SourceTxHash)
	})

	t.Run("the wire order is another txid", func(t *testing.T) {
		t.Parallel()

		rec := get(t, c.get, url.Values{"chainId": {btcChain}, "txHash": {depositWire}})
		require.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("get multiple keys by the displayed txid", func(t *testing.T) {
		t.Parallel()

		rec := get(t, c.getMultiple, url.Values{"chainId": {btcChain}, "txHash": {depositDisplay}})
		require.Equal(t, http.StatusOK, rec.Code)

		var resp map[string]*response.BridgingRequestStateResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Contains(t, resp, depositDisplay)
	})

	t.Run("a bad txid is rejected", func(t *testing.T) {
		t.Parallel()

		rec := get(t, c.get, url.Values{"chainId": {btcChain}, "txHash": {"abcd"}})
		require.Equal(t, http.StatusBadRequest, rec.Code)
	})
}

type fakeManager struct {
	common.BridgingAddressesManager
	payment map[uint8][]string
}

func (f *fakeManager) GetAllPaymentAddresses(chainID uint8) []string { return f.payment[chainID] }

type fakeCoordinator struct {
	common.BridgingAddressesCoordinator
	called bool
}

func (f *fakeCoordinator) GetAddressToBridgeTo(uint8, bool) (common.AddressAndAmount, error) {
	f.called = true

	return common.AddressAndAmount{Address: "cardano-addr"}, nil
}

func TestBridgingAddressControllerBitcoin(t *testing.T) {
	t.Parallel()

	const bridgeAddr = "bcrt1pbridge"

	conv := btcConverter()
	manager := &fakeManager{payment: map[uint8][]string{13: {bridgeAddr}}}
	coordinator := &fakeCoordinator{}
	c := NewBridgingAddressController(coordinator, manager, *conv, &oCore.AppConfig{}, hclog.NewNullLogger())

	t.Run("the bech32m bridge address, not the cardano coordinator", func(t *testing.T) {
		t.Parallel()

		rec := get(t, c.getBridgingAddressToBridgeTo, url.Values{"chainId": {btcChain}, "containsNativeTokens": {"false"}})
		require.Equal(t, http.StatusOK, rec.Code)

		var resp response.BridgingAddressResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Equal(t, bridgeAddr, resp.Address)
		require.Equal(t, btcChain, resp.ChainID)
		require.False(t, coordinator.called)
	})

	t.Run("all addresses", func(t *testing.T) {
		t.Parallel()

		rec := get(t, c.getAllBridgingAddresses, url.Values{"chainId": {btcChain}})
		require.Equal(t, http.StatusOK, rec.Code)

		var resp response.AllBridgingAddressesResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Equal(t, []string{bridgeAddr}, resp.Addresses)
	})

	t.Run("no address yet is an error", func(t *testing.T) {
		t.Parallel()

		empty := NewBridgingAddressController(
			coordinator, &fakeManager{}, *conv, &oCore.AppConfig{}, hclog.NewNullLogger())

		rec := get(t, empty.getBridgingAddressToBridgeTo,
			url.Values{"chainId": {btcChain}, "containsNativeTokens": {"false"}})
		require.Equal(t, http.StatusBadRequest, rec.Code)
	})
}

func TestSettingsResponseBitcoin(t *testing.T) {
	t.Parallel()

	cfg := &oCore.BitcoinChainConfig{
		BitcoinChainConfig: bitcointx.BitcoinChainConfig{
			ConfirmationBlockCount: 6,
			MinFeeForBridging:      new(big.Int).Mul(big.NewInt(1000), big.NewInt(10_000_000_000)),
		},
		MinOperationFee:              2000,
		MinColCoinsAllowedToBridge:   3000,
		MaxAmountAllowedToBridgeSats: 5_000_000,
	}

	resp := response.NewSettingsResponse(&core.AppConfig{
		BitcoinChains: map[string]*oCore.BitcoinChainConfig{btcChain: cfg},
		BridgingSettings: oCore.BridgingSettings{
			MaxAmountAllowedToBridge: big.NewInt(1), MaxTokenAmountAllowedToBridge: big.NewInt(1),
		},
	})

	require.Equal(t, "10000000000000", resp.MinChainFeeForBridging[btcChain])
	require.Equal(t, "2000", resp.MinOperationFee[btcChain])
	require.Equal(t, "3000", resp.MinColCoinsAllowedToBridge[btcChain])
	require.Equal(t, uint64(330), resp.MinUtxoChainValue[btcChain], "the dust limit of a taproot output")
	require.Equal(t, uint(6), resp.BitcoinConfirmationBlockCount[btcChain])
	require.Equal(t, uint64(5_000_000), resp.BitcoinMaxAmountAllowedToBridgeSats[btcChain])
	require.Equal(t, int64(330), txbuilder.DustThreshold(bridgeScript))
}
