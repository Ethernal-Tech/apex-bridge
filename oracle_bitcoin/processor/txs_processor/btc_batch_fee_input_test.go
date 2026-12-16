package processor

import (
	"testing"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// AD-1306: after the settlement of batch N-1 by a tx the batcher did not build (an untagged exact payout,
// a foreign spend), or by a tagged tx without exactly one fee output, the next batch spends the oldest
// non-coinbase fee UTXO as of the settlement, and the oracle derives the same F from the fee inputs of
// the record (the batcher side is tested with the same function on the same fixture).
func TestRequiredFeeInputAfterUnexpectedSettlement(t *testing.T) {
	t.Parallel()

	topUp := wire.OutPoint{Hash: chainhash.Hash{0xfa}, Index: 0}

	spec := testutil.DefaultBatchSpec(t, 4)
	spec.ExtraFeeInputs = []wire.OutPoint{topUp}
	b := testutil.NewBatchWithCancel(t, spec)
	feeScript := b.Fee.PkScript()

	creator := func(op wire.OutPoint, height int64, feeOuts int, tag []byte) *indexer.Tx {
		tx := &indexer.Tx{TxID: op.Hash, Height: height}

		// feeOuts outputs to the fee script, one of them the output op that the batch spends
		tx.Outputs = make([]indexer.TxOutput, int(op.Index)+feeOuts)
		tx.Outputs[op.Index] = indexer.TxOutput{PkScript: feeScript}

		for i := range feeOuts - 1 {
			tx.Outputs[int(op.Index)+1+i] = indexer.TxOutput{PkScript: feeScript}
		}

		if tag != nil {
			tx.Outputs = append(tx.Outputs, indexer.TxOutput{PkScript: tag})
		}

		return tx
	}

	run := func(lookup fakeLookup, fallback bool) *wire.OutPoint {
		f, err := bitcointx.RequiredFeeInput(b, 4, lookup, fallback)
		require.NoError(t, err)

		return f
	}

	t.Run("untagged settlement: the oldest fee input, only with the fallback", func(t *testing.T) {
		t.Parallel()

		// spec.FeeInput is created at 70 (the untagged fee change), the top-up at 20
		lookup := fakeLookup{
			spec.FeeInput.Hash: creator(spec.FeeInput, 70, 1, nil),
			topUp.Hash:         creator(topUp, 20, 1, nil),
		}

		require.Nil(t, run(lookup, false))
		require.Equal(t, topUp, *run(lookup, true))
	})

	t.Run("tagged settlement with one fee output: that output, whatever its age", func(t *testing.T) {
		t.Parallel()

		lookup := fakeLookup{
			spec.FeeInput.Hash: creator(spec.FeeInput, 70, 1, txbuilder.BatchTagScript(3)),
			topUp.Hash:         creator(topUp, 20, 1, nil),
		}

		require.Equal(t, spec.FeeInput, *run(lookup, false))
		require.Equal(t, spec.FeeInput, *run(lookup, true))
	})

	t.Run("tagged settlement with two fee outputs: the oldest fee input", func(t *testing.T) {
		t.Parallel()

		lookup := fakeLookup{
			spec.FeeInput.Hash: creator(spec.FeeInput, 70, 2, txbuilder.CancelTagScript(3)),
			topUp.Hash:         creator(topUp, 20, 1, nil),
		}

		require.Nil(t, run(lookup, false))
		require.Equal(t, topUp, *run(lookup, true))
	})

	t.Run("a coinbase coin is never F", func(t *testing.T) {
		t.Parallel()

		coinbase := creator(topUp, 5, 1, nil)
		coinbase.Coinbase = true

		lookup := fakeLookup{spec.FeeInput.Hash: creator(spec.FeeInput, 70, 1, nil), topUp.Hash: coinbase}

		require.Equal(t, spec.FeeInput, *run(lookup, true))
	})

	t.Run("two txs tagged with N-1: ambiguous, F cannot be told", func(t *testing.T) {
		t.Parallel()

		lookup := fakeLookup{
			spec.FeeInput.Hash: creator(spec.FeeInput, 70, 1, txbuilder.BatchTagScript(3)),
			topUp.Hash:         creator(topUp, 20, 1, txbuilder.CancelTagScript(3)),
		}

		require.Nil(t, run(lookup, true))
	})
}

// AD-1306: the batch after an unexpected settlement of its predecessor has no tagged fee change among the
// creators of its fee inputs, and F is the oldest of them: a foreign spend of F fails the batch (not
// deferred), a foreign spend of the newer top-up is no settlement.
func TestReceiverRequiredFeeInputFallsBackToTheOldest(t *testing.T) {
	t.Parallel()

	topUp := wire.OutPoint{Hash: chainhash.Hash{0xfa}, Index: 0}
	spec := testutil.DefaultBatchSpec(t, 4)
	spec.ExtraFeeInputs = []wire.OutPoint{topUp}

	setup := func(f *receiverFixture) {
		f.lookup[spec.FeeInput.Hash] = &indexer.Tx{TxID: spec.FeeInput.Hash, Height: 50}
		f.lookup[topUp.Hash] = &indexer.Tx{TxID: topUp.Hash, Height: 10}
	}

	t.Run("a foreign spend of the oldest fee input fails the batch", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		f.expectRecord(b)
		setup(f)

		foreign := spendOf(b, settleHeight, []wire.OutPoint{topUp}, testutil.Receiver(t, 40, 150_000))
		require.Len(t, f.feed(foreign), 1)
		require.Len(t, f.tick().BatchExecutionFailedClaims, 1)
		require.Empty(t, f.expectedLeft())
	})

	t.Run("a foreign spend of the newer fee input is not a settlement", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		f.expectRecord(b)
		setup(f)

		foreign := spendOf(b, settleHeight, []wire.OutPoint{spec.FeeInput}, testutil.Receiver(t, 40, 150_000))
		f.feed(foreign)
		requireNoBatchClaims(t, f.tick())
		require.Len(t, f.expectedLeft(), 1)
	})
}
