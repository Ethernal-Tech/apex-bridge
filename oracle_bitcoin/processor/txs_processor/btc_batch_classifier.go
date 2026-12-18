package processor

import (
	"errors"
	"fmt"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/apex-bridge/telemetry"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

// The batch part of the classifier: which confirmed tx settles which batch (batch_settlement.go has
// the rules). No height and no time ever fails a batch here.

// errUnreachableSettlement is returned for a settlement kind the caller should never pass on.
var errUnreachableSettlement = errors.New("unreachable batch settlement")

// lastBatch is the bridge's last batch for this classifier call.
type lastBatch struct {
	lookup *core.BatchLookup
	b      *inFlightBatch // nil when the bridge has no batch or its record does not decode
}

// loadBatches reads the in-flight batches and the settlements already recorded. A row stored without
// its record (before the record was kept) is upgraded with the record of the bridge when the batch
// is the bridge's last one; until it is, a tagged spend of its id is deferred (legacy).
func (c *classifier) loadBatches() error {
	expectedTxs, err := c.r.db.GetAllExpectedTxs(c.chainID, 0)
	if err != nil {
		return fmt.Errorf("failed to get expected txs: %w", err)
	}

	for _, expected := range expectedTxs {
		b, err := newInFlightBatch(expected)
		if err != nil {
			// the record of the bridge did not decode: only b itself can be recognised, by its txid and
			// the tag of its id (kept when the metadata parsed)
			c.alert(true, telemetry.BitcoinAlertBatchTxMismatch, "the record of an expected batch does not decode",
				"txHash", common.BitcoinTxHashBytesToString(expected.Hash[:]), "err", err)

			fallback := &inFlightBatch{expected: expected}
			if b != nil {
				fallback.id = b.id
			}

			b = fallback
		} else if b.batch == nil {
			b = c.upgradeLegacy(b)
		}

		c.inFlight = append(c.inFlight, b)

		processed, err := c.r.db.GetProcessedTxByInnerActionTxHash(c.chainID, expected.Hash[:])
		if err != nil {
			return fmt.Errorf("failed to get the settlement of an expected tx: %w", err)
		}

		if processed != nil {
			c.settled[expected.Hash] = processed.TxID
		}
	}

	unprocessed, err := c.r.db.GetAllUnprocessedTxs(c.chainID, 0)
	if err != nil {
		return fmt.Errorf("failed to get unprocessed txs: %w", err)
	}

	c.unprocessed = make(map[core.Hash]struct{}, len(unprocessed))

	for _, tx := range unprocessed {
		c.unprocessed[tx.TxID] = struct{}{}

		if tx.InnerActionHash != (core.Hash{}) {
			c.settled[tx.InnerActionHash] = tx.TxID
		}
	}

	return nil
}

// upgradeLegacy replaces a row stored without its record by the bridge's expected tx of the same
// hash (same batch, a new key with the TTL). A row the bridge no longer has as its last batch is
// settled on the bridge already and stays as it is; one that cannot be looked up yet, or whose id
// the bridge's view has not reached yet (it lags), is legacy: a tagged spend of it waits.
func (c *classifier) upgradeLegacy(b *inFlightBatch) *inFlightBatch {
	if c.r.batchLookup == nil {
		c.legacy[b.id] = true

		return b
	}

	lookup, err := c.r.batchLookup.LookupBatch(c.chainID, b.id)
	if err != nil || lookup.Expected == nil || lookup.Expected.Hash != b.expected.Hash {
		c.legacy[b.id] = err != nil || !lookup.Reached

		if err != nil {
			c.r.logger.Warn("Failed to look up the record of an expected batch stored without it",
				"batchId", b.id, "err", err)
		}

		return b
	}

	if err := c.r.db.ReplaceExpectedTx(b.expected, lookup.Expected); err != nil {
		c.r.logger.Warn("Failed to store the record of an expected batch", "batchId", b.id, "err", err)
		c.legacy[b.id] = true

		return b
	}

	upgraded, err := newInFlightBatch(lookup.Expected)
	if err != nil {
		c.legacy[b.id] = true

		return b
	}

	c.r.logger.Info("Expected batch stored without its record upgraded", "batchId", b.id)

	return upgraded
}

// unsettledTouching returns the in-flight batches tx is or spends an input of, skipping a batch that
// another tx settled already: a later batch may spend a bridging UTXO that the record of an earlier
// batch held but the version that executed it did not spend.
func (c *classifier) unsettledTouching(tx *indexer.Tx) []*inFlightBatch {
	var result []*inFlightBatch

	for _, b := range c.inFlight {
		if settler, settled := c.settled[b.expected.Hash]; settled && settler != tx.TxID {
			continue
		}

		if b.touchedBy(tx) {
			result = append(result, b)
		}
	}

	return result
}

// matchInFlight classifies tx against the unsettled in-flight batches it touches; matched is false
// when it settles none of them and conflicts with none the bridge still has in progress. A settlement
// of any of them wins. A conflict that settles nothing (it spends inputs of b but not F, or pays only
// some receivers) counts only for a batch the bridge has not moved past: when this oracle missed the
// settlement of batch N, its expected row stays, and batch N+1 may spend a bridging input that N's
// record held but the version that executed N did not. Such a tx is matched like any other spend
// instead, the bridge's last batch first, so the stale row never swallows the current settlement.
func (c *classifier) matchInFlight(
	btcTx *core.BitcoinTx, tx *indexer.Tx, txHash string,
) (*core.BitcoinTx, outcome, error, bool) {
	var conflicts []*inFlightBatch

	kinds := map[*inFlightBatch]settlement{}

	for _, b := range c.unsettledTouching(tx) {
		if b.batch == nil {
			// a row without its record is matched by txid and tag only
			result, out, err := c.settle(btcTx, tx, txHash, b)

			return result, out, err, true
		}

		kind, err := c.kindOf(tx, b)
		if err != nil {
			c.r.logger.Warn("Failed to tell the required fee input of a batch, deferring the tx",
				"txHash", txHash, "batchId", b.id, "err", err)

			return btcTx, outcomeDeferred, nil, true
		}

		switch kind {
		case settledExecuted, settledCancelled, settledForeign:
			result, out, err := c.claimSettlement(btcTx, tx, txHash, b, kind)

			return result, out, err, true
		default:
			conflicts = append(conflicts, b)
			kinds[b] = kind
		}
	}

	if len(conflicts) == 0 {
		return btcTx, outcomeIgnored, nil, false
	}

	last, err := c.last()
	if err != nil {
		c.r.logger.Warn("Failed to look up the bridge's last batch, deferring a tx that conflicts with a batch",
			"txHash", txHash, "err", err)

		return btcTx, outcomeDeferred, nil, true
	}

	for _, b := range conflicts {
		if !movedPast(last, b) {
			if kinds[b] == unknownRequired {
				return c.deferUnknownRequired(btcTx, txHash, b), outcomeDeferred, nil, true
			}

			result, out, err := c.claimSettlement(btcTx, tx, txHash, b, kinds[b]) // an alert, no claim

			return result, out, err, true
		}

		c.r.logger.Info("A tx conflicts with an expected batch the bridge has settled already, matching it "+
			"like any other spend", "txHash", txHash, "batchId", b.id)
	}

	return btcTx, outcomeIgnored, nil, false
}

// deferUnknownRequired keeps a version or cancel of b in the outbox while F of b is unknown.
func (c *classifier) deferUnknownRequired(btcTx *core.BitcoinTx, txHash string, b *inFlightBatch) *core.BitcoinTx {
	c.r.logger.Warn("A version or cancel of a batch whose required fee input is unknown, deferring it: only "+
		"the batch and its cancel by txid settle it until the input is known",
		"txHash", txHash, "batchId", b.id)

	return btcTx
}

// movedPast reports whether the bridge no longer has b in progress: its last batch is a later one, or
// b itself with a final status. Without an answer about the last batch, b counts as in progress.
func movedPast(last *lastBatch, b *inFlightBatch) bool {
	if last == nil || last.b == nil {
		return false
	}

	return last.b.id > b.id || (last.b.id == b.id && last.lookup.Status != core.BatchStatusInProgress)
}

// last asks the bridge for its last batch once per classifier call.
func (c *classifier) last() (*lastBatch, error) {
	if c.lastCache != nil || c.r.batchLookup == nil {
		return c.lastCache, nil
	}

	lookup, err := c.r.batchLookup.LookupLastBatch(c.chainID)
	if err != nil {
		return nil, err
	}

	result := &lastBatch{lookup: lookup}

	if lookup.Reached && lookup.Expected != nil {
		b, err := newInFlightBatch(lookup.Expected)
		if err != nil {
			c.alert(true, telemetry.BitcoinAlertBatchTxMismatch, "the record of the bridge's last batch does not decode",
				"err", err)
		} else {
			result.b = b
		}
	}

	c.lastCache = result

	return result, nil
}

// required returns F of b, looked up once.
func (c *classifier) required(b *inFlightBatch) error {
	if b.resolved || b.batch == nil {
		return nil
	}

	var lookup core.TxLookup
	if c.r.txLookup != nil {
		lookup = c.r.txLookup
	}

	prev, err := c.previousSettlement(b)
	if err != nil {
		return err
	}

	f, err := bitcointx.RequiredFeeInput(b.batch, b.id, lookup, prev)
	if err != nil {
		return err
	}

	b.required, b.resolved = f, true

	if f == nil {
		c.r.logger.Warn("The required fee input of a batch cannot be told: only a version of it settles it",
			"batchId", b.id)
	}

	return nil
}

// previousSettlement is the record of batch b.id-1 and the tx the oracle settled it with, which the choice
// of F of b depends on (see bitcointx.RequiredFeeInput). It is read from the oracle's own database, so it
// is the same after a restart; nil when b is batch 1 or there is none (the batch was settled before the
// oracle kept the record, or its settling tx is not in the indexer store): F is then unknown, which defers
// a spend of a fee input of b.
func (c *classifier) previousSettlement(b *inFlightBatch) (*bitcointx.PreviousSettlement, error) {
	if b.id <= 1 || c.r.txLookup == nil {
		return nil, nil
	}

	settled, err := c.r.db.GetSettledBatch(c.chainID, b.id-1)
	if err != nil {
		return nil, fmt.Errorf("get the settlement of batch %d: %w", b.id-1, err)
	}

	if settled == nil || len(settled.Expected.Record) == 0 {
		return nil, nil
	}

	record, err := wallet.DecodeBatch(settled.Expected.Record)
	if err != nil {
		return nil, fmt.Errorf("record of batch %d: %w", b.id-1, err)
	}

	tx, err := c.r.txLookup.GetTx(settled.Processed.TxID)
	if errors.Is(err, indexer.ErrNotFound) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("settling tx of batch %d: %w", b.id-1, err)
	}

	return &bitcointx.PreviousSettlement{Batch: record, Tx: tx}, nil
}

// kindOf classifies tx against b. A batch stored without its record is matched by txid and tag.
func (c *classifier) kindOf(tx *indexer.Tx, b *inFlightBatch) (settlement, error) {
	if b.batch == nil {
		if tx.TxID == b.expected.Hash && readTags(tx).OnlyBatch(b.id) {
			return settledExecuted, nil
		}

		return notSettlement, nil
	}

	if err := c.required(b); err != nil {
		return notSettlement, err
	}

	return settlementOf(tx, b.batch, b.id, b.required), nil
}

// settle handles tx, which is b or spends an input of b (b is in flight and not settled yet).
func (c *classifier) settle(
	btcTx *core.BitcoinTx, tx *indexer.Tx, txHash string, b *inFlightBatch,
) (*core.BitcoinTx, outcome, error) {
	kind, err := c.kindOf(tx, b)
	if err != nil {
		c.r.logger.Warn("Failed to tell the required fee input of a batch, deferring the tx",
			"txHash", txHash, "batchId", b.id, "err", err)

		return btcTx, outcomeDeferred, nil
	}

	if b.batch == nil && kind != settledExecuted {
		// an expected tx without its record: the txid is the batch's, the tag is another id
		c.batchMismatch(txHash, readTags(tx).First(), "an expected batch has the same txid and another batch id")

		return btcTx, outcomeIgnored, nil
	}

	return c.claimSettlement(btcTx, tx, txHash, b, kind)
}

// claimSettlement turns a settlement of b by tx into a claim, or into an alert without one.
func (c *classifier) claimSettlement(
	btcTx *core.BitcoinTx, tx *indexer.Tx, txHash string, b *inFlightBatch, kind settlement,
) (*core.BitcoinTx, outcome, error) {
	batchHash := common.BitcoinTxHashBytesToString(b.expected.Hash[:])

	var txType common.BridgingTxType

	switch kind {
	case settledExecuted:
		txType = common.BridgingTxTypeBatchExecution
	case settledCancelled:
		txType = core.BtcTxTypeBatchExecutionFailed
	case settledForeign:
		// F is spent: no version and no cancel of b can confirm any more, so b failed
		c.alert(true, telemetry.BitcoinAlertBatchConflictingSpend,
			"a confirmed tx spends the required fee input of an in-flight batch and is neither a version "+
				"nor a cancel of it. It needs a quorum of the fee keys. The batch can never execute: it is "+
				"claimed as failed",
			"txHash", txHash, "height", tx.Height, "batchId", b.id, "batchTxHash", batchHash)

		txType = core.BtcTxTypeBatchExecutionFailed
	case foreignOverlap:
		c.alert(true, telemetry.BitcoinAlertBatchConflictPaysReceiver,
			"a confirmed tx spends the required fee input of an in-flight batch, is neither a version nor a "+
				"cancel of it and pays some, not all, receivers of the batch. It needs a quorum of the fee keys. "+
				"A failure claim would pay those receivers twice: nothing is claimed, the batch stays in flight. "+
				"No admin action on the contracts closes it today: Bitcoin batching for this chain stops until "+
				"a contract upgrade. Operator action required",
			"txHash", txHash, "height", tx.Height, "batchId", b.id, "batchTxHash", batchHash)

		return btcTx, outcomeIgnored, nil
	case inputConflict:
		c.alert(true, telemetry.BitcoinAlertBatchInputConflict,
			"a confirmed tx spends inputs of an in-flight batch but not its required fee input, and is not "+
				"a version of it. A version of the batch may still confirm: nothing is claimed",
			"txHash", txHash, "height", tx.Height, "batchId", b.id, "batchTxHash", batchHash)

		return btcTx, outcomeIgnored, nil
	default:
		c.alert(true, telemetry.BitcoinAlertUnclassifiableTx, "a tx that touches a batch has no settlement kind",
			"txHash", txHash, "batchId", b.id, "kind", kind.String())

		return nil, outcomeDeferred, fmt.Errorf("%w: tx %s, batch %d, kind %s",
			errUnreachableSettlement, txHash, b.id, kind)
	}

	metadata, err := core.MarshalBtcMetadata(core.BatchExecutedBtcMetadata{
		BridgingTxType: txType, BatchNonceID: b.id,
	})
	if err != nil {
		return btcTx, outcomeDeferred, nil
	}

	c.settled[b.expected.Hash] = tx.TxID

	c.r.logger.Info("Confirmed settlement of a batch",
		"chainID", c.chainID, "batchId", b.id, "settlement", kind.String(), "txHash", txHash,
		"batchTxHash", batchHash, "height", tx.Height)

	btcTx.Metadata = metadata
	// the inner action is the batch the bridge confirmed; TxID is the tx that settled it
	btcTx.InnerActionHash = b.expected.Hash

	return btcTx, outcomeRelevant, nil
}

// classifyControlledSpend handles a tx that spends funds of the bridging or the fee address and
// touches no unsettled in-flight batch of this oracle. The bridge's last batch is checked first:
// the oracle may not have fetched it yet (a late start, a reindex), and the settlement rules apply
// to it whether the tx is tagged or not. Only then do the tags count.
func (c *classifier) classifyControlledSpend(
	btcTx *core.BitcoinTx, tx *indexer.Tx, txHash string, spendsBridge bool,
) (*core.BitcoinTx, outcome, error) {
	last, err := c.last()
	if err != nil {
		c.r.logger.Warn("Failed to look up the bridge's last batch, deferring a spend of bridge or fee UTXOs",
			"txHash", txHash, "err", err)

		return btcTx, outcomeDeferred, nil
	}

	if last != nil && last.b != nil && last.b.touchedBy(tx) {
		return c.settleLast(btcTx, tx, txHash, last)
	}

	tags := readTags(tx)

	if !tags.Any() {
		if spendsBridge {
			c.unknownSpend(tx, txHash, false, 0)

			return btcTx, outcomeIgnored, nil
		}

		// the fee address is the validators' too: what it pays out is never a deposit
		if c.paidToBridge(tx) > 0 {
			c.alert(false, telemetry.BitcoinAlertFeeAddressPayment,
				"a spend of the fee address pays the bridge address, ignoring it", "txHash", txHash)
		}

		return btcTx, outcomeIgnored, nil
	}

	batchID, isCancel, ok := tags.Single()
	if !ok {
		c.tagMismatch(txHash, tags, "more than one batch or cancel tag")

		return btcTx, outcomeIgnored, nil
	}

	if c.legacy[batchID] {
		// the row of this batch has no record yet: the tx cannot be checked, it is looked at again
		c.alert(false, telemetry.BitcoinAlertDeferredBridgeSpend,
			"a tagged spend of a batch whose expected tx has no record yet, waiting for the record",
			"txHash", txHash, "batchId", batchID)

		return btcTx, outcomeDeferred, nil
	}

	for _, b := range c.inFlight {
		if b.id != batchID {
			continue
		}

		if settler, settled := c.settled[b.expected.Hash]; settled && settler != tx.TxID {
			c.doubleSettlement(txHash, b, settler, "the batch is already settled by another tx")

			return btcTx, outcomeIgnored, nil
		}

		c.tagMismatch(txHash, tags, "tagged with the id of an in-flight batch but spends none of its inputs")

		return btcTx, outcomeIgnored, nil
	}

	return c.lookupTagged(btcTx, tx, txHash, batchID, isCancel)
}

// settleLast handles a tx that touches the bridge's last batch, which this oracle has not in flight
// (or has settled already).
func (c *classifier) settleLast(
	btcTx *core.BitcoinTx, tx *indexer.Tx, txHash string, last *lastBatch,
) (*core.BitcoinTx, outcome, error) {
	b := last.b

	kind, err := c.kindOf(tx, b)
	if err != nil {
		return btcTx, outcomeDeferred, nil //nolint:nilerr // the indexer store is asked again with the tx
	}

	if kind == unknownRequired {
		if last.lookup.Status == core.BatchStatusInProgress {
			return c.deferUnknownRequired(btcTx, txHash, b), outcomeDeferred, nil
		}

		// the bridge settled the batch already: nothing is claimed for a version or cancel of it
		c.r.logger.Info("A version or cancel of the last batch, which the bridge has settled, nothing to claim",
			"txHash", txHash, "batchId", b.id, "status", last.lookup.Status)

		return btcTx, outcomeIgnored, nil
	}

	settlesIt := kind == settledExecuted || kind == settledCancelled || kind == settledForeign

	// the order matters: a replay of the settlement the bridge has comes before the double settlement
	// check, and a kind that settles nothing is an alert only, whatever the status
	switch status := last.lookup.Status; {
	case status == core.BatchStatusExecuted && kind == settledExecuted:
		// the batch of this tx is the last one and it is executed: a restart or a reindex shows it again
		c.r.logger.Info("Tx of the last batch, which is already executed on the bridge, nothing to claim",
			"txHash", txHash, "batchId", b.id)
		c.count(telemetry.BitcoinAlertBatchAlreadyExecuted)

		return btcTx, outcomeIgnored, nil
	case status == core.BatchStatusFailed && (kind == settledCancelled || kind == settledForeign):
		c.r.logger.Info("Tx that failed the last batch, which already failed on the bridge, nothing to claim",
			"txHash", txHash, "batchId", b.id)
		c.count(telemetry.BitcoinAlertBatchAlreadyFailed)

		return btcTx, outcomeIgnored, nil
	case status != core.BatchStatusInProgress && settlesIt:
		c.doubleSettlement(txHash, b, core.Hash{}, fmt.Sprintf(
			"a %s settlement of a batch whose status on the bridge is %d", kind, status))

		return btcTx, outcomeIgnored, nil
	case !settlesIt:
		return c.claimSettlement(btcTx, tx, txHash, b, kind) // an alert, no claim
	}

	if settler, settled := c.settled[b.expected.Hash]; settled {
		if settler != tx.TxID {
			c.doubleSettlement(txHash, b, settler, "this oracle already settled the batch with another tx")
		}

		return btcTx, outcomeIgnored, nil
	}

	processed, err := c.r.db.GetProcessedTxByInnerActionTxHash(c.chainID, b.expected.Hash[:])
	if err != nil {
		return btcTx, outcomeDeferred, nil //nolint:nilerr // the tx is looked at again
	}

	if processed != nil {
		if processed.TxID != tx.TxID {
			c.doubleSettlement(txHash, b, processed.TxID, "this oracle already claimed another settlement of the batch")
		}

		return btcTx, outcomeIgnored, nil
	}

	// the state processor matches the settlement to its expected tx: store it (deduplicated by hash)
	if err := c.r.db.AddExpectedTxs([]*core.BridgeExpectedBitcoinTx{b.expected}); err != nil {
		c.r.logger.Warn("Failed to store the expected tx of a batch, deferring the tx",
			"txHash", txHash, "batchId", b.id, "err", err)

		return btcTx, outcomeDeferred, nil
	}

	c.inFlight = append(c.inFlight, b)

	return c.claimSettlement(btcTx, tx, txHash, b, kind)
}

// lookupTagged handles a tagged spend whose batch id is not in flight here and that does not touch
// the bridge's last batch: it settles nothing, so nothing is ever credited for it.
func (c *classifier) lookupTagged(
	btcTx *core.BitcoinTx, tx *indexer.Tx, txHash string, batchID uint64, isCancel bool,
) (*core.BitcoinTx, outcome, error) {
	if c.r.batchLookup == nil {
		return c.deferTagged(btcTx, tx, txHash, batchID, false)
	}

	lookup, err := c.r.batchLookup.LookupBatch(c.chainID, batchID)
	if err != nil {
		// the bridge cannot be reached: keep the tx, it is looked at again
		c.r.logger.Warn("Failed to look up the batch of a tagged spend, deferring it",
			"txHash", txHash, "batchId", batchID, "err", err)

		return btcTx, outcomeDeferred, nil
	}

	switch {
	case !lookup.Reached:
		return c.deferTagged(btcTx, tx, txHash, batchID, true)
	case lookup.Expected == nil:
		return c.olderBatch(btcTx, txHash, batchID, isCancel, lookup.Status)
	default:
		c.tagMismatch(txHash, readTags(tx), "tagged with the id of the bridge's last batch but spends none of its inputs")

		return btcTx, outcomeIgnored, nil
	}
}

// olderBatch handles a tagged spend for a batch older than the bridge's last one. Its record is not
// available, so the tx cannot be verified; nothing is ever claimed for it.
func (c *classifier) olderBatch(
	btcTx *core.BitcoinTx, txHash string, batchID uint64, isCancel bool, status uint8,
) (*core.BitcoinTx, outcome, error) {
	switch {
	case status == core.BatchStatusExecuted && !isCancel,
		status == core.BatchStatusFailed && isCancel:
		// KNOWN GAP (accepted as a follow-up): the bridge API gives the raw tx of the last batch only,
		// so for an older batch the txid of this tx is NOT verified. A spend of bridge UTXOs that
		// replays the tag of an old settled batch would be dropped here with a warning. Planned fix:
		// verify the tx through the claim votes in ClaimsHelper, that is
		// numberOfVotes(keccak256(abi.encode("BEC"|"BEFC", {0, batchID, chainIdNum, txid}))) >= quorum.
		c.alert(false, telemetry.BitcoinAlertHistoricalBatch,
			"a tagged spend for an older batch the bridge already settled, nothing to claim",
			"txHash", txHash, "batchId", batchID, "cancel", isCancel, "status", status)
	case status == core.BatchStatusExecuted || status == core.BatchStatusFailed:
		// a cancel of an executed batch, or a batch tx of a failed one: both cannot happen on one chain
		c.alert(true, telemetry.BitcoinAlertDoubleSettlement,
			"a tagged spend contradicts how the bridge settled an older batch: its receivers may be paid twice",
			"txHash", txHash, "batchId", batchID, "cancel", isCancel, "status", status)
	default:
		c.batchMismatch(txHash, batchID, "an older batch that is not settled on the bridge")
	}

	return btcTx, outcomeIgnored, nil
}

// deferTagged keeps a tagged spend whose batch id the bridge has not reached for
// DeferredBatchTxMaxBlocks confirmed blocks; the confirmed blocks submitter waits for it meanwhile.
// This is the only height comparison of the batch path, and it cannot fail a batch: it only drops a
// tx that settles no batch. The drop is decided only on a fresh answer of the bridge in this same
// call (checked, when true: the id is not reached, and the tx touches neither the bridge's last batch
// nor an in-flight one, so it spends no required fee input of a batch the bridge has). Without a
// bridge to ask, the tx is never dropped.
func (c *classifier) deferTagged(
	btcTx *core.BitcoinTx, tx *indexer.Tx, txHash string, batchID uint64, checked bool,
) (*core.BitcoinTx, outcome, error) {
	maxBlocks := int64(c.config.DeferredBatchTxMaxBlocksOrDefault()) //nolint:gosec

	if checked && c.latestHeight-tx.Height >= maxBlocks {
		c.alert(true, telemetry.BitcoinAlertDeferralExpired,
			"a spend of bridge UTXOs carries a batch id the bridge never reached, it is not a batch of the bridge",
			"txHash", txHash, "batchId", batchID, "height", tx.Height, "latestConfirmedHeight", c.latestHeight)

		return btcTx, outcomeIgnored, nil
	}

	c.alert(false, telemetry.BitcoinAlertDeferredBridgeSpend,
		"a spend of bridge UTXOs for a batch the bridge has not reached yet, waiting for it",
		"txHash", txHash, "batchId", batchID, "height", tx.Height, "latestConfirmedHeight", c.latestHeight)

	return btcTx, outcomeDeferred, nil
}

func (c *classifier) unknownSpend(tx *indexer.Tx, txHash string, tagged bool, batchID uint64) {
	c.alert(true, telemetry.BitcoinAlertUnknownBridgeSpend,
		"unknown spend of bridge UTXOs. It needs a quorum of validators, the bridge keys may be compromised",
		"txHash", txHash, "height", tx.Height, "batchTagged", tagged, "batchId", batchID)
}

// batchMismatch is the alert that needs an operator (the oracle itself goes on). A batch id that
// the bridge has with another transaction means a batch was executed that the bridge did not
// build, or the bridge state and the chain disagree.
func (c *classifier) batchMismatch(txHash string, batchID uint64, reason string) {
	c.alert(true, telemetry.BitcoinAlertBatchTxMismatch,
		"ALERT, operator action required; the oracle does not stop: a spend of bridge UTXOs carries the "+
			"tag of a batch but is not the transaction of that batch",
		"txHash", txHash, "batchId", batchID, "reason", reason)
}

// tagMismatch is the alert for a SKYB/SKYC tagged spend that settles no in-flight batch: it is
// never credited.
func (c *classifier) tagMismatch(txHash string, tags txTags, reason string) {
	c.alert(true, telemetry.BitcoinAlertBatchTagMismatch,
		"a spend of bridge or fee UTXOs carries a batch or cancel tag but settles no in-flight batch, "+
			"nothing is claimed",
		"txHash", txHash, "batchTags", tags.Batch, "cancelTags", tags.Cancel, "reason", reason)
}

// doubleSettlement is the alert for a second, different settlement of one batch. On one chain the
// batch and its cancel cannot both confirm; both seen means a reorg deeper than the confirmation
// depth or a wrong view of the chain. The first settlement stands; nothing is claimed for this one.
func (c *classifier) doubleSettlement(txHash string, b *inFlightBatch, first core.Hash, reason string) {
	c.alert(true, telemetry.BitcoinAlertDoubleSettlement,
		"a second settlement of a batch was confirmed, nothing is claimed for it; check for a deep reorg",
		"txHash", txHash, "batchId", b.id, "batchTxHash", common.BitcoinTxHashBytesToString(b.expected.Hash[:]),
		"firstSettlement", common.BitcoinTxHashBytesToString(first[:]), "reason", reason)
}

// known reports whether the oracle stored the tx already: processed, or waiting for its claim.
func (c *classifier) known(txID core.Hash) (bool, error) {
	if _, ok := c.unprocessed[txID]; ok {
		return true, nil
	}

	processed, err := c.r.db.GetProcessedTx(oCore.DBTxID{ChainID: c.chainID, DBKey: txID[:]})
	if err != nil {
		return false, fmt.Errorf("failed to check whether tx %x is processed: %w", txID, err)
	}

	return processed != nil, nil
}
