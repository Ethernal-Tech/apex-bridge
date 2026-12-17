package processor

import (
	"errors"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	"github.com/Ethernal-Tech/apex-bridge/telemetry"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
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
	settledBatchSpec := func(
		t *testing.T, v *fakeSettledVerifier, spec testutil.BatchSpec,
	) (*receiverFixture, *wallet.Batch, *core.BridgeExpectedBitcoinTx) {
		t.Helper()

		f := newReceiverFixture(t)
		f.receiver.WithSettledTxVerifier(v)
		f.resolver.lookups[batchID] = olderBatch(core.BatchStatusFailed)

		b := testutil.NewBatchWithCancel(t, spec)
		expected := f.expectRecord(b)

		require.NoError(t, f.db.UpdateTxs(
			&core.BitcoinUpdateTxsData{ExpectedProcessed: []*core.BridgeExpectedBitcoinTx{expected}},
			f.cfg.ChainIDConverter))

		return f, b, expected
	}

	settledBatch := func(t *testing.T, v *fakeSettledVerifier) (*receiverFixture, *core.BridgeExpectedBitcoinTx, *indexer.Tx) {
		t.Helper()

		f, b, expected := settledBatchSpec(t, v, testutil.DefaultBatchSpec(t, batchID))

		return f, expected, testutil.IndexerTx(b.Cancel, b, 90)
	}

	// topUpBatch has two fee inputs, so its required fee input is unknown to the oracle
	topUpBatch := func(t *testing.T, v *fakeSettledVerifier) (*receiverFixture, *wallet.Batch, testutil.BatchSpec) {
		t.Helper()

		spec := testutil.DefaultBatchSpec(t, batchID)
		spec.ExtraFeeInputs = []wire.OutPoint{{Hash: chainhash.Hash{0xe1}, Index: 1}}
		f, b, _ := settledBatchSpec(t, v, spec)

		return f, b, spec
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
		tx := f.bridgeSpend(48, 90, indexer.TxOutput{PkScript: txbuilder.CancelTagScript(batchID)},
			indexer.TxOutput{Value: txbuilder.AnchorValue, PkScript: txbuilder.AnchorScript()},
			indexer.TxOutput{Value: 150_000, PkScript: f.addrs.FeeScript})

		require.Len(t, f.feed(tx), 1)
		require.Empty(t, v.calls)
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertOlderCancelUnverifiable])
		require.Zero(t, f.alerts[telemetry.BitcoinAlertUnknownBridgeSpend])
	})

	skyc := wire.NewTxOut(0, txbuilder.CancelTagScript(batchID))

	t.Run("without a stored record a SKYC tx that pays an outside address stays critical", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		f.receiver.WithSettledTxVerifier(&fakeSettledVerifier{settled: true})
		f.resolver.lookups[batchID] = olderBatch(core.BatchStatusFailed)

		tx := f.bridgeSpend(49, 90, indexer.TxOutput{PkScript: txbuilder.CancelTagScript(batchID)},
			indexer.TxOutput{Value: 100_000, PkScript: testutil.Receiver(t, 40, 100_000).PkScript}, f.bridgeOut(800_000))

		require.Len(t, f.feed(tx), 1)
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertUnknownBridgeSpend])
		require.Zero(t, f.alerts[telemetry.BitcoinAlertOlderCancelUnverifiable])
	})

	t.Run("an anchor of another value than the exact one is a payout", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		f.receiver.WithSettledTxVerifier(&fakeSettledVerifier{settled: true})
		f.resolver.lookups[batchID] = olderBatch(core.BatchStatusFailed)

		anchor := indexer.TxOutput{PkScript: txbuilder.AnchorScript(), Value: 1_000_000}
		tx := f.bridgeSpend(50, 90, indexer.TxOutput{PkScript: txbuilder.CancelTagScript(batchID)}, anchor,
			indexer.TxOutput{Value: 150_000, PkScript: f.addrs.FeeScript})

		require.Len(t, f.feed(tx), 1)
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertUnknownBridgeSpend])

		// the exact anchor is no payout
		f2 := newReceiverFixture(t)
		f2.receiver.WithSettledTxVerifier(&fakeSettledVerifier{settled: true})
		f2.resolver.lookups[batchID] = olderBatch(core.BatchStatusFailed)

		exact := indexer.TxOutput{PkScript: txbuilder.AnchorScript(), Value: txbuilder.AnchorValue}
		tx2 := f2.bridgeSpend(51, 90, indexer.TxOutput{PkScript: txbuilder.CancelTagScript(batchID)}, exact,
			indexer.TxOutput{Value: 150_000, PkScript: f2.addrs.FeeScript})

		require.Len(t, f2.feed(tx2), 1)
		require.Equal(t, 1, f2.alerts[telemetry.BitcoinAlertOlderCancelUnverifiable])
	})

	// AD-1309 (Codex round 3): only the exact cancel shape is downgraded

	feeOut := func(f *receiverFixture, v int64) indexer.TxOutput {
		return indexer.TxOutput{Value: v, PkScript: f.addrs.FeeScript}
	}
	tag := func(v int64) indexer.TxOutput {
		return indexer.TxOutput{Value: v, PkScript: txbuilder.CancelTagScript(batchID)}
	}
	anchor := indexer.TxOutput{Value: txbuilder.AnchorValue, PkScript: txbuilder.AnchorScript()}

	t.Run("the exact cancel shape is unverifiable, not critical", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		f.receiver.WithSettledTxVerifier(&fakeSettledVerifier{settled: true})
		f.resolver.lookups[batchID] = olderBatch(core.BatchStatusFailed)
		require.Len(t, f.feed(f.bridgeSpend(61, 90, tag(0), anchor, feeOut(f, 150_000))), 1)
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertOlderCancelUnverifiable])
		require.Zero(t, f.alerts[telemetry.BitcoinAlertUnknownBridgeSpend])
	})

	for name, build := range map[string]func(f *receiverFixture) []indexer.TxOutput{
		"a value bearing SKYC tag": func(f *receiverFixture) []indexer.TxOutput {
			return []indexer.TxOutput{tag(50_000), anchor, feeOut(f, 100_000)}
		},
		"an empty script output": func(f *receiverFixture) []indexer.TxOutput {
			return []indexer.TxOutput{tag(0), {Value: 10_000}, feeOut(f, 100_000)}
		},
		"an extra output": func(f *receiverFixture) []indexer.TxOutput {
			return []indexer.TxOutput{tag(0), anchor, feeOut(f, 100_000),
				{Value: 1, PkScript: []byte{0x6a, 0x01, 0x01}}}
		},
		"a bridge output": func(f *receiverFixture) []indexer.TxOutput {
			return []indexer.TxOutput{tag(0), anchor, f.bridgeOut(100_000)}
		},
		"the tag only": func(f *receiverFixture) []indexer.TxOutput {
			return []indexer.TxOutput{tag(0)}
		},
		"the tag and an anchor": func(f *receiverFixture) []indexer.TxOutput {
			return []indexer.TxOutput{tag(0), anchor}
		},
		"the tag and a fee output without an anchor": func(f *receiverFixture) []indexer.TxOutput {
			return []indexer.TxOutput{tag(0), feeOut(f, 100_000)}
		},
		"the tag, an anchor and two fee outputs": func(f *receiverFixture) []indexer.TxOutput {
			return []indexer.TxOutput{tag(0), anchor, feeOut(f, 50_000), feeOut(f, 50_000)}
		},
		"the tag, two anchors and a fee output": func(f *receiverFixture) []indexer.TxOutput {
			return []indexer.TxOutput{tag(0), anchor, anchor, feeOut(f, 100_000)}
		},
		"two anchors": func(f *receiverFixture) []indexer.TxOutput {
			return []indexer.TxOutput{tag(0), anchor, anchor, feeOut(f, 100_000)}
		},
	} {
		t.Run(name+" stays critical", func(t *testing.T) {
			t.Parallel()

			f := newReceiverFixture(t)
			outs := build(f)

			f.receiver.WithSettledTxVerifier(&fakeSettledVerifier{settled: true})
			f.resolver.lookups[batchID] = olderBatch(core.BatchStatusFailed)
			require.Len(t, f.feed(f.bridgeSpend(62, 90, outs...)), 1)
			require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertUnknownBridgeSpend])
			require.Zero(t, f.alerts[telemetry.BitcoinAlertOlderCancelUnverifiable])
		})
	}

	t.Run("with the required fee input unknown a cancel shaped tx is unverifiable", func(t *testing.T) {
		t.Parallel()

		f, b, spec := topUpBatch(t, &fakeSettledVerifier{settled: true})
		tx := spendOf(b, 90, []wire.OutPoint{spec.FeeInput}, wire.NewTxOut(150_000, b.Fee.PkScript()),
			wire.NewTxOut(txbuilder.AnchorValue, txbuilder.AnchorScript()), skyc)

		require.Len(t, f.feed(tx), 1)
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertOlderCancelUnverifiable])
		require.Zero(t, f.alerts[telemetry.BitcoinAlertUnknownBridgeSpend])
	})

	t.Run("with the required fee input unknown a tx that pays an outside address stays critical", func(t *testing.T) {
		t.Parallel()

		f, b, spec := topUpBatch(t, &fakeSettledVerifier{settled: true})
		tx := spendOf(b, 90, []wire.OutPoint{spec.FeeInput}, testutil.Receiver(t, 40, 100_000),
			wire.NewTxOut(50_000, b.Fee.PkScript()), skyc)

		require.Len(t, f.feed(tx), 1)
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertUnknownBridgeSpend])
		require.Zero(t, f.alerts[telemetry.BitcoinAlertOlderCancelUnverifiable])
	})
}

// AD-1309 (round 2): a failing claim votes read alerts on the first failure of a run only.
func TestReceiverOlderBatchVerifyFailureAlertsOncePerRun(t *testing.T) {
	t.Parallel()

	v := &fakeSettledVerifier{err: errors.New("rpc")}
	f := newReceiverFixture(t)
	f.receiver.WithSettledTxVerifier(v)
	f.resolver.lookups[3] = olderBatch(core.BatchStatusExecuted)

	f.feed(f.taggedSpend(52, 90, 3))
	f.feed(f.taggedSpend(52, 90, 3))
	require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertOlderBatchVerifyFailed])

	// a successful read ends the run: the next failure alerts again
	v.err, v.settled = nil, true

	f.feed(f.taggedSpend(53, 91, 3))

	v.err = errors.New("rpc")

	f.feed(f.taggedSpend(54, 92, 3))
	require.Equal(t, 2, f.alerts[telemetry.BitcoinAlertOlderBatchVerifyFailed])
}

// AD-1309 (round 2): an anchor output is an anchor only at its exact value, else a payout.
func TestPayoutsOfAnchorValue(t *testing.T) {
	t.Parallel()

	script := txbuilder.AnchorScript()

	require.Empty(t, payoutsOf([]indexer.TxOutput{{PkScript: script, Value: txbuilder.AnchorValue}}, nil, nil))
	require.Len(t, payoutsOf([]indexer.TxOutput{{PkScript: script, Value: txbuilder.AnchorValue + 1}}, nil, nil), 1)
	require.Len(t, payoutsOf([]indexer.TxOutput{{PkScript: script, Value: 0}}, nil, nil), 1)
}

// AD-1309 (Codex round 1): a changed validator set is a critical alert and the tx is deferred.
func TestReceiverOlderBatchValidatorSetChanged(t *testing.T) {
	t.Parallel()

	f := newReceiverFixture(t)
	f.receiver.WithSettledTxVerifier(&fakeSettledVerifier{err: core.ErrValidatorSetChanged, settled: true})
	f.resolver.lookups[3] = olderBatch(core.BatchStatusExecuted)
	tx := f.taggedSpend(55, 90, 3)

	require.Empty(t, f.feed(tx))
	require.Nil(t, f.processed(tx))
	require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertValidatorSetChanged])
	require.Zero(t, f.alerts[telemetry.BitcoinAlertHistoricalBatch])
	require.Contains(t, f.logs.String(), "CRITICAL ALERT")
}
