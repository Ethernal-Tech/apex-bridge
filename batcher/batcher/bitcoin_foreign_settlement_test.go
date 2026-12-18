package batcher

import (
	"bytes"
	"strings"
	"testing"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	btcoracle "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// foreignSettlement is batch 1 (two fee inputs: the oldest coin, F, and a top-up), settled at height 61 by a
// foreign spend of both that pays someone else and has no fee output. The fee address then holds two coins
// besides the ones the record spent: D (height 20) and E (height 30).
type foreignSettlement struct {
	env    *btcEnv
	store  *fakeBtcStore
	record []byte
	first  *btcwallet.Batch
	tx     *wire.MsgTx
}

func newForeignSettlement(t *testing.T, onlyF ...bool) *foreignSettlement {
	t.Helper()

	env := newBtcEnv(t, func(c *bitcointx.BitcoinChainConfig) { c.MaxFeeUtxoCount = 2 })
	store := env.newStore(btcActiveTip)
	store.utxos = store.utxos[:5]
	store.utxos = append(store.utxos,
		env.utxo(env.feeAddr, 1, 8_000, 5), env.utxo(env.feeAddr, 2, 7_500, 10),
		env.utxo(env.feeAddr, 3, 2_500, 20), env.utxo(env.feeAddr, 4, 7_000, 30))

	for _, u := range store.utxos[5:] {
		store.addTx(u.txid, u.height, nil, nil, nil)
	}

	ops0, _ := env.ops(0, store.clone(), btcFeeRef(60, 12_000), nil)
	first, err := btcGenerate(ops0, env.simpleTxs(), 1)
	require.NoError(t, err)
	require.Equal(t, 2, countGroup(first, btcwallet.GroupFee))

	record, err := btcwallet.EncodeBatch(first)
	require.NoError(t, err)

	pk, err := btcwallet.PkScriptFromAddress(env.receiverAddr(9), btccommon.NetworkRegtest)
	require.NoError(t, err)

	tx := wire.NewMsgTx(2)
	oldest := env.utxo(env.feeAddr, 1, 0, 0)

	for _, in := range first.Tx.TxIn[len(first.Tx.TxIn)-2:] {
		if len(onlyF) > 0 && onlyF[0] && in.PreviousOutPoint != (wire.OutPoint{Hash: oldest.txid, Index: oldest.vout}) {
			continue
		}

		tx.AddTxIn(wire.NewTxIn(&in.PreviousOutPoint, nil, nil))
	}

	tx.AddTxOut(wire.NewTxOut(70_000, pk))
	env.settle(store, tx, 61)

	return &foreignSettlement{env: env, store: store, record: record, first: first, tx: tx}
}

func (s *foreignSettlement) opsFor(prev *eth.ConfirmedBatch) *BitcoinChainOperations {
	ops, _ := s.env.ops(0, s.store, btcFeeRef(60, 12_000), prev)

	return ops
}

func (s *foreignSettlement) confirmed() *eth.ConfirmedBatch {
	return &eth.ConfirmedBatch{ID: 1, RawTransaction: s.record}
}

func (s *foreignSettlement) coin(i int) wire.OutPoint {
	u := s.env.utxo(s.env.feeAddr, i, 0, 0)

	return wire.OutPoint{Hash: u.txid, Index: u.vout}
}

// AD-1306 (security): a tag is data anyone can write. A coin that an attacker sent to the fee address in
// a tx tagged with the id of the settled batch, with one fee output, does not become F of the next batch,
// also not for a batcher that was restarted (no pin): F is the oldest coin as of the settlement.
func TestBitcoinGenerate_ForgedTagTopUpDoesNotDecideF(t *testing.T) {
	t.Parallel()

	s := newForeignSettlement(t)

	forged := s.env.utxo(s.env.feeAddr, 5, 50_000, 61)
	s.store.utxos = append(s.store.utxos, forged)
	s.store.addTx(forged.txid, 61, nil,
		[][]byte{nil, nil, s.env.scripts.Fee.PkScript(), txbuilder.BatchTagScript(1)}, []int64{0, 0, 50_000, 0})

	next, err := btcGenerate(s.opsFor(s.confirmed()), s.env.simpleTxs()[1:], 2) // a fresh ops: restarted
	require.NoError(t, err)
	require.True(t, spendsOutpoint(next, s.coin(3)), "F is the oldest coin")
	require.True(t, spendsOutpoint(next, wire.OutPoint{Hash: forged.txid, Index: forged.vout}),
		"the forged coin is a top-up, the fixture needs it in the record")

	f, err := bitcointx.RequiredFeeInput(next, 2, s.store, &bitcointx.PreviousSettlement{
		Batch: s.first, Tx: s.store.txs[s.tx.TxHash()],
	})
	require.NoError(t, err)
	require.Equal(t, s.coin(3), *f)

	// without the settlement the tags alone tell nothing: F unknown, not the forged coin
	f, err = bitcointx.RequiredFeeInput(next, 2, s.store, nil)
	require.NoError(t, err)
	require.Nil(t, f)
}

// AD-1306: when F is spent between the settlement and the build (a later fee-key tx), the next batch is never
// built. That is a CRITICAL ALERT once per batch and a metric, not a silent skip.
func TestBitcoinGenerate_RequiredFeeInputSpentAfterSettlementAlertsOnce(t *testing.T) {
	t.Parallel()

	s := newForeignSettlement(t)

	// D, the F of the next batch, is spent at 62 by someone else
	d := s.coin(3)
	spend := wire.NewMsgTx(2)
	spend.AddTxIn(wire.NewTxIn(&d, nil, nil))
	spend.AddTxOut(wire.NewTxOut(5_000, s.env.scripts.Bridge.PkScript()))
	s.env.settle(s.store, spend, 62)
	s.store.tip = 74

	ops := s.opsFor(s.confirmed())
	logs := captureLogs(ops)

	for range 3 {
		_, err := btcGenerate(ops, s.env.simpleTxs()[1:], 2)
		require.ErrorIs(t, err, errBitcoinRequiredFeeInputMissing)
	}

	require.Equal(t, 1, logs.count("fee input that Bitcoin batch must spend is not in the fee UTXO set"))
}

// AD-1306: a coin created in the block of the settling tx is part of the set as of that height.
func TestBitcoinGenerate_CoinCreatedInTheSettlingBlockCanBeF(t *testing.T) {
	t.Parallel()

	s := newForeignSettlement(t)

	// D and E are gone before the settlement; a coin of the settling block is the only one left
	for i := range s.store.utxos {
		if u := &s.store.utxos[i]; u.addr == s.env.feeAddr && (u.height == 20 || u.height == 30) {
			u.spent = 55
		}
	}

	top := s.env.utxo(s.env.feeAddr, 6, 30_000, 61)
	s.store.utxos = append(s.store.utxos, top)
	s.store.addTx(top.txid, 61, nil, nil, nil)

	next, err := btcGenerate(s.opsFor(s.confirmed()), s.env.simpleTxs()[1:], 2)
	require.NoError(t, err)
	require.True(t, spendsOutpoint(next, wire.OutPoint{Hash: top.txid, Index: top.vout}))
}

// secondBatch is batch 2 built over the genuine settlement of batch 1 (its b, at height 61), with two fee
// inputs: the fee change of batch 1 is too small alone, so it takes a top-up.
type secondBatch struct {
	env     *btcEnv
	mk      func(tip int64) *fakeBtcStore
	builder *BitcoinChainOperations
	first   *btcwallet.Batch
	record1 []byte
	second  *btcwallet.Batch
	record  []byte
	prev    *eth.ConfirmedBatch
}

func newSecondBatch(t *testing.T, forged ...bool) *secondBatch {
	t.Helper()

	env := newBtcEnv(t, func(c *bitcointx.BitcoinChainConfig) { c.MaxFeeUtxoCount = 2 })

	mk := func(tip int64) *fakeBtcStore {
		store := env.newStore(tip)
		store.utxos = store.utxos[:5]
		store.utxos = append(store.utxos,
			env.utxo(env.feeAddr, 1, 8_000, 5), env.utxo(env.feeAddr, 2, 7_500, 10),
			env.utxo(env.feeAddr, 4, 7_000, 30))

		for _, u := range store.utxos[5:] {
			store.addTx(u.txid, u.height, nil, nil, nil)
		}

		if len(forged) > 0 && forged[0] {
			// a coin sent by someone else: its creator copied the tag of batch 1 and has one fee output, but
			// spends no coin of the fee address; it is the largest top-up, so batch 2 spends it
			a := env.utxo(env.feeAddr, 8, 20_000, 61)
			store.utxos = append(store.utxos, a)
			store.addTx(a.txid, 61, nil, [][]byte{nil, nil, env.scripts.Fee.PkScript(), txbuilder.BatchTagScript(1)},
				[]int64{0, 0, 20_000, 0})
		}

		return store
	}

	ops0, _ := env.ops(0, mk(btcActiveTip), btcFeeRef(60, 12_000), nil)
	first, err := btcGenerate(ops0, env.simpleTxs(), 1)
	require.NoError(t, err)

	record1, err := btcwallet.EncodeBatch(first)
	require.NoError(t, err)

	settled := func(tip int64) *fakeBtcStore {
		store := mk(tip)
		env.settle(store, first.Tx, 59)

		return store
	}

	builder, _ := env.ops(0, settled(68), btcFeeRef(66, 12_000), &eth.ConfirmedBatch{ID: 1, RawTransaction: record1})
	second, err := btcGenerate(builder, env.simpleTxs()[1:], 2)
	require.NoError(t, err)

	if countGroup(second, btcwallet.GroupFee) < 2 {
		t.Skip("the fixture's batch 2 has one fee input: nothing to tell apart")
	}

	record2, err := btcwallet.EncodeBatch(second)
	require.NoError(t, err)

	return &secondBatch{env: env, mk: settled, builder: builder, first: first, record1: record1, second: second, record: record2,
		prev: &eth.ConfirmedBatch{ID: 2, RawTransaction: record2}}
}

// AD-1306: a batcher without the pin (restarted, or one that never built the previous record) takes F of the
// previous record from the settlement of the batch before it that its oracle stored. It gets through the
// settlement of batch 2 by another honest version of it, and by a foreign spend of F, or of all its fee inputs:
// it finds the spender, and builds batch 3 from it, the fee change of the version or the oldest fee coin. A
// spend of the other fee input only does not spend F: for the oracle it is an input conflict, no settlement, so
// the batcher stops, as the oracle does not claim it.
func TestBitcoinGenerate_RestartBuildsAfterTheSettlementOfThePreviousBatch(t *testing.T) {
	t.Parallel()

	for name, foreign := range map[string]bool{
		"another honest version of batch 2": false, "a foreign spend": true, "a foreign spend of F only": true,
		"a foreign spend of the non-F input only (waits for the spender of F)": true,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s := newSecondBatch(t)

			settling := s.second
			if !foreign { // another version of batch 2: built over a later view (another H and fee rate)
				later, _ := s.env.ops(1, s.mk(68), btcFeeRef(66, 15_000), s.firstConfirmed(t))
				v, err := btcGenerate(later, s.env.simpleTxs()[1:], 2)
				require.NoError(t, err)
				require.NotEqual(t, s.second.TxHash(), v.TxHash())

				settling = v
			}

			store := s.mk(74)
			tx := settling.Tx

			// a top-up that arrived after batch 2 was built, for the next batch to start from
			g := s.env.utxo(s.env.feeAddr, 6, 30_000, 65)
			store.utxos = append(store.utxos, g)
			store.addTx(g.txid, 65, nil, nil, nil)

			if foreign {
				pk, err := btcwallet.PkScriptFromAddress(s.env.receiverAddr(8), btccommon.NetworkRegtest)
				require.NoError(t, err)

				tx = wire.NewMsgTx(2)

				// F is the fee change of batch 1, the other fee input is a top-up
				change := s.env.feeOutpoint(s.first.Tx)

				for i, in := range s.second.Tx.TxIn {
					isF := in.PreviousOutPoint == change
					if s.second.Groups[i] == btcwallet.GroupFee &&
						(!strings.HasSuffix(name, "F only") || isF) &&
						(!strings.HasSuffix(name, "non-F input only (waits for the spender of F)") || !isF) {
						tx.AddTxIn(wire.NewTxIn(&in.PreviousOutPoint, nil, nil))
					}
				}

				tx.AddTxOut(wire.NewTxOut(60_000, pk))
			}

			s.env.settle(store, tx, 70)

			restarted, _ := s.env.ops(2, store, btcFeeRef(72, 12_000), s.prev) // never built batch 2, no pin
			restarted.SetSettledBatchLookup(s.batchOneSettled())

			logs := captureLogs(restarted)

			next, err := btcGenerate(restarted, s.env.simpleTxs()[1:], 3)

			if strings.Contains(name, "waits") {
				require.ErrorIs(t, err, errBitcoinPreviousBatchNotIndexed)
				require.Equal(t, 1, logs.count("unexpected fee input spend"))

				return
			}

			require.NoError(t, err)
			require.GreaterOrEqual(t, int64(next.Tx.LockTime), int64(70))

			if foreign {
				require.Equal(t, 1, logs.count("CRITICAL ALERT"))
			} else {
				require.Zero(t, logs.count("CRITICAL"))
				require.True(t, spendsOutpoint(next, s.env.feeOutpoint(tx)), "the fee change of the version")
			}
		})
	}
}

// AD-1306 (Codex): without the oracle's settlement of the batch before (the lookup is not wired, or has no row
// yet) a restarted batcher cannot tell F of the previous record, whichever fee input the visible spender
// spends: it waits and does not advance. With it, F is known, the spend of the other input is only an alert,
// and the batcher follows the spender of F once it is indexed.
func TestBitcoinGenerate_RestartWaitsForTheOraclesSettlement(t *testing.T) {
	t.Parallel()

	s := newSecondBatch(t)
	store := s.mk(74)

	g := s.env.utxo(s.env.feeAddr, 6, 30_000, 65)
	store.utxos = append(store.utxos, g)
	store.addTx(g.txid, 65, nil, nil, nil)

	// only the non-F input of batch 2 is spent first
	pk, err := btcwallet.PkScriptFromAddress(s.env.receiverAddr(8), btccommon.NetworkRegtest)
	require.NoError(t, err)

	change := s.env.feeOutpoint(s.first.Tx)
	other := wire.NewMsgTx(2)

	for i, in := range s.second.Tx.TxIn {
		if s.second.Groups[i] == btcwallet.GroupFee && in.PreviousOutPoint != change {
			other.AddTxIn(wire.NewTxIn(&in.PreviousOutPoint, nil, nil))
		}
	}

	other.AddTxOut(wire.NewTxOut(60_000, pk))
	s.env.settle(store, other, 70)

	restarted, _ := s.env.ops(2, store, btcFeeRef(72, 12_000), s.prev)
	logs := captureLogs(restarted)

	// not wired: waits, builds nothing
	_, err = btcGenerate(restarted, s.env.simpleTxs()[1:], 3)
	require.ErrorIs(t, err, errBitcoinPreviousBatchNotIndexed)

	// wired, but the oracle has no row yet: the same
	restarted.SetSettledBatchLookup(fakeSettled{})

	_, err = btcGenerate(restarted, s.env.simpleTxs()[1:], 3)
	require.ErrorIs(t, err, errBitcoinPreviousBatchNotIndexed)

	// the oracle stored batch 1: F is the fee change of batch 1, the spend of the other input settles nothing
	restarted.SetSettledBatchLookup(s.batchOneSettled())

	_, err = btcGenerate(restarted, s.env.simpleTxs()[1:], 3)
	require.ErrorIs(t, err, errBitcoinPreviousBatchNotIndexed)
	require.Equal(t, 1, logs.count("unexpected fee input spend"))

	// the spender of F arrives: followed
	spendF := wire.NewMsgTx(2)
	spendF.AddTxIn(wire.NewTxIn(&change, nil, nil))
	spendF.AddTxOut(wire.NewTxOut(60_000, pk))
	s.env.settle(store, spendF, 72)

	_, err = btcGenerate(restarted, s.env.simpleTxs()[1:], 3)
	require.NoError(t, err)
}

// AD-1306 (Codex): the pin of the batcher that built the record and the F the oracle derives from its stored
// settlement must be the same: otherwise a CRITICAL ALERT and a stop.
func TestBitcoinGenerate_PinThatTheOracleDoesNotShareStops(t *testing.T) {
	t.Parallel()

	s := newSecondBatch(t)
	store := s.mk(74)
	s.env.settle(store, s.second.Tx, 70)

	g := s.env.utxo(s.env.feeAddr, 6, 30_000, 65)
	store.utxos = append(store.utxos, g)
	store.addTx(g.txid, 65, nil, nil, nil)

	// the batcher that built batch 2 (it holds the pin), told that it is the last confirmed one
	builder, _ := s.env.ops(0, store, btcFeeRef(72, 12_000), s.prev)
	builder.pinned = s.builder.pinned
	require.NotNil(t, s.builder.pinned)

	// the oracle's settlement of batch 1 is another tx, with no fee change: it derives the oldest fee input of
	// the record as F, not the fee change the batcher pinned
	other := chainhash.HashH([]byte("another settlement of batch 1"))
	store.txs[other] = &indexer.Tx{TxID: other, Height: 59}

	builder.SetSettledBatchLookup(fakeSettled{1: oracleSettled(s.record1, other)})
	logs := captureLogs(builder)

	_, err := btcGenerate(builder, s.env.simpleTxs()[1:], 3)
	require.ErrorIs(t, err, errBitcoinOracleMismatch)
	require.Equal(t, 1, logs.count("CRITICAL ALERT"))

	// the oracle agrees with the pin: it builds
	builder.SetSettledBatchLookup(s.batchOneSettled())

	_, err = btcGenerate(builder, s.env.simpleTxs()[1:], 3)
	require.NoError(t, err)
}

// AD-1306 (Codex): the settling tx the oracle stored and the spender the indexer shows must be the same.
func TestBitcoinGenerate_SpenderThatTheOracleDidNotSettleStops(t *testing.T) {
	t.Parallel()

	s := newSecondBatch(t)
	store := s.mk(74)

	g := s.env.utxo(s.env.feeAddr, 6, 30_000, 65)
	store.utxos = append(store.utxos, g)
	store.addTx(g.txid, 65, nil, nil, nil)
	s.env.settle(store, s.second.Tx, 70)

	other := chainhash.HashH([]byte("another tx"))
	store.txs[other] = &indexer.Tx{TxID: other, Height: 70}

	rows := s.batchOneSettled()
	rows[2] = oracleSettled(s.record, other)

	restarted, _ := s.env.ops(2, store, btcFeeRef(72, 12_000), s.prev)
	restarted.SetSettledBatchLookup(rows)

	_, err := btcGenerate(restarted, s.env.simpleTxs()[1:], 3)
	require.ErrorIs(t, err, errBitcoinOracleMismatch)
}

func (s *secondBatch) firstConfirmed(t *testing.T) *eth.ConfirmedBatch {
	t.Helper()

	return &eth.ConfirmedBatch{ID: 1, RawTransaction: s.record1}
}

// AD-1306: when the creator of a fee input of the previous record is not in the indexer store yet, neither the
// spender nor the candidates for F can be told: the batcher without the pin waits, with the unresolved alert,
// and builds as soon as they can: nothing is guessed.
func TestBitcoinGenerate_RestartWaitsUntilTheFeeInputsAreIndexed(t *testing.T) {
	t.Parallel()

	s := newSecondBatch(t)

	// a version of batch 2 settles it (needs F)
	later, _ := s.env.ops(1, s.mk(68), btcFeeRef(66, 15_000), s.firstConfirmed(t))
	v, err := btcGenerate(later, s.env.simpleTxs()[1:], 2)
	require.NoError(t, err)

	store2 := s.mk(74)
	g := s.env.utxo(s.env.feeAddr, 6, 30_000, 65)
	store2.utxos = append(store2.utxos, g)
	store2.addTx(g.txid, 65, nil, nil, nil)
	s.env.settle(store2, v.Tx, 70)

	missing := map[chainhash.Hash]*indexer.Tx{}

	for i, in := range s.second.Tx.TxIn {
		if h := in.PreviousOutPoint.Hash; s.second.Groups[i] == btcwallet.GroupFee {
			missing[h] = store2.txs[h]
			delete(store2.txs, h)
		}
	}

	restarted, _ := s.env.ops(2, store2, btcFeeRef(72, 12_000), s.prev)
	restarted.SetSettledBatchLookup(s.batchOneSettled())

	logs := captureLogs(restarted)

	_, err = btcGenerate(restarted, s.env.simpleTxs()[1:], 3)
	require.ErrorIs(t, err, errBitcoinPreviousBatchNotIndexed)
	require.Zero(t, logs.count("does not settle it"))

	for h, tx := range missing {
		store2.txs[h] = tx
	}

	_, err = btcGenerate(restarted, s.env.simpleTxs()[1:], 3)
	require.NoError(t, err)
}

// AD-1306: a cached settlement is dropped when its tx is in another block at the same height (a reorg), so
// the fallback F is derived again from the new view.
func TestBitcoinGenerate_SettlementCacheDroppedOnSameHeightReorg(t *testing.T) {
	t.Parallel()

	s := newForeignSettlement(t)
	ops := s.opsFor(s.confirmed())

	next, err := btcGenerate(ops, s.env.simpleTxs()[1:], 2)
	require.NoError(t, err)
	require.True(t, spendsOutpoint(next, s.coin(3)))

	// the same tx in another block of height 61, where D had been spent already
	s.store.txs[s.tx.TxHash()].BlockHash[0] = 0x42

	for i := range s.store.utxos {
		if u := &s.store.utxos[i]; u.txid == s.coin(3).Hash && u.vout == s.coin(3).Index {
			u.spent = 55
		}
	}

	g := s.env.utxo(s.env.feeAddr, 7, 20_000, 25)
	s.store.utxos = append(s.store.utxos, g)
	s.store.addTx(g.txid, 25, nil, nil, nil)

	next, err = btcGenerate(ops, s.env.simpleTxs()[1:], 2)
	require.NoError(t, err)
	require.False(t, spendsOutpoint(next, s.coin(3)))
	require.True(t, spendsOutpoint(next, wire.OutPoint{Hash: g.txid, Index: g.vout}), "the oldest coin of the new view")
}

// AD-1306: a tx with the tag and the receivers of a version is expected only in the exact shape the library
// builds. One with an anchor that anyone can sweep, no anchor, two anchors or an extra output is still a
// settlement for the oracle (it pays exactly the receivers), but the fee keys were used outside the batcher:
// the alert fires, and F follows the fallback rule on both sides.
func TestBitcoinGenerate_OnlyTheExactFormOfAVersionIsExpected(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		outs  func(env *btcEnv) []*wire.TxOut
		alert bool
	}{
		"the exact form":      {func(*btcEnv) []*wire.TxOut { return []*wire.TxOut{anchor(txbuilder.AnchorValue)} }, false},
		"an oversized anchor": {func(*btcEnv) []*wire.TxOut { return []*wire.TxOut{anchor(50_000_000)} }, true},
		"no anchor":           {func(*btcEnv) []*wire.TxOut { return nil }, true},
		"two anchors": {func(*btcEnv) []*wire.TxOut {
			return []*wire.TxOut{anchor(txbuilder.AnchorValue), anchor(txbuilder.AnchorValue)}
		}, true},
		// an output that is none of the known ones is a payout: not the receivers of the record any more
		"an extra payout (partial overlap, a hard stop)": {func(env *btcEnv) []*wire.TxOut {
			pk, err := btcwallet.PkScriptFromAddress(env.receiverAddr(9), btccommon.NetworkRegtest)
			require.NoError(env.t, err)

			return []*wire.TxOut{anchor(txbuilder.AnchorValue), wire.NewTxOut(1_000, pk)}
		}, true},
		"two fee changes": {func(env *btcEnv) []*wire.TxOut {
			return []*wire.TxOut{anchor(txbuilder.AnchorValue), wire.NewTxOut(5_000, env.scripts.Fee.PkScript())}
		}, true},
		"two bridge outputs": {func(env *btcEnv) []*wire.TxOut {
			return []*wire.TxOut{
				anchor(txbuilder.AnchorValue),
				wire.NewTxOut(10_000, env.scripts.Bridge.PkScript()), wire.NewTxOut(10_000, env.scripts.Bridge.PkScript()),
			}
		}, true},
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

			tx := wire.NewMsgTx(2)
			tx.AddTxIn(wire.NewTxIn(&first.Tx.TxIn[len(first.Tx.TxIn)-1].PreviousOutPoint, nil, nil))
			tx.AddTxIn(wire.NewTxIn(&first.Tx.TxIn[0].PreviousOutPoint, nil, nil)) // a bridge coin

			for _, out := range first.Tx.TxOut { // the receivers of the record, as a version pays them
				if !bytes.Equal(out.PkScript, env.scripts.Bridge.PkScript()) &&
					!bytes.Equal(out.PkScript, env.scripts.Fee.PkScript()) &&
					!bytes.Equal(out.PkScript, txbuilder.AnchorScript()) && out.Value > 0 {
					tx.AddTxOut(wire.NewTxOut(out.Value, out.PkScript))
				}
			}

			tx.AddTxOut(wire.NewTxOut(50_000, env.scripts.Fee.PkScript()))

			for _, out := range tc.outs(env) {
				tx.AddTxOut(out)
			}

			tx.AddTxOut(wire.NewTxOut(0, txbuilder.BatchTagScript(1)))
			env.settle(store, tx, 61)

			ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), &eth.ConfirmedBatch{ID: 1, RawTransaction: record})
			logs := captureLogs(ops)

			_, err = btcGenerate(ops, env.simpleTxs()[1:], 2)
			if strings.Contains(name, "hard stop") {
				require.ErrorIs(t, err, errBitcoinUnexpectedSettlement)
				require.Equal(t, 1, logs.count("CRITICAL ALERT"))

				return
			}

			require.NoError(t, err)

			if tc.alert {
				require.Equal(t, 1, logs.count("CRITICAL ALERT"))
			} else {
				require.Zero(t, logs.count("CRITICAL"))
			}
		})
	}
}

// AD-1306 (Codex): the shape of the inputs is part of the expected form too. The builders pay a version from
// bridge coins and spend only fee coins in a cancel, so a tagged payout of fee inputs only, or a cancel that
// spends a bridge coin, is the fee keys used outside the batcher: the alert fires.
func TestBitcoinGenerate_ExpectedSettlementChecksTheInputs(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		cancel, bridgeInput, alert, thirdParty bool
		tagValue                               int64
		bridgeOut                              bool
	}{
		"a version of fee and bridge inputs":       {cancel: false, bridgeInput: true},
		"a tagged payout of fee inputs only":       {cancel: false, alert: true},
		"a cancel of fee inputs only":              {cancel: true},
		"a cancel that spends a bridge coin too":   {cancel: true, bridgeInput: true, alert: true},
		"a version with an input of a third party": {bridgeInput: true, alert: true, thirdParty: true},
		"a version with a tag that carries value":  {bridgeInput: true, alert: true, tagValue: 1},
		"a cancel with a tag that carries value":   {cancel: true, alert: true, tagValue: 1},
		"a cancel with a bridge output":            {cancel: true, alert: true, bridgeOut: true},
		"a version with a bridge change":           {bridgeInput: true, bridgeOut: true},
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

			tx := wire.NewMsgTx(2)
			tx.AddTxIn(wire.NewTxIn(&first.Tx.TxIn[len(first.Tx.TxIn)-1].PreviousOutPoint, nil, nil))

			if tc.bridgeInput {
				tx.AddTxIn(wire.NewTxIn(&first.Tx.TxIn[0].PreviousOutPoint, nil, nil))
			}

			if tc.thirdParty {
				outside := wire.OutPoint{Hash: chainhash.HashH([]byte("a coin of a third party")), Index: 1}
				tx.AddTxIn(wire.NewTxIn(&outside, nil, nil))
			}

			tag := txbuilder.BatchTagScript(1)

			if tc.cancel {
				tag = txbuilder.CancelTagScript(1)
			} else {
				for _, out := range first.Tx.TxOut {
					if !bytes.Equal(out.PkScript, env.scripts.Bridge.PkScript()) &&
						!bytes.Equal(out.PkScript, env.scripts.Fee.PkScript()) &&
						!bytes.Equal(out.PkScript, txbuilder.AnchorScript()) && out.Value > 0 {
						tx.AddTxOut(wire.NewTxOut(out.Value, out.PkScript))
					}
				}
			}

			tx.AddTxOut(wire.NewTxOut(50_000, env.scripts.Fee.PkScript()))

			if tc.bridgeOut {
				tx.AddTxOut(wire.NewTxOut(20_000, env.scripts.Bridge.PkScript()))
			}

			tx.AddTxOut(anchor(txbuilder.AnchorValue))
			tx.AddTxOut(wire.NewTxOut(tc.tagValue, tag))
			env.settle(store, tx, 61)

			ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), &eth.ConfirmedBatch{ID: 1, RawTransaction: record})
			logs := captureLogs(ops)

			_, err = btcGenerate(ops, env.simpleTxs()[1:], 2)
			require.NoError(t, err)

			if tc.alert {
				require.Equal(t, 1, logs.count("CRITICAL ALERT"))
			} else {
				require.Zero(t, logs.count("CRITICAL"))
			}
		})
	}
}

func anchor(value int64) *wire.TxOut { return wire.NewTxOut(value, txbuilder.AnchorScript()) }

// AD-1306 (security): the fee keys spend only a top-up in S, and later the real F in T. The batcher never builds
// on the change of S: it follows the spender of F, T. S is the alert "unexpected fee input spend".
//
// sThenT runs it: with a pin and no oracle row, with the oracle's row of batch 2 (the settling tx T), or with
// neither (it waits for T whatever happens).
func TestBitcoinGenerate_RestartDoesNotFollowAForgedSpenderBeforeTheRealOne(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ pin, row, indexT bool }{
		"S then T, with the oracle row": {false, true, true},
		"S then T, with only a pin":     {true, false, true},
		"S only, no row, no pin":        {false, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s := newSecondBatch(t)
			change := s.env.feeOutpoint(s.first.Tx)

			var topUp wire.OutPoint

			for i, in := range s.second.Tx.TxIn {
				if s.second.Groups[i] == btcwallet.GroupFee && in.PreviousOutPoint != change {
					topUp = in.PreviousOutPoint
				}
			}

			pk, err := btcwallet.PkScriptFromAddress(s.env.receiverAddr(8), btccommon.NetworkRegtest)
			require.NoError(t, err)

			spend := func(op wire.OutPoint, withChange bool) *wire.MsgTx {
				tx := wire.NewMsgTx(2)
				tx.AddTxIn(wire.NewTxIn(&op, nil, nil))
				tx.AddTxOut(wire.NewTxOut(60_000, pk))

				if withChange {
					tx.AddTxOut(wire.NewTxOut(9_000, s.env.scripts.Fee.PkScript()))
				}

				return tx
			}

			store := s.mk(74)
			g := s.env.utxo(s.env.feeAddr, 6, 30_000, 65)
			store.utxos = append(store.utxos, g)
			store.addTx(g.txid, 65, nil, nil, nil)

			sTx, tTx := spend(topUp, true), spend(change, false)
			s.env.settle(store, sTx, 70) // S: the change of S must never become F

			var ops *BitcoinChainOperations

			ops, _ = s.env.ops(2, store, btcFeeRef(72, 12_000), s.prev)

			if tc.pin {
				ops.pinned = s.builder.pinned // the batcher that built batch 2
				require.NotNil(t, ops.pinned)
			}

			if tc.row {
				rows := s.batchOneSettled()
				rows[2] = oracleSettled(s.record, tTx.TxHash())
				ops.SetSettledBatchLookup(rows)
			} else if !tc.pin {
				ops.SetSettledBatchLookup(s.batchOneSettled())
			}

			logs := captureLogs(ops)

			_, err = btcGenerate(ops, s.env.simpleTxs()[1:], 3)
			require.ErrorIs(t, err, errBitcoinPreviousBatchNotIndexed, "only S is there: waits")
			require.Equal(t, 1, logs.count("unexpected fee input spend"))

			if !tc.indexT {
				// and without F known it waits even when nothing else is there
				return
			}

			s.env.settle(store, tTx, 72) // T, the spend of F

			next, err := btcGenerate(ops, s.env.simpleTxs()[1:], 3)
			require.NoError(t, err)
			require.False(t, spendsOutpoint(next, s.env.feeOutpoint(sTx)), "never on the change of S")
			require.GreaterOrEqual(t, int64(next.Tx.LockTime), int64(70))
		})
	}
}

// AD-1306 (security): a cached settlement is looked up again every round. A later spender of the other fee input
// of the record (it was not indexed when the cache was filled) is the alert "unexpected fee input spend", and
// changes nothing: the settlement is the spender of F.
func TestBitcoinGenerate_CachedSettlementSeesALaterSecondSpender(t *testing.T) {
	t.Parallel()

	s := newForeignSettlement(t, true) // the settling tx spends the required fee input only

	ops := s.opsFor(s.confirmed())
	_, err := btcGenerate(ops, s.env.simpleTxs()[1:], 2)
	require.NoError(t, err)
	require.NotNil(t, ops.settled)

	pk, err := btcwallet.PkScriptFromAddress(s.env.receiverAddr(8), btccommon.NetworkRegtest)
	require.NoError(t, err)

	topUp := s.coin(2)
	u := wire.NewMsgTx(2)
	u.AddTxIn(wire.NewTxIn(&topUp, nil, nil))
	u.AddTxOut(wire.NewTxOut(40_000, pk))
	s.env.settle(s.store, u, 62)

	logs := captureLogs(ops)

	_, err = btcGenerate(ops, s.env.simpleTxs()[1:], 2)
	require.NoError(t, err)
	require.Equal(t, 1, logs.count("unexpected fee input spend"))
	require.NotNil(t, ops.settled)
}

// AD-1306: the versions and the cancels another validator's batcher builds (another H, another fee rate) have
// the exact shape: no alert, and the next batch spends their fee change. A consolidation version too.
func TestBitcoinGenerate_HonestVersionsAndCancelsAreExpected(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		consolidation bool
		cancel        bool
	}{
		"a version of a payout":           {false, false},
		"the cancel of a version":         {false, true},
		"a version of a consolidation":    {true, false},
		"the cancel of a consolidation v": {true, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			env := newBtcEnv(t, func(c *bitcointx.BitcoinChainConfig) { c.MaxInputsPerBatch = 5 })

			mk := func(tip int64) *fakeBtcStore {
				store := env.newStore(tip)
				store.utxos = nil

				for i := range 12 {
					store.utxos = append(store.utxos, env.utxo(env.bridgeAddr, i, 100_000, 10))
				}

				fee := env.utxo(env.feeAddr, 1000, 500_000, 10)
				store.utxos = append(store.utxos, fee)
				store.addTx(fee.txid, 10, nil, nil, nil)

				return store
			}

			txs := []eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType,
				btcRecv(env.receiverAddr(1), 250_000))}
			if tc.consolidation {
				txs = []eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType,
					btcRecv(env.receiverAddr(1), 750_000))}
			}

			ops0, _ := env.ops(0, mk(btcActiveTip), btcFeeRef(60, 12_000), nil)
			first := mustGenerate(t, ops0, txs, 1)
			require.Equal(t, tc.consolidation, first.BatchType == eth.BatchTypeConsolidation)

			ops1, _ := env.ops(1, mk(68), btcFeeRef(66, 15_000), nil)
			version := decodeRecord(t, mustGenerate(t, ops1, txs, 1))
			require.NotEqual(t, first.TxHash, version.TxHash().String())

			settling := version.Tx
			if tc.cancel {
				settling = version.Cancel
			}

			store := mk(74)
			env.settle(store, settling, 70)

			ops, _ := env.ops(2, store, btcFeeRef(72, 12_000), &eth.ConfirmedBatch{ID: 1, RawTransaction: first.TxRaw})
			logs := captureLogs(ops)

			next, err := btcGenerate(ops, txs, 2)
			require.NoError(t, err)
			require.Zero(t, logs.count("CRITICAL"))
			require.True(t, spendsOutpoint(next, env.feeOutpoint(settling)))
		})
	}
}

// drainedFeePool is batch 1 settled by a foreign tx that spends every fee coin there is (and creates no fee
// change), at height 61.
func drainedFeePool(t *testing.T) *foreignSettlement {
	t.Helper()

	s := newForeignSettlement(t)

	drain := wire.NewMsgTx(2)
	pk, err := btcwallet.PkScriptFromAddress(s.env.receiverAddr(9), btccommon.NetworkRegtest)
	require.NoError(t, err)

	// the coins the foreign settlement left unspent (3 and 4) are spent in the same tx
	for _, i := range []int{3, 4} {
		c := s.coin(i)
		drain.AddTxIn(wire.NewTxIn(&c, nil, nil))
	}

	drain.AddTxOut(wire.NewTxOut(9_000, pk))
	s.env.settle(s.store, drain, 61)

	return s
}

func (s *foreignSettlement) topUp(i int, value, height int64) wire.OutPoint {
	u := s.env.utxo(s.env.feeAddr, i, value, height)
	s.store.utxos = append(s.store.utxos, u)

	scripts, values := make([][]byte, u.vout+1), make([]int64, u.vout+1)
	scripts[u.vout], values[u.vout] = s.env.scripts.Fee.PkScript(), value
	s.store.addTx(u.txid, height, nil, scripts, values)

	return wire.OutPoint{Hash: u.txid, Index: u.vout}
}

// fakeSettled is the oracle's store of settled batches.
type fakeSettled map[uint64]*btcoracle.SettledBatch

func (f fakeSettled) GetSettledBatch(_ string, id uint64) (*btcoracle.SettledBatch, error) {
	return f[id], nil
}

// oracleSettled is the row the oracle stored for a batch: its record and the settling tx.
func oracleSettled(record []byte, settling chainhash.Hash) *btcoracle.SettledBatch {
	return &btcoracle.SettledBatch{
		Expected:  &btcoracle.BridgeExpectedBitcoinTx{Record: record},
		Processed: &btcoracle.ProcessedBitcoinTx{TxID: settling},
	}
}

// batchOneSettled is the oracle of a validator that settled batch 1 with the b of the record.
func (s *secondBatch) batchOneSettled() fakeSettled {
	return fakeSettled{1: oracleSettled(s.record1, s.first.TxHash())}
}

// AD-1306 (Codex): a foreign settlement that spent every fee coin leaves nothing as of its height. The first
// top-up after it is F, among two in one block the one first by (txid, vout), and the oracle's rule (the oldest
// fee input of the record) gives the same coin.
func TestBitcoinGenerate_DrainedFeePoolRecoversWithTheFirstTopUp(t *testing.T) {
	t.Parallel()

	s := drainedFeePool(t)

	// no top-up yet: nothing to build on, waiting for it (fee pool insufficient)
	_, err := btcGenerate(s.opsFor(s.confirmed()), s.env.simpleTxs()[1:], 2)
	require.ErrorIs(t, err, txbuilder.ErrFeePoolInsufficient)

	// two top-ups in the same block at 65, and a later one at 68
	a, b := s.topUp(6, 40_000, 65), s.topUp(7, 40_000, 65)
	s.topUp(8, 40_000, 68)
	s.store.tip = 74

	want := a
	if bitcointx.CompareOutPoints(b, a) < 0 {
		want = b
	}

	ops := s.opsFor(s.confirmed())

	next, err := btcGenerate(ops, s.env.simpleTxs()[1:], 2)
	require.NoError(t, err)
	require.True(t, spendsOutpoint(next, want), "F is the first top-up")

	// the oracle derives the same coin from the record and the stored settlement
	f, err := bitcointx.RequiredFeeInput(next, 2, s.store, &bitcointx.PreviousSettlement{
		Batch: s.first, Tx: s.store.txs[s.tx.TxHash()],
	})
	require.NoError(t, err)
	require.Equal(t, want, *f)

	// and so does a batcher that restarted: the same coin
	again, err := btcGenerate(s.opsFor(s.confirmed()), s.env.simpleTxs()[1:], 2)
	require.NoError(t, err)
	require.True(t, spendsOutpoint(again, want))
}

// AD-1306 (Codex): the first top-up after a drained pool can be above the rounded tip: the settlement at 61,
// the top-up at 67 and the tip at 68, which rounds down to 66. H is not below the block of F, so the
// UTXO set the batch is built from has F: no missing-F alert, no wait for the next rounding window.
func TestBitcoinGenerate_TopUpAboveTheRoundedTipIsInTheReferenceView(t *testing.T) {
	t.Parallel()

	s := drainedFeePool(t)
	topUp := s.topUp(6, 40_000, 67)
	s.store.tip = 68

	ops := s.opsFor(s.confirmed())
	logs := captureLogs(ops)

	rounded, err := ops.getRoundedHeight()
	require.NoError(t, err)
	require.Equal(t, uint64(66), rounded)

	next, err := btcGenerate(ops, s.env.simpleTxs()[1:], 2)
	require.NoError(t, err)
	require.Zero(t, logs.count("must spend is not in the fee UTXO set"), "no missing-F alert")
	require.True(t, spendsOutpoint(next, topUp))
	require.Equal(t, uint32(67), next.Tx.LockTime, "H is the block of F")
}

// AD-1306 (Codex): the first top-up stays F after it is spent. A is topped up, spent, and B topped up later: a
// restarted batcher does not pick B (batches of N+1 already built with A would not conflict with it): it is
// the missing-F alert and nothing is built.
func TestBitcoinGenerate_FirstTopUpStaysFAfterItIsSpent(t *testing.T) {
	t.Parallel()

	s := drainedFeePool(t)
	a := s.topUp(6, 40_000, 65)

	pk, err := btcwallet.PkScriptFromAddress(s.env.receiverAddr(8), btccommon.NetworkRegtest)
	require.NoError(t, err)

	spend := wire.NewMsgTx(2)
	spend.AddTxIn(wire.NewTxIn(&a, nil, nil))
	spend.AddTxOut(wire.NewTxOut(30_000, pk))
	s.env.settle(s.store, spend, 66)

	s.topUp(7, 40_000, 68)
	s.store.tip = 74

	ops := s.opsFor(s.confirmed())
	logs := captureLogs(ops)

	_, err = btcGenerate(ops, s.env.simpleTxs()[1:], 2)
	require.ErrorIs(t, err, errBitcoinRequiredFeeInputMissing)
	require.Equal(t, 1, logs.count("must spend is not in the fee UTXO set"))
}
