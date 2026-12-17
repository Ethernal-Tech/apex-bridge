package relayer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"
)

// stuckFixture is a batch with an anchor in b and in cancel_b, a cheap b (about 1 sat/vB).
type stuckFixture struct {
	batch    *btcwallet.Batch
	record   []byte
	b        *wire.MsgTx
	cancel   *wire.MsgTx
	bFee     int64
	cancelFe int64
}

func newStuckFixture(t *testing.T, id int) *stuckFixture {
	t.Helper()

	payment := make([]btcwallet.XOnlyPubKey, 4)
	fee := make([]btcwallet.XOnlyPubKey, 4)

	for i := range payment {
		m := sha256.Sum256([]byte(fmt.Sprintf("stuck-test/%d/payment", i)))
		f := sha256.Sum256([]byte(fmt.Sprintf("stuck-test/%d/fee", i)))

		w, err := btcwallet.NewWallet(m[:], f[:])
		require.NoError(t, err)

		payment[i], fee[i] = w.MultiSig.PublicKey(), w.Fee.PublicKey()
	}

	bridge, err := btcwallet.NewBridgeMultiATaprootScript(payment)
	require.NoError(t, err)

	feeScript, err := btcwallet.NewBridgeMultiATaprootScript(fee)
	require.NoError(t, err)

	batch := &btcwallet.Batch{Tx: wire.NewMsgTx(btcwallet.BatchTxVersion), Bridge: bridge, Fee: feeScript}

	for i, group := range []btcwallet.InputGroup{
		btcwallet.GroupBridging, btcwallet.GroupFee, btcwallet.GroupBridging, btcwallet.GroupFee,
	} {
		hash := chainhash.Hash(sha256.Sum256([]byte(fmt.Sprintf("stuck-test/%d/utxo/%d", id, i))))
		in := wire.NewTxIn(wire.NewOutPoint(&hash, uint32(i)), nil, nil)
		in.Sequence = txbuilder.BatchSequence

		batch.Tx.AddTxIn(in)
		batch.Amounts = append(batch.Amounts, 100_000+int64(i)*1_000)
		batch.Groups = append(batch.Groups, group)
	}

	// inputs 406000, outputs 405000 + anchor 240 + tag: b pays 760 sat
	batch.Tx.AddTxOut(wire.NewTxOut(405_000, btcwallet.P2TRPkScript(bridge.OutputKey())))
	batch.Tx.AddTxOut(wire.NewTxOut(txbuilder.AnchorValue, txbuilder.AnchorScript()))
	batch.Tx.AddTxOut(wire.NewTxOut(0, txbuilder.BatchTagScript(uint64(id))))
	batch.Tx.LockTime = 880_000

	batch.Cancel = wire.NewMsgTx(btcwallet.BatchTxVersion)

	for _, i := range []int{1, 3} {
		in := wire.NewTxIn(&batch.Tx.TxIn[i].PreviousOutPoint, nil, nil)
		in.Sequence = txbuilder.BatchSequence

		batch.Cancel.AddTxIn(in)
	}

	// inputs 204000: change 203000 + anchor 240 -> pays 760 sat
	batch.Cancel.AddTxOut(wire.NewTxOut(203_000, btcwallet.P2TRPkScript(feeScript.OutputKey())))
	batch.Cancel.AddTxOut(wire.NewTxOut(txbuilder.AnchorValue, txbuilder.AnchorScript()))
	batch.Cancel.AddTxOut(wire.NewTxOut(0, txbuilder.CancelTagScript(uint64(id))))
	batch.Cancel.LockTime = 880_006

	record, err := btcwallet.EncodeBatch(batch)
	require.NoError(t, err)

	decoded, err := btcwallet.DecodeBatch(record)
	require.NoError(t, err)

	fb, fc, err := txbuilder.Fees(decoded)
	require.NoError(t, err)

	return &stuckFixture{batch: decoded, record: record, b: decoded.Tx, cancel: decoded.Cancel, bFee: fb, cancelFe: fc}
}

func (f *stuckFixture) submission(t *testing.T, id uint64, accepted bool, hSubmit int64) *BitcoinSubmission {
	t.Helper()

	rawB, err := serializeTx(f.b)
	require.NoError(t, err)

	rawC, err := serializeTx(f.cancel)
	require.NoError(t, err)

	return &BitcoinSubmission{
		BatchID: id, TxID: f.b.TxHash().String(), Accepted: accepted, HSubmit: hSubmit,
		RawTx: rawB, CancelRawTx: rawC, BatchRecord: f.record,
	}
}

// fakeStuckNode is a node with a mempool and a chain, driven by the tests.
type fakeStuckNode struct {
	provider.ITxProvider

	mu sync.Mutex

	tip        int64
	tipErr     error
	mempool    map[chainhash.Hash]*provider.MempoolEntry
	mined      map[chainhash.Hash]int64
	estimate   provider.FeeRate
	estimateEr error
	utxos      []provider.Utxo

	// broadcastFn decides the answer for a transaction; nil accepts it into the mempool
	broadcastFn func(tx *wire.MsgTx) error
	packageFn   func(txs []*wire.MsgTx) error
	// packageResult, when set, answers submitpackage with a full result
	packageResult func(txs []*wire.MsgTx) (*provider.PackageResult, error)
	onStatus      func()
	// hideEntry lists txids getmempoolentry does not find although the status says mempool
	hideEntry map[chainhash.Hash]bool

	broadcasts []*wire.MsgTx
	packages   [][]*wire.MsgTx
}

func newFakeStuckNode(relayerUtxos ...int64) *fakeStuckNode {
	n := &fakeStuckNode{
		mempool:  map[chainhash.Hash]*provider.MempoolEntry{},
		mined:    map[chainhash.Hash]int64{},
		estimate: 50, // sat/vB
	}

	for i, v := range relayerUtxos {
		h := chainhash.Hash(sha256.Sum256([]byte(fmt.Sprintf("relayer-utxo/%d", i))))
		n.utxos = append(n.utxos, provider.Utxo{OutPoint: *wire.NewOutPoint(&h, 0), Value: v, Confirmed: true})
	}

	return n
}

func (n *fakeStuckNode) GetTip(context.Context) (provider.Tip, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	return provider.Tip{Height: n.tip}, n.tipErr
}

func (n *fakeStuckNode) GetTxStatus(_ context.Context, id chainhash.Hash) (provider.TxStatus, error) {
	if n.onStatus != nil {
		n.onStatus()
	}

	n.mu.Lock()
	defer n.mu.Unlock()

	if h, ok := n.mined[id]; ok {
		return provider.TxStatus{State: provider.TxStateConfirmed, BlockHeight: h}, nil
	}

	if _, ok := n.mempool[id]; ok {
		return provider.TxStatus{State: provider.TxStateMempool}, nil
	}

	return provider.TxStatus{}, nil
}

func (n *fakeStuckNode) GetMempoolEntry(_ context.Context, id chainhash.Hash) (*provider.MempoolEntry, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	if e, ok := n.mempool[id]; ok && !n.hideEntry[id] {
		return e, nil
	}

	return nil, provider.ErrNotFound
}

func (n *fakeStuckNode) EstimateSmartFee(context.Context, int) (provider.FeeEstimate, error) {
	return provider.FeeEstimate{FeeRate: n.estimate, Blocks: 1}, n.estimateEr
}

func (n *fakeStuckNode) GetUtxos(context.Context, string) ([]provider.Utxo, error) {
	return n.utxos, nil
}

func (n *fakeStuckNode) addToMempool(tx *wire.MsgTx, fee int64) {
	n.mempool[tx.TxHash()] = &provider.MempoolEntry{BaseFee: fee, ModifiedFee: fee, DescendantFee: fee}
}

func (n *fakeStuckNode) Broadcast(_ context.Context, tx *wire.MsgTx) (chainhash.Hash, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.broadcasts = append(n.broadcasts, tx)

	if n.broadcastFn != nil {
		if err := n.broadcastFn(tx); err != nil {
			return chainhash.Hash{}, err
		}
	}

	n.addToMempool(tx, 1000)

	return tx.TxHash(), nil
}

func (n *fakeStuckNode) SubmitPackage(_ context.Context, txs []*wire.MsgTx) (*provider.PackageResult, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.packages = append(n.packages, txs)

	if n.packageResult != nil {
		return n.packageResult(txs)
	}

	if n.packageFn != nil {
		if err := n.packageFn(txs); err != nil {
			return nil, err
		}
	}

	for _, tx := range txs {
		n.addToMempool(tx, 1000)
	}

	return &provider.PackageResult{Message: "success"}, nil
}

func (n *fakeStuckNode) broadcastIDs() []chainhash.Hash {
	n.mu.Lock()
	defer n.mu.Unlock()

	out := make([]chainhash.Hash, len(n.broadcasts))
	for i, tx := range n.broadcasts {
		out[i] = tx.TxHash()
	}

	return out
}

type stuckRig struct {
	t       *testing.T
	r       *stuckTxRoutine
	node    *fakeStuckNode
	store   *BitcoinSubmissionStore
	fx      *stuckFixture
	signer  *bitcointx.RelayerSigner
	logs    *bytes.Buffer
	address string
}

func testStuckCfg() bitcointx.StuckTx {
	return bitcointx.StuckTx{
		BoostAfterBlocks: 3, CancelAfterBlocks: 6, PollIntervalSeconds: 30,
		MaxBoostFeeRateSatPerKvB: 100_000, MaxBoostFeeSats: 50_000,
	}
}

func newStuckRig(t *testing.T, node *fakeStuckNode) *stuckRig {
	t.Helper()

	raw := sha256.Sum256([]byte("relayer-key"))

	signer, err := bitcointx.NewRelayerSigner(raw[:])
	require.NoError(t, err)

	address, err := signer.Address(btccommon.NetworkRegtest)
	require.NoError(t, err)

	store, err := NewBitcoinSubmissionStore(filepath.Join(t.TempDir(), "relayer.db"), "btc")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	logs := &bytes.Buffer{}
	logger := hclog.New(&hclog.LoggerOptions{Output: logs, Level: hclog.Trace})

	feeCfg := bitcointx.FeeRate{MinRelayFeeSatPerKvB: 1000, IncrementalRelayFeeSatPerKvB: 1000}

	rig := &stuckRig{
		t: t, node: node, store: store, fx: newStuckFixture(t, 1), signer: signer, logs: logs, address: address,
	}
	rig.r = newStuckTxRoutine("btc", node, store, signer, address, testStuckCfg(), feeCfg, logger, nil)

	return rig
}

// restart is a new routine on the same store, as after a restart of the relayer.
func (s *stuckRig) restart() {
	s.r = newStuckTxRoutine("btc", s.node, s.store, s.signer, s.address, s.r.cfg, s.r.feeCfg, hclog.New(
		&hclog.LoggerOptions{Output: s.logs, Level: hclog.Trace}), s.r.mu)
}

func (s *stuckRig) put(sub *BitcoinSubmission) {
	s.t.Helper()
	require.NoError(s.t, s.store.Put(sub))
}

func (s *stuckRig) step(height int64) {
	s.t.Helper()
	require.NoError(s.t, s.r.step(context.Background(), height))
}

func (s *stuckRig) get() *BitcoinSubmission {
	s.t.Helper()

	sub, err := s.store.Get()
	require.NoError(s.t, err)

	return sub
}

const hSubmit = int64(1000)

func TestStuckTxRebroadcastsBatchTheNodeLost(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))

	rig.step(hSubmit + 1)

	require.Equal(t, []chainhash.Hash{rig.fx.b.TxHash()}, node.broadcastIDs())

	// in the mempool again: nothing to do
	rig.step(hSubmit + 2)
	require.Len(t, node.broadcasts, 1)
	require.Nil(t, rig.get().Boost, "no boost before H_submit + 3")
}

func TestStuckTxBoostsAtBoostHeight(t *testing.T) {
	node := newFakeStuckNode(200_000, 50_000)
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)

	rig.step(hSubmit + 2)
	require.Empty(t, node.broadcasts)

	rig.step(hSubmit + 3)
	require.Len(t, node.broadcasts, 1)

	child := node.broadcasts[0]
	boost := rig.get().Boost
	require.NotNil(t, boost)
	require.True(t, boost.Accepted)
	require.Equal(t, child.TxHash().String(), boost.TxID)
	require.Equal(t, int64(50_000), boost.FeeRateSatPerKvB, "the estimate of the node, 50 sat/vB")

	// spends the anchor of b first, then a relayer utxo, and pays the change to the relayer
	require.Equal(t, wire.NewOutPoint(ptr(rig.fx.b.TxHash()), 1), &child.TxIn[0].PreviousOutPoint)
	require.Len(t, child.TxIn, 2)
	require.Len(t, child.TxOut, 1)
	require.Equal(t, rig.signer.PkScript(), child.TxOut[0].PkScript)
	require.Empty(t, child.TxIn[0].Witness, "the anchor needs no witness")
	require.Len(t, child.TxIn[1].Witness, 1, "key path signature")
	require.Equal(t, int32(3), child.Version, "TRUC")

	// the package of b and the child reaches the target rate
	parent, err := txbuilder.BatchParent(rig.fx.batch)
	require.NoError(t, err)

	require.GreaterOrEqual(t, (parent.Fee+boost.FeeSats)*1000/int64(parent.VSize+vsizeOf(child)), int64(50_000)-50)

	// a second block at the same estimate does not boost again
	rig.step(hSubmit + 4)
	require.Len(t, node.broadcasts, 1)
}

func vsizeOf(tx *wire.MsgTx) int {
	return (3*tx.SerializeSizeStripped() + tx.SerializeSize() + 3) / 4
}

func ptr[T any](v T) *T { return &v }

func TestStuckTxBoostRateIsCapped(t *testing.T) {
	node := newFakeStuckNode(1_000_000)
	node.estimate = 800 // sat/vB, far above MaxBoostFeeRate (100 sat/vB)
	rig := newStuckRig(t, node)
	rig.r.cfg.MaxBoostFeeSats = 1_000_000
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)

	rig.step(hSubmit + 3)

	boost := rig.get().Boost
	require.NotNil(t, boost)
	require.Equal(t, int64(100_000), boost.FeeRateSatPerKvB)

	parent, err := txbuilder.BatchParent(rig.fx.batch)
	require.NoError(t, err)

	child := node.broadcasts[0]
	pkgRate := (parent.Fee + boost.FeeSats) * 1000 / int64(parent.VSize+vsizeOf(child))
	require.LessOrEqual(t, pkgRate, int64(100_000)+100, "the package pays at most the capped rate")
}

func TestStuckTxBoostFeeIsCapped(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	rig.r.cfg.MaxBoostFeeSats = 300 // a boost at 50 sat/vB needs far more
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)

	rig.step(hSubmit + 3)

	require.Empty(t, node.broadcasts)
	require.Nil(t, rig.get().Boost)
	require.Contains(t, rig.logs.String(), "more than the configured maximum")
}

func TestStuckTxNoDoubleBoostAfterRestart(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)

	// the node does not answer the first send: the child is stored, not accepted (a crash between
	// the store and the send looks the same)
	fail := true
	node.broadcastFn = func(*wire.MsgTx) error {
		if fail {
			return errors.New("connection reset")
		}

		return nil
	}

	require.ErrorIs(t, rig.r.step(context.Background(), hSubmit+3), errStepIncomplete)
	require.Len(t, node.broadcasts, 1)

	first := rig.get().Boost
	require.NotNil(t, first)
	require.False(t, first.Accepted)

	fail = false

	rig.restart()
	rig.step(hSubmit + 3)
	rig.restart()
	rig.step(hSubmit + 4)
	rig.restart()
	rig.step(hSubmit + 5)

	// the same child went out again, and no other was ever built
	require.Len(t, node.broadcasts, 2)
	require.Equal(t, node.broadcasts[0].TxHash(), node.broadcasts[1].TxHash())
	require.Equal(t, first.TxID, rig.get().Boost.TxID)
	require.True(t, rig.get().Boost.Accepted)
}

func TestStuckTxBoostsAgainOnlyForAHigherRate(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	rig.r.cfg.MaxBoostFeeSats = 1_000_000
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)

	rig.step(hSubmit + 3)
	require.Len(t, node.broadcasts, 1)

	node.estimate = 52 // +4%, below the re-bump step

	rig.step(hSubmit + 4)
	require.Len(t, node.broadcasts, 1)

	// the boost child of the first one is in the mempool; the second replaces it
	first := node.broadcasts[0]
	node.mempool[rig.fx.b.TxHash()].SpentBy = []chainhash.Hash{first.TxHash()}
	node.mempool[first.TxHash()].ModifiedFee = rig.get().Boost.FeeSats

	node.estimate = 70

	rig.step(hSubmit + 5)
	require.Len(t, node.broadcasts, 2)
	require.Equal(t, int64(70_000), rig.get().Boost.FeeRateSatPerKvB)
	require.Greater(t, rig.get().Boost.FeeSats, rig.fx.bFee) // pays for the earlier one as well
}

func TestStuckTxCancelsAtCancelHeightAndStopsRebroadcastingB(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)

	rig.step(hSubmit + 5)
	require.False(t, rig.get().CancelStarted)

	rig.step(hSubmit + 6)

	ids := node.broadcastIDs()
	require.Contains(t, ids, rig.fx.cancel.TxHash())
	require.True(t, rig.get().CancelStarted)

	// cancel_b replaced b in the node: b is gone, cancel_b is in the mempool
	delete(node.mempool, rig.fx.b.TxHash())

	n := len(node.broadcasts)

	node.estimate = 0.001 // cancel_b already pays the market rate: no child for it

	rig.step(hSubmit + 7)
	require.Len(t, node.broadcasts, n, "cancel_b is in the mempool, b is not rebroadcast")

	// cancel_b dropped out: it is sent again, b never
	delete(node.mempool, rig.fx.cancel.TxHash())
	rig.restart()
	rig.step(hSubmit + 8)

	last := node.broadcasts[len(node.broadcasts)-1]
	require.Equal(t, rig.fx.cancel.TxHash(), last.TxHash())

	for _, tx := range node.broadcasts[n:] {
		require.NotEqual(t, rig.fx.b.TxHash(), tx.TxHash())
	}
}

func TestStuckTxCancelNotFinalIsLoggedAndRetried(t *testing.T) {
	node := newFakeStuckNode(200_000)
	node.broadcastFn = func(tx *wire.MsgTx) error {
		if tx.TxHash() == newStuckFixtureHash(t) {
			return &provider.RPCError{Code: -26, Message: "non-final"}
		}

		return nil
	}
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)

	rig.step(hSubmit + 6)
	require.Contains(t, rig.logs.String(), "cancel_b is not final yet")
	require.Empty(t, node.packages, "a lock time problem is not helped by a package")
}

func newStuckFixtureHash(t *testing.T) chainhash.Hash {
	t.Helper()

	return newStuckFixture(t, 1).cancel.TxHash()
}

func TestStuckTxCancelAfterBoostGoesAsPackage(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)

	rig.step(hSubmit + 3)
	require.Len(t, node.broadcasts, 1)

	boost := rig.get().Boost
	boostChild := node.broadcasts[0]

	// b with its boost child in the mempool; cancel_b alone cannot replace them
	node.mempool[rig.fx.b.TxHash()].SpentBy = []chainhash.Hash{boostChild.TxHash()}
	node.mempool[rig.fx.b.TxHash()].DescendantFee = rig.fx.bFee + boost.FeeSats
	node.broadcastFn = func(tx *wire.MsgTx) error {
		if tx.TxHash() == rig.fx.cancel.TxHash() {
			return &provider.RPCError{Code: -26, Message: "insufficient fee, rejecting replacement"}
		}

		return nil
	}

	rig.step(hSubmit + 6)

	require.Len(t, node.packages, 1)

	pkg := node.packages[0]
	require.Len(t, pkg, 2)
	require.Equal(t, rig.fx.cancel.TxHash(), pkg[0].TxHash())

	child := pkg[1]
	require.Equal(t, wire.NewOutPoint(ptr(rig.fx.cancel.TxHash()), 1), &child.TxIn[0].PreviousOutPoint,
		"the child spends the anchor of cancel_b")

	cb := rig.get().CancelBoost
	require.NotNil(t, cb)
	require.True(t, cb.Accepted)

	// the package pays what it replaces (b and the boost) plus the incremental relay fee
	cancelParent, err := txbuilder.CancelParent(rig.fx.batch)
	require.NoError(t, err)

	replaced := rig.fx.bFee + boost.FeeSats
	pkgVSize := int64(cancelParent.VSize + vsizeOf(child))

	require.GreaterOrEqual(t, cancelParent.Fee+cb.FeeSats, replaced+pkgVSize, "at least 1 sat/vB more than it replaces")
	require.Contains(t, rig.logs.String(), "cancel_b alone was refused")
}

func TestStuckTxMinedStops(t *testing.T) {
	for name, mine := range map[string]func(*stuckRig){
		"batch":  func(s *stuckRig) { s.node.mined[s.fx.b.TxHash()] = hSubmit + 2 },
		"cancel": func(s *stuckRig) { s.node.mined[s.fx.cancel.TxHash()] = hSubmit + 7 },
	} {
		t.Run(name, func(t *testing.T) {
			node := newFakeStuckNode(200_000)
			rig := newStuckRig(t, node)
			rig.put(rig.fx.submission(t, 1, true, hSubmit))
			mine(rig)

			for h := hSubmit + 1; h <= hSubmit+9; h++ {
				rig.step(h)
			}

			require.Empty(t, node.broadcasts)
			require.Empty(t, node.packages)
			require.Nil(t, rig.get().Boost)
			require.Contains(t, rig.logs.String(), "mined")
		})
	}
}

func TestStuckTxReplacementRejectedIsClassifiedAndNotRetried(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	rig.r.cfg.MaxBoostFeeSats = 1_000_000
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)

	// a receiver attached its own child to b
	other := chainhash.Hash(sha256.Sum256([]byte("receiver child")))
	node.mempool[rig.fx.b.TxHash()].SpentBy = []chainhash.Hash{other}
	node.mempool[other] = &provider.MempoolEntry{BaseFee: 7_000, ModifiedFee: 7_000}
	node.estimate = 3 // the package alone would need about 1,500 sat; evicting the sibling costs more
	node.broadcastFn = func(*wire.MsgTx) error {
		return &provider.RPCError{Code: -26, Message: "TRUC-violation, tx would exceed descendant count limit"}
	}

	rig.step(hSubmit + 3)

	boost := rig.get().Boost
	require.NotNil(t, boost)
	require.NotEmpty(t, boost.Rejected)
	require.False(t, boost.Accepted)
	// the child was built to evict the sibling: it pays for it and for its own relay
	require.Greater(t, boost.FeeSats, int64(7_000))
	require.Contains(t, rig.logs.String(), "refused as a replacement")

	n := len(node.broadcasts)

	rig.step(hSubmit + 4)
	rig.step(hSubmit + 5)
	require.Len(t, node.broadcasts, n, "not retried blindly at the same rate")

	// a clearly higher estimate builds a new child
	node.estimate = 200

	rig.step(hSubmit + 5)
	require.Greater(t, len(node.broadcasts), n)
}

func TestStuckTxEmptyWalletSkipsBoostButCancels(t *testing.T) {
	node := newFakeStuckNode() // no UTXO
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)

	rig.step(hSubmit + 3)
	require.Empty(t, node.broadcasts)
	require.Contains(t, rig.logs.String(), "relayer wallet is low or empty")

	rig.step(hSubmit + 6)
	require.Equal(t, []chainhash.Hash{rig.fx.cancel.TxHash()}, node.broadcastIDs())
}

func TestStuckTxLowWalletSkipsBoost(t *testing.T) {
	node := newFakeStuckNode(300) // cannot pay a boost and leave a change above dust
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)

	rig.step(hSubmit + 3)
	require.Empty(t, node.broadcasts)
	require.Contains(t, rig.logs.String(), "relayer wallet is low or empty")
}

func TestStuckTxNewBatchReplacesTheOld(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))

	next := newStuckFixture(t, 2)

	// the new batch is submitted while the routine looks at the old one
	node.onStatus = func() {
		node.onStatus = nil

		sub := next.submission(t, 2, true, hSubmit+2)
		require.NoError(t, rig.store.Put(sub))
	}

	rig.step(hSubmit + 3)
	require.Empty(t, node.broadcasts, "the old batch is finished: no action on a stale record")

	// the next pass works on batch 2
	rig.step(hSubmit + 4)
	require.Equal(t, []chainhash.Hash{next.b.TxHash()}, node.broadcastIDs())
	require.Equal(t, uint64(2), rig.get().BatchID)

	// a stale routine cannot write over the successor either
	ok, err := rig.store.Update(1, rig.fx.b.TxHash().String(), func(s *BitcoinSubmission) { s.CancelStarted = true })
	require.NoError(t, err)
	require.False(t, ok)
	require.False(t, rig.get().CancelStarted)
}

func TestStuckTxConflictMeansNoAction(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))

	ok, err := rig.store.Update(1, rig.fx.b.TxHash().String(), func(s *BitcoinSubmission) { s.Conflict = true })
	require.NoError(t, err)
	require.True(t, ok)

	for _, h := range []int64{hSubmit + 1, hSubmit + 3, hSubmit + 6, hSubmit + 9} {
		rig.step(h)
	}

	require.Empty(t, node.broadcasts)
	require.Empty(t, node.packages)
}

func TestStuckTxUnacceptedRecord(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, false, 0))

	// the node does not know b: SendTx owns it
	rig.step(hSubmit + 10)
	require.Empty(t, node.broadcasts)
	require.False(t, rig.get().Accepted)

	// the node knows b (a crash after the broadcast): H_submit comes from the tip
	node.addToMempool(rig.fx.b, rig.fx.bFee)
	rig.step(hSubmit + 10)

	sub := rig.get()
	require.True(t, sub.Accepted)
	require.Equal(t, hSubmit+10, sub.HSubmit)
	require.Empty(t, node.broadcasts, "too early for a boost")
}

func TestStuckTxPollActsOnlyWhenTheHeightChanges(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))

	ctx := context.Background()
	node.tip = hSubmit + 1

	last := rig.r.poll(ctx, -1)
	require.Equal(t, hSubmit+1, last)
	require.Len(t, node.broadcasts, 1)

	delete(node.mempool, rig.fx.b.TxHash())
	require.Equal(t, last, rig.r.poll(ctx, last))
	require.Len(t, node.broadcasts, 1, "same height, no action")

	node.tipErr = errors.New("down")

	require.Equal(t, last, rig.r.poll(ctx, last))

	node.tipErr = nil
	node.tip = hSubmit + 2
	require.Equal(t, hSubmit+2, rig.r.poll(ctx, last))
	require.Len(t, node.broadcasts, 2)
}

func TestStuckTxRunStopsWithContextAndClose(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.tip = hSubmit + 1

	ops := &BitcoinChainOperations{
		chainID: "btc", store: rig.store, logger: hclog.NewNullLogger(), stuck: rig.r,
	}

	done := make(chan struct{})

	go func() {
		ops.Run(context.Background())
		close(done)
	}()

	require.Eventually(t, func() bool {
		node.mu.Lock()
		defer node.mu.Unlock()

		return len(node.broadcasts) == 1
	}, 2*time.Second, 10*time.Millisecond)

	// Close stops the routine and waits for it before the store goes away
	require.NoError(t, ops.Close())

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "Run did not return")
	}

	// a second Run after Close does nothing
	ops.Run(context.Background())
}

func TestClassifySendError(t *testing.T) {
	rpc := func(msg string) error { return &provider.RPCError{Code: -26, Message: msg} }

	for name, tc := range map[string]struct {
		err  error
		want sendClass
	}{
		"nil":          {nil, sendOK},
		"known":        {provider.ErrAlreadyKnown, sendOK},
		"in chain":     {provider.ErrAlreadyInChain, sendOK},
		"missing":      {provider.ErrMissingInputs, sendMissingInputs},
		"non final":    {rpc("non-final"), sendNonFinal},
		"replacement":  {rpc("insufficient fee, rejecting replacement abc"), sendReplacement},
		"conflict":     {rpc("txn-mempool-conflict"), sendReplacement},
		"truc":         {rpc("TRUC-violation, tx has a sibling"), sendReplacement},
		"fee":          {rpc("min relay fee not met, 100 < 110"), sendFeeTooLow},
		"policy":       {fmt.Errorf("%w: dust", provider.ErrRejected), sendRejected},
		"package":      {fmt.Errorf("%w: x", provider.ErrPackageRejected), sendRejected},
		"network down": {errors.New("connection refused"), sendTransient},
	} {
		require.Equal(t, tc.want, classifySendError(tc.err), name)
	}
}

func TestStuckTxSignerSignsOnlyItsOwnInputs(t *testing.T) {
	raw := sha256.Sum256([]byte("relayer-key"))

	signer, err := bitcointx.NewRelayerSigner(raw[:])
	require.NoError(t, err)

	require.NotContains(t, fmt.Sprintf("%v %+v %#v", signer, signer, signer), fmt.Sprintf("%x", raw))

	h := chainhash.Hash(sha256.Sum256([]byte("p")))
	tx := wire.NewMsgTx(3)
	tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&h, 1), nil, nil))
	tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&h, 2), nil, nil))
	tx.AddTxOut(wire.NewTxOut(1000, signer.PkScript()))

	prevs := []*wire.TxOut{
		wire.NewTxOut(240, txbuilder.AnchorScript()), wire.NewTxOut(5000, signer.PkScript()),
	}
	require.NoError(t, signer.SignChild(tx, prevs))
	require.Empty(t, tx.TxIn[0].Witness)
	require.Len(t, tx.TxIn[1].Witness, 1)

	// the signature is valid for the script
	flags := txscript.StandardVerifyFlags
	vm, err := txscript.NewEngine(prevs[1].PkScript, tx, 1, flags, nil,
		txscript.NewTxSigHashes(tx, multiFetcher(tx, prevs)), prevs[1].Value, multiFetcher(tx, prevs))
	require.NoError(t, err)
	require.NoError(t, vm.Execute())

	// another script is refused
	prevs[1] = wire.NewTxOut(5000, []byte{txscript.OP_TRUE})
	require.Error(t, signer.SignChild(tx, prevs))
	require.False(t, strings.Contains(fmt.Sprint(signer.SignChild(tx, prevs)), fmt.Sprintf("%x", raw)))
}

func multiFetcher(tx *wire.MsgTx, prevs []*wire.TxOut) *txscript.MultiPrevOutFetcher {
	f := txscript.NewMultiPrevOutFetcher(nil)
	for i, in := range tx.TxIn {
		f.AddPrevOut(in.PreviousOutPoint, prevs[i])
	}

	return f
}

func TestSubmissionStorePutKeepsTheRoutineState(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	sub := rig.fx.submission(t, 1, true, hSubmit)
	rig.put(sub)

	ok, err := rig.store.Update(1, sub.TxID, func(s *BitcoinSubmission) {
		s.Boost = &BitcoinBoost{TxID: "aa", Accepted: true}
		s.CancelStarted = true
	})
	require.NoError(t, err)
	require.True(t, ok)

	// SendTx polls the same batch again: the boost and the cancel are not forgotten
	rig.put(rig.fx.submission(t, 1, true, hSubmit+5))
	require.NotNil(t, rig.get().Boost)
	require.True(t, rig.get().CancelStarted)
	require.Equal(t, hSubmit, rig.get().HSubmit)

	// a new batch starts clean
	next := newStuckFixture(t, 2)
	rig.put(next.submission(t, 2, true, hSubmit+9))
	require.Nil(t, rig.get().Boost)
	require.False(t, rig.get().CancelStarted)
}

// AD-1277 review round 1: regression tests for the findings fixed after the first review (retry of
// the same height, SendTx lock, rebuild on fee growth, already-in-chain stop, checkChild guards).
func TestStuckTxTransientErrorRetriesTheSameHeight(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)

	down := true
	node.broadcastFn = func(*wire.MsgTx) error {
		if down {
			return errors.New("connection reset")
		}

		return nil
	}

	ctx := context.Background()
	node.tip = hSubmit + 6

	// cancel_b at H+6 fails with a node error: the height is not consumed
	last := rig.r.poll(ctx, hSubmit+5)
	require.Equal(t, hSubmit+5, last)
	require.Len(t, node.broadcasts, 1)

	down = false

	last = rig.r.poll(ctx, last)
	require.Equal(t, hSubmit+6, last, "the retry did not wait for the next block")
	require.Len(t, node.broadcasts, 2)
	require.Equal(t, rig.fx.cancel.TxHash(), node.broadcasts[1].TxHash())
}

func TestStuckTxBatchAlreadyInChainIsNeverBoosted(t *testing.T) {
	// the status lookup says "not found" (a node still building its tx index), the broadcast says
	// the batch is in a block
	node := newFakeStuckNode(200_000)
	node.broadcastFn = func(*wire.MsgTx) error { return provider.ErrAlreadyInChain }
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))

	rig.step(hSubmit + 3)
	rig.step(hSubmit + 4)

	require.Equal(t, []chainhash.Hash{rig.fx.b.TxHash(), rig.fx.b.TxHash()}, node.broadcastIDs(),
		"only b was sent, no child")
	require.Empty(t, node.packages)
	require.Nil(t, rig.get().Boost)
	require.Contains(t, rig.logs.String(), "already in a block")
}

func TestStuckTxBoostGoesAsPackageWhenTheNodeHasNoEntryOfB(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)
	node.hideEntry = map[chainhash.Hash]bool{rig.fx.b.TxHash(): true}

	rig.step(hSubmit + 3)

	require.Len(t, node.packages, 1, "no lone child for a b the mempool does not show")
	require.Len(t, node.packages[0], 2)
	require.Equal(t, rig.fx.b.TxHash(), node.packages[0][0].TxHash())
	require.Empty(t, node.broadcasts)
}

func TestStuckTxCheckChildRejectsTamperedChildren(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)

	parent, err := txbuilder.BatchParent(rig.fx.batch)
	require.NoError(t, err)

	script := rig.signer.PkScript()
	owned := map[wire.OutPoint]bool{node.utxos[0].OutPoint: true}

	build := func() *txbuilder.Child {
		child, err := txbuilder.BuildChild(txbuilder.ChildParams{
			Parent: *parent, TargetFeeRate: 20_000, MaxFee: 50_000, ChangeScript: script,
			Candidates: []txbuilder.Input{{Utxo: node.utxos[0], PkScript: script}},
		})
		require.NoError(t, err)

		return child
	}

	require.NoError(t, rig.r.checkChild(build(), parent, owned, script))

	other := chainhash.Hash(sha256.Sum256([]byte("foreign")))

	for name, tc := range map[string]struct {
		mutate func(c *txbuilder.Child)
		want   error
	}{
		"foreign outpoint": {func(c *txbuilder.Child) {
			c.Tx.TxIn[1].PreviousOutPoint = *wire.NewOutPoint(&other, 0)
		}, nil},
		"first input is not the anchor": {func(c *txbuilder.Child) {
			c.Tx.TxIn[0].PreviousOutPoint = *wire.NewOutPoint(&other, 1)
		}, nil},
		"two outputs": {func(c *txbuilder.Child) {
			c.Tx.AddTxOut(wire.NewTxOut(300, script))
		}, nil},
		"foreign change script": {func(c *txbuilder.Child) {
			c.Tx.TxOut[0].PkScript = []byte{txscript.OP_TRUE}
		}, nil},
		"fee mismatch": {func(c *txbuilder.Child) {
			c.Tx.TxOut[0].Value -= 1000 // more goes to fees than the child says
		}, errBoostAboveCap},
		"fee above the cap": {func(c *txbuilder.Child) {
			c.Fee = rig.r.cfg.MaxBoostFeeSats + 1
		}, errBoostAboveCap},
	} {
		child := build()
		tc.mutate(child)

		err := rig.r.checkChild(child, parent, owned, script)
		require.Error(t, err, name)

		if tc.want != nil {
			require.ErrorIs(t, err, tc.want, name)
		}
	}
}

func TestStuckTxCancelPackageRespectsTheFeeCap(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)

	// b with a boost that cost 5,000 sat sits in the mempool; replacing it costs more than the cap
	node.mempool[rig.fx.b.TxHash()].DescendantFee = rig.fx.bFee + 5_000
	rig.r.cfg.MaxBoostFeeSats = 1_000
	node.broadcastFn = func(tx *wire.MsgTx) error {
		if tx.TxHash() == rig.fx.cancel.TxHash() {
			return &provider.RPCError{Code: -26, Message: "insufficient fee, rejecting replacement"}
		}

		return nil
	}

	rig.step(hSubmit + 6)

	require.Empty(t, node.packages)
	require.Nil(t, rig.get().CancelBoost)
	require.Contains(t, rig.logs.String(), "more than the configured maximum")
}

func TestStuckTxCancelChildIsRebuiltWhenWhatItReplacesGrows(t *testing.T) {
	node := newFakeStuckNode(2_000_000)
	rig := newStuckRig(t, node)
	rig.r.cfg.MaxBoostFeeSats = 1_000_000
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)

	node.broadcastFn = func(tx *wire.MsgTx) error {
		if tx.TxHash() == rig.fx.cancel.TxHash() {
			return &provider.RPCError{Code: -26, Message: "insufficient fee, rejecting replacement"}
		}

		return nil
	}

	// the first package attempt does not reach the node
	failing := true
	node.packageFn = func([]*wire.MsgTx) error {
		if failing {
			return errors.New("connection reset")
		}

		return nil
	}

	require.ErrorIs(t, rig.r.step(context.Background(), hSubmit+6), errStepIncomplete)

	first := rig.get().CancelBoost
	require.NotNil(t, first)
	require.False(t, first.Accepted)

	// a receiver attaches a child to b: replacing b now costs more than the stored child pays for
	failing = false
	node.mempool[rig.fx.b.TxHash()].DescendantFee = rig.fx.bFee + 30_000

	rig.step(hSubmit + 7)

	second := rig.get().CancelBoost
	require.NotNil(t, second)
	require.NotEqual(t, first.TxID, second.TxID)
	require.True(t, second.Accepted)
	require.Greater(t, second.ReplacedFee, first.ReplacedFee)
	require.Greater(t, second.FeeSats, first.FeeSats)
	require.Len(t, node.packages, 2)
}

func TestStuckTxChildIsDroppedWhenItsInputsAreGone(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)

	spent := true
	node.broadcastFn = func(tx *wire.MsgTx) error {
		if spent && tx.TxHash() != rig.fx.b.TxHash() {
			return provider.ErrMissingInputs
		}

		return nil
	}

	rig.step(hSubmit + 3)
	require.Nil(t, rig.get().Boost, "a dead child is not kept")

	spent = false

	rig.step(hSubmit + 4)
	require.Len(t, node.broadcasts, 2)
	require.NotNil(t, rig.get().Boost)
	require.True(t, rig.get().Boost.Accepted)
}

func TestStuckTxBoostIsRebuiltWhenASiblingAppears(t *testing.T) {
	node := newFakeStuckNode(2_000_000)
	rig := newStuckRig(t, node)
	rig.r.cfg.MaxBoostFeeSats = 1_000_000
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)

	node.broadcastFn = func(tx *wire.MsgTx) error {
		if tx.TxHash() != rig.fx.b.TxHash() && rig.get().Boost != nil && !rig.get().Boost.Accepted &&
			rig.get().Boost.Rejected == "" && node.estimate == 50 {
			return &provider.RPCError{Code: -26, Message: "TRUC-violation"}
		}

		return nil
	}

	rig.step(hSubmit + 3)
	require.NotEmpty(t, rig.get().Boost.Rejected)

	// the rate did not move, but a receiver's child now sits on b: the refusal is not final
	other := chainhash.Hash(sha256.Sum256([]byte("receiver child")))
	node.mempool[rig.fx.b.TxHash()].SpentBy = []chainhash.Hash{other}
	node.mempool[other] = &provider.MempoolEntry{BaseFee: 9_000, ModifiedFee: 9_000}
	node.estimate = 50
	node.broadcastFn = nil

	rig.step(hSubmit + 4)

	boost := rig.get().Boost
	require.True(t, boost.Accepted)
	require.Empty(t, boost.Rejected)
	require.Equal(t, int64(9_000), boost.SiblingFee)
	require.Greater(t, boost.FeeSats, int64(9_000))
}

func TestStuckTxSendTxCannotInterleaveWithARoutineBroadcast(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))

	next := newStuckFixture(t, 2)
	putDone := make(chan struct{})
	finishedMidBroadcast := false

	// while the routine's broadcast of b is in flight, SendTx (same lock) stores the next batch
	node.broadcastFn = func(*wire.MsgTx) error {
		go func() {
			rig.r.mu.Lock()
			defer rig.r.mu.Unlock()

			_ = rig.store.Put(next.submission(t, 2, true, hSubmit+1))

			close(putDone)
		}()

		select {
		case <-putDone:
			finishedMidBroadcast = true
		case <-time.After(200 * time.Millisecond):
		}

		return nil
	}

	rig.step(hSubmit + 1)

	<-putDone

	require.False(t, finishedMidBroadcast, "the record changed in the middle of the routine's send")
	require.Equal(t, []chainhash.Hash{rig.fx.b.TxHash()}, node.broadcastIDs())
	require.Equal(t, uint64(2), rig.get().BatchID)
}

func TestStuckTxAdoptDoesNotClearAConflict(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, false, 0))

	stale := rig.get()

	ok, err := rig.store.Update(1, stale.TxID, func(s *BitcoinSubmission) { s.Conflict = true })
	require.NoError(t, err)
	require.True(t, ok)

	got, err := rig.r.adopt(stale, hSubmit)
	require.NoError(t, err)
	require.Nil(t, got)
	require.True(t, rig.get().Conflict)
	require.False(t, rig.get().Accepted)
}

func TestStuckTxMalformedStoredChildTxIDIsNotActedOn(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)

	ok, err := rig.store.Update(1, rig.fx.b.TxHash().String(), func(s *BitcoinSubmission) {
		s.Boost = &BitcoinBoost{TxID: "not-a-txid", Accepted: true, FeeRateSatPerKvB: 50_000}
	})
	require.NoError(t, err)
	require.True(t, ok)

	rig.step(hSubmit + 3)

	require.Empty(t, node.broadcasts)
	require.Contains(t, rig.logs.String(), "no valid txid")
}

func TestStuckTxRunRefusesASecondStartAndCanRestart(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	node.tip = hSubmit

	logs := &bytes.Buffer{}
	ops := &BitcoinChainOperations{
		chainID: "btc", store: rig.store, stuck: rig.r,
		logger: hclog.New(&hclog.LoggerOptions{Output: logs, Level: hclog.Trace}),
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() { ops.Run(ctx); close(done) }()

	require.Eventually(t, func() bool {
		ops.closeMu.RLock()
		defer ops.closeMu.RUnlock()

		return ops.runCancel != nil
	}, time.Second, 5*time.Millisecond)

	ops.Run(context.Background()) // refused, returns at once
	require.Contains(t, logs.String(), "second start refused")

	cancel()
	<-done

	ops.closeMu.RLock()
	require.Nil(t, ops.runCancel, "a finished Run can be started again")
	ops.closeMu.RUnlock()
	require.NoError(t, ops.Close())
}

// AD-1277 review round 2.
func TestStuckTxNewBoostOutPaysTheOldOneStillInTheMempool(t *testing.T) {
	node := newFakeStuckNode(2_000_000)
	rig := newStuckRig(t, node)

	// a rate just above the batch's own (about 1.3 sat/vB): there the 10% step alone does not
	// cover the old child's fee plus 1 sat/vB of the new child's size (BIP125 rules 3 and 4)
	batchParent, err := txbuilder.BatchParent(rig.fx.batch)
	require.NoError(t, err)

	rate1 := (batchParent.Fee*1000/int64(batchParent.VSize)*105/100/100 + 1) * 100
	rate2 := rate1 * 110 / 100
	node.estimate = provider.FeeRate(float64(rate1) / 1000)

	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)

	rig.step(hSubmit + 3)

	first := rig.get().Boost
	require.NotNil(t, first)
	require.Len(t, node.broadcasts, 1)

	// the old boost is in the mempool as the only child of b
	old := node.broadcasts[0]
	node.mempool[rig.fx.b.TxHash()].SpentBy = []chainhash.Hash{old.TxHash()}
	node.mempool[old.TxHash()].ModifiedFee = first.FeeSats

	node.estimate = provider.FeeRate(float64(rate2) / 1000) // exactly +10%

	rig.step(hSubmit + 4)

	second := rig.get().Boost
	require.NotEqual(t, first.TxID, second.TxID)
	require.Len(t, node.broadcasts, 2)
	require.Zero(t, second.SiblingFee, "no foreign sibling: the trigger does not count our own boost")

	// the replacement pays the old child's fee plus 1 sat/vB of its own size
	require.GreaterOrEqual(t, second.FeeSats, first.FeeSats+int64(vsizeOf(node.broadcasts[1])))

	// and the same situation does not rebuild again
	newest := node.broadcasts[1]
	node.mempool[rig.fx.b.TxHash()].SpentBy = []chainhash.Hash{newest.TxHash()}
	node.mempool[newest.TxHash()].ModifiedFee = second.FeeSats

	rig.step(hSubmit + 5)
	require.Len(t, node.broadcasts, 2)
}

func TestStuckTxRepeatedDropsPauseUntilSomethingChanges(t *testing.T) {
	node := newFakeStuckNode(2_000_000)
	rig := newStuckRig(t, node)
	rig.r.cfg.CancelAfterBlocks = 40
	rig.r.cfg.MaxBoostFeeSats = 1_000_000
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)

	node.broadcastFn = func(tx *wire.MsgTx) error {
		if tx.TxHash() != rig.fx.b.TxHash() {
			return provider.ErrMissingInputs
		}

		return nil
	}

	for h := hSubmit + 3; h < hSubmit+13; h++ {
		rig.step(h)
	}

	require.Len(t, node.broadcasts, maxChildDrops, "no rebuild after the third drop at the same rate")
	require.Equal(t, 1, strings.Count(rig.logs.String(), "keeps refusing"), "reported once")

	// a new rate changes the situation
	node.estimate = 80

	rig.step(hSubmit + 14)
	require.Len(t, node.broadcasts, maxChildDrops+1)

	// so does a new batch
	next := newStuckFixture(t, 2)
	node.addToMempool(next.b, next.bFee)
	rig.put(next.submission(t, 2, true, hSubmit+14))
	rig.step(hSubmit + 17)
	require.Len(t, node.broadcasts, maxChildDrops+2)
}

func TestStuckTxRetriesOfOneHeightAreBounded(t *testing.T) {
	node := newFakeStuckNode(200_000)
	node.broadcastFn = func(*wire.MsgTx) error { return errors.New("connection reset") }
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))

	ctx := context.Background()
	node.tip = hSubmit + 1

	last := int64(-1)

	for i := 1; i < maxSameHeightRetries; i++ {
		last = rig.r.poll(ctx, last)
		require.Equal(t, int64(-1), last, "attempt %d is retried", i)
	}

	last = rig.r.poll(ctx, last)
	require.Equal(t, hSubmit+1, last, "the height is accepted after the last attempt")
	require.Len(t, node.broadcasts, maxSameHeightRetries)

	// accepted: no more attempts at this height
	require.Equal(t, last, rig.r.poll(ctx, last))
	require.Len(t, node.broadcasts, maxSameHeightRetries)
	require.Contains(t, rig.logs.String(), "giving up on this height")
}

// AD-1277 Codex round 1: a cancel_b that waits in the mempool is fee-bumped like b.
func TestStuckTxCancelInTheMempoolIsBoostedAndRebuilt(t *testing.T) {
	node := newFakeStuckNode(2_000_000)
	rig := newStuckRig(t, node)
	rig.r.cfg.MaxBoostFeeSats = 1_000_000
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.cancel, rig.fx.cancelFe)

	node.estimate = 20

	rig.step(hSubmit + 6)

	first := rig.get().CancelBoost
	require.NotNil(t, first, "cancel_b is in the mempool and still gets a child")
	require.True(t, first.Accepted)
	require.Len(t, node.broadcasts, 1)
	require.Equal(t, wire.NewOutPoint(ptr(rig.fx.cancel.TxHash()), 1), &node.broadcasts[0].TxIn[0].PreviousOutPoint,
		"the child spends the anchor of cancel_b")
	require.Empty(t, node.packages, "cancel_b is known: the child goes alone")

	// the child sits on cancel_b; the same rate does nothing
	node.mempool[rig.fx.cancel.TxHash()].SpentBy = []chainhash.Hash{node.broadcasts[0].TxHash()}
	node.mempool[node.broadcasts[0].TxHash()].ModifiedFee = first.FeeSats

	rig.step(hSubmit + 7)
	require.Len(t, node.broadcasts, 1)

	// the market rises 10%: a new child replaces it and out-pays it
	node.estimate = 22

	rig.step(hSubmit + 8)

	second := rig.get().CancelBoost
	require.NotEqual(t, first.TxID, second.TxID)
	require.Len(t, node.broadcasts, 2)
	require.GreaterOrEqual(t, second.FeeSats, first.FeeSats+int64(vsizeOf(node.broadcasts[1])))

	// the node loses the child: the same one is sent again
	delete(node.mempool, node.broadcasts[1].TxHash())
	node.mempool[rig.fx.cancel.TxHash()].SpentBy = nil

	rig.step(hSubmit + 9)
	require.Len(t, node.broadcasts, 3)
	require.Equal(t, node.broadcasts[1].TxHash(), node.broadcasts[2].TxHash())
	require.Equal(t, second.TxID, rig.get().CancelBoost.TxID)
}

func TestStuckTxCancelInTheMempoolRespectsTheCap(t *testing.T) {
	node := newFakeStuckNode(2_000_000)
	rig := newStuckRig(t, node)
	rig.r.cfg.MaxBoostFeeSats = 100
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.cancel, rig.fx.cancelFe)

	rig.step(hSubmit + 6)

	require.Empty(t, node.broadcasts)
	require.Nil(t, rig.get().CancelBoost)
	require.Contains(t, rig.logs.String(), "more than the configured maximum")
}

// AD-1277 Codex round 2: an accepted batch with an unknown H_submit is not left untracked.
func TestStuckTxAcceptedBatchWithUnknownHSubmitIsAdoptedEvenIfTheNodeLostIt(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, 0)) // accepted, but both tip lookups failed in SendTx
	require.Zero(t, rig.get().HSubmit)

	const tip = int64(2000)

	// the node does not know b: the routine takes the tip as H_submit and rebroadcasts b
	rig.step(tip)

	require.Equal(t, tip, rig.get().HSubmit)
	require.Equal(t, []chainhash.Hash{rig.fx.b.TxHash()}, node.broadcastIDs())

	// boost and cancel come at the heights counted from the adopted H_submit
	rig.step(tip + 2)
	require.Len(t, node.broadcasts, 1)

	rig.step(tip + 3)
	require.NotNil(t, rig.get().Boost)
	require.Len(t, node.broadcasts, 2)

	rig.step(tip + 6)
	require.True(t, rig.get().CancelStarted)
	require.Equal(t, rig.fx.cancel.TxHash(), node.broadcasts[len(node.broadcasts)-1].TxHash())
}

// AD-1277 Codex round 3: an adequate child of another relayer is not outbid.
func foreignChildOn(node *fakeStuckNode, parent *wire.MsgTx, parentFee int64, parentVSize int, childFee int64) {
	other := chainhash.Hash(sha256.Sum256([]byte("foreign relayer child")))

	const childVSize = 150

	e := node.mempool[parent.TxHash()]
	e.SpentBy = []chainhash.Hash{other}
	e.DescendantFee = parentFee + childFee
	e.DescendantSize = int64(parentVSize + childVSize)

	node.mempool[other] = &provider.MempoolEntry{BaseFee: childFee, ModifiedFee: childFee}
}

func TestStuckTxAdequateForeignChildIsNotReplaced(t *testing.T) {
	for _, kind := range []string{"b", "cancel_b"} {
		node := newFakeStuckNode(2_000_000)
		rig := newStuckRig(t, node)
		rig.r.cfg.MaxBoostFeeSats = 1_000_000
		rig.put(rig.fx.submission(t, 1, true, hSubmit))

		node.estimate = 50 // 50,000 sat/kvB

		var (
			parent *txbuilder.Parent
			err    error
			height = hSubmit + 3
		)

		if kind == "b" {
			node.addToMempool(rig.fx.b, rig.fx.bFee)

			parent, err = txbuilder.BatchParent(rig.fx.batch)
		} else {
			node.addToMempool(rig.fx.cancel, rig.fx.cancelFe)

			parent, err = txbuilder.CancelParent(rig.fx.batch)
			height = hSubmit + 6
		}

		require.NoError(t, err)

		// the foreign child lifts the package to 60 sat/vB, above the target of 50
		tx := rig.fx.b
		if kind != "b" {
			tx = rig.fx.cancel
		}

		foreignChildOn(node, tx, parent.Fee, parent.VSize, 60*int64(parent.VSize+150)-parent.Fee)

		rig.step(height)

		require.Empty(t, node.broadcasts, kind)
		require.Empty(t, node.packages, kind)
		require.Nil(t, rig.get().Boost, kind)
		require.Nil(t, rig.get().CancelBoost, kind)
	}
}

func TestStuckTxInadequateForeignChildIsOutbid(t *testing.T) {
	for _, kind := range []string{"b", "cancel_b"} {
		node := newFakeStuckNode(2_000_000)
		rig := newStuckRig(t, node)
		rig.r.cfg.MaxBoostFeeSats = 1_000_000
		rig.put(rig.fx.submission(t, 1, true, hSubmit))

		node.estimate = 50

		var (
			parent *txbuilder.Parent
			err    error
			height = hSubmit + 3
			tx     = rig.fx.b
		)

		if kind == "b" {
			node.addToMempool(rig.fx.b, rig.fx.bFee)

			parent, err = txbuilder.BatchParent(rig.fx.batch)
		} else {
			node.addToMempool(rig.fx.cancel, rig.fx.cancelFe)

			parent, err = txbuilder.CancelParent(rig.fx.batch)
			height, tx = hSubmit+6, rig.fx.cancel
		}

		require.NoError(t, err)

		// the foreign child only lifts the package to 10 sat/vB, below the target of 50
		foreignFee := 10*int64(parent.VSize+150) - parent.Fee
		foreignChildOn(node, tx, parent.Fee, parent.VSize, foreignFee)

		rig.step(height)

		require.Len(t, node.broadcasts, 1, kind)

		boost := rig.get().Boost
		if kind != "b" {
			boost = rig.get().CancelBoost
		}

		require.NotNil(t, boost, kind)
		require.GreaterOrEqual(t, boost.FeeSats, foreignFee+int64(vsizeOf(node.broadcasts[0])), "out-pays the foreign child")
	}
}

func TestStuckTxEvictedOwnChildIsResentWhenThePackageWithoutItIsBelowTheTarget(t *testing.T) {
	node := newFakeStuckNode(2_000_000)
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)

	rig.step(hSubmit + 3)
	require.Len(t, node.broadcasts, 1)

	// the node lost our child: b alone is below the target again
	parent, err := txbuilder.BatchParent(rig.fx.batch)
	require.NoError(t, err)

	delete(node.mempool, node.broadcasts[0].TxHash())

	e := node.mempool[rig.fx.b.TxHash()]
	e.SpentBy, e.DescendantFee, e.DescendantSize = nil, parent.Fee, int64(parent.VSize)

	rig.step(hSubmit + 4)
	require.Len(t, node.broadcasts, 2)
	require.Equal(t, node.broadcasts[0].TxHash(), node.broadcasts[1].TxHash())
}

// AD-1277 Codex round 4: a record stored before BatchRecord existed degrades, it does not fail.
func TestStuckTxLegacyRecordWithoutBatchRecordDegrades(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)

	// exactly the format of the base branch: no batchRecord, no boost, no cancelStarted
	rawB, err := serializeTx(rig.fx.b)
	require.NoError(t, err)

	rawC, err := serializeTx(rig.fx.cancel)
	require.NoError(t, err)

	legacy, err := json.Marshal(struct {
		BatchID       uint64 `json:"batchId"`
		TxID          string `json:"txId"`
		Accepted      bool   `json:"accepted,omitempty"`
		AcceptedBy    int    `json:"acceptedBy,omitempty"`
		HSubmit       int64  `json:"hSubmit"`
		AttemptHeight int64  `json:"attemptHeight,omitempty"`
		Conflict      bool   `json:"conflict,omitempty"`
		RawTx         []byte `json:"rawTx"`
		CancelRawTx   []byte `json:"cancelRawTx,omitempty"`
	}{1, rig.fx.b.TxHash().String(), true, 0, hSubmit, hSubmit, false, rawB, rawC})
	require.NoError(t, err)

	require.NoError(t, rig.store.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(bitcoinSubmissionBucket).Put([]byte("btc"), legacy)
	}))

	require.Empty(t, rig.get().BatchRecord)

	// b is rebroadcast
	rig.step(hSubmit + 1)
	require.Equal(t, []chainhash.Hash{rig.fx.b.TxHash()}, node.broadcastIDs())

	// no boost, no endless errors
	for h := hSubmit + 3; h <= hSubmit+5; h++ {
		rig.step(h)
	}

	require.Len(t, node.broadcasts, 1)
	require.Nil(t, rig.get().Boost)
	require.Equal(t, 1, strings.Count(rig.logs.String(), "no batch record"))

	// cancel_b alone goes out at +6; when it is refused there is no package, and still one error
	node.broadcastFn = func(tx *wire.MsgTx) error {
		if tx.TxHash() == rig.fx.cancel.TxHash() {
			return &provider.RPCError{Code: -26, Message: "insufficient fee, rejecting replacement"}
		}

		return nil
	}

	rig.step(hSubmit + 6)
	rig.step(hSubmit + 7)

	require.Contains(t, node.broadcastIDs(), rig.fx.cancel.TxHash())
	require.Empty(t, node.packages)
	require.Nil(t, rig.get().CancelBoost)
	require.Equal(t, 1, strings.Count(rig.logs.String(), "no batch record"))
}

// AD-1277 Codex round 5: an already-known parent does not mask a rejected child.
func TestStuckTxPackageChildRejectionIsNotMaskedByAKnownParent(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)
	node.hideEntry = map[chainhash.Hash]bool{rig.fx.b.TxHash(): true} // the boost goes as a package

	node.packageResult = func(txs []*wire.MsgTx) (*provider.PackageResult, error) {
		result := &provider.PackageResult{Message: "transaction failed", Txs: []provider.PackageTxResult{
			{Txid: txs[0].TxHash(), Error: "txn-already-known"},
			{Txid: txs[1].TxHash(), Error: "bad-txns-in-belowout"},
		}}
		err := errors.Join(
			fmt.Errorf("%w: transaction failed", provider.ErrPackageRejected),
			fmt.Errorf("%w: %w", provider.ErrRejected, provider.ErrAlreadyKnown),
			fmt.Errorf("%w: bad-txns-in-belowout", provider.ErrRejected),
		)

		return result, err
	}

	rig.step(hSubmit + 3)

	boost := rig.get().Boost
	require.NotNil(t, boost)
	require.False(t, boost.Accepted, "the child was rejected, whatever the parent's state")
	require.NotEmpty(t, boost.Rejected)
}

func TestStuckTxPackageParentAndChildKnownIsOK(t *testing.T) {
	node := newFakeStuckNode(200_000)
	rig := newStuckRig(t, node)
	rig.put(rig.fx.submission(t, 1, true, hSubmit))
	node.addToMempool(rig.fx.b, rig.fx.bFee)
	node.hideEntry = map[chainhash.Hash]bool{rig.fx.b.TxHash(): true}

	node.packageResult = func(txs []*wire.MsgTx) (*provider.PackageResult, error) {
		return &provider.PackageResult{Message: "transaction failed", Txs: []provider.PackageTxResult{
			{Txid: txs[0].TxHash(), Error: "txn-already-known"},
			{Txid: txs[1].TxHash(), Error: "txn-already-in-mempool"},
		}}, fmt.Errorf("%w: %w", provider.ErrRejected, provider.ErrAlreadyKnown)
	}

	rig.step(hSubmit + 3)
	require.True(t, rig.get().Boost.Accepted)
}
