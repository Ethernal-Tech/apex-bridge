package processor

import (
	"errors"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	"github.com/Ethernal-Tech/apex-bridge/telemetry"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/stretchr/testify/require"
)

type fakeSettledVerifier struct {
	settled bool
	err     error
	calls   []verifyCall
}

type verifyCall struct {
	batchID  uint64
	isCancel bool
	txID     core.Hash
}

func (v *fakeSettledVerifier) VerifySettledTx(_ string, batchID uint64, isCancel bool, txID core.Hash) (bool, error) {
	v.calls = append(v.calls, verifyCall{batchID, isCancel, txID})

	return v.settled, v.err
}

// AD-1309: the txid of a tagged spend for an older settled batch is verified through the claim votes.
func TestReceiverOlderBatchTxVerification(t *testing.T) {
	t.Parallel()

	setup := func(v *fakeSettledVerifier, status uint8, cancel bool) (*receiverFixture, *indexer.Tx) {
		f := newReceiverFixture(t)
		f.receiver.WithSettledTxVerifier(v)
		f.resolver.lookups[3] = olderBatch(status)

		if cancel { // a cancel tag of an executed batch contradicts the bridge
			return f, f.bridgeSpend(46, 90, indexer.TxOutput{PkScript: txbuilder.CancelTagScript(3)}, f.bridgeOut(900_000))
		}

		return f, f.taggedSpend(46, 90, 3)
	}

	t.Run("a tx with a quorum of votes is accepted as already settled", func(t *testing.T) {
		t.Parallel()

		v := &fakeSettledVerifier{settled: true}
		f, tx := setup(v, core.BatchStatusExecuted, false)

		require.Len(t, f.feed(tx), 1)
		require.NotNil(t, f.processed(tx))
		require.Empty(t, f.unprocessed())
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertHistoricalBatch])
		require.Zero(t, f.alerts[telemetry.BitcoinAlertUnknownBridgeSpend])
		require.Equal(t, []verifyCall{{3, false, core.Hash(tx.TxID)}}, v.calls)
	})

	t.Run("a tx without a quorum is an unknown spend of bridge funds", func(t *testing.T) {
		t.Parallel()

		f, tx := setup(&fakeSettledVerifier{settled: false}, core.BatchStatusExecuted, false)

		require.Len(t, f.feed(tx), 1)
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertUnknownBridgeSpend])
		require.Zero(t, f.alerts[telemetry.BitcoinAlertHistoricalBatch])
		require.Contains(t, f.logs.String(), "CRITICAL ALERT")
		require.Empty(t, f.unprocessed())
	})

	t.Run("a contract error defers the tx and accepts nothing", func(t *testing.T) {
		t.Parallel()

		f, tx := setup(&fakeSettledVerifier{err: errors.New("rpc down")}, core.BatchStatusExecuted, false)

		require.Empty(t, f.feed(tx)) // not handled: offered again
		require.Nil(t, f.processed(tx))
		require.Zero(t, f.alerts[telemetry.BitcoinAlertHistoricalBatch])
		require.Zero(t, f.alerts[telemetry.BitcoinAlertUnknownBridgeSpend])
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertOlderBatchVerifyFailed])
		require.Empty(t, f.unprocessed())
	})

	t.Run("a contradicting settlement is not sent to the verifier", func(t *testing.T) {
		t.Parallel()

		v := &fakeSettledVerifier{settled: true}
		f, tx := setup(v, core.BatchStatusExecuted, true)

		require.Len(t, f.feed(tx), 1)
		require.Empty(t, v.calls)
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertDoubleSettlement])
	})
}

// AD-1309: the claim of a failed batch carries the txid of the batch tx b, which the oracle knows only
// from the record it stored for the batch; the cancel must be a cancel of that record.
func TestReceiverOlderCancelVerification(t *testing.T) {
	t.Parallel()

	const batchID = 2

	// settledBatch stores the record of batch 2 as settled (moved to the processed expected txs)
	settledBatch := func(t *testing.T, v *fakeSettledVerifier) (*receiverFixture, *core.BridgeExpectedBitcoinTx, *indexer.Tx) {
		t.Helper()

		f := newReceiverFixture(t)
		f.receiver.WithSettledTxVerifier(v)
		f.resolver.lookups[batchID] = olderBatch(core.BatchStatusFailed)

		b := testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, batchID))
		expected := f.expectRecord(b)

		require.NoError(t, f.db.UpdateTxs(
			&core.BitcoinUpdateTxsData{ExpectedProcessed: []*core.BridgeExpectedBitcoinTx{expected}},
			f.cfg.ChainIDConverter))

		return f, expected, testutil.IndexerTx(b.Cancel, b, 90)
	}

	t.Run("cancel_b with a quorum of votes on the txid of b is accepted as settled", func(t *testing.T) {
		t.Parallel()

		v := &fakeSettledVerifier{settled: true}
		f, expected, cancel := settledBatch(t, v)

		require.Len(t, f.feed(cancel), 1)
		require.Equal(t, []verifyCall{{batchID, true, expected.Hash}}, v.calls) // b, not the cancel
		require.NotEqual(t, core.Hash(cancel.TxID), expected.Hash)
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertHistoricalBatch])
		require.Zero(t, f.alerts[telemetry.BitcoinAlertUnknownBridgeSpend])
	})

	t.Run("cancel_b without a quorum is an unknown spend", func(t *testing.T) {
		t.Parallel()

		f, _, cancel := settledBatch(t, &fakeSettledVerifier{settled: false})

		require.Len(t, f.feed(cancel), 1)
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertUnknownBridgeSpend])
	})

	t.Run("a contract error defers the cancel", func(t *testing.T) {
		t.Parallel()

		f, _, cancel := settledBatch(t, &fakeSettledVerifier{err: errors.New("rpc")})

		require.Empty(t, f.feed(cancel))
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertOlderBatchVerifyFailed])
	})

	t.Run("a SKYC tagged spend that is no cancel of the stored batch is an unknown spend", func(t *testing.T) {
		t.Parallel()

		v := &fakeSettledVerifier{settled: true}
		f, _, _ := settledBatch(t, v)
		tx := f.bridgeSpend(47, 90, indexer.TxOutput{PkScript: txbuilder.CancelTagScript(batchID)}, f.bridgeOut(900_000))

		require.Len(t, f.feed(tx), 1)
		require.Empty(t, v.calls)
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertUnknownBridgeSpend])
	})

	t.Run("without a stored record the cancel is unverifiable, not an unknown spend", func(t *testing.T) {
		t.Parallel()

		v := &fakeSettledVerifier{settled: true}
		f := newReceiverFixture(t)
		f.receiver.WithSettledTxVerifier(v)
		f.resolver.lookups[batchID] = olderBatch(core.BatchStatusFailed)
		tx := f.bridgeSpend(48, 90, indexer.TxOutput{PkScript: txbuilder.CancelTagScript(batchID)}, f.bridgeOut(900_000))

		require.Len(t, f.feed(tx), 1)
		require.Empty(t, v.calls)
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertOlderCancelUnverifiable])
		require.Zero(t, f.alerts[telemetry.BitcoinAlertUnknownBridgeSpend])
	})
}
