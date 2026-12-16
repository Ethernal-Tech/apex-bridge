package processor

import (
	"testing"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// AD-1306: F of batch N comes from the settlement of N-1 and never from a tag alone. After a settlement the
// batcher did not build (an untagged exact payout, a foreign spend), or one with no single fee change, the
// oracle derives the oldest non-coinbase fee input of the record, as the batcher does with the oldest fee
// UTXO as of the settlement; a coin sent by an attacker in a tx tagged N-1 changes nothing.
func TestRequiredFeeInputFromThePreviousSettlement(t *testing.T) {
	t.Parallel()

	old := wire.OutPoint{Hash: chainhash.Hash{0xfa}, Index: 0}
	forged := wire.OutPoint{Hash: chainhash.Hash{0xfb}, Index: 0}

	prevSpec := testutil.DefaultBatchSpec(t, 3)
	prev := testutil.NewBatchWithCancel(t, prevSpec)
	feeScript := prev.Fee.PkScript()

	// the txs that settle batch 3, as the chain could have them
	genuine := testutil.IndexerTx(prev.Tx, prev, 70) // b itself: tagged, one fee change
	genuineChange, ok := bitcointx.NextFeeChange(bitcointx.PreviousSettlement{Batch: prev, Tx: genuine}, 3)
	require.True(t, ok)

	foreignTx := func(feeOuts int, tag []byte) *indexer.Tx {
		tx := &indexer.Tx{TxID: chainhash.Hash{0xaa, byte(feeOuts)}, Height: 70,
			Inputs:  []indexer.TxInput{{TxID: prevSpec.FeeInput.Hash, Vout: prevSpec.FeeInput.Index}},
			Outputs: []indexer.TxOutput{{Value: 1, PkScript: testutil.Receiver(t, 40, 1).PkScript}}}
		for range feeOuts {
			tx.Outputs = append(tx.Outputs, indexer.TxOutput{Value: 5_000, PkScript: feeScript})
		}

		if tag != nil {
			tx.Outputs = append(tx.Outputs, indexer.TxOutput{PkScript: tag})
		}

		return tx
	}

	// creator of a fee coin that carries a tag of N-1 with one fee output: the forged "settlement"
	creator := func(op wire.OutPoint, height int64, tag []byte) *indexer.Tx {
		tx := &indexer.Tx{TxID: op.Hash, Height: height}
		tx.Outputs = make([]indexer.TxOutput, int(op.Index)+1)
		tx.Outputs[op.Index] = indexer.TxOutput{PkScript: feeScript}

		if tag != nil {
			tx.Outputs = append(tx.Outputs, indexer.TxOutput{PkScript: tag})
		}

		return tx
	}

	record := func(required wire.OutPoint, others ...wire.OutPoint) *wallet.Batch {
		spec := testutil.DefaultBatchSpec(t, 4)
		spec.FeeInput = required
		spec.ExtraFeeInputs = others

		return testutil.NewBatchWithCancel(t, spec)
	}

	run := func(b *wallet.Batch, lookup fakeLookup, settling *indexer.Tx) *wire.OutPoint {
		var prevSettlement *bitcointx.PreviousSettlement
		if settling != nil {
			prevSettlement = &bitcointx.PreviousSettlement{Batch: prev, Tx: settling}
		}

		f, err := bitcointx.RequiredFeeInput(b, 4, lookup, prevSettlement)
		require.NoError(t, err)

		return f
	}

	t.Run("genuine settlement: its fee change, whatever its age", func(t *testing.T) {
		t.Parallel()

		b := record(genuineChange, old)
		lookup := fakeLookup{genuineChange.Hash: genuine, old.Hash: creator(old, 20, nil)}

		require.Equal(t, genuineChange, *run(b, lookup, genuine))
	})

	t.Run("foreign or untagged settlement: the oldest fee input, even when it has a fee change", func(t *testing.T) {
		t.Parallel()

		for name, settling := range map[string]*indexer.Tx{
			"foreign, one fee output":           foreignTx(1, nil),
			"foreign, no fee output":            foreignTx(0, nil),
			"foreign, two fee outputs":          foreignTx(2, nil),
			"tagged foreign, one fee output":    foreignTx(1, txbuilder.CancelTagScript(3)),
			"tagged foreign, no fee output":     foreignTx(0, txbuilder.BatchTagScript(3)),
			"tagged foreign, two fee outputs":   foreignTx(2, txbuilder.BatchTagScript(3)),
			"payout of the receivers, untagged": untaggedPayout(prev, 70),
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				newest := wire.OutPoint{Hash: settling.TxID, Index: 1}
				b := record(newest, old)
				lookup := fakeLookup{settling.TxID: settling, old.Hash: creator(old, 20, nil)}

				require.Equal(t, old, *run(b, lookup, settling))
			})
		}
	})

	t.Run("a forged tag of N-1 on a top-up does not decide F", func(t *testing.T) {
		t.Parallel()

		// the settlement is foreign: F is the oldest coin, not the coin of the tx that copied the tag
		b := record(old, forged)
		lookup := fakeLookup{
			old.Hash:    creator(old, 20, nil),
			forged.Hash: creator(forged, 90, txbuilder.BatchTagScript(3)),
		}

		require.Equal(t, old, *run(b, lookup, foreignTx(0, nil)))

		// the settlement is genuine: F is its fee change, not the forged one
		b = record(genuineChange, forged)
		lookup = fakeLookup{genuineChange.Hash: genuine, forged.Hash: creator(forged, 5, txbuilder.BatchTagScript(3))}

		require.Equal(t, genuineChange, *run(b, lookup, genuine))

		// without the settlement the tags alone tell nothing
		require.Nil(t, run(record(forged, old), lookup, nil))
	})

	t.Run("a coinbase coin is never F", func(t *testing.T) {
		t.Parallel()

		coinbase := creator(old, 5, nil)
		coinbase.Coinbase = true

		b := record(forged, old)
		lookup := fakeLookup{forged.Hash: creator(forged, 70, nil), old.Hash: coinbase}

		require.Equal(t, forged, *run(b, lookup, foreignTx(0, nil)))
	})

	t.Run("the fee change of the settlement is not an input of the record: F cannot be told", func(t *testing.T) {
		t.Parallel()

		b := record(old, forged)
		lookup := fakeLookup{old.Hash: creator(old, 20, nil), forged.Hash: creator(forged, 30, nil)}

		require.Nil(t, run(b, lookup, genuine))
	})
}

// untaggedPayout is a tx of the receivers of the record that spends its fee input and has one fee output.
func untaggedPayout(batch *wallet.Batch, height int64) *indexer.Tx {
	tx := testutil.IndexerTx(batch.Tx, batch, height)
	tx.TxID = chainhash.Hash{0xcc}
	outs := make([]indexer.TxOutput, 0, len(tx.Outputs))

	for _, out := range tx.Outputs {
		if _, ok := txbuilder.ParseBatchTag(out.PkScript); !ok {
			outs = append(outs, out)
		}
	}

	tx.Outputs = outs

	return tx
}

// AD-1306 through the receiver: the oracle settles batch 3 with a foreign spend (BEFC), and then derives F of
// batch 4 from the settlement it stored (the same after a restart), not from the tags of the fee inputs of
// its record.
func TestReceiverRequiredFeeInputAfterAForeignSettlement(t *testing.T) {
	t.Parallel()

	old := wire.OutPoint{Hash: chainhash.Hash{0xfa}, Index: 0}
	forged := wire.OutPoint{Hash: chainhash.Hash{0xfb}, Index: 0}

	setup := func(t *testing.T) (*receiverFixture, *wallet.Batch) {
		t.Helper()

		f := newReceiverFixture(t)
		spec3 := testutil.DefaultBatchSpec(t, 3)
		b3 := testutil.NewBatchWithCancel(t, spec3)
		f.expectRecord(b3)

		// batch 3 is settled by a foreign spend of its fee input that pays someone else
		foreign := spendOf(b3, settleHeight, []wire.OutPoint{spec3.FeeInput}, testutil.Receiver(t, 40, 150_000))
		require.Len(t, f.feed(foreign), 1)
		require.Len(t, f.tick().BatchExecutionFailedClaims, 1)
		require.Empty(t, f.expectedLeft())

		f.lookup[foreign.TxID] = foreign

		// batch 4 spends the oldest coin and a top-up whose creator copied the SKYB tag of batch 3
		spec4 := testutil.DefaultBatchSpec(t, 4)
		spec4.FeeInput = old
		spec4.ExtraFeeInputs = []wire.OutPoint{forged}
		b4 := testutil.NewBatchWithCancel(t, spec4)

		f.lookup[old.Hash] = &indexer.Tx{TxID: old.Hash, Height: 10}
		f.lookup[forged.Hash] = &indexer.Tx{TxID: forged.Hash, Height: 200,
			Outputs: []indexer.TxOutput{{PkScript: b3.Fee.PkScript()}, {PkScript: txbuilder.BatchTagScript(3)}}}
		f.expectRecord(b4)

		return f, b4
	}

	t.Run("a spend of the oldest coin fails the batch", func(t *testing.T) {
		t.Parallel()

		f, b4 := setup(t)

		foreign := spendOf(b4, settleHeight+10, []wire.OutPoint{old}, testutil.Receiver(t, 41, 150_000))
		require.Len(t, f.feed(foreign), 1)
		require.Len(t, f.tick().BatchExecutionFailedClaims, 1)
	})

	t.Run("a spend of the coin with the copied tag is not a settlement of the batch", func(t *testing.T) {
		t.Parallel()

		f, b4 := setup(t)

		foreign := spendOf(b4, settleHeight+10, []wire.OutPoint{forged}, testutil.Receiver(t, 41, 150_000))
		f.feed(foreign)
		requireNoBatchClaims(t, f.tick())
		require.Len(t, f.expectedLeft(), 1)
	})
}

// previousSettlement is batch 3 settled by its own b: the settlement the oracle derives F of batch 4 from.
type previousSettlement struct {
	batch  *wallet.Batch
	change wire.OutPoint
}

func newPreviousSettlement(t *testing.T) previousSettlement {
	t.Helper()

	b := testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, 3))
	change, ok := bitcointx.NextFeeChange(bitcointx.PreviousSettlement{Batch: b, Tx: testutil.IndexerTx(b.Tx, b, settleHeight-10)}, 3)
	require.True(t, ok)

	return previousSettlement{batch: b, change: change}
}

// settle has the oracle claim batch 3 with its b, and the indexer store keep that tx.
func (p previousSettlement) settle(f *receiverFixture) {
	f.t.Helper()

	f.expectRecord(p.batch)

	tx := testutil.IndexerTx(p.batch.Tx, p.batch, settleHeight-10)
	require.Len(f.t, f.feed(tx), 1)
	require.Len(f.t, f.tick().BatchExecutedClaims, 1)

	f.lookup[tx.TxID] = tx
}
