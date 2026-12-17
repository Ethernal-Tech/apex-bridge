package batcher

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/batcher/core"
	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/address/v2/bech32"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

// logCapture collects what the batcher logs, to count its alerts.
type logCapture struct{ bytes.Buffer }

func (l *logCapture) count(s string) int { return strings.Count(l.String(), s) }

func captureLogs(ops *BitcoinChainOperations) *logCapture {
	buf := &logCapture{}
	ops.logger = hclog.New(&hclog.LoggerOptions{Output: buf, Level: hclog.Error, DisableTime: true})

	return buf
}

// feeOutpoint returns the output of tx that pays the fee script.
func (e *btcEnv) feeOutpoint(tx *wire.MsgTx) wire.OutPoint {
	e.t.Helper()

	for i, out := range tx.TxOut {
		if bytes.Equal(out.PkScript, e.scripts.Fee.PkScript()) {
			return wire.OutPoint{Hash: tx.TxHash(), Index: uint32(i)}
		}
	}

	require.FailNow(e.t, "no fee output")

	return wire.OutPoint{}
}

func btcGenerate(ops *BitcoinChainOperations, txs []eth.ConfirmedTransaction, id uint64) (*btcwallet.Batch, error) {
	data, err := ops.GenerateBatchTransaction(context.Background(), btcTestChainID, txs, id)
	if err != nil {
		return nil, err
	}

	return btcwallet.DecodeBatch(data.TxRaw)
}

// laterView is the same chain a few blocks later (tip 68, window of H = 66): a fee top-up larger
// than the fee change, a new deposit, and a higher fee rate.
func laterView(env *btcEnv, base *fakeBtcStore) *fakeBtcStore {
	later := base.clone()
	later.tip = 68
	later.utxos = append(later.utxos,
		env.utxo(env.feeAddr, 700, 900_000, 63), env.utxo(env.bridgeAddr, 701, 300_000, 64))

	return later
}

// AD-1273 (security review, double payout): every version of batch N must conflict with every other
// version of it, so that two confirmed versions can never both pay out. Versions built at different
// H, with a fee top-up and new deposits in between, all spend the fee change of the transaction that
// settled batch N-1 (ADR-6).
func TestBitcoinGenerate_EveryVersionSpendsTheRequiredFeeInput(t *testing.T) {
	t.Parallel()

	for name, consolidate := range map[string]bool{"payout": false, "consolidation": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			env := newBtcEnv(t, func(c *bitcointx.BitcoinChainConfig) {
				if consolidate {
					c.MaxInputsPerBatch = 2
				}
			})
			base, prev, first := settledPrevious(t, env, 55, false)
			required := env.feeOutpoint(first.Tx)

			txs := []eth.ConfirmedTransaction{
				btcTx(3, common.BridgingConfirmedTxType, btcRecv(env.receiverAddr(3), 500_000)),
			}
			moreTxs := append(append([]eth.ConfirmedTransaction{}, txs...),
				btcTx(4, common.BridgingConfirmedTxType, btcRecv(env.receiverAddr(4), 30_000)))

			opsA, _ := env.ops(0, base.clone(), btcFeeRef(60, 12_000), prev)
			opsB, _ := env.ops(1, laterView(env, base), btcFeeRef(66, 30_000), prev)

			a, err := btcGenerate(opsA, txs, 2)
			require.NoError(t, err)

			b, err := btcGenerate(opsB, moreTxs, 2)
			require.NoError(t, err)

			require.NotEqual(t, a.TxHash(), b.TxHash(), "two different versions of batch 2")
			require.Equal(t, uint32(60), a.Tx.LockTime)
			require.Equal(t, uint32(66), b.Tx.LockTime)

			require.True(t, spendsOutpoint(a, required), "version A spends the fee change of batch 1")
			require.True(t, spendsOutpoint(b, required), "version B spends it too, so A and B conflict")

			if consolidate {
				require.Equal(t, 2, countGroup(a, btcwallet.GroupBridging), "a consolidation")
				require.Equal(t, 2, countGroup(b, btcwallet.GroupBridging))
			}

			// batch 1 has no predecessor: it spends the oldest fee UTXO, which a top-up does not change
			s1 := env.newStore(btcActiveTip)
			s1b := laterView(env, s1)
			first1, err := btcGenerate(mustOps(env, 0, s1, nil), env.simpleTxs(), 1)
			require.NoError(t, err)

			first2, err := btcGenerate(mustOps(env, 1, s1b, nil), env.simpleTxs(), 1)
			require.NoError(t, err)

			oldest := env.utxo(env.feeAddr, 100, 0, 0)
			op := wire.OutPoint{Hash: oldest.txid, Index: oldest.vout}
			require.True(t, spendsOutpoint(first1, op))
			require.True(t, spendsOutpoint(first2, op), "batch 1 conflicts with itself across H too")
		})
	}
}

func mustOps(env *btcEnv, i int, store *fakeBtcStore, prev *eth.ConfirmedBatch) *BitcoinChainOperations {
	ops, _ := env.ops(i, store, btcFeeRef(btcFeeHeightOf(store), 12_000), prev)

	return ops
}

// btcFeeHeightOf is the head fee block the tests give a store: its rounded tip.
func btcFeeHeightOf(store *fakeBtcStore) int64 { return store.tip / 6 * 6 }

// AD-1273: the previous batch may have been settled by another version of it than the record Blade
// confirmed; the settling transaction is found through the fee input, its height is the floor of H and
// its fee change is the input of the next batch.
func TestBitcoinGenerate_PreviousBatchSettledByAnotherVersion(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)

	// two versions of batch 1: Blade confirmed v1, the chain mined v2
	v1, err := btcGenerate(mustOps(env, 0, env.newStore(62), nil), env.simpleTxs(), 1)
	require.NoError(t, err)

	v2, err := btcGenerate(mustOps(env, 1, env.newStore(68), nil), env.simpleTxs(), 1)
	require.NoError(t, err)
	require.NotEqual(t, v1.TxHash(), v2.TxHash())

	record, err := btcwallet.EncodeBatch(v1)
	require.NoError(t, err)

	store := env.newStore(74) // rounds to 72
	env.settle(store, v2.Tx, 73)

	ops, _ := env.ops(0, store, btcFeeRef(72, 12_000), &eth.ConfirmedBatch{ID: 1, RawTransaction: record})
	next, err := btcGenerate(ops, env.simpleTxs()[1:], 2)
	require.NoError(t, err)

	require.Equal(t, uint32(73), next.Tx.LockTime, "H is not below the block of the version that confirmed")
	require.True(t, spendsOutpoint(next, env.feeOutpoint(v2.Tx)), "the fee change of the version that confirmed")
}

// AD-1273: the transaction that spent the previous batch's fee input must be its b, its cancel or carry
// its tag; anything else is a critical alert and builds nothing.
func TestBitcoinGenerate_UnexpectedSettlementIsCritical(t *testing.T) {
	t.Parallel()

	foreign := func(env *btcEnv, store *fakeBtcStore, first *btcwallet.Batch, tag []byte, payRecorded, other bool) {
		tx := wire.NewMsgTx(2)
		tx.AddTxIn(wire.NewTxIn(&first.Tx.TxIn[len(first.Tx.TxIn)-1].PreviousOutPoint, nil, nil))

		if _, isBatchTag := txbuilder.ParseBatchTag(tag); isBatchTag { // a version pays from bridge coins
			tx.AddTxIn(wire.NewTxIn(&first.Tx.TxIn[0].PreviousOutPoint, nil, nil))
		}

		tx.AddTxOut(wire.NewTxOut(50_000, env.scripts.Fee.PkScript()))

		if payRecorded {
			// the receivers of the recorded b, in the other order
			for i := len(first.Tx.TxOut) - 1; i >= 0; i-- {
				out := first.Tx.TxOut[i]
				if !bytes.Equal(out.PkScript, env.scripts.Bridge.PkScript()) &&
					!bytes.Equal(out.PkScript, env.scripts.Fee.PkScript()) &&
					!bytes.Equal(out.PkScript, txbuilder.AnchorScript()) && out.Value > 0 {
					tx.AddTxOut(wire.NewTxOut(out.Value, out.PkScript))
				}
			}
		}

		if other {
			pk, err := btcwallet.PkScriptFromAddress(env.receiverAddr(9), btccommon.NetworkRegtest)
			require.NoError(env.t, err)
			tx.AddTxOut(wire.NewTxOut(70_000, pk))
		}

		if tag != nil {
			tx.AddTxOut(wire.NewTxOut(txbuilder.AnchorValue, txbuilder.AnchorScript()))
			tx.AddTxOut(wire.NewTxOut(0, tag))
		}

		env.settle(store, tx, 61)
	}

	for name, tc := range map[string]struct {
		tag   []byte
		pays  bool // it pays the receivers of the recorded b
		other bool // it pays another receiver, instead of or in addition
		ok    bool // the oracle settles it, so batching goes on
		alert bool // ... after the CRITICAL ALERT of a settlement the batcher did not build
	}{
		"no tag, same receivers (executed)":     {nil, true, false, true, true},
		"another id, same receivers (executed)": {txbuilder.BatchTagScript(7), true, false, true, true},
		"a cancel of 7, no receivers (foreign)": {txbuilder.CancelTagScript(7), false, false, true, true},
		"tag of batch 1, same receivers":        {txbuilder.BatchTagScript(1), true, false, true, false},
		// AD-1273 (security review): the tag alone is not enough, a transaction that copies it but
		// pays other receivers is not a version of the batch Blade confirmed
		"tag of batch 1, other receivers (foreign)":                                {txbuilder.BatchTagScript(1), false, true, true, true},
		"grown set: a version with an extra receiver, partial overlap (hard stop)": {txbuilder.BatchTagScript(1), true, true, false, false},
		"consolidation version of a payout record (foreign)":                       {txbuilder.BatchTagScript(1), false, false, true, true},
		"cancel tag of 1, no receivers":                                            {txbuilder.CancelTagScript(1), false, false, true, false},
		"cancel tag of 1 that pays someone (foreign)":                              {txbuilder.CancelTagScript(1), false, true, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			env := newBtcEnv(t)
			store := env.newStore(btcActiveTip)

			ops0, _ := env.ops(0, store.clone(), btcFeeRef(60, 12_000), nil)
			first, err := btcGenerate(ops0, env.simpleTxs(), 1)
			require.NoError(t, err)

			record, err := btcwallet.EncodeBatch(first)
			require.NoError(t, err)

			foreign(env, store, first, tc.tag, tc.pays, tc.other)

			ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), &eth.ConfirmedBatch{ID: 1, RawTransaction: record})
			logs := captureLogs(ops)

			_, err = btcGenerate(ops, env.simpleTxs()[1:], 2)
			if tc.ok {
				require.NoError(t, err)

				if tc.alert {
					require.Equal(t, 1, logs.count("CRITICAL ALERT"))
				} else {
					require.Zero(t, logs.count("CRITICAL"))
				}

				return
			}

			require.ErrorIs(t, err, errBitcoinUnexpectedSettlement)
			require.Equal(t, 1, logs.count("CRITICAL ALERT"))
		})
	}
}

// AD-1306: two different transactions spending two fee inputs of one batch: the spender of the required fee
// input settles it, the other one is a CRITICAL ALERT (unexpected fee input spend) that changes nothing.
func TestBitcoinGenerate_SpenderOfAnotherFeeInputIsAnAlertNotAStop(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t, func(c *bitcointx.BitcoinChainConfig) { c.MaxFeeUtxoCount = 2 })
	store := env.newStore(btcActiveTip)
	store.utxos = store.utxos[:5]
	store.utxos = append(store.utxos, env.utxo(env.feeAddr, 1, 8_000, 5), env.utxo(env.feeAddr, 2, 7_500, 10))

	for _, u := range store.utxos[5:] {
		store.addTx(u.txid, u.height, nil, nil, nil)
	}

	ops0, _ := env.ops(0, store.clone(), btcFeeRef(60, 12_000), nil)
	first, err := btcGenerate(ops0, env.simpleTxs(), 1)
	require.NoError(t, err)
	require.Equal(t, 2, countGroup(first, btcwallet.GroupFee))

	record, err := btcwallet.EncodeBatch(first)
	require.NoError(t, err)

	for i, in := range first.Tx.TxIn[len(first.Tx.TxIn)-2:] {
		tx := wire.NewMsgTx(2)
		tx.AddTxIn(wire.NewTxIn(&in.PreviousOutPoint, nil, nil))
		tx.AddTxOut(wire.NewTxOut(int64(5_000+i), env.scripts.Fee.PkScript()))
		tx.AddTxOut(wire.NewTxOut(0, txbuilder.BatchTagScript(1)))
		env.settle(store, tx, 61)
	}

	ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), &eth.ConfirmedBatch{ID: 1, RawTransaction: record})
	logs := captureLogs(ops)

	_, err = btcGenerate(ops, env.simpleTxs()[1:], 2)
	require.NoError(t, err)
	require.Equal(t, 1, logs.count("unexpected fee input spend"))
}

// AD-1273: a previous batch that stays unsettled escalates after some confirmed blocks (not rounds),
// and recovers once it settles.
func TestBitcoinGenerate_UnresolvedPreviousBatchEscalatesByBlocks(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	store, prev, _ := settledPrevious(t, env, 61, false)

	// undo the settlement for now
	spent := make([]int64, len(store.utxos))
	for i := range store.utxos {
		spent[i], store.utxos[i].spent = store.utxos[i].spent, 0
	}

	ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), prev)
	ops.unresolvedAlertBlocks = 2
	logs := captureLogs(ops)

	// many rounds in the same block: no escalation, rounds are not what counts
	for range 5 {
		_, err := btcGenerate(ops, env.simpleTxs()[1:], 2)
		require.ErrorIs(t, err, errBitcoinPreviousBatchNotIndexed)
	}

	require.Zero(t, logs.count("still not settled"))

	store.tip++ // one block without a spender

	_, err := btcGenerate(ops, env.simpleTxs()[1:], 2)
	require.ErrorIs(t, err, errBitcoinPreviousBatchNotIndexed)
	require.Zero(t, logs.count("still not settled"))

	store.tip++ // two blocks: the limit

	_, err = btcGenerate(ops, env.simpleTxs()[1:], 2)
	require.ErrorIs(t, err, errBitcoinPreviousBatchNotIndexed)
	require.Equal(t, 1, logs.count("still not settled"))

	// AD-1273: later rounds at or above the limit do not repeat the alert for the same batch id
	for range 3 {
		_, err = btcGenerate(ops, env.simpleTxs()[1:], 2)
		require.ErrorIs(t, err, errBitcoinPreviousBatchNotIndexed)
	}

	require.Equal(t, 1, logs.count("still not settled"), "throttled per batch id")

	// it settles: the counter is cleared and the batch builds
	for i := range store.utxos {
		store.utxos[i].spent = spent[i]
	}

	_, err = btcGenerate(ops, env.simpleTxs()[1:], 2)
	require.NoError(t, err)
	require.Empty(t, ops.unresolved)
}

// AD-1273: a fee input of the previous record that is not indexed at all counts as unresolved too (it
// used to return before the counter).
func TestBitcoinGenerate_NotIndexedFeeInputCountsAsUnresolved(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	store, prev, _ := settledPrevious(t, env, 61, false)
	store.txs = map[chainhash.Hash]*indexer.Tx{} // nothing is indexed

	ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), prev)
	ops.unresolvedAlertBlocks = 1
	logs := captureLogs(ops)

	_, err := btcGenerate(ops, env.simpleTxs()[1:], 2)
	require.ErrorIs(t, err, errBitcoinPreviousBatchNotIndexed)
	require.Len(t, ops.unresolved, 1, "counted")

	store.tip++

	_, err = btcGenerate(ops, env.simpleTxs()[1:], 2)
	require.ErrorIs(t, err, errBitcoinPreviousBatchNotIndexed)
	require.Equal(t, 1, logs.count("still not settled"))
}

// AD-1273: the settlement is confirmed history and is looked up once; a later round costs one GetTx
// to check it is still confirmed, and a reorg below its height drops the cache.
func TestBitcoinGenerate_SettlementIsCached(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	store, prev, first := settledPrevious(t, env, 61, false)
	ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), prev)

	_, err := btcGenerate(ops, env.simpleTxs()[1:], 2)
	require.NoError(t, err)

	lookups := func() int {
		store.mu.Lock()
		defer store.mu.Unlock()

		return len(store.utxoCalls)
	}

	// the first round did the binary search (more than the two selection reads)
	require.Greater(t, lookups(), 4)

	before := lookups()

	_, err = btcGenerate(ops, env.simpleTxs()[1:], 2)
	require.NoError(t, err)
	require.NotNil(t, ops.settled, "the classification and the fee input are cached")
	// the spender is looked for again every round (a second spender of a fee input must be seen), so the
	// reads are more than the two of the selection, but the cache is kept
	require.Greater(t, lookups()-before, 2)

	// a reorg removes the settling transaction: the cache is dropped and the lookup runs again
	delete(store.txs, first.TxHash())

	for i := range store.utxos {
		store.utxos[i].spent = 0
	}

	_, err = btcGenerate(ops, env.simpleTxs()[1:], 2)
	require.ErrorIs(t, err, errBitcoinPreviousBatchNotIndexed)
	require.Nil(t, ops.settled)
}

// AD-1273 (security review, high): the fee change of the previous batch is far too small to pay the
// next batch and a larger top-up arrived: the batch spends both, it is not stuck. The same when the
// oldest fee UTXO is dust (batch 1), and for a consolidation.
func TestBitcoinGenerate_RequiredFeeInputTooSmallJoinsATopUp(t *testing.T) {
	t.Parallel()

	for name, consolidate := range map[string]bool{"payout": false, "consolidation": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			env := newBtcEnv(t, func(c *bitcointx.BitcoinChainConfig) {
				if consolidate {
					c.MaxInputsPerBatch = 2
				}
			})

			// batch 1: the oldest fee UTXO is dust (somebody paid 400 sat to the fee address first)
			store := env.newStore(btcActiveTip)
			dust := env.utxo(env.feeAddr, 50, 400, 3)
			store.utxos = append(store.utxos, dust)
			store.addTx(dust.txid, dust.height, nil, nil, nil)

			ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), nil)
			txs := env.simpleTxs()

			if consolidate {
				txs = []eth.ConfirmedTransaction{
					btcTx(1, common.BridgingConfirmedTxType, btcRecv(env.receiverAddr(1), 450_000))}
			}

			first, err := btcGenerate(ops, txs, 1)
			require.NoError(t, err, "batch 1 with a dust oldest fee UTXO")
			require.True(t, spendsOutpoint(first, wire.OutPoint{Hash: dust.txid, Index: dust.vout}),
				"it still conflicts with every version: the oldest UTXO is spent")
			require.Greater(t, countGroup(first, btcwallet.GroupFee), 1, "a larger UTXO joined it")

			// batch N: the fee change of batch 1 is smaller than the next fee, and a top-up arrived
			prevStore, prev, settled := settledPrevious(t, env, 55, false)
			for i := range prevStore.utxos {
				if prevStore.utxos[i].addr == env.feeAddr && prevStore.utxos[i].spent == 0 &&
					prevStore.utxos[i].txid == settled.Tx.TxHash() {
					prevStore.utxos[i].value = 700 // the fee change has shrunk to nothing useful
				}
			}

			prevStore.utxos = append(prevStore.utxos, env.utxo(env.feeAddr, 800, 2_000_000, 56))
			prevStore.addTx(prevStore.utxos[len(prevStore.utxos)-1].txid, 56, nil, nil, nil)

			opsN, _ := env.ops(1, prevStore, btcFeeRef(60, 12_000), prev)

			next, err := btcGenerate(opsN, txs[:1], 2)
			require.NoError(t, err, "batch N with a fee change too small to pay and a larger top-up")
			require.True(t, spendsOutpoint(next, env.feeOutpoint(settled.Tx)), "it spends the fee change")
			require.GreaterOrEqual(t, countGroup(next, btcwallet.GroupFee), 2, "and the top-up")
		})
	}
}

// AD-1273: the stuck state of a dust bridging change, through GenerateBatchTransaction. It alerts once
// per batch id and recovers when the bridging address gets a coin that makes the change dust-free.
func TestBitcoinGenerate_DustChangeStuckStateAlertsOnceAndRecovers(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	store := env.newStore(btcActiveTip)
	store.utxos = []btcTestUtxo{env.utxo(env.bridgeAddr, 1, 100_000, 10), env.utxo(env.feeAddr, 2, 100_000, 10)}

	ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), nil)
	logs := captureLogs(ops)

	// 99,900 of 100,000: a remainder of 100 sat, below dust, and no other coin to add
	txs := []eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType, btcRecv(env.receiverAddr(1), 99_900))}

	for range 3 {
		_, err := btcGenerate(ops, txs, 1)
		require.ErrorIs(t, err, txbuilder.ErrBridgingChangeDust)
	}

	require.Equal(t, 1, logs.count("ALERT"), "once per batch id, not every round")

	// another batch id alerts again
	_, err := btcGenerate(ops, txs, 2)
	require.Error(t, err)

	// the way out: a deposit; the selection adds the new coin and the change is dust-free
	store.utxos = append(store.utxos, env.utxo(env.bridgeAddr, 3, 50_000, 10))

	batch, err := btcGenerate(ops, txs, 1)
	require.NoError(t, err)
	require.Equal(t, 2, countGroup(batch, btcwallet.GroupBridging), "the library added the second coin itself")
}

// AD-1273: receivers the oracle should not have admitted fail the round, with an alert that names the
// batch and the receiver.
func TestBitcoinGenerate_ReceiverValidationFailsTheRound(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)

	gen := func(txs ...eth.ConfirmedTransaction) (*logCapture, error) {
		ops, _ := env.ops(0, env.newStore(btcActiveTip), btcFeeRef(60, 12_000), nil)
		logs := captureLogs(ops)

		_, err := ops.GenerateBatchTransaction(context.Background(), btcTestChainID, txs, 1)

		return logs, err
	}

	ok := btcRecv(env.receiverAddr(1), 100_000)

	for name, tc := range map[string]struct {
		txs  []eth.ConfirmedTransaction
		want string
	}{
		"uppercase fee address": {
			[]eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType, ok,
				btcRecv(strings.ToUpper(env.feeAddr), 50_000))}, "bridging or the fee address"},
		"the bridging address": {
			[]eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType, ok,
				btcRecv(env.bridgeAddr, 50_000))}, "bridging or the fee address"},
		"uppercase bridging address": {
			[]eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType, ok,
				btcRecv(strings.ToUpper(env.bridgeAddr), 50_000))}, "bridging or the fee address"},
		"refund that leaves less than dust": {
			[]eth.ConfirmedTransaction{btcTx(1, common.RefundConfirmedTxType, btcRecv(env.receiverAddr(2), 1_200))},
			"dust"},
		"refund receiver at index 1": {
			[]eth.ConfirmedTransaction{btcTx(1, common.RefundConfirmedTxType, ok, btcRecv(env.receiverAddr(2), 90_000))},
			"a refund has one receiver"},
		"v1 address with a 20 byte program": {
			[]eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType, ok,
				btcRecv(segwitV1Prog20(t), 50_000))}, "invalid bitcoin address"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			logs, err := gen(tc.txs...)
			require.ErrorContains(t, err, tc.want)
			require.Equal(t, 1, logs.count("ALERT"))
			require.Contains(t, logs.String(), "batchID=1")
			require.Contains(t, logs.String(), "receiver=")
		})
	}

	t.Run("a fee amount to the fee address string is not a payout", func(t *testing.T) {
		t.Parallel()

		ops, _ := env.ops(0, env.newStore(btcActiveTip), btcFeeRef(60, 12_000), nil)
		batch, err := btcGenerate(ops, []eth.ConfirmedTransaction{
			btcTx(1, common.BridgingConfirmedTxType, ok, btcRecv(env.feeAddr, 2_000))}, 1)
		require.NoError(t, err)

		for _, out := range batch.Tx.TxOut {
			require.NotEqual(t, int64(2_000), out.Value, "the fee amount joins the fee change")
		}
	})

	t.Run("too many receivers for one batch", func(t *testing.T) {
		t.Parallel()

		receivers := make([]eth.BridgeReceiver, 0, 255)
		for seed := 1; seed <= 255; seed++ {
			receivers = append(receivers, btcRecv(env.receiverAddr(byte(seed)), 1_000))
		}

		ops, _ := env.ops(0, env.newStore(btcActiveTip), btcFeeRef(60, 12_000), nil)
		logs := captureLogs(ops)

		for range 2 {
			_, err := ops.GenerateBatchTransaction(context.Background(), btcTestChainID,
				[]eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType, receivers...)}, 1)
			require.ErrorIs(t, err, txbuilder.ErrTooManyOutputs)
		}

		require.Equal(t, 1, logs.count("ALERT"), "once per batch id")
	})
}

func segwitV1Prog20(t *testing.T) string {
	t.Helper()

	data, err := bech32.ConvertBits(bytes.Repeat([]byte{0x11}, 20), 8, 5, true)
	require.NoError(t, err)

	addr, err := bech32.EncodeM("bcrt", append([]byte{1}, data...))
	require.NoError(t, err)

	return addr
}

// AD-1273: only the record the batcher built last is signed (the wallet signs whatever a record pays
// out), and the error of a record it did not build names that.
func TestBitcoinSign_OnlyTheLastBuiltRecord(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	store := env.newStore(btcActiveTip)

	ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), nil)
	other, _ := env.ops(1, store, btcFeeRef(60, 12_000), nil)

	r1 := mustGenerate(t, ops, env.simpleTxs(), 1)

	// never built here: even a perfectly valid record of the same chain is refused
	_, err := other.SignBatchTransaction(r1)
	require.ErrorContains(t, err, "not the one this batcher built")

	// a record built earlier is not signed once a newer one was built
	r2 := mustGenerate(t, ops, env.simpleTxs()[:1], 1)
	require.NotEqual(t, r1.TxRaw, r2.TxRaw)

	_, err = ops.SignBatchTransaction(r1)
	require.ErrorContains(t, err, "not the one this batcher built")

	_, err = ops.SignBatchTransaction(r2)
	require.NoError(t, err)

	// a record with a different cancel under the same b is another record
	tampered := *r2
	tampered.TxRaw = bytes.Clone(r2.TxRaw)
	tampered.TxRaw[len(tampered.TxRaw)-1] ^= 1

	_, err = ops.SignBatchTransaction(&tampered)
	require.Error(t, err)
}

// AD-1273: the Bitcoin batch key covers the whole record.
func TestBitcoinBatchKeyCoversTheWholeRecord(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	ops, _ := env.ops(0, env.newStore(btcActiveTip), btcFeeRef(60, 12_000), nil)

	a := &core.GeneratedBatchTxData{TxRaw: []byte{1, 2, 3}, TxHash: "same"}
	b := &core.GeneratedBatchTxData{TxRaw: []byte{1, 2, 4}, TxHash: "same"}

	require.NotEqual(t, ops.BatchKey(a), ops.BatchKey(b))
	require.Equal(t, ops.BatchKey(a), ops.BatchKey(&core.GeneratedBatchTxData{TxRaw: []byte{1, 2, 3}, TxHash: "other"}))
}

// AD-1273: an alert that was logged for a batch id is logged again when the problem comes back after a
// successful build (the throttle is per run of failures, not for ever).
func TestBitcoinGenerate_AlertsAgainAfterASuccessfulBuild(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	store := env.newStore(btcActiveTip)
	store.utxos = []btcTestUtxo{env.utxo(env.bridgeAddr, 1, 100_000, 10), env.utxo(env.feeAddr, 2, 100_000, 10)}

	ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), nil)
	logs := captureLogs(ops)

	stuck := []eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType, btcRecv(env.receiverAddr(1), 99_900))}
	fine := []eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType, btcRecv(env.receiverAddr(1), 50_000))}

	_, err := btcGenerate(ops, stuck, 1)
	require.ErrorIs(t, err, txbuilder.ErrBridgingChangeDust)
	require.Equal(t, 1, logs.count("ALERT"))

	_, err = btcGenerate(ops, fine, 1)
	require.NoError(t, err)

	_, err = btcGenerate(ops, stuck, 1)
	require.ErrorIs(t, err, txbuilder.ErrBridgingChangeDust)
	require.Equal(t, 2, logs.count("ALERT"), "the same batch id alerts again after a success")
}

// AD-1273: a reorg that puts the settling transaction into another block drops the cached settlement,
// and H follows the new height.
func TestBitcoinGenerate_SettlementCacheFollowsAReorgToAnotherHeight(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	store, prev, first := settledPrevious(t, env, 61, false)
	ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), prev)

	batch, err := btcGenerate(ops, env.simpleTxs()[1:], 2)
	require.NoError(t, err)
	require.EqualValues(t, 61, batch.Tx.LockTime)

	// the same transaction is now confirmed one block later
	store.txs[first.TxHash()].Height = 62

	for i := range store.utxos {
		if store.utxos[i].spent == 61 {
			store.utxos[i].spent = 62
		}

		if store.utxos[i].txid == first.TxHash() {
			store.utxos[i].height = 62
		}
	}

	batch, err = btcGenerate(ops, env.simpleTxs()[1:], 2)
	require.NoError(t, err)
	require.EqualValues(t, 62, batch.Tx.LockTime)
}

// AD-1273 (regtest flake): the library walks the bridging UTXOs in outpoint order and does not know the
// configured input cap, so it could pick three small coins (over the cap) although the merged coin and
// one more would pay. The batcher then offers only the largest coins the cap allows, so a payout that
// fits the cap in its largest coins is a payout, not another consolidation.
func TestBitcoinGenerate_CapRetryUsesTheLargestCoins(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t, func(c *bitcointx.BitcoinChainConfig) { c.MaxInputsPerBatch = 2 })

	for base := 100; base < 124; base++ {
		store := env.newStore(btcActiveTip)
		store.utxos = []btcTestUtxo{
			env.utxo(env.feeAddr, 1, 500_000, 10),
			env.utxo(env.bridgeAddr, base, 500_000, 10),
			env.utxo(env.bridgeAddr, base+1000, 500_000, 10),
			env.utxo(env.bridgeAddr, base+2000, 500_000, 10),
			env.utxo(env.bridgeAddr, base+3000, 1_000_000, 10), // the merged coin
		}

		ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), nil)

		data, err := ops.GenerateBatchTransaction(context.Background(), btcTestChainID,
			[]eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType, btcRecv(env.receiverAddr(1), 1_200_000))}, 1)
		require.NoError(t, err, "base %d", base)
		require.Equal(t, eth.BatchTypeNormal, data.BatchType, "base %d", base)

		batch := decodeRecord(t, data)
		require.LessOrEqual(t, countGroup(batch, btcwallet.GroupBridging), 2, "base %d", base)
	}
}

// AD-1273 (security review): the previous batch is judged by the scripts of its own record, not by the
// scripts derived from today's validator set. A set that changed since the record was built must not
// turn its (genuine) settlement into "no fee output" or an unexpected settlement.
func TestBitcoinResolvePreviousBatch_UsesTheScriptsOfTheRecord(t *testing.T) {
	t.Parallel()

	for _, tagged := range []bool{false, true} {
		env := newBtcEnv(t)
		store, prev, first := settledPrevious(t, env, 61, false)

		if tagged {
			// another version of the batch (same receivers, so another txid) settled it
			other, err := btcGenerate(mustOps(env, 1, env.newStore(68), nil), env.simpleTxs(), 1)
			require.NoError(t, err)

			store, prev, first = settledPrevious(t, env, 61, false)
			for i := range store.utxos {
				store.utxos[i].spent = 0
			}

			delete(store.txs, first.TxHash())
			env.settle(store, other.Tx, 61)

			first = other
		}

		rotated := newBtcEnv(t) // another validator set: other keys, other scripts
		require.NotEqual(t, rotated.scripts.Fee.PkScript(), env.scripts.Fee.PkScript())

		ops, _ := rotated.ops(0, store, btcFeeRef(60, 12_000), prev)

		got, err := ops.resolvePreviousBatch(context.Background(), btcTestChainID, 2)
		require.NoError(t, err, "tagged=%v", tagged)
		require.EqualValues(t, 61, got.height)
		require.Equal(t, env.feeOutpoint(first.Tx), got.feeChange.OutPoint)
	}
}

// AD-1273: without a configured cap the TRUC size limit is the cap. A payout that needs more small coins
// than one transaction can spend is retried over the largest coins the limit allows, and when those do
// not pay either it becomes a consolidation (never a failed round).
func TestBitcoinGenerate_TrucLimitRetryFallsThroughToConsolidation(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t, func(c *bitcointx.BitcoinChainConfig) { c.MaxInputsPerBatch = 0 })
	store := env.newStore(btcActiveTip)
	store.utxos = []btcTestUtxo{env.utxo(env.feeAddr, 1, 500_000, 10)}

	for i := range 600 {
		store.utxos = append(store.utxos, env.utxo(env.bridgeAddr, 100+i, 10_000, 10))
	}

	ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), nil)

	data, err := ops.GenerateBatchTransaction(context.Background(), btcTestChainID,
		[]eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType, btcRecv(env.receiverAddr(1), 5_900_000))}, 1)
	require.NoError(t, err)
	require.Equal(t, eth.BatchTypeConsolidation, data.BatchType)
}

// AD-1273: a payout that fits the TRUC limit in its largest coins is a payout, with no configured cap.
func TestBitcoinGenerate_TrucLimitRetryUsesTheLargestCoins(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t, func(c *bitcointx.BitcoinChainConfig) { c.MaxInputsPerBatch = 0 })
	store := env.newStore(btcActiveTip)
	store.utxos = []btcTestUtxo{env.utxo(env.feeAddr, 1, 500_000, 10), env.utxo(env.bridgeAddr, 5000, 3_000_000, 10)}

	for i := range 600 {
		store.utxos = append(store.utxos, env.utxo(env.bridgeAddr, 100+i, 10_000, 10))
	}

	ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), nil)

	data, err := ops.GenerateBatchTransaction(context.Background(), btcTestChainID,
		[]eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType, btcRecv(env.receiverAddr(1), 2_900_000))}, 1)
	require.NoError(t, err)
	require.Equal(t, eth.BatchTypeNormal, data.BatchType)
}

// AD-1306: the oracle settles a batch with an exact (untagged) payout of its receivers (executed) and with
// a foreign spend of its required fee input that pays none of them (failed). The batcher accepts exactly
// those, raises the CRITICAL ALERT, and builds the next batch: it spends the fee change of the settling
// tx only when that tx is tagged with the batch id and has one fee output; any other settling tx leaves
// the oldest non-coinbase fee UTXO as of its height as the required fee input, and the oracle (the same
// shared function on the next record) derives the same one.
func TestBitcoinGenerate_RecoversAfterForeignSettlement(t *testing.T) {
	t.Parallel()

	const settleAt = 61

	type form struct {
		tag       []byte
		payRecord bool // pays the receivers of the recorded b
		feeOuts   int  // outputs to the fee script
		alert     bool
		change    bool // the next batch spends the fee change of the settling tx
		onlyF     bool // the settling tx spends only the required fee input, not the top-up
	}

	for name, tc := range map[string]form{
		"tagged version, one fee change (control)":           {txbuilder.BatchTagScript(1), true, 1, false, true, false},
		"exact untagged payout with fee change":              {nil, true, 1, true, false, false},
		"foreign spend with fee change":                      {nil, false, 1, true, false, false},
		"foreign spend without fee change":                   {nil, false, 0, true, false, false},
		"tagged foreign spend with fee change (not trusted)": {txbuilder.CancelTagScript(1), false, 1, true, false, false},
		"tagged version with two fee outputs":                {txbuilder.BatchTagScript(1), true, 2, true, false, false},
		"tagged foreign spend without a fee output":          {txbuilder.BatchTagScript(1), false, 0, true, false, false},
		"exact untagged payout with two fee outputs":         {nil, true, 2, true, false, false},
		"foreign spend with two fee outputs, untagged":       {nil, false, 2, true, false, false},
		"foreign spend of F only, with fee change":           {nil, false, 1, true, false, true},
		"exact payout spending F only, no fee change":        {nil, true, 0, true, false, true},
		"tagged version spending F only, one change":         {txbuilder.BatchTagScript(1), true, 1, false, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			env := newBtcEnv(t, func(c *bitcointx.BitcoinChainConfig) { c.MaxFeeUtxoCount = 2 })
			store := env.newStore(btcActiveTip)
			store.utxos = store.utxos[:5]
			store.utxos = append(store.utxos,
				env.utxo(env.feeAddr, 1, 8_000, 5), env.utxo(env.feeAddr, 2, 7_500, 10),
				env.utxo(env.feeAddr, 3, 6_000, 20), env.utxo(env.feeAddr, 4, 6_500, 30))

			for _, u := range store.utxos[5:] {
				store.addTx(u.txid, u.height, nil, nil, nil)
			}

			ops0, _ := env.ops(0, store.clone(), btcFeeRef(60, 12_000), nil)
			first, err := btcGenerate(ops0, env.simpleTxs(), 1)
			require.NoError(t, err)
			require.Equal(t, 2, countGroup(first, btcwallet.GroupFee))

			record, err := btcwallet.EncodeBatch(first)
			require.NoError(t, err)

			// the settling tx spends both fee inputs of the record, or only the required one (the oldest)
			tx := wire.NewMsgTx(2)
			oldestFee := env.utxo(env.feeAddr, 1, 0, 0)

			for _, in := range first.Tx.TxIn[len(first.Tx.TxIn)-2:] {
				if tc.onlyF && in.PreviousOutPoint != (wire.OutPoint{Hash: oldestFee.txid, Index: oldestFee.vout}) {
					continue
				}

				tx.AddTxIn(wire.NewTxIn(&in.PreviousOutPoint, nil, nil))
			}

			if tc.tag != nil { // a version pays from bridge coins, as the library builds it
				tx.AddTxIn(wire.NewTxIn(&first.Tx.TxIn[0].PreviousOutPoint, nil, nil))
			}

			if tc.payRecord {
				for _, out := range first.Tx.TxOut {
					if !bytes.Equal(out.PkScript, env.scripts.Bridge.PkScript()) &&
						!bytes.Equal(out.PkScript, env.scripts.Fee.PkScript()) &&
						!bytes.Equal(out.PkScript, txbuilder.AnchorScript()) && out.Value > 0 {
						tx.AddTxOut(wire.NewTxOut(out.Value, out.PkScript))
					}
				}
			} else {
				pk, err := btcwallet.PkScriptFromAddress(env.receiverAddr(9), btccommon.NetworkRegtest)
				require.NoError(t, err)
				tx.AddTxOut(wire.NewTxOut(70_000, pk))
			}

			for i := range tc.feeOuts {
				tx.AddTxOut(wire.NewTxOut(int64(5_000+i), env.scripts.Fee.PkScript()))
			}

			if tc.tag != nil {
				tx.AddTxOut(wire.NewTxOut(txbuilder.AnchorValue, txbuilder.AnchorScript()))
				tx.AddTxOut(wire.NewTxOut(0, tc.tag))
			}

			env.settle(store, tx, settleAt)

			// the oldest fee coin as of the settlement is the one that was not spent: height 20, or the top-up
			// (height 10) when the settling tx spent only F
			expected := env.utxo(env.feeAddr, 3, 0, 0)
			if tc.onlyF {
				expected = env.utxo(env.feeAddr, 2, 0, 0)
			}

			required := wire.OutPoint{Hash: expected.txid, Index: expected.vout}

			if tc.change {
				required = wire.OutPoint{Hash: tx.TxHash(), Index: 0}
				for i, out := range tx.TxOut {
					if bytes.Equal(out.PkScript, env.scripts.Fee.PkScript()) {
						required.Index = uint32(i)

						break
					}
				}
			}

			ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), &eth.ConfirmedBatch{ID: 1, RawTransaction: record})
			logs := captureLogs(ops)

			next, err := btcGenerate(ops, env.simpleTxs()[1:], 2)
			require.NoError(t, err)
			require.True(t, spendsOutpoint(next, required), "the next batch spends the expected fee input")
			require.GreaterOrEqual(t, countGroup(next, btcwallet.GroupFee), 1)
			require.Equal(t, uint32(settleAt), next.Tx.LockTime, "H is not below the block of the settlement")

			if tc.alert {
				require.Equal(t, 1, logs.count("CRITICAL ALERT"))
			} else {
				require.Zero(t, logs.count("CRITICAL"))
			}

			// the oracle derives the same F from the next record and the indexer's view
			settling, err := store.GetTx(tx.TxHash())
			require.NoError(t, err)

			f, err := bitcointx.RequiredFeeInput(next, 2, store,
				&bitcointx.PreviousSettlement{Batch: first, Tx: settling})
			require.NoError(t, err)
			require.NotNil(t, f)
			require.Equal(t, required, *f)
		})
	}
}

// AD-1306: a spend of the required fee input that pays only some of the receivers settles nothing for the
// oracle (the batch stays in flight), so the batcher stops with the CRITICAL ALERT, as for a spend of a
// top-up only.
func TestBitcoinGenerate_PartialOverlapDoesNotSettle(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	store := env.newStore(btcActiveTip)

	ops0, _ := env.ops(0, store.clone(), btcFeeRef(60, 12_000), nil)
	first, err := btcGenerate(ops0, env.simpleTxs(), 1)
	require.NoError(t, err)

	record, err := btcwallet.EncodeBatch(first)
	require.NoError(t, err)

	var receivers []*wire.TxOut

	for _, out := range first.Tx.TxOut {
		if !bytes.Equal(out.PkScript, env.scripts.Bridge.PkScript()) &&
			!bytes.Equal(out.PkScript, env.scripts.Fee.PkScript()) &&
			!bytes.Equal(out.PkScript, txbuilder.AnchorScript()) && out.Value > 0 {
			receivers = append(receivers, out)
		}
	}

	require.Greater(t, len(receivers), 1, "the fixture pays several receivers")

	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&first.Tx.TxIn[len(first.Tx.TxIn)-1].PreviousOutPoint, nil, nil))
	tx.AddTxOut(wire.NewTxOut(receivers[0].Value, receivers[0].PkScript)) // only some of them
	tx.AddTxOut(wire.NewTxOut(50_000, env.scripts.Fee.PkScript()))
	env.settle(store, tx, 61)

	ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), &eth.ConfirmedBatch{ID: 1, RawTransaction: record})
	logs := captureLogs(ops)

	_, err = btcGenerate(ops, env.simpleTxs()[1:], 2)
	require.ErrorIs(t, err, errBitcoinUnexpectedSettlement)
	require.Equal(t, 1, logs.count("CRITICAL ALERT"))
}

// AD-1306: a foreign spend of a top-up only (not of the required fee input) settles nothing for the oracle,
// since a version that spends the required fee input may still confirm: the batcher waits for the spender of
// F, with the CRITICAL ALERT for the spend that is none.
func TestBitcoinGenerate_SpendOfATopUpOnlyDoesNotSettle(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t, func(c *bitcointx.BitcoinChainConfig) { c.MaxFeeUtxoCount = 2 })
	store := env.newStore(btcActiveTip)
	store.utxos = store.utxos[:5]
	store.utxos = append(store.utxos, env.utxo(env.feeAddr, 1, 8_000, 5), env.utxo(env.feeAddr, 2, 7_500, 10))

	for _, u := range store.utxos[5:] {
		store.addTx(u.txid, u.height, nil, nil, nil)
	}

	ops0, _ := env.ops(0, store.clone(), btcFeeRef(60, 12_000), nil)
	first, err := btcGenerate(ops0, env.simpleTxs(), 1)
	require.NoError(t, err)
	require.Equal(t, 2, countGroup(first, btcwallet.GroupFee))

	record, err := btcwallet.EncodeBatch(first)
	require.NoError(t, err)

	oldest := env.utxo(env.feeAddr, 1, 0, 0)
	topUp := wire.OutPoint{Hash: env.utxo(env.feeAddr, 2, 0, 0).txid, Index: env.utxo(env.feeAddr, 2, 0, 0).vout}
	require.True(t, spendsOutpoint(first, topUp))
	require.True(t, spendsOutpoint(first, wire.OutPoint{Hash: oldest.txid, Index: oldest.vout}))

	pk, err := btcwallet.PkScriptFromAddress(env.receiverAddr(9), btccommon.NetworkRegtest)
	require.NoError(t, err)

	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&topUp, nil, nil))
	tx.AddTxOut(wire.NewTxOut(70_000, pk))
	env.settle(store, tx, 61)

	ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), &eth.ConfirmedBatch{ID: 1, RawTransaction: record})
	logs := captureLogs(ops)

	_, err = btcGenerate(ops, env.simpleTxs()[1:], 2)
	require.ErrorIs(t, err, errBitcoinPreviousBatchNotIndexed, "F is not spent: the batch is still in flight")
	require.Equal(t, 1, logs.count("unexpected fee input spend"))
}
