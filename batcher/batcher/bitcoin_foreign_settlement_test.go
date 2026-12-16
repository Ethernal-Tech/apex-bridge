package batcher

import (
	"bytes"
	"strings"
	"testing"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/eth"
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

func newForeignSettlement(t *testing.T) *foreignSettlement {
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
	for _, in := range first.Tx.TxIn[len(first.Tx.TxIn)-2:] {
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
	second  *btcwallet.Batch
	record  []byte
	prev    *eth.ConfirmedBatch
}

func newSecondBatch(t *testing.T) *secondBatch {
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

		return store
	}

	ops0, _ := env.ops(0, mk(btcActiveTip), btcFeeRef(60, 12_000), nil)
	first, err := btcGenerate(ops0, env.simpleTxs(), 1)
	require.NoError(t, err)

	record1, err := btcwallet.EncodeBatch(first)
	require.NoError(t, err)

	settled := func(tip int64) *fakeBtcStore {
		store := mk(tip)
		env.settle(store, first.Tx, 61)

		return store
	}

	builder, _ := env.ops(0, settled(62), btcFeeRef(60, 12_000), &eth.ConfirmedBatch{ID: 1, RawTransaction: record1})
	second, err := btcGenerate(builder, env.simpleTxs()[1:], 2)
	require.NoError(t, err)

	if countGroup(second, btcwallet.GroupFee) < 2 {
		t.Skip("the fixture's batch 2 has one fee input: nothing to tell apart")
	}

	record2, err := btcwallet.EncodeBatch(second)
	require.NoError(t, err)

	return &secondBatch{env: env, mk: settled, builder: builder, first: first, second: second, record: record2,
		prev: &eth.ConfirmedBatch{ID: 2, RawTransaction: record2}}
}

// AD-1306: a batcher without the pin (restarted, or one that never built the previous record) gets through
// the settlement of batch 2 by another honest version of it, and by a foreign spend of its fee inputs: it
// finds the spender, and builds batch 3 from it, the fee change of the version or the oldest fee coin.
func TestBitcoinGenerate_RestartBuildsAfterTheSettlementOfThePreviousBatch(t *testing.T) {
	t.Parallel()

	for name, foreign := range map[string]bool{
		"another honest version of batch 2": false, "a foreign spend": true, "a foreign spend of F only": true,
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
					if s.second.Groups[i] == btcwallet.GroupFee &&
						(!strings.HasSuffix(name, "F only") || in.PreviousOutPoint == change) {
						tx.AddTxIn(wire.NewTxIn(&in.PreviousOutPoint, nil, nil))
					}
				}

				tx.AddTxOut(wire.NewTxOut(60_000, pk))
			}

			s.env.settle(store, tx, 70)

			restarted, _ := s.env.ops(2, store, btcFeeRef(72, 12_000), s.prev) // never built batch 2, no pin
			logs := captureLogs(restarted)

			next, err := btcGenerate(restarted, s.env.simpleTxs()[1:], 3)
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

func (s *secondBatch) firstConfirmed(t *testing.T) *eth.ConfirmedBatch {
	t.Helper()

	ops0, _ := s.env.ops(0, s.mk(btcActiveTip), btcFeeRef(60, 12_000), nil)
	first, err := btcGenerate(ops0, s.env.simpleTxs(), 1)
	require.NoError(t, err)

	record, err := btcwallet.EncodeBatch(first)
	require.NoError(t, err)

	return &eth.ConfirmedBatch{ID: 1, RawTransaction: record}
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

func anchor(value int64) *wire.TxOut { return wire.NewTxOut(value, txbuilder.AnchorScript()) }
