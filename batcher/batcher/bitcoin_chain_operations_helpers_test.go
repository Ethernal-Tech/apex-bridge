package batcher

import (
	"bytes"
	"context"
	"fmt"
	"math/big"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/batcher/core"
	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Test chain: regtest, 4 validators (k = 3), rounding threshold 6 with a no-batch period of 20%,
// so the confirmed tip is "active" at the offsets 1 to 4 of every window of 6 blocks.
const (
	btcTestChainID = common.ChainIDStrBitcoin
	// a confirmed tip inside the window of H = 60
	btcActiveTip = int64(62)
	btcTestH     = uint32(60)
)

type btcTestUtxo struct {
	addr     string
	txid     chainhash.Hash
	vout     uint32
	value    int64
	height   int64
	spent    int64 // the height of the block that spends it, 0 when unspent
	coinbase bool
}

// fakeBtcStore is the indexer database of a test validator. It records the heights the UTXO set
// was asked for.
type fakeBtcStore struct {
	BitcoinIndexerStore // the methods the batcher does not use stay nil

	mu        sync.Mutex
	tip       int64
	utxos     []btcTestUtxo
	txs       map[chainhash.Hash]*indexer.Tx
	utxoCalls []int64
}

func (s *fakeBtcStore) GetLatestConfirmedPoint() (*indexer.BlockPoint, error) {
	return &indexer.BlockPoint{Height: s.tip, Hash: btcBlockHash(s.tip)}, nil
}

func (s *fakeBtcStore) GetUTXOsByAddress(address string, asOfHeight int64) ([]*indexer.UTXO, error) {
	s.mu.Lock()
	s.utxoCalls = append(s.utxoCalls, asOfHeight)
	s.mu.Unlock()

	if asOfHeight > s.tip {
		return nil, indexer.ErrHeightNotConfirmed
	}

	var out []*indexer.UTXO

	for _, u := range s.utxos {
		if u.addr == address && u.height <= asOfHeight && (u.spent == 0 || u.spent > asOfHeight) {
			out = append(out, &indexer.UTXO{TxID: u.txid, Vout: u.vout, Value: u.value, Height: u.height, Coinbase: u.coinbase})
		}
	}

	return out, nil
}

func (s *fakeBtcStore) GetTx(txid indexer.Hash) (*indexer.Tx, error) {
	if tx, ok := s.txs[txid]; ok && tx.Height <= s.tip {
		return tx, nil
	}

	return nil, indexer.ErrNotFound
}

func (s *fakeBtcStore) GetConfirmedBlockByHeight(height int64) (*indexer.Block, error) {
	block := &indexer.Block{Height: height, Hash: btcBlockHash(height)}

	for id, tx := range s.txs {
		if tx.Height == height {
			block.TxIDs = append(block.TxIDs, id)
		}
	}

	slices.SortFunc(block.TxIDs, func(a, b chainhash.Hash) int { return bytes.Compare(a[:], b[:]) })

	return block, nil
}

// addTx records a confirmed transaction that created the outputs (with the scripts) and spent the
// inputs.
func (s *fakeBtcStore) addTx(txid chainhash.Hash, height int64, spends []wire.OutPoint, scripts [][]byte, values []int64) {
	tx := &indexer.Tx{TxID: txid, Height: height}

	for _, op := range spends {
		tx.Inputs = append(tx.Inputs, indexer.TxInput{TxID: op.Hash, Vout: op.Index})
	}

	for i, sc := range scripts {
		tx.Outputs = append(tx.Outputs, indexer.TxOutput{Value: values[i], PkScript: sc})
	}

	s.txs[txid] = tx
}

// clone makes the store of another validator over the same chain, its UTXOs in reverse order.
func (s *fakeBtcStore) clone() *fakeBtcStore {
	c := &fakeBtcStore{tip: s.tip, utxos: slices.Clone(s.utxos), txs: s.txs}
	slices.Reverse(c.utxos)

	return c
}

func btcBlockHash(height int64) chainhash.Hash {
	return chainhash.HashH([]byte(fmt.Sprintf("block %d", height)))
}

// fakeBtcChain is the node: it knows the block hashes of the best chain.
type fakeBtcChain struct {
	hashes map[int64]chainhash.Hash // overrides
}

func (c *fakeBtcChain) GetBlockHash(_ context.Context, height int64) (chainhash.Hash, error) {
	if h, ok := c.hashes[height]; ok {
		return h, nil
	}

	return btcBlockHash(height), nil
}

type fakeBtcFeeSource struct {
	ref   *indexer.FeeReference
	err   error
	calls atomic.Int32
}

func (f *fakeBtcFeeSource) Reference(context.Context) (*indexer.FeeReference, error) {
	f.calls.Add(1)

	return f.ref, f.err
}

func btcFeeRef(height int64, rate int64) *indexer.FeeReference {
	point := indexer.BlockPoint{Height: height, Hash: btcBlockHash(height)}

	return &indexer.FeeReference{
		Tip: indexer.BlockPoint{Height: height + 1, Hash: btcBlockHash(height + 1)}, Height: height, Hash: point.Hash,
		Window: []indexer.BlockPoint{point}, RawP75: indexer.FeeRateSatPerKvB(rate), BaseRate: indexer.FeeRateSatPerKvB(rate),
	}
}

type btcEnv struct {
	t          *testing.T
	cfg        *bitcointx.BitcoinChainConfig
	wallets    []*btcwallet.Wallet
	data       []eth.ValidatorChainData
	scripts    *bitcointx.BridgeScripts
	bridgeAddr string
	feeAddr    string
}

func newBtcEnv(t *testing.T, mutate ...func(*bitcointx.BitcoinChainConfig)) *btcEnv {
	t.Helper()

	minFee, err := common.SatsToWei(big.NewInt(1000))
	require.NoError(t, err)

	cfg := &bitcointx.BitcoinChainConfig{
		Network:           string(btccommon.NetworkRegtest),
		MinFeeForBridging: minFee,
		NodeRPC:           bitcointx.NodeRPC{URL: "http://127.0.0.1:18443"},
		FeeRate:           bitcointx.FeeRate{MaxFeeRateSatPerKvB: 1_000_000},
		StuckTx:           bitcointx.StuckTx{MaxBoostFeeRateSatPerKvB: 1_000_000, MaxBoostFeeSats: 100_000},
	}
	for _, m := range mutate {
		m(cfg)
	}

	cfg.ApplyDefaults()
	require.NoError(t, cfg.Validate())

	env := &btcEnv{t: t, cfg: cfg}

	for range 4 {
		w, err := btcwallet.GenerateWallet()
		require.NoError(t, err)

		env.wallets = append(env.wallets, w)
		env.data = append(env.data, eth.ValidatorChainData{Key: [4]*big.Int{
			new(big.Int).SetBytes(w.MultiSig.PublicKey().Bytes()),
			new(big.Int).SetBytes(w.Fee.PublicKey().Bytes()),
			big.NewInt(0), big.NewInt(0),
		}})
	}

	env.scripts, err = bitcointx.DeriveBridgeScripts(env.data)
	require.NoError(t, err)

	env.bridgeAddr, env.feeAddr, err = env.scripts.Addresses(btccommon.NetworkRegtest)
	require.NoError(t, err)

	return env
}

// newStore returns a store with the confirmed tip and the standard coins: five bridging UTXOs and
// one fee UTXO, all confirmed long before H.
func (e *btcEnv) newStore(tip int64) *fakeBtcStore {
	s := &fakeBtcStore{tip: tip, txs: map[chainhash.Hash]*indexer.Tx{}}

	for i := range 5 {
		s.utxos = append(s.utxos, e.utxo(e.bridgeAddr, i, 200_000, 10))
	}

	s.utxos = append(s.utxos, e.utxo(e.feeAddr, 100, 100_000, 10))

	for _, u := range s.utxos {
		s.addTx(u.txid, u.height, nil, nil, nil)
	}

	return s
}

func (e *btcEnv) utxo(addr string, i int, value, height int64) btcTestUtxo {
	return btcTestUtxo{addr: addr, txid: chainhash.HashH([]byte(fmt.Sprintf("utxo %s %d", addr, i))),
		vout: uint32(i % 3), value: value, height: height}
}

// ops creates the operations of validator i over the store. The bridge reports prev as the last
// confirmed batch.
func (e *btcEnv) ops(
	i int, store *fakeBtcStore, fee *indexer.FeeReference, prev *eth.ConfirmedBatch,
) (*BitcoinChainOperations, *fakeBtcFeeSource) {
	e.t.Helper()

	bridge := &eth.BridgeSmartContractMock{}
	bridge.On("GetValidatorsChainData", mock.Anything, btcTestChainID).Return(e.data, nil)

	if prev == nil {
		prev = &eth.ConfirmedBatch{}
	}

	bridge.On("GetConfirmedBatch", mock.Anything, btcTestChainID).Return(prev, nil)

	return e.opsWithBridge(i, store, fee, bridge)
}

func (e *btcEnv) opsWithBridge(
	i int, store *fakeBtcStore, fee *indexer.FeeReference, bridge eth.IBridgeSmartContract,
) (*BitcoinChainOperations, *fakeBtcFeeSource) {
	e.t.Helper()

	source := &fakeBtcFeeSource{ref: fee}

	ops, err := newBitcoinChainOperations(e.cfg, nil, store, e.wallets[i], source, &fakeBtcChain{}, bridge,
		hclog.NewNullLogger())
	require.NoError(e.t, err)

	return ops, source
}

func (e *btcEnv) receiverAddr(seed byte) string {
	e.t.Helper()

	key, err := btcwallet.NewKey(append(make([]byte, 31), seed))
	require.NoError(e.t, err)

	addr, err := btcwallet.P2TRAddress(key.PublicKey(), btccommon.NetworkRegtest)
	require.NoError(e.t, err)

	return addr
}

func satsWei(sats int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(sats), big.NewInt(10_000_000_000))
}

func btcTx(nonce uint64, typ common.ConfirmedTxType, receivers ...eth.BridgeReceiver) eth.ConfirmedTransaction {
	return eth.ConfirmedTransaction{Nonce: nonce, TransactionType: uint8(typ), Receivers: receivers}
}

func btcRecv(addr string, sats int64) eth.BridgeReceiver {
	return eth.BridgeReceiver{DestinationAddress: addr, Amount: satsWei(sats), AmountWrapped: big.NewInt(0)}
}

func (e *btcEnv) simpleTxs() []eth.ConfirmedTransaction {
	return []eth.ConfirmedTransaction{
		btcTx(1, common.BridgingConfirmedTxType, btcRecv(e.receiverAddr(1), 150_000), btcRecv(common.EthZeroAddr, 2_000)),
		btcTx(2, common.BridgingConfirmedTxType, btcRecv(e.receiverAddr(2), 90_000)),
	}
}

func mustGenerate(t *testing.T, ops *BitcoinChainOperations, txs []eth.ConfirmedTransaction, id uint64,
) *core.GeneratedBatchTxData {
	t.Helper()

	data, err := ops.GenerateBatchTransaction(context.Background(), btcTestChainID, txs, id)
	require.NoError(t, err)

	return data
}

func decodeRecord(t *testing.T, data *core.GeneratedBatchTxData) *btcwallet.Batch {
	t.Helper()

	batch, err := btcwallet.DecodeBatch(data.TxRaw)
	require.NoError(t, err)

	return batch
}
