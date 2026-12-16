package batcher

import (
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/eth"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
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

// AD-1306: after a restart (no pin) the F of a multi-input record of batch N > 1 cannot be told from the
// batcher's own view, so the batcher waits for a spend of its fee inputs other than b and cancel_b, with the
// unresolved alert, instead of guessing; the batcher that built the record has it.
func TestBitcoinGenerate_RestartWaitsWhenFOfThePreviousRecordIsUnknown(t *testing.T) {
	t.Parallel()

	s := newForeignSettlement(t)

	// batch 2 is built, and settled by a foreign spend of its fee inputs
	builder := s.opsFor(s.confirmed())
	second, err := btcGenerate(builder, s.env.simpleTxs()[1:], 2)
	require.NoError(t, err)

	if countGroup(second, btcwallet.GroupFee) < 2 {
		t.Skip("the fixture's batch 2 has one fee input: nothing to tell apart")
	}

	record2, err := btcwallet.EncodeBatch(second)
	require.NoError(t, err)

	pk, err := btcwallet.PkScriptFromAddress(s.env.receiverAddr(8), btccommon.NetworkRegtest)
	require.NoError(t, err)

	tx := wire.NewMsgTx(2)

	for i, in := range second.Tx.TxIn {
		if second.Groups[i] == btcwallet.GroupFee {
			tx.AddTxIn(wire.NewTxIn(&in.PreviousOutPoint, nil, nil))
		}
	}

	tx.AddTxOut(wire.NewTxOut(60_000, pk))
	s.env.settle(s.store, tx, 70)

	prev := &eth.ConfirmedBatch{ID: 2, RawTransaction: record2}

	s.store.tip = 74 // the settlement at 70 is in the confirmed view

	restarted, _ := s.env.ops(0, s.store, btcFeeRef(72, 12_000), prev)
	logs := captureLogs(restarted)

	_, err = btcGenerate(restarted, s.env.simpleTxs()[2:], 3)
	require.ErrorIs(t, err, errBitcoinPreviousBatchNotIndexed)
	require.Contains(t, err.Error(), "required fee input cannot be told")
	require.Zero(t, logs.count("does not settle it"))

	// the batcher that built batch 2 pinned its F: it classifies the spend as the oracle does
	builder.mu.Lock()
	builder.alerted = map[string]uint64{}
	builder.mu.Unlock()

	_, err = btcGenerate(builder, s.env.simpleTxs()[2:], 3)
	require.NotErrorIs(t, err, errBitcoinPreviousBatchNotIndexed)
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
