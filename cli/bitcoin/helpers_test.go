package clibitcoin

import (
	"context"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"testing"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
)

// testKey is a fixed private key (hex), so that failures reproduce.
const testKey = "0000000000000000000000000000000000000000000000000000000000000001"

// fakeProvider is a provider with the UTXOs of one address; Broadcast keeps what it gets.
type fakeProvider struct {
	mu        sync.Mutex
	utxos     map[string][]provider.Utxo
	txs       map[chainhash.Hash]*wire.MsgTx
	broadcast []*wire.MsgTx
	estimate  provider.FeeRate
}

func newFakeProvider() *fakeProvider {
	return &fakeProvider{utxos: map[string][]provider.Utxo{}, txs: map[chainhash.Hash]*wire.MsgTx{}}
}

// fund gives addr a confirmed UTXO of sats, made by a transaction that pays script.
func (f *fakeProvider) fund(addr string, script []byte, sats int64) {
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&chainhash.Hash{byte(len(f.txs) + 1)}, 0), nil, nil))
	tx.AddTxOut(wire.NewTxOut(sats, script))

	f.txs[tx.TxHash()] = tx
	f.utxos[addr] = append(f.utxos[addr], provider.Utxo{
		OutPoint: wire.OutPoint{Hash: tx.TxHash(), Index: 0}, Value: sats, Confirmed: true, BlockHeight: 10,
	})
}

func (f *fakeProvider) GetUtxos(_ context.Context, addr string) ([]provider.Utxo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.utxos[addr], nil
}

func (f *fakeProvider) GetTip(context.Context) (provider.Tip, error) {
	return provider.Tip{Height: 100}, nil
}

func (f *fakeProvider) EstimateFeeRate(context.Context, int) (provider.FeeRate, error) {
	if f.estimate != 0 {
		return f.estimate, nil
	}

	return 2, nil
}

func (f *fakeProvider) Broadcast(_ context.Context, tx *wire.MsgTx) (chainhash.Hash, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.broadcast = append(f.broadcast, tx)

	return tx.TxHash(), nil
}

func (f *fakeProvider) GetTx(_ context.Context, id chainhash.Hash) (*wire.MsgTx, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if tx, ok := f.txs[id]; ok {
		return tx, nil
	}

	return nil, provider.ErrNotFound
}

func (f *fakeProvider) GetTxStatus(context.Context, chainhash.Hash) (provider.TxStatus, error) {
	return provider.TxStatus{State: provider.TxStateConfirmed}, nil
}

// fakeReader is a Blade with one bitcoin chain.
type fakeReader struct {
	validators []eth.ValidatorChainData
	chain      RegisteredChain
	registered bool
}

func (r *fakeReader) ValidatorsChainData(context.Context, uint8) ([]eth.ValidatorChainData, error) {
	return r.validators, nil
}

func (r *fakeReader) RegisteredChain(context.Context, uint8) (RegisteredChain, bool, error) {
	return r.chain, r.registered, nil
}

func validatorData(t *testing.T, n int) []eth.ValidatorChainData {
	t.Helper()

	data := make([]eth.ValidatorChainData, n)

	for i := range data {
		w, err := btcwallet.GenerateWallet()
		require.NoError(t, err)

		data[i] = eth.ValidatorChainData{Key: [4]*big.Int{
			new(big.Int).SetBytes(w.MultiSig.PublicKey().Bytes()),
			new(big.Int).SetBytes(w.Fee.PublicKey().Bytes()),
			big.NewInt(0), big.NewInt(0),
		}}
	}

	return data
}

// chainIDsFile writes a chain IDs config with a bitcoin regtest chain and an EVM and a Cardano one.
func chainIDsFile(t *testing.T) string {
	t.Helper()

	p := filepath.Join(t.TempDir(), "chain_ids.json")
	require.NoError(t, os.WriteFile(p, []byte(`{"chainIDs":[
		{"chainID":"prime","chainIDNum":1,"chainType":"cardano"},
		{"chainID":"nexus","chainIDNum":3,"chainType":"evm"},
		{"chainID":"bitcoin","chainIDNum":13,"chainType":"bitcoin","bitcoinNetwork":"regtest"}]}`), 0o600))

	return p
}

func testConverter(t *testing.T) *common.ChainIDConverter {
	t.Helper()

	cfg, err := common.LoadChainIDsConfig(chainIDsFile(t), "")
	require.NoError(t, err)

	return cfg.ToChainIDConverter()
}

func newTestSigner(t *testing.T, typ AddressType) *Signer {
	t.Helper()

	s, err := NewSigner(testKey, typ, btccommon.NetworkRegtest)
	require.NoError(t, err)

	return s
}

// verifyScripts runs the script engine on every input of tx against prevouts.
func verifyScripts(t *testing.T, tx *wire.MsgTx, prevOuts map[wire.OutPoint]*wire.TxOut) {
	t.Helper()

	fetcher := txscript.NewMultiPrevOutFetcher(prevOuts)
	hashes := txscript.NewTxSigHashes(tx, fetcher)

	for i, in := range tx.TxIn {
		out := prevOuts[in.PreviousOutPoint]
		vm, err := txscript.NewEngine(out.PkScript, tx, i, txscript.StandardVerifyFlags, nil, hashes, out.Value, fetcher)
		require.NoError(t, err)
		require.NoError(t, vm.Execute(), "input %d", i)
	}
}

func newTestSignerKey(t *testing.T, key string, typ AddressType) *Signer {
	t.Helper()

	s, err := NewSigner(key, typ, btccommon.NetworkRegtest)
	require.NoError(t, err)

	return s
}

type ethAddress = ethcommon.Address

type nullOutputter struct{}

func (*nullOutputter) SetError(error)                           {}
func (*nullOutputter) SetCommandResult(common.ICommandResult)   {}
func (*nullOutputter) WriteOutput()                             {}
func (*nullOutputter) WriteCommandResult(common.ICommandResult) {}
func (*nullOutputter) Write(p []byte) (int, error)              { return len(p), nil }
