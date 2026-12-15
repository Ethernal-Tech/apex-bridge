package processor

import (
	"errors"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	successtxprocessors "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/processor/tx_processors/success"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/apex-bridge/telemetry"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// AD-1276: batch failure on Bitcoin is decided by a confirmed conflicting tx, never by time.

const settleHeight = 120

// tick runs the state processor once over every priority and returns the claims it made.
func (f *receiverFixture) tick() *oCore.BridgeClaims {
	f.t.Helper()

	claims := &oCore.BridgeClaims{}

	f.state.Reset()

	for _, priority := range []uint8{0, 1} {
		f.state.RunChecks(claims, common.ChainIDStrBitcoin, 100, priority)
	}

	f.state.PersistNew()

	return claims
}

// restart builds a new receiver and state processor over the same database, as a restart does.
func (f *receiverFixture) restart() {
	f.receiver = NewBtcTxsReceiver(f.cfg, f.db, f.procs, f.updater, f.resolver, f.lookup, f.logger)
	f.receiver.alertHook = f.onAlert
	f.state = f.newState()
}

func (f *receiverFixture) expectedLeft() []*core.BridgeExpectedBitcoinTx {
	f.t.Helper()

	expected, err := f.db.GetAllExpectedTxs(common.ChainIDStrBitcoin, 0)
	require.NoError(f.t, err)

	return expected
}

// version is another signed version of the batch of spec: another fee rate (bridge change).
func version(t *testing.T, spec testutil.BatchSpec) *wallet.Batch {
	t.Helper()

	spec.BridgeChange -= 3_000

	return testutil.NewBatchWithCancel(t, spec)
}

// spendOf is a tx that spends the given outpoints of the batch and has the given outputs.
func spendOf(batch *wallet.Batch, height int64, ins []wire.OutPoint, outs ...*wire.TxOut) *indexer.Tx {
	msg := wire.NewMsgTx(3)
	for i := range ins {
		msg.AddTxIn(wire.NewTxIn(&ins[i], nil, nil))
	}

	for _, out := range outs {
		msg.AddTxOut(out)
	}

	return testutil.IndexerTx(msg, batch, height)
}

func requireNoBatchClaims(t *testing.T, claims *oCore.BridgeClaims) {
	t.Helper()

	require.Empty(t, claims.BatchExecutedClaims)
	require.Empty(t, claims.BatchExecutionFailedClaims)
}

// recordReceivers are the receiver outputs of the batch record, for a tx that pays them all.
func recordReceivers(spec testutil.BatchSpec) []*wire.TxOut {
	return spec.Receivers
}

func TestSettlementOf(t *testing.T) {
	t.Parallel()

	spec := testutil.DefaultBatchSpec(t, 4)
	b := testutil.NewBatchWithCancel(t, spec)
	v := version(t, spec)
	f := &spec.FeeInput

	otherInputs := spec
	otherInputs.BridgingInputs = []wire.OutPoint{{Hash: chainhash.Hash{0xb2}, Index: 3}}
	vOtherInputs := testutil.NewBatchWithCancel(t, otherInputs)

	fewerReceivers := spec
	fewerReceivers.Receivers = spec.Receivers[:1]
	fewerReceivers.BridgeChange += spec.Receivers[1].Value
	vFewer := testutil.NewBatchWithCancel(t, fewerReceivers)

	feeChange := wire.NewTxOut(150_000, b.Fee.PkScript())
	user := testutil.Receiver(t, 40, 100_000)
	skyb, skyc := wire.NewTxOut(0, txbuilder.BatchTagScript(4)), wire.NewTxOut(0, txbuilder.CancelTagScript(4))

	tests := []struct {
		name string
		tx   *indexer.Tx
		want settlement
	}{
		{"b", testutil.IndexerTx(b.Tx, b, settleHeight), settledExecuted},
		{"cancel_b", testutil.IndexerTx(b.Cancel, b, settleHeight), settledCancelled},
		{"another version", testutil.IndexerTx(v.Tx, v, settleHeight), settledExecuted},
		{"a version with other bridging inputs", testutil.IndexerTx(vOtherInputs.Tx, b, settleHeight), settledExecuted},
		{"the cancel of another version", testutil.IndexerTx(v.Cancel, v, settleHeight), settledCancelled},
		{"a SKYB spend of F with fewer receivers pays a receiver", testutil.IndexerTx(vFewer.Tx, b, settleHeight), foreignOverlap},
		{"a SKYC spend of F that pays a user", spendOf(b, settleHeight, []wire.OutPoint{*f}, user, skyc), settledForeign},
		{"an untagged spend of F", spendOf(b, settleHeight, []wire.OutPoint{*f}, feeChange), settledForeign},
		{
			"a cancel of another batch id spending F",
			spendOf(b, settleHeight, []wire.OutPoint{*f}, feeChange,
				wire.NewTxOut(0, txbuilder.CancelTagScript(5))), settledForeign,
		},
		// AD-1276 security: a version or a cancel that does not spend F is no settlement
		{"a SKYC with no receivers spending only bridging inputs", spendOf(b, settleHeight, spec.BridgingInputs,
			wire.NewTxOut(900_000, b.Bridge.PkScript()), skyc), inputConflict},
		{"a SKYB with the same receivers spending only bridging inputs", spendOf(b, settleHeight, spec.BridgingInputs,
			append(recordReceivers(spec), skyb)...), inputConflict},
		{"an untagged spend of a bridging input", spendOf(b, settleHeight, spec.BridgingInputs, user), inputConflict},
		{
			"a tx that spends no input of b",
			spendOf(b, settleHeight, []wire.OutPoint{{Hash: chainhash.Hash{0x77}}}, feeChange, skyc), notSettlement,
		},
	}

	for _, tc := range tests {
		require.Equal(t, tc.want, settlementOf(tc.tx, b, 4, f), tc.name)
	}

	// AD-1276 (Codex round 3): F unknown: only b and cancel_b by txid settle; a version or cancel that
	// spends a fee input of b is deferred until F is known; nothing else fails the batch
	require.Equal(t, settledExecuted, settlementOf(testutil.IndexerTx(b.Tx, b, settleHeight), b, 4, nil))
	require.Equal(t, settledCancelled, settlementOf(testutil.IndexerTx(b.Cancel, b, settleHeight), b, 4, nil))
	require.Equal(t, unknownRequired, settlementOf(testutil.IndexerTx(v.Tx, v, settleHeight), b, 4, nil))
	require.Equal(t, unknownRequired, settlementOf(testutil.IndexerTx(v.Cancel, v, settleHeight), b, 4, nil))
	require.Equal(t, inputConflict, settlementOf(spendOf(b, settleHeight, spec.BridgingInputs,
		append(recordReceivers(spec), skyb)...), b, 4, nil), "a version that spends no fee input cannot spend F")
	// AD-1276 (Codex round 4): an untagged spend of a fee input may be a spend of F: deferred too
	require.Equal(t, unknownRequired, settlementOf(spendOf(b, settleHeight, []wire.OutPoint{*f}, feeChange), b, 4, nil))
	require.Equal(t, inputConflict, settlementOf(spendOf(b, settleHeight, spec.BridgingInputs, user), b, 4, nil))
}

// AD-1276: F is told from the chain the way the batcher chooses it.
func TestRequiredFeeInput(t *testing.T) {
	t.Parallel()

	topUp := wire.OutPoint{Hash: chainhash.Hash{0xfa}, Index: 0}

	twoFees := func(id uint64) (*wallet.Batch, testutil.BatchSpec) {
		spec := testutil.DefaultBatchSpec(t, id)
		spec.ExtraFeeInputs = []wire.OutPoint{topUp}

		return testutil.NewBatchWithCancel(t, spec), spec
	}

	tagged := func(txid chainhash.Hash, height int64, tag []byte) *indexer.Tx {
		return &indexer.Tx{TxID: txid, Height: height, Outputs: []indexer.TxOutput{{PkScript: tag}}}
	}

	t.Run("one fee input", func(t *testing.T) {
		t.Parallel()

		spec := testutil.DefaultBatchSpec(t, 4)

		f, err := requiredFeeInput(testutil.NewBatchWithCancel(t, spec), 4, nil)
		require.NoError(t, err)
		require.Equal(t, spec.FeeInput, *f)
	})

	t.Run("batch N > 1: the fee change of the settlement of N-1", func(t *testing.T) {
		t.Parallel()

		b, spec := twoFees(4)
		lookup := fakeLookup{
			spec.FeeInput.Hash: tagged(spec.FeeInput.Hash, 50, txbuilder.CancelTagScript(3)),
			topUp.Hash:         tagged(topUp.Hash, 10, nil),
		}

		f, err := requiredFeeInput(b, 4, lookup)
		require.NoError(t, err)
		require.Equal(t, spec.FeeInput, *f)

		// the tag of another id is no settlement of N-1: F cannot be told
		lookup[spec.FeeInput.Hash] = tagged(spec.FeeInput.Hash, 50, txbuilder.BatchTagScript(2))

		f, err = requiredFeeInput(b, 4, lookup)
		require.NoError(t, err)
		require.Nil(t, f)
	})

	t.Run("batch 1: the oldest non-coinbase fee input", func(t *testing.T) {
		t.Parallel()

		b, spec := twoFees(1)
		lookup := fakeLookup{
			spec.FeeInput.Hash: tagged(spec.FeeInput.Hash, 20, nil),
			topUp.Hash:         tagged(topUp.Hash, 30, nil),
		}

		f, err := requiredFeeInput(b, 1, lookup)
		require.NoError(t, err)
		require.Equal(t, spec.FeeInput, *f)

		// an older coinbase coin is never the required input
		coinbase := tagged(topUp.Hash, 5, nil)
		coinbase.Coinbase = true
		lookup[topUp.Hash] = coinbase

		f, err = requiredFeeInput(b, 1, lookup)
		require.NoError(t, err)
		require.Equal(t, spec.FeeInput, *f)
	})

	t.Run("a fee input not in the indexer store", func(t *testing.T) {
		t.Parallel()

		b, _ := twoFees(4)

		f, err := requiredFeeInput(b, 4, fakeLookup{})
		require.NoError(t, err)
		require.Nil(t, f)

		// a fee input whose tx the indexer store fails to read: an error, the tx is looked at again
		spec := testutil.DefaultBatchSpec(t, 4)
		spec.ExtraFeeInputs = []wire.OutPoint{{Hash: brokenTxID, Index: 0}}

		_, err = requiredFeeInput(testutil.NewBatchWithCancel(t, spec), 4, fakeLookup{
			spec.FeeInput.Hash: tagged(spec.FeeInput.Hash, 50, txbuilder.CancelTagScript(3)),
		})
		require.Error(t, err)
	})

	t.Run("batch N > 1: two fee inputs from settlements of N-1", func(t *testing.T) {
		t.Parallel()

		b, spec := twoFees(4)
		lookup := fakeLookup{
			spec.FeeInput.Hash: tagged(spec.FeeInput.Hash, 50, txbuilder.BatchTagScript(3)),
			topUp.Hash:         tagged(topUp.Hash, 50, txbuilder.CancelTagScript(3)),
		}

		// both cannot settle N-1 on one chain: not the batcher's choice, F cannot be told
		f, err := requiredFeeInput(b, 4, lookup)
		require.NoError(t, err)
		require.Nil(t, f)
	})
}

func TestReceiverBatchCancelled(t *testing.T) {
	t.Parallel()

	// cancel_b confirmed (the outbox holds confirmed txs only): exactly one BEFC, also after a
	// re-feed of the same tx and after a restart
	t.Run("cancel_b confirmed: BEFC exactly once", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, 4))
		expected := f.expectRecord(b)
		cancel := testutil.IndexerTx(b.Cancel, b, settleHeight)

		require.Len(t, f.feed(cancel), 1)

		got := f.unprocessed()
		require.Len(t, got, 1)
		require.Equal(t, core.BtcTxTypeBatchExecutionFailed, mustType(t, got[0].Metadata))
		require.Equal(t, expected.Hash, got[0].InnerActionHash)
		require.Equal(t, core.Hash(cancel.TxID), got[0].TxID)
		require.Zero(t, got[0].Priority)

		claims := f.tick()
		require.Empty(t, claims.BatchExecutedClaims)
		require.Len(t, claims.BatchExecutionFailedClaims, 1)
		require.Equal(t, expected.Hash[:], claims.BatchExecutionFailedClaims[0].ObservedTransactionHash)
		require.Equal(t, uint64(4), claims.BatchExecutionFailedClaims[0].BatchNonceId)
		require.Empty(t, f.expectedLeft()) // the cancel settled the expected tx

		// the indexer offers the cancel again (a reindex): nothing new, not even a lookup or an alert
		calls := f.resolver.calls
		require.Len(t, f.feed(cancel), 1)
		requireNoBatchClaims(t, f.tick())
		require.Equal(t, calls, f.resolver.calls)
		require.Empty(t, f.alerts)

		// restart while the bridge still has the batch in progress (the BEFC quorum is not reached)
		f.restart()
		f.bridgeHasLast(b, core.BatchStatusInProgress)
		require.Len(t, f.feed(cancel), 1)
		requireNoBatchClaims(t, f.tick())

		// and after the bridge failed the batch
		f.bridgeHasLast(b, core.BatchStatusFailed)
		require.Len(t, f.feed(cancel), 1)
		requireNoBatchClaims(t, f.tick())
		require.Empty(t, f.expectedLeft())
		require.Zero(t, f.alerts[telemetry.BitcoinAlertBatchConflictingSpend])
	})

	t.Run("the cancel of another version: BEFC", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		spec := testutil.DefaultBatchSpec(t, 4)
		expected := f.expectRecord(testutil.NewBatchWithCancel(t, spec))
		v := version(t, spec)

		require.Len(t, f.feed(testutil.IndexerTx(v.Cancel, v, settleHeight)), 1)

		claims := f.tick()
		require.Empty(t, claims.BatchExecutedClaims)
		require.Len(t, claims.BatchExecutionFailedClaims, 1)
		require.Equal(t, expected.Hash[:], claims.BatchExecutionFailedClaims[0].ObservedTransactionHash)
	})

	// the oracle had not fetched the batch yet (a late start): the bridge's last batch is used
	t.Run("cancel of the bridge's last batch, not fetched yet: BEFC", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, 4))
		f.bridgeHasLast(b, core.BatchStatusInProgress)

		require.Len(t, f.feed(testutil.IndexerTx(b.Cancel, b, settleHeight)), 1)

		claims := f.tick()
		require.Len(t, claims.BatchExecutionFailedClaims, 1)
		require.Equal(t, uint64(4), claims.BatchExecutionFailedClaims[0].BatchNonceId)
		require.Empty(t, f.expectedLeft())
	})
}

func TestReceiverBatchExecutedVersions(t *testing.T) {
	t.Parallel()

	t.Run("b confirmed: BEC", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, 4))
		expected := f.expectRecord(b)

		require.Len(t, f.feed(testutil.IndexerTx(b.Tx, b, settleHeight)), 1)

		claims := f.tick()
		require.Empty(t, claims.BatchExecutionFailedClaims)
		require.Len(t, claims.BatchExecutedClaims, 1)
		require.Equal(t, expected.Hash[:], claims.BatchExecutedClaims[0].ObservedTransactionHash)
		require.Empty(t, f.expectedLeft())
	})

	t.Run("another signed version of b confirmed: BEC with the confirmed txid", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		spec := testutil.DefaultBatchSpec(t, 4)
		expected := f.expectRecord(testutil.NewBatchWithCancel(t, spec))
		v := version(t, spec)
		require.NotEqual(t, expected.Hash, core.Hash(v.TxHash()))

		require.Len(t, f.feed(testutil.IndexerTx(v.Tx, v, settleHeight)), 1)

		got := f.unprocessed()
		require.Len(t, got, 1)
		require.Equal(t, expected.Hash, got[0].InnerActionHash)

		claims := f.tick()
		require.Empty(t, claims.BatchExecutionFailedClaims)
		require.Len(t, claims.BatchExecutedClaims, 1)

		vTxID := v.TxHash()
		require.Equal(t, vTxID[:], claims.BatchExecutedClaims[0].ObservedTransactionHash)
		require.Empty(t, f.expectedLeft())
		require.Empty(t, f.alerts)
	})

	// both b and cancel_b reached the oracle (a wrong view of the chain): b came first and stands
	t.Run("b and its cancel both seen, b first: BEC and no BEFC", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, 4))
		f.expectRecord(b)
		f.bridgeHasLast(b, core.BatchStatusInProgress)

		require.Len(t, f.feed(testutil.IndexerTx(b.Tx, b, settleHeight), testutil.IndexerTx(b.Cancel, b, settleHeight)), 2)

		claims := f.tick()
		require.Len(t, claims.BatchExecutedClaims, 1)
		require.Empty(t, claims.BatchExecutionFailedClaims)
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertDoubleSettlement])
	})

	t.Run("b claimed, its cancel seen later: no BEFC", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, 4))
		f.expectRecord(b)

		require.Len(t, f.feed(testutil.IndexerTx(b.Tx, b, settleHeight)), 1)
		require.Len(t, f.tick().BatchExecutedClaims, 1)

		// the bridge still has the batch in progress (the BEC quorum is not reached yet)
		f.bridgeHasLast(b, core.BatchStatusInProgress)
		require.Len(t, f.feed(testutil.IndexerTx(b.Cancel, b, settleHeight+1)), 1)
		requireNoBatchClaims(t, f.tick())
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertDoubleSettlement])
	})

	// the bridge failed the batch, then a version of it confirmed: the payout must not be repeated
	t.Run("a version of a batch the bridge failed: critical alert, no claim", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, 4))
		f.bridgeHasLast(b, core.BatchStatusFailed)

		require.Len(t, f.feed(testutil.IndexerTx(b.Tx, b, settleHeight)), 1)
		requireNoBatchClaims(t, f.tick())
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertDoubleSettlement])
	})

	// a version may spend other bridging inputs than the record; the next batch may then spend a
	// bridging UTXO the record held. That is not a conflict once the batch is settled.
	t.Run("the next batch spends a bridging UTXO the record of the settled batch held", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		spec := testutil.DefaultBatchSpec(t, 4)
		f.expectRecord(testutil.NewBatchWithCancel(t, spec))

		vSpec := spec
		vSpec.BridgingInputs = []wire.OutPoint{{Hash: chainhash.Hash{0xb2}, Index: 3}}
		v := testutil.NewBatchWithCancel(t, vSpec)

		nextSpec := testutil.DefaultBatchSpec(t, 5)
		nextSpec.BridgingInputs = spec.BridgingInputs
		next := testutil.NewBatchWithCancel(t, nextSpec)
		f.bridgeHasLast(next, core.BatchStatusInProgress)

		require.Len(t, f.feed(testutil.IndexerTx(v.Tx, v, settleHeight), testutil.IndexerTx(next.Tx, next, settleHeight+1)), 2)
		require.Len(t, f.tick().BatchExecutedClaims, 2)
		require.Empty(t, f.alerts)
	})
}

func TestReceiverNoTimeBasedFailure(t *testing.T) {
	t.Parallel()

	f := newReceiverFixture(t)
	b := testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, 4))
	expected := f.expectRecord(b)
	f.bridgeHasLast(b, core.BatchStatusInProgress)

	// a bridging request the batch pays out, waiting in pending
	deposit := &core.BitcoinTx{
		OriginChainID: common.ChainIDStrBitcoin, TxID: core.Hash{0xde}, Height: 90, Priority: 1,
		Metadata: []byte(`{"t":"bridge"}`),
	}
	require.NoError(t, f.db.AddTxs(nil, []*core.BitcoinTx{deposit}))
	require.NoError(t, f.db.UpdateTxs(&core.BitcoinUpdateTxsData{
		MoveUnprocessedToPending: []*core.BitcoinTx{deposit},
	}, f.cfg.ChainIDConverter))

	monitor := NewStaleExpectedTxsMonitor(f.db, f.cfg.BitcoinChains[common.ChainIDStrBitcoin], f.logger)

	// thousands of blocks past the earliest cancel height, with unrelated txs and no conflict
	for height := int64(expected.TTL); height <= int64(expected.TTL)+5_000; height += 50 {
		f.latest = height
		f.feed(testutil.NewTestTx(byte(height), height,
			[]indexer.TxInput{testutil.UserInput(byte(height), f.user, f.userPk, 50_000)},
			[]indexer.TxOutput{{Value: 40_000, PkScript: f.userPk}}))
		monitor.OnConfirmedBlock(common.ChainIDStrBitcoin, height)
		requireNoBatchClaims(t, f.tick())
	}

	// the batch is still expected, the payout still pending with no batch failure counted
	require.Len(t, f.expectedLeft(), 1)

	pending, err := f.db.GetPendingTx(oCore.DBTxID{ChainID: common.ChainIDStrBitcoin, DBKey: deposit.TxID[:]})
	require.NoError(t, err)
	require.Zero(t, pending.(*core.BitcoinTx).BatchTryCount)
	require.Contains(t, f.logs.String(), "was not settled on chain") // the monitor only warns
	require.Empty(t, f.alerts)
}

// AD-1276, no halt: a foreign spend of F proves the batch failed; a spend of other inputs proves nothing.
func TestReceiverConflictingSpends(t *testing.T) {
	t.Parallel()

	spec := testutil.DefaultBatchSpec(t, 4)

	t.Run("F spent by a foreign tx: one BEFC and a critical alert, also after re-feed and restart", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		expected := f.expectRecord(b)
		foreign := spendOf(b, settleHeight, []wire.OutPoint{spec.FeeInput}, testutil.Receiver(t, 40, 150_000))

		require.Len(t, f.feed(foreign), 1)

		claims := f.tick()
		require.Empty(t, claims.BatchExecutedClaims)
		require.Len(t, claims.BatchExecutionFailedClaims, 1)
		require.Equal(t, expected.Hash[:], claims.BatchExecutionFailedClaims[0].ObservedTransactionHash)
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertBatchConflictingSpend])
		require.Empty(t, f.expectedLeft())

		require.Len(t, f.feed(foreign), 1)
		requireNoBatchClaims(t, f.tick())

		f.restart()
		f.bridgeHasLast(b, core.BatchStatusInProgress)
		require.Len(t, f.feed(foreign), 1)
		requireNoBatchClaims(t, f.tick())
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertBatchConflictingSpend])
	})

	t.Run("F spent by a foreign tx that pays a receiver of the batch: alert, no claim", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		f.expectRecord(b)

		require.Len(t, f.feed(spendOf(b, settleHeight, []wire.OutPoint{spec.FeeInput}, spec.Receivers[0])), 1)
		requireNoBatchClaims(t, f.tick())
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertBatchConflictPaysReceiver])
		require.Len(t, f.expectedLeft(), 1)
	})

	nonF := map[string]func(b *wallet.Batch) *indexer.Tx{
		"an untagged spend of a bridging input": func(b *wallet.Batch) *indexer.Tx {
			return spendOf(b, settleHeight, spec.BridgingInputs, testutil.Receiver(t, 40, 900_000))
		},
		"a SKYC with no receivers spending only bridging inputs": func(b *wallet.Batch) *indexer.Tx {
			return spendOf(b, settleHeight, spec.BridgingInputs, wire.NewTxOut(900_000, b.Bridge.PkScript()),
				wire.NewTxOut(0, txbuilder.CancelTagScript(4)))
		},
		"a SKYB with the same receivers spending only bridging inputs": func(b *wallet.Batch) *indexer.Tx {
			return spendOf(b, settleHeight, spec.BridgingInputs,
				append(recordReceivers(spec), wire.NewTxOut(0, txbuilder.BatchTagScript(4)))...)
		},
	}

	for name, conflicting := range nonF {
		t.Run(name+": alert, no claim, the batch stays pending; a version later still executes it", func(t *testing.T) {
			t.Parallel()

			f := newReceiverFixture(t)
			b := testutil.NewBatchWithCancel(t, spec)
			f.expectRecord(b)

			require.Len(t, f.feed(conflicting(b)), 1)
			requireNoBatchClaims(t, f.tick())
			require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertBatchInputConflict])
			require.Len(t, f.expectedLeft(), 1)

			// a version that spends other bridging inputs and F confirms later
			vSpec := spec
			vSpec.BridgingInputs = []wire.OutPoint{{Hash: chainhash.Hash{0xb2}, Index: 3}}
			v := testutil.NewBatchWithCancel(t, vSpec)

			require.Len(t, f.feed(testutil.IndexerTx(v.Tx, v, settleHeight+1)), 1)

			claims := f.tick()
			require.Len(t, claims.BatchExecutedClaims, 1)
			require.Empty(t, claims.BatchExecutionFailedClaims)
			require.Empty(t, f.expectedLeft())
		})
	}

	t.Run("a spend of a top-up fee input that is not F: alert, no claim", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		topUp := wire.OutPoint{Hash: chainhash.Hash{0xfa}, Index: 0}
		twoFees := testutil.DefaultBatchSpec(t, 4)
		twoFees.ExtraFeeInputs = []wire.OutPoint{topUp}
		b := testutil.NewBatchWithCancel(t, twoFees)
		f.expectRecord(b)
		f.lookup[twoFees.FeeInput.Hash] = &indexer.Tx{TxID: twoFees.FeeInput.Hash, Height: 50,
			Outputs: []indexer.TxOutput{{PkScript: txbuilder.BatchTagScript(3)}}}
		f.lookup[topUp.Hash] = &indexer.Tx{TxID: topUp.Hash, Height: 10}

		require.Len(t, f.feed(spendOf(b, settleHeight, []wire.OutPoint{topUp}, testutil.Receiver(t, 40, 150_000))), 1)
		requireNoBatchClaims(t, f.tick())
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertBatchInputConflict])

		// F itself, spent by a foreign tx: failed
		require.Len(t, f.feed(spendOf(b, settleHeight+1, []wire.OutPoint{twoFees.FeeInput},
			testutil.Receiver(t, 41, 150_000))), 1)
		require.Len(t, f.tick().BatchExecutionFailedClaims, 1)
	})

	// AD-1276 security low 4: no batch in flight here, the bridge's last batch is asked
	t.Run("an untagged spend of F of the bridge's last batch, not fetched yet: BEFC", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		f.bridgeHasLast(b, core.BatchStatusInProgress)

		require.Len(t, f.feed(spendOf(b, settleHeight, []wire.OutPoint{spec.FeeInput},
			wire.NewTxOut(150_000, b.Fee.PkScript()))), 1)
		require.Len(t, f.tick().BatchExecutionFailedClaims, 1)
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertBatchConflictingSpend])
		require.Zero(t, f.alerts[telemetry.BitcoinAlertUnknownBridgeSpend])
	})
}

// AD-1276: a row stored without its record is upgraded from the bridge, and deduplicated by hash.
func TestReceiverLegacyExpectedRow(t *testing.T) {
	t.Parallel()

	t.Run("a record-less row gets its record; its cancel gives one BEFC", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, 4))
		f.expectBatch(b.TxHash(), 4) // a row as stored before the record was kept
		f.bridgeHasLast(b, core.BatchStatusInProgress)

		cancel := testutil.IndexerTx(b.Cancel, b, settleHeight)
		require.Len(t, f.feed(cancel), 1)

		left := f.expectedLeft()
		require.Len(t, left, 1)
		require.NotEmpty(t, left[0].Record)
		require.Equal(t, uint64(b.Cancel.LockTime), left[0].TTL)

		claims := f.tick()
		require.Len(t, claims.BatchExecutionFailedClaims, 1)
		require.Empty(t, f.expectedLeft())

		// the fetcher offers the bridge's expected tx again (another key): it is not expected again
		upgraded, err := f.receiver.batchLookup.LookupLastBatch(common.ChainIDStrBitcoin)
		require.NoError(t, err)
		require.NoError(t, f.db.AddExpectedTxs([]*core.BridgeExpectedBitcoinTx{upgraded.Expected}))
		require.Empty(t, f.expectedLeft())

		require.Len(t, f.feed(cancel), 1)
		requireNoBatchClaims(t, f.tick())
	})

	// the upgrade lookup fails while the bridge still answers for its last batch: the cancel of the
	// row must wait, not be dropped as a tag mismatch (its BEFC would be lost)
	t.Run("a cancel of a record-less row waits while the record cannot be read", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, 4))
		f.expectBatch(b.TxHash(), 4)
		f.resolver.batchErr = errNotReachable

		cancel := testutil.IndexerTx(b.Cancel, b, settleHeight)
		require.Empty(t, f.feed(cancel))
		require.Nil(t, f.processed(cancel))
		require.Zero(t, f.alerts[telemetry.BitcoinAlertBatchTagMismatch])

		f.resolver.batchErr = nil
		f.bridgeHasLast(b, core.BatchStatusInProgress)
		require.Len(t, f.feed(cancel), 1)
		require.Len(t, f.tick().BatchExecutionFailedClaims, 1)
	})

	// a record-less row claimed under its old key: the bridge's expected tx (a new key) is not
	// expected again
	t.Run("a batch claimed under the old key is not expected again under the new one", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, 4))
		f.expectBatch(b.TxHash(), 4)
		f.resolver.err = errNotReachable

		require.Len(t, f.feed(testutil.IndexerTx(b.Tx, b, settleHeight)), 1)
		require.Len(t, f.tick().BatchExecutedClaims, 1)
		require.Empty(t, f.expectedLeft())

		expected := f.expectRecord(b) // the fetcher offers the bridge's expected tx
		require.NotEmpty(t, expected.Record)
		require.Empty(t, f.expectedLeft())
	})

	t.Run("a tagged spend of a record-less row waits for the record", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, 4))
		f.expectBatch(b.TxHash(), 4)
		f.resolver.err = errNotReachable

		cancel := testutil.IndexerTx(b.Cancel, b, settleHeight)
		require.Empty(t, f.feed(cancel)) // deferred, not ignored
		require.Nil(t, f.processed(cancel))

		f.resolver.err = nil
		f.bridgeHasLast(b, core.BatchStatusInProgress)
		require.Len(t, f.feed(cancel), 1)
		require.Len(t, f.tick().BatchExecutionFailedClaims, 1)
	})

	// AD-1276 (Codex round 2): the bridge's view lags behind the row (Reached=false, no error). A
	// confirmed cancel or version of it waits for the bridge; it is never dropped as a tag mismatch
	for name, settling := range map[string]func(b *wallet.Batch, spec testutil.BatchSpec) *indexer.Tx{
		"a cancel": func(b *wallet.Batch, _ testutil.BatchSpec) *indexer.Tx {
			return testutil.IndexerTx(b.Cancel, b, settleHeight)
		},
		"another version": func(_ *wallet.Batch, spec testutil.BatchSpec) *indexer.Tx {
			v := version(t, spec)

			return testutil.IndexerTx(v.Tx, v, settleHeight)
		},
	} {
		t.Run("AD-1276: "+name+" of a record-less row the bridge has not reached waits, then settles once",
			func(t *testing.T) {
				t.Parallel()

				f := newReceiverFixture(t)
				spec := testutil.DefaultBatchSpec(t, 4)
				b := testutil.NewBatchWithCancel(t, spec)
				f.expectBatch(b.TxHash(), 4) // no answer set: the bridge has not reached batch 4

				tx := settling(b, spec)
				require.Empty(t, f.feed(tx))
				require.Empty(t, f.feed(tx))
				require.Nil(t, f.processed(tx))
				require.Zero(t, f.alerts[telemetry.BitcoinAlertBatchTagMismatch])
				requireNoBatchClaims(t, f.tick())

				f.bridgeHasLast(b, core.BatchStatusInProgress)
				require.Len(t, f.feed(tx), 1)

				claims := f.tick()
				if name == "a cancel" {
					require.Len(t, claims.BatchExecutionFailedClaims, 1)
					require.Empty(t, claims.BatchExecutedClaims)
				} else {
					require.Len(t, claims.BatchExecutedClaims, 1)
					require.Empty(t, claims.BatchExecutionFailedClaims)
				}

				require.Len(t, f.feed(tx), 1)
				requireNoBatchClaims(t, f.tick())
			})
	}

	// AD-1276 (Codex round 2): a stored record that does not decode keeps the id of the metadata, so
	// the batch tx itself (txid and the tag of its id) is still recognised
	t.Run("AD-1276: an undecodable record still recognises its own batch tx", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, 4))

		md, err := core.MarshalBtcMetadata(core.BatchExecutedBtcMetadata{
			BridgingTxType: common.BridgingTxTypeBatchExecution, BatchNonceID: 4,
		})
		require.NoError(t, err)
		require.NoError(t, f.db.AddExpectedTxs([]*core.BridgeExpectedBitcoinTx{{
			ChainID: common.ChainIDStrBitcoin, Hash: core.Hash(b.TxHash()), Metadata: md, Record: []byte{9, 9, 9},
		}}))

		require.Len(t, f.feed(testutil.IndexerTx(b.Tx, b, settleHeight)), 1)

		claims := f.tick()
		require.Len(t, claims.BatchExecutedClaims, 1)
		require.Empty(t, claims.BatchExecutionFailedClaims)
		require.Empty(t, f.expectedLeft())
		require.Positive(t, f.alerts[telemetry.BitcoinAlertBatchTxMismatch], "the record that does not decode")
	})
}

// AD-1276 F5: a tagged spend is dropped only on a fresh answer of the bridge, and never when it
// settles the bridge's last batch.
func TestReceiverDeferredTaggedSpend(t *testing.T) {
	t.Parallel()

	spec := testutil.DefaultBatchSpec(t, 4)

	t.Run("an unreached id that spends F of the bridge's last batch is settled, not dropped", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		f.bridgeHasLast(b, core.BatchStatusInProgress)

		tx := spendOf(b, settleHeight, []wire.OutPoint{spec.FeeInput}, wire.NewTxOut(150_000, b.Fee.PkScript()),
			wire.NewTxOut(0, txbuilder.CancelTagScript(77)))

		f.latest = settleHeight + 100 // far past the deferral bound
		require.Len(t, f.feed(tx), 1)
		require.Len(t, f.tick().BatchExecutionFailedClaims, 1)
		require.Zero(t, f.alerts[telemetry.BitcoinAlertDeferralExpired])
	})

	t.Run("without a bridge to ask, a tagged spend is never dropped", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		f.receiver.batchLookup = nil
		b := testutil.NewBatchWithCancel(t, spec)
		tx := spendOf(b, settleHeight, []wire.OutPoint{{Hash: chainhash.Hash{0x55}}},
			wire.NewTxOut(150_000, b.Fee.PkScript()), wire.NewTxOut(0, txbuilder.CancelTagScript(77)))

		f.latest = settleHeight + 100
		require.Empty(t, f.feed(tx))
		require.Zero(t, f.alerts[telemetry.BitcoinAlertDeferralExpired])
	})
}

// AD-1276 F6: a tx above the latest confirmed height is never classified.
func TestReceiverUnconfirmedTx(t *testing.T) {
	t.Parallel()

	f := newReceiverFixture(t)
	b := testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, 4))
	f.expectRecord(b)
	cancel := testutil.IndexerTx(b.Cancel, b, settleHeight)

	// offered on every tick while above the latest confirmed height: one alert per tx, not per tick
	f.latest = settleHeight - 1
	require.Empty(t, f.feed(cancel))
	require.Empty(t, f.feed(cancel))
	require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertUnconfirmedTx])
	requireNoBatchClaims(t, f.tick())

	// confirmed: classified, the batch fails
	f.latest = settleHeight
	require.Len(t, f.feed(cancel), 1)
	require.Len(t, f.tick().BatchExecutionFailedClaims, 1)
	require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertUnconfirmedTx])
	require.Empty(t, f.receiver.unconfirmed, "a confirmed tx is forgotten")
}

// AD-1276 round 2: a tx that spends F and pays exactly the receivers of b executes it, tagged or not.
func TestReceiverExactPayoutOfF(t *testing.T) {
	t.Parallel()

	spec := testutil.DefaultBatchSpec(t, 4)

	t.Run("an untagged tx that spends F and pays exactly the receivers: one BEC", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		expected := f.expectRecord(b)
		// the receivers in another order, with another bridge change and no tag
		payout := spendOf(b, settleHeight, append([]wire.OutPoint{spec.FeeInput}, spec.BridgingInputs...),
			spec.Receivers[1], spec.Receivers[0], wire.NewTxOut(400_000, b.Bridge.PkScript()))

		require.Len(t, f.feed(payout), 1)
		require.Equal(t, expected.Hash, f.unprocessed()[0].InnerActionHash)

		claims := f.tick()
		require.Empty(t, claims.BatchExecutionFailedClaims)
		require.Len(t, claims.BatchExecutedClaims, 1)
		require.Equal(t, payout.TxID[:], claims.BatchExecutedClaims[0].ObservedTransactionHash)
		require.Empty(t, f.expectedLeft())
		require.Empty(t, f.alerts)

		// re-fed: nothing more
		require.Len(t, f.feed(payout), 1)
		requireNoBatchClaims(t, f.tick())
	})

	t.Run("the same of the bridge's last batch, not fetched yet: one BEC", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		f.bridgeHasLast(b, core.BatchStatusInProgress)

		require.Len(t, f.feed(spendOf(b, settleHeight, []wire.OutPoint{spec.FeeInput}, spec.Receivers...)), 1)

		claims := f.tick()
		require.Len(t, claims.BatchExecutedClaims, 1)
		require.Empty(t, claims.BatchExecutionFailedClaims)
		require.Empty(t, f.alerts)
	})

	partial := map[string][]*wire.TxOut{
		"one receiver only":           {spec.Receivers[0]},
		"a receiver paid another sum": {spec.Receivers[0], wire.NewTxOut(spec.Receivers[1].Value-1, spec.Receivers[1].PkScript)},
		"the receivers and one more":  append(recordReceivers(spec), testutil.Receiver(t, 40, 1_000)),
	}

	for name, outs := range partial {
		t.Run("a tx that spends F and pays "+name+": alert, no claim", func(t *testing.T) {
			t.Parallel()

			f := newReceiverFixture(t)
			b := testutil.NewBatchWithCancel(t, spec)
			f.expectRecord(b)

			require.Len(t, f.feed(spendOf(b, settleHeight, []wire.OutPoint{spec.FeeInput}, outs...)), 1)
			requireNoBatchClaims(t, f.tick())
			require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertBatchConflictPaysReceiver])
			require.Len(t, f.expectedLeft(), 1)
		})
	}
}

// AD-1276 round 2: when F cannot be told, only liveness is lost. No spend fails the batch; b and
// cancel_b by txid still settle it.
func TestReceiverUnknownRequiredFeeInput(t *testing.T) {
	t.Parallel()

	topUp := wire.OutPoint{Hash: chainhash.Hash{0xfa}, Index: 0}
	spec := testutil.DefaultBatchSpec(t, 4)
	spec.ExtraFeeInputs = []wire.OutPoint{topUp}

	creators := map[string]func(f *receiverFixture){
		"two fee inputs from settlements of N-1": func(f *receiverFixture) {
			f.lookup[spec.FeeInput.Hash] = &indexer.Tx{TxID: spec.FeeInput.Hash, Height: 50,
				Outputs: []indexer.TxOutput{{PkScript: txbuilder.BatchTagScript(3)}}}
			f.lookup[topUp.Hash] = &indexer.Tx{TxID: topUp.Hash, Height: 50,
				Outputs: []indexer.TxOutput{{PkScript: txbuilder.CancelTagScript(3)}}}
		},
		"fee input txs not in the indexer store": func(*receiverFixture) {},
	}

	for name, setup := range creators {
		for _, spent := range []wire.OutPoint{spec.FeeInput, topUp} {
			t.Run(name+": a foreign spend of fee input "+spent.String()+" is deferred", func(t *testing.T) {
				t.Parallel()

				f := newReceiverFixture(t)
				b := testutil.NewBatchWithCancel(t, spec)
				f.expectRecord(b)
				setup(f)

				// AD-1276 (Codex round 4): the input may be F: kept for a later classification
				foreign := spendOf(b, settleHeight, []wire.OutPoint{spent}, testutil.Receiver(t, 40, 150_000))
				require.Empty(t, f.feed(foreign))
				require.Nil(t, f.processed(foreign))
				requireNoBatchClaims(t, f.tick())
				require.Zero(t, f.alerts[telemetry.BitcoinAlertBatchInputConflict])
				require.Zero(t, f.alerts[telemetry.BitcoinAlertBatchConflictingSpend])
				require.Len(t, f.expectedLeft(), 1)

				// cancel_b by its txid still fails the batch, once
				require.Len(t, f.feed(testutil.IndexerTx(b.Cancel, b, settleHeight+1)), 1)

				claims := f.tick()
				require.Empty(t, claims.BatchExecutedClaims)
				require.Len(t, claims.BatchExecutionFailedClaims, 1)
				require.Empty(t, f.expectedLeft())
			})
		}
	}
}

// AD-1276 round 2: settlement matching needs only outpoints, so a spend of F whose prevout the node
// did not report settles the batch; it is not stored as invalid.
func TestReceiverIncompleteSettlement(t *testing.T) {
	t.Parallel()

	spec := testutil.DefaultBatchSpec(t, 4)

	incomplete := func(b *wallet.Batch) *indexer.Tx {
		tx := spendOf(b, settleHeight, []wire.OutPoint{spec.FeeInput}, testutil.Receiver(t, 40, 150_000))
		tx.Inputs[0].Prevout = nil

		return tx
	}

	t.Run("an in-flight batch: BEFC", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		f.expectRecord(b)

		require.Len(t, f.feed(incomplete(b)), 1)
		require.Len(t, f.tick().BatchExecutionFailedClaims, 1)
		require.Zero(t, f.alerts[telemetry.BitcoinAlertUnclassifiableTx])
	})

	t.Run("the bridge's last batch, not fetched yet: BEFC", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		f.bridgeHasLast(b, core.BatchStatusInProgress)

		require.Len(t, f.feed(incomplete(b)), 1)
		require.Len(t, f.tick().BatchExecutionFailedClaims, 1)
		require.Zero(t, f.alerts[telemetry.BitcoinAlertUnclassifiableTx])
	})

	t.Run("no batch touched: stored invalid", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		tx := incomplete(b)

		require.Len(t, f.feed(tx), 1)
		require.True(t, f.processed(tx).IsInvalid)
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertUnclassifiableTx])
	})

	t.Run("the bridge cannot be asked: deferred, not invalid", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		f.resolver.err = errors.New("bridge down")
		tx := incomplete(testutil.NewBatchWithCancel(t, spec))

		require.Empty(t, f.feed(tx))
		require.Nil(t, f.processed(tx))
	})
}

func TestReceiverBatchTagMismatch(t *testing.T) {
	t.Parallel()

	spec := testutil.DefaultBatchSpec(t, 4)
	feeChangeOf := func(b *wallet.Batch) *wire.TxOut { return wire.NewTxOut(150_000, b.Fee.PkScript()) }
	otherFeeUtxo := []wire.OutPoint{{Hash: chainhash.Hash{0x55}, Index: 0}}

	t.Run("a cancel tag of the in-flight batch that spends none of its inputs", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		f.expectRecord(b)

		tx := spendOf(b, settleHeight, otherFeeUtxo, feeChangeOf(b), wire.NewTxOut(0, txbuilder.CancelTagScript(4)))

		require.Len(t, f.feed(tx), 1)
		requireNoBatchClaims(t, f.tick())
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertBatchTagMismatch])
		require.Len(t, f.expectedLeft(), 1)
	})

	t.Run("a cancel tag of the bridge's last batch that spends none of its inputs", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		f.bridgeHasLast(b, core.BatchStatusInProgress)

		tx := spendOf(b, settleHeight, otherFeeUtxo, feeChangeOf(b), wire.NewTxOut(0, txbuilder.CancelTagScript(4)))

		require.Len(t, f.feed(tx), 1)
		requireNoBatchClaims(t, f.tick())
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertBatchTagMismatch])
		require.Empty(t, f.expectedLeft())
	})

	t.Run("a cancel tag of an older batch the bridge executed", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		f.resolver.lookups[2] = olderBatch(core.BatchStatusExecuted)

		tx := spendOf(b, settleHeight, otherFeeUtxo, feeChangeOf(b), wire.NewTxOut(0, txbuilder.CancelTagScript(2)))

		require.Len(t, f.feed(tx), 1)
		requireNoBatchClaims(t, f.tick())
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertDoubleSettlement])
	})

	t.Run("a cancel tag of a batch id the bridge never reached", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		tx := spendOf(b, settleHeight, otherFeeUtxo, feeChangeOf(b), wire.NewTxOut(0, txbuilder.CancelTagScript(77)))

		f.latest = settleHeight
		require.Empty(t, f.feed(tx)) // deferred for a bounded number of blocks

		f.latest = settleHeight + 6
		require.Len(t, f.feed(tx), 1)
		requireNoBatchClaims(t, f.tick())
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertDeferralExpired])
	})

	t.Run("two tags", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		tx := spendOf(b, settleHeight, otherFeeUtxo, feeChangeOf(b),
			wire.NewTxOut(0, txbuilder.CancelTagScript(4)), wire.NewTxOut(0, txbuilder.BatchTagScript(4)))

		require.Len(t, f.feed(tx), 1)
		requireNoBatchClaims(t, f.tick())
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertBatchTagMismatch])
		require.Zero(t, f.resolver.calls)
	})
}

// AD-1276: a batch settlement never falls through to the refund processor, even when its own
// processor is missing from the collection.
func TestBatchSettlementNeverRefunded(t *testing.T) {
	t.Parallel()

	f := newReceiverFixture(t)
	onlyRefund := NewTxProcessorsCollection([]core.BitcoinTxSuccessProcessor{
		successtxprocessors.NewRefundRequestProcessor(f.logger),
	})

	for _, txType := range []common.BridgingTxType{common.BridgingTxTypeBatchExecution, core.BtcTxTypeBatchExecutionFailed} {
		metadata, err := core.MarshalBtcMetadata(core.BatchExecutedBtcMetadata{BridgingTxType: txType, BatchNonceID: 4})
		require.NoError(t, err)

		tx := &core.BitcoinTx{
			OriginChainID: common.ChainIDStrBitcoin, TxID: core.Hash{0xca}, InnerActionHash: core.Hash{0xb0},
			Metadata: metadata,
		}

		_, err = onlyRefund.getSuccess(tx, f.cfg)
		require.ErrorContains(t, err, "no processor for a batch settlement", txType)
	}
}

var errNotReachable = errors.New("bridge not reachable")

// AD-1276: a spend that only conflicts with a batch this oracle settled already is an input conflict,
// not a second settlement.
func TestReceiverConflictAfterSettlement(t *testing.T) {
	t.Parallel()

	f := newReceiverFixture(t)
	spec := testutil.DefaultBatchSpec(t, 4)
	b := testutil.NewBatchWithCancel(t, spec)
	f.expectRecord(b)
	f.bridgeHasLast(b, core.BatchStatusInProgress)

	vSpec := spec
	vSpec.BridgingInputs = []wire.OutPoint{{Hash: chainhash.Hash{0xb2}, Index: 3}}
	v := testutil.NewBatchWithCancel(t, vSpec)

	require.Len(t, f.feed(testutil.IndexerTx(v.Tx, v, settleHeight)), 1)
	require.Len(t, f.tick().BatchExecutedClaims, 1)

	// the bridging input of the record that the version did not spend is spent by someone else
	require.Len(t, f.feed(spendOf(b, settleHeight+1, spec.BridgingInputs, testutil.Receiver(t, 40, 900_000))), 1)
	requireNoBatchClaims(t, f.tick())
	require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertBatchInputConflict])
	require.Zero(t, f.alerts[telemetry.BitcoinAlertDoubleSettlement])
}

// AD-1276 F10: a kind that cannot settle is an error and an alert, never silently ignored.
func TestClaimSettlementUnreachableKind(t *testing.T) {
	t.Parallel()

	f := newReceiverFixture(t)
	b := testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, 4))
	expected := f.expectRecord(b)

	cl, err := f.receiver.newClassifier(common.ChainIDStrBitcoin, f.latest)
	require.NoError(t, err)

	inFlight, err := newInFlightBatch(expected)
	require.NoError(t, err)

	tx := testutil.IndexerTx(b.Tx, b, settleHeight)

	_, _, err = cl.claimSettlement(&core.BitcoinTx{TxID: tx.TxID}, tx, "tx", inFlight, notSettlement)
	require.ErrorIs(t, err, errUnreachableSettlement)
	require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertUnclassifiableTx])
}

// AD-1276 (Codex P1): a consolidation record has no receivers. A SKYB version of it that spends F
// executes it; an untagged spend of F fails it (nobody can be paid twice, no version can confirm).
func TestReceiverConsolidationSettlement(t *testing.T) {
	t.Parallel()

	spec := testutil.DefaultBatchSpec(t, 4)
	spec.Receivers = nil
	spec.BridgeChange = testutil.BatchBridgingInputValue - 5_000 // the whole bridging value comes back

	t.Run("a SKYB version with no receivers that spends F: one BEC", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		expected := f.expectRecord(b)
		v := version(t, spec)
		require.NotEqual(t, expected.Hash, core.Hash(v.TxHash()))

		require.Len(t, f.feed(testutil.IndexerTx(v.Tx, v, settleHeight)), 1)

		claims := f.tick()
		require.Empty(t, claims.BatchExecutionFailedClaims)
		require.Len(t, claims.BatchExecutedClaims, 1)
		require.Empty(t, f.expectedLeft())
		require.Empty(t, f.alerts)
	})

	t.Run("an untagged spend of F that pays nobody: one BEFC and a critical alert", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		f.expectRecord(b)

		require.Len(t, f.feed(spendOf(b, settleHeight, append([]wire.OutPoint{spec.FeeInput}, spec.BridgingInputs...),
			wire.NewTxOut(900_000, b.Bridge.PkScript()), wire.NewTxOut(150_000, b.Fee.PkScript()))), 1)

		claims := f.tick()
		require.Empty(t, claims.BatchExecutedClaims)
		require.Len(t, claims.BatchExecutionFailedClaims, 1)
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertBatchConflictingSpend])
	})
}

// AD-1276 (Codex P1): this oracle missed the settlement of batch N, so its expected row stays, while
// the bridge moved on to N+1. N+1 spends a bridging input that N's record held but the version that
// executed N did not: it settles N+1, and the stale row of N does not swallow it.
func TestReceiverStaleExpectedBatch(t *testing.T) {
	t.Parallel()

	shared := wire.OutPoint{Hash: chainhash.Hash{0xb9}, Index: 2}

	specN := testutil.DefaultBatchSpec(t, 4)
	specN.BridgingInputs = append(specN.BridgingInputs, shared)
	specN.BridgeChange += testutil.BatchBridgingInputValue

	specNext := testutil.DefaultBatchSpec(t, 5)
	specNext.BridgingInputs = []wire.OutPoint{shared}

	setup := func(t *testing.T, nextExpected bool) (*receiverFixture, *wallet.Batch) {
		t.Helper()

		f := newReceiverFixture(t)
		f.expectRecord(testutil.NewBatchWithCancel(t, specN))

		next := testutil.NewBatchWithCancel(t, specNext)
		f.bridgeHasLast(next, core.BatchStatusInProgress)

		if nextExpected {
			f.expectRecord(next)
		}

		return f, next
	}

	for name, nextExpected := range map[string]bool{
		"N+1 not fetched yet": false, "N+1 expected here too": true,
	} {
		t.Run(name+": N+1 confirmed gives one BEC for N+1, no input conflict", func(t *testing.T) {
			t.Parallel()

			f, next := setup(t, nextExpected)

			require.Len(t, f.feed(testutil.IndexerTx(next.Tx, next, settleHeight)), 1)

			claims := f.tick()
			require.Empty(t, claims.BatchExecutionFailedClaims)
			require.Len(t, claims.BatchExecutedClaims, 1)

			nextTxID := next.TxHash()
			require.Equal(t, nextTxID[:], claims.BatchExecutedClaims[0].ObservedTransactionHash)
			require.Zero(t, f.alerts[telemetry.BitcoinAlertBatchInputConflict])
		})
	}

	t.Run("a foreign spend of F of N+1 and the shared input: one BEFC for N+1", func(t *testing.T) {
		t.Parallel()

		f, next := setup(t, false)

		require.Len(t, f.feed(spendOf(next, settleHeight, []wire.OutPoint{shared, specNext.FeeInput},
			testutil.Receiver(t, 40, 900_000))), 1)

		claims := f.tick()
		require.Empty(t, claims.BatchExecutedClaims)
		require.Len(t, claims.BatchExecutionFailedClaims, 1)
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertBatchConflictingSpend])
		require.Zero(t, f.alerts[telemetry.BitcoinAlertBatchInputConflict])
	})

	t.Run("a foreign spend of the shared input only: an input conflict with N+1, no claim", func(t *testing.T) {
		t.Parallel()

		f, next := setup(t, false)

		require.Len(t, f.feed(spendOf(next, settleHeight, []wire.OutPoint{shared}, testutil.Receiver(t, 40, 900_000))), 1)
		requireNoBatchClaims(t, f.tick())
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertBatchInputConflict])
	})

	t.Run("N still in progress on the bridge: the conflict with N is reported", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, specN)
		f.expectRecord(b)
		f.bridgeHasLast(b, core.BatchStatusInProgress)

		require.Len(t, f.feed(spendOf(b, settleHeight, []wire.OutPoint{shared}, testutil.Receiver(t, 40, 900_000))), 1)
		requireNoBatchClaims(t, f.tick())
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertBatchInputConflict])
		require.Len(t, f.expectedLeft(), 1)
	})

	t.Run("the bridge cannot be asked: the conflict is deferred, not handled", func(t *testing.T) {
		t.Parallel()

		f, next := setup(t, false)
		f.resolver.err = errors.New("bridge down")

		require.Empty(t, f.feed(testutil.IndexerTx(next.Tx, next, settleHeight)))
		require.Zero(t, f.alerts[telemetry.BitcoinAlertBatchInputConflict])
	})
}

// AD-1276 (Codex round 3): with F unknown, a version that spends only a top-up fee input may still be
// followed by a version that spends F and pays the same receivers: it is deferred, never a BEC.
func TestReceiverUnknownFVersionDeferred(t *testing.T) {
	t.Parallel()

	topUp := wire.OutPoint{Hash: chainhash.Hash{0xfa}, Index: 0}
	spec := testutil.DefaultBatchSpec(t, 4)
	spec.ExtraFeeInputs = []wire.OutPoint{topUp}
	skyb := wire.NewTxOut(0, txbuilder.BatchTagScript(4))

	// creators of the fee inputs not in the indexer store: F unknown
	topUpOnly := func(b *wallet.Batch) *indexer.Tx {
		return spendOf(b, settleHeight, append([]wire.OutPoint{topUp}, spec.BridgingInputs...),
			append(recordReceivers(spec), skyb)...)
	}

	t.Run("an exact-payout SKYB spending only a top-up: deferred, no BEC; b by txid: BEC", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		f.expectRecord(b)

		tx := topUpOnly(b)
		require.Empty(t, f.feed(tx))
		require.Nil(t, f.processed(tx))
		requireNoBatchClaims(t, f.tick())
		require.Len(t, f.expectedLeft(), 1)

		bTx := testutil.IndexerTx(b.Tx, b, settleHeight+1)
		require.Len(t, f.feed(bTx), 1)

		claims := f.tick()
		require.Len(t, claims.BatchExecutedClaims, 1)
		require.Empty(t, claims.BatchExecutionFailedClaims)

		bTxID := b.TxHash()
		require.Equal(t, bTxID[:], claims.BatchExecutedClaims[0].ObservedTransactionHash)
	})

	t.Run("cancel_b by txid: BEFC", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		f.expectRecord(b)

		require.Len(t, f.feed(testutil.IndexerTx(b.Cancel, b, settleHeight)), 1)

		claims := f.tick()
		require.Len(t, claims.BatchExecutionFailedClaims, 1)
		require.Empty(t, claims.BatchExecutedClaims)
	})

	t.Run("the same as the bridge's last batch: deferred", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		f.bridgeHasLast(b, core.BatchStatusInProgress)

		tx := topUpOnly(b)
		require.Empty(t, f.feed(tx))
		require.Nil(t, f.processed(tx))
		requireNoBatchClaims(t, f.tick())
	})

	t.Run("once F is known: the top-up-only version is an input conflict, the F version executes", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		f.expectRecord(b)

		tx := topUpOnly(b)
		require.Empty(t, f.feed(tx))

		// the indexer store now has the creators: F is the fee change of the settlement of batch 3
		f.lookup[spec.FeeInput.Hash] = &indexer.Tx{TxID: spec.FeeInput.Hash, Height: 50,
			Outputs: []indexer.TxOutput{{PkScript: txbuilder.CancelTagScript(3)}}}
		f.lookup[topUp.Hash] = &indexer.Tx{TxID: topUp.Hash, Height: 10}

		require.Len(t, f.feed(tx), 1)
		requireNoBatchClaims(t, f.tick())
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertBatchInputConflict])

		v := version(t, spec)
		require.Len(t, f.feed(testutil.IndexerTx(v.Tx, v, settleHeight+1)), 1)
		require.Len(t, f.tick().BatchExecutedClaims, 1)
	})
}

// AD-1276 (Codex round 4): with F unknown, an untagged spend of a fee input is deferred, not marked
// processed, and classified once F is known: F spent gives BEFC (or BEC for an exact payout), another
// fee input gives an input conflict.
func TestReceiverUnknownFUntaggedSpendDeferred(t *testing.T) {
	t.Parallel()

	topUp := wire.OutPoint{Hash: chainhash.Hash{0xfa}, Index: 0}
	spec := testutil.DefaultBatchSpec(t, 4)
	spec.ExtraFeeInputs = []wire.OutPoint{topUp}

	// F becomes known: the fee change of the settlement of batch 3
	learnF := func(f *receiverFixture) {
		f.lookup[spec.FeeInput.Hash] = &indexer.Tx{TxID: spec.FeeInput.Hash, Height: 50,
			Outputs: []indexer.TxOutput{{PkScript: txbuilder.CancelTagScript(3)}}}
		f.lookup[topUp.Hash] = &indexer.Tx{TxID: topUp.Hash, Height: 10}
	}

	tests := []struct {
		name  string
		spent wire.OutPoint
		outs  []*wire.TxOut
		check func(t *testing.T, f *receiverFixture, claims *oCore.BridgeClaims)
	}{
		{
			name: "the input turns out to be F: BEFC and the foreign-spend alert", spent: spec.FeeInput,
			outs: []*wire.TxOut{testutil.Receiver(t, 40, 150_000)},
			check: func(t *testing.T, f *receiverFixture, claims *oCore.BridgeClaims) {
				t.Helper()
				require.Len(t, claims.BatchExecutionFailedClaims, 1)
				require.Empty(t, claims.BatchExecutedClaims)
				require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertBatchConflictingSpend])
			},
		},
		{
			name: "the input turns out to be F, an exact payout: BEC", spent: spec.FeeInput, outs: recordReceivers(spec),
			check: func(t *testing.T, _ *receiverFixture, claims *oCore.BridgeClaims) {
				t.Helper()
				require.Len(t, claims.BatchExecutedClaims, 1)
				require.Empty(t, claims.BatchExecutionFailedClaims)
			},
		},
		{
			name: "the input turns out not to be F: input conflict, no claim", spent: topUp,
			outs: []*wire.TxOut{testutil.Receiver(t, 40, 150_000)},
			check: func(t *testing.T, f *receiverFixture, claims *oCore.BridgeClaims) {
				t.Helper()
				requireNoBatchClaims(t, claims)
				require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertBatchInputConflict])
				require.Len(t, f.expectedLeft(), 1)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newReceiverFixture(t)
			b := testutil.NewBatchWithCancel(t, spec)
			f.expectRecord(b)

			tx := spendOf(b, settleHeight, []wire.OutPoint{tc.spent}, tc.outs...)
			require.Empty(t, f.feed(tx))
			require.Nil(t, f.processed(tx), "deferred, not processed")
			requireNoBatchClaims(t, f.tick())
			require.Zero(t, f.alerts[telemetry.BitcoinAlertBatchInputConflict])

			// a new classifier call reads F again
			learnF(f)
			require.Len(t, f.feed(tx), 1)
			tc.check(t, f, f.tick())
		})
	}
}

// AD-1307 with AD-1276: a settlement is claimed only from a tx the indexer confirms at its height.
// A confirmed cancel_b (or b) whose block a deep reorg replaced makes no BEFC (BEC) and settles no
// expected tx until the indexer confirms it again; then it is claimed exactly once.
func TestSettlementOfAReplacedTxWaitsForTheIndexer(t *testing.T) {
	t.Parallel()

	for name, settling := range map[string]func(b *wallet.Batch) *indexer.Tx{
		"cancel_b: BEFC": func(b *wallet.Batch) *indexer.Tx { return testutil.IndexerTx(b.Cancel, b, settleHeight) },
		"b: BEC":         func(b *wallet.Batch) *indexer.Tx { return testutil.IndexerTx(b.Tx, b, settleHeight) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newReceiverFixture(t)
			b := testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, 4))
			expected := f.expectRecord(b)
			tx := settling(b)
			tx.BlockHash = indexer.Hash{0xaa, settleHeight}

			require.Len(t, f.feed(tx), 1)
			require.Len(t, f.unprocessed(), 1)

			// a deep reorg replaced the block of the settlement: the indexer holds another block at
			// its height, without the tx
			f.view.mu.Lock()
			delete(f.view.txs, tx.TxID)
			f.view.blocks[settleHeight] = indexer.Hash{0xbb, settleHeight}
			f.view.mu.Unlock()

			for range 2 {
				requireNoBatchClaims(t, f.tick())
			}

			require.Len(t, f.unprocessed(), 1, "the settlement stays unprocessed, it is not invalidated")
			require.Len(t, f.expectedLeft(), 1, "the expected batch is not settled")
			require.Equal(t, expected.Hash, f.expectedLeft()[0].Hash)

			// the indexer confirms the tx again (mined again at the same height)
			f.view.mu.Lock()
			f.view.txs[tx.TxID] = settleHeight
			f.view.mu.Unlock()

			claims := f.tick()
			require.Equal(t, 1, len(claims.BatchExecutedClaims)+len(claims.BatchExecutionFailedClaims), "claimed once")

			if b.Cancel.TxHash() == tx.TxID {
				require.Len(t, claims.BatchExecutionFailedClaims, 1)
				require.Equal(t, expected.Hash[:], claims.BatchExecutionFailedClaims[0].ObservedTransactionHash)
			} else {
				require.Len(t, claims.BatchExecutedClaims, 1)
				require.Equal(t, expected.Hash[:], claims.BatchExecutedClaims[0].ObservedTransactionHash)
			}

			require.Empty(t, f.expectedLeft(), "the settlement settled the expected batch")
			requireNoBatchClaims(t, f.tick())
		})
	}
}
