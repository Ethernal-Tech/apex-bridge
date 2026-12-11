package processor

import (
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	successtxprocessors "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/processor/tx_processors/success"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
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
	f.state = NewBtcStateProcessor(f.t.Context(), f.cfg, f.db, f.procs, f.logger)
}

func (f *receiverFixture) halt() *core.BatchSettlementHalt {
	f.t.Helper()

	halt, err := f.db.GetBatchSettlementHalt(common.ChainIDStrBitcoin)
	require.NoError(f.t, err)

	return halt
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

func TestSettlementOf(t *testing.T) {
	t.Parallel()

	spec := testutil.DefaultBatchSpec(t, 4)
	b := testutil.NewBatchWithCancel(t, spec)
	v := version(t, spec)

	otherInputs := spec
	otherInputs.BridgingInputs = []wire.OutPoint{{Hash: chainhash.Hash{0xb2}, Index: 3}}
	vOtherInputs := testutil.NewBatchWithCancel(t, otherInputs)

	fewerReceivers := spec
	fewerReceivers.Receivers = spec.Receivers[:1]
	fewerReceivers.BridgeChange += spec.Receivers[1].Value
	vFewer := testutil.NewBatchWithCancel(t, fewerReceivers)

	feeChange := wire.NewTxOut(150_000, b.Fee.PkScript())
	user := testutil.Receiver(t, 40, 100_000)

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
		{"a version with fewer receivers", testutil.IndexerTx(vFewer.Tx, b, settleHeight), conflictingSpend},
		{
			"a cancel-tagged tx that pays a receiver",
			spendOf(b, settleHeight, []wire.OutPoint{spec.FeeInput}, user,
				wire.NewTxOut(0, txbuilder.CancelTagScript(4))), conflictingSpend,
		},
		{
			"an untagged spend of the fee input",
			spendOf(b, settleHeight, []wire.OutPoint{spec.FeeInput}, feeChange), conflictingSpend,
		},
		{
			"an untagged spend of a bridging input",
			spendOf(b, settleHeight, spec.BridgingInputs, user), conflictingSpend,
		},
		{
			"a cancel of another batch id",
			spendOf(b, settleHeight, []wire.OutPoint{spec.FeeInput}, feeChange,
				wire.NewTxOut(0, txbuilder.CancelTagScript(5))), conflictingSpend,
		},
		{
			"a tx that spends no input of b",
			spendOf(b, settleHeight, []wire.OutPoint{{Hash: chainhash.Hash{0x77}}}, feeChange,
				wire.NewTxOut(0, txbuilder.CancelTagScript(4))), notSettlement,
		},
	}

	for _, tc := range tests {
		require.Equal(t, tc.want, settlementOf(tc.tx, b, 4), tc.name)
	}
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

		// the indexer offers the cancel again (a reindex): nothing new
		require.Len(t, f.feed(cancel), 1)
		requireNoBatchClaims(t, f.tick())

		// restart while the bridge still has the batch in progress (the BEFC quorum is not reached)
		f.restart()
		f.bridgeHasLast(b, core.BatchStatusInProgress)
		require.Len(t, f.feed(cancel), 1)
		requireNoBatchClaims(t, f.tick())

		// and after the bridge failed the batch
		f.bridgeHasLast(b, core.BatchStatusFailed)
		require.Len(t, f.feed(cancel), 1)
		requireNoBatchClaims(t, f.tick())
		require.Nil(t, f.halt())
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
		require.Nil(t, f.halt())
	})

	// both b and cancel_b reached the oracle (a wrong view of the chain): b came first and stands
	t.Run("b and its cancel both seen, b first: BEC and no BEFC", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, 4))
		f.expectRecord(b)

		require.Len(t, f.feed(testutil.IndexerTx(b.Tx, b, settleHeight), testutil.IndexerTx(b.Cancel, b, settleHeight)), 2)

		claims := f.tick()
		require.Len(t, claims.BatchExecutedClaims, 1)
		require.Empty(t, claims.BatchExecutionFailedClaims)
		require.Contains(t, f.logs.String(), "batch_double_settlement")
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
		require.Contains(t, f.logs.String(), "batch_double_settlement")
	})

	// the bridge failed the batch, then a version of it confirmed: the payout must not be repeated
	t.Run("a version of a batch the bridge failed: critical alert, no claim", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, 4))
		f.bridgeHasLast(b, core.BatchStatusFailed)

		require.Len(t, f.feed(testutil.IndexerTx(b.Tx, b, settleHeight)), 1)
		requireNoBatchClaims(t, f.tick())
		require.Contains(t, f.logs.String(), "batch_double_settlement")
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

		f.feed(testutil.IndexerTx(v.Tx, v, settleHeight), testutil.IndexerTx(next.Tx, next, settleHeight+1))

		require.Nil(t, f.halt())
		require.Len(t, f.tick().BatchExecutedClaims, 1)
	})
}

func TestReceiverNoTimeBasedFailure(t *testing.T) {
	t.Parallel()

	f := newReceiverFixture(t)
	b := testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, 4))
	expected := f.expectRecord(b)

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
	require.Contains(t, f.logs.String(), "was not settled on chain") // only a warning
}

func TestReceiverConflictingSpendHalts(t *testing.T) {
	t.Parallel()

	spec := testutil.DefaultBatchSpec(t, 4)

	cases := map[string]func(t *testing.T, b *wallet.Batch) *indexer.Tx{
		"an untagged spend of the fee input": func(t *testing.T, b *wallet.Batch) *indexer.Tx {
			t.Helper()

			return spendOf(b, settleHeight, []wire.OutPoint{spec.FeeInput}, testutil.Receiver(t, 40, 150_000))
		},
		"a batch-tagged spend that pays other receivers": func(t *testing.T, b *wallet.Batch) *indexer.Tx {
			t.Helper()

			return spendOf(b, settleHeight, append([]wire.OutPoint{spec.FeeInput}, spec.BridgingInputs...),
				testutil.Receiver(t, 40, 900_000), wire.NewTxOut(0, txbuilder.BatchTagScript(4)))
		},
	}

	for name, conflicting := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newReceiverFixture(t)
			b := testutil.NewBatchWithCancel(t, spec)
			expected := f.expectRecord(b)
			tx := conflicting(t, b)

			require.Len(t, f.feed(tx), 1)
			require.Empty(t, f.unprocessed())
			requireNoBatchClaims(t, f.tick())
			require.Contains(t, f.logs.String(), "CRITICAL ALERT")
			require.Contains(t, f.logs.String(), "conflicting_batch_spend")

			halt := f.halt()
			require.NotNil(t, halt)
			require.Equal(t, uint64(4), halt.BatchID)
			require.Equal(t, expected.Hash, halt.BatchHash)
			require.Equal(t, core.Hash(tx.TxID), halt.SpenderTxID)

			// the halt withholds every later settlement of the chain, also after a restart
			f.restart()

			v := version(t, spec)
			require.Len(t, f.feed(testutil.IndexerTx(v.Cancel, v, settleHeight+1)), 1)
			requireNoBatchClaims(t, f.tick())
			require.Contains(t, f.logs.String(), "batch_settlement_withheld")
			require.Len(t, f.expectedLeft(), 1) // the batch stays in flight
		})
	}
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
		require.Contains(t, f.logs.String(), "batch_tag_mismatch")
		require.Len(t, f.expectedLeft(), 1)
		require.Nil(t, f.halt())
	})

	t.Run("a cancel tag of the bridge's last batch that spends none of its inputs", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		f.bridgeHasLast(b, core.BatchStatusInProgress)

		tx := spendOf(b, settleHeight, otherFeeUtxo, feeChangeOf(b), wire.NewTxOut(0, txbuilder.CancelTagScript(4)))

		require.Len(t, f.feed(tx), 1)
		requireNoBatchClaims(t, f.tick())
		require.Contains(t, f.logs.String(), "batch_tag_mismatch")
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
		require.Contains(t, f.logs.String(), "batch_double_settlement")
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
		require.Contains(t, f.logs.String(), "deferral_expired")
	})

	t.Run("two tags", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		b := testutil.NewBatchWithCancel(t, spec)
		tx := spendOf(b, settleHeight, otherFeeUtxo, feeChangeOf(b),
			wire.NewTxOut(0, txbuilder.CancelTagScript(4)), wire.NewTxOut(0, txbuilder.BatchTagScript(4)))

		require.Len(t, f.feed(tx), 1)
		requireNoBatchClaims(t, f.tick())
		require.Contains(t, f.logs.String(), "batch_tag_mismatch")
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
