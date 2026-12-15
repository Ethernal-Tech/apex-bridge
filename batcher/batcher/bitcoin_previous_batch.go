package batcher

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/Ethernal-Tech/apex-bridge/telemetry"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// previousBatch is what batch N needs from the settlement of batch N-1. The zero value (batch 1)
// has no floor for H and no required fee input.
type previousBatch struct {
	// height is the height of the confirmed block with the transaction that settled batch N-1.
	height uint64
	// feeChange is the fee change output of that transaction, which batch N must spend.
	feeChange *provider.Utxo
}

// settledCache is the settlement of batch id, kept because it is confirmed history: the lookup
// (a binary search over UTXO sets) runs once, and later rounds only check with one GetTx that the
// settling transaction is still confirmed at the same height (a reorg below its height drops it).
type settledCache struct {
	id      uint64
	spender chainhash.Hash
	height  int64
	prev    *previousBatch
}

// resolvePreviousBatch finds the transaction that settled batch N-1 in the confirmed view.
//
// Blade only knows the record it confirmed; the chain may have settled the batch with another
// version of it (another H or fee rate, hence another txid, but the same required fee input, see
// GenerateBatchTransaction), or with the cancel. The indexer has no spender lookup, so the spender
// of a fee input of the previous record is found like this:
//
//  1. GetTx gives the height at which the input was created;
//  2. a binary search over GetUTXOsByAddress(feeAddress, h) (the outpoint is there from its creation
//     until a confirmed block spends it) gives the first height at which it is gone;
//  3. the transactions of that block that touch an address of interest (Block.TxIDs, GetTx) are
//     scanned for the one with that input.
//
// Runbook: fee UTXOs are never moved by hand. The batcher chains every batch through the fee change of
// the previous one, so a transaction of the operators (or anyone) that spends a fee UTXO of the
// bridge breaks that chain; the CRITICAL ALERT below means exactly that: a foreign spender of the
// fee input. Stop, find the transaction, and top the fee address up with new UTXOs instead of
// moving the ones that are there.
//
// It returns errBitcoinPreviousBatchNotIndexed while nothing spent the fee inputs yet (counting the
// rounds and escalating when that lasts), and a critical alert when the spender is neither b,
// cancel_b nor a transaction tagged with the batch id.
func (bco *BitcoinChainOperations) resolvePreviousBatch(
	ctx context.Context, chainID string, batchID uint64,
) (*previousBatch, error) {
	last, err := bco.bridge.GetConfirmedBatch(ctx, chainID)
	if err != nil {
		return nil, fmt.Errorf("get the last confirmed batch: %w", err)
	}

	if last == nil || last.ID == 0 {
		if batchID > 1 {
			return nil, fmt.Errorf("%w: batch %d has no confirmed predecessor", errBitcoinPreviousBatchIDMismatch, batchID)
		}

		return &previousBatch{}, nil
	}

	if last.ID+1 != batchID {
		return nil, fmt.Errorf("%w: the last confirmed batch is %d, expected %d",
			errBitcoinPreviousBatchIDMismatch, last.ID, batchID-1)
	}

	previous, err := btcwallet.DecodeBatch(last.RawTransaction)
	if err != nil {
		return nil, fmt.Errorf("decode the previous batch record: %w", err)
	}

	if prev := bco.cachedSettlement(last.ID); prev != nil {
		return prev, nil
	}

	recordFeeAddr, err := previous.Fee.Address(bco.network)
	if err != nil {
		return nil, fmt.Errorf("fee address of the previous record: %w", err)
	}

	spender, err := bco.findSettlement(previous, recordFeeAddr)
	if errors.Is(err, errBitcoinPreviousBatchNotIndexed) {
		// a fee input of the record is not even indexed yet: that is the same wait
		return nil, bco.previousUnresolved(chainID, last.ID, previous, err)
	}

	if err != nil {
		return nil, err
	}

	if spender == nil {
		return nil, bco.previousUnresolved(chainID, last.ID, previous, nil)
	}

	bco.mu.Lock()
	delete(bco.unresolved, last.ID)
	bco.mu.Unlock()

	if !isSettlementOf(spender, previous, last.ID) {
		telemetry.UpdateBatcherBitcoinSettlementUnexpected(chainID, last.ID)
		bco.logger.Error("CRITICAL ALERT: the fee input of the previous Bitcoin batch was spent by a "+
			"transaction that is neither its batch, its cancel nor tagged with its id",
			"batchID", last.ID, "spender", spender.TxID.String(), "height", spender.Height)

		return nil, fmt.Errorf("%w: batch %d, transaction %s", errBitcoinUnexpectedSettlement, last.ID, spender.TxID)
	}

	if spender.Height < 0 {
		return nil, fmt.Errorf("transaction %s has height %d", spender.TxID, spender.Height)
	}

	feeScript := previous.Fee.PkScript() // the record's fee script, see isSettlementOf

	var change *provider.Utxo

	for i, out := range spender.Outputs {
		if !bytes.Equal(out.PkScript, feeScript) {
			continue
		}

		if change != nil {
			return nil, fmt.Errorf("%w: %s has two fee outputs", errBitcoinUnexpectedSettlement, spender.TxID)
		}

		change = &provider.Utxo{
			OutPoint: wire.OutPoint{Hash: spender.TxID, Index: uint32(i)},
			Value:    out.Value, Confirmed: true, BlockHeight: spender.Height,
		}
	}

	if change == nil {
		return nil, fmt.Errorf("%w: %s has no fee output", errBitcoinUnexpectedSettlement, spender.TxID)
	}

	prev := &previousBatch{height: uint64(spender.Height), feeChange: change}

	bco.mu.Lock()
	bco.settled = &settledCache{id: last.ID, spender: spender.TxID, height: spender.Height, prev: prev}
	bco.mu.Unlock()

	return prev, nil
}

// cachedSettlement returns the cached settlement of batch id when its transaction is still confirmed
// at the same height, and drops the cache otherwise.
func (bco *BitcoinChainOperations) cachedSettlement(id uint64) *previousBatch {
	bco.mu.Lock()
	cached := bco.settled
	bco.mu.Unlock()

	if cached == nil || cached.id != id {
		return nil
	}

	tx, err := bco.db.GetTx(cached.spender)
	if err == nil && tx.Height == cached.height {
		return cached.prev
	}

	bco.mu.Lock()
	bco.settled = nil
	bco.mu.Unlock()

	return nil
}

// previousUnresolved records that the previous batch is not settled in the confirmed view and
// escalates once it has stayed so for unresolvedAlertBlocks confirmed blocks: Blade moved on to batch
// N, so its predecessor should be settled in the confirmed view of every validator within a few
// blocks. Rounds are not counted, only the confirmed blocks since it was first seen unsettled.
// cause is the lookup error that found no spender yet (nil when there was simply none).
func (bco *BitcoinChainOperations) previousUnresolved(
	chainID string, prevID uint64, prev *btcwallet.Batch, cause error,
) error {
	point, err := bco.db.GetLatestConfirmedPoint()
	if err != nil {
		return err
	}

	if point == nil {
		return errors.New("the indexer has no confirmed block")
	}

	bco.mu.Lock()

	since, seen := bco.unresolved[prevID]
	if !seen {
		since = point.Height
		bco.unresolved[prevID] = since
	}

	limit := bco.unresolvedAlertBlocks
	bco.mu.Unlock()

	if blocks := point.Height - since; blocks >= limit {
		telemetry.UpdateBatcherBitcoinPreviousBatchUnresolved(chainID, prevID)
		bco.alertOnce("unresolved", prevID, "ALERT: the previous Bitcoin batch is still not settled in the confirmed view",
			"batchID", prevID, "confirmedBlocks", blocks, "txid", prev.TxHash().String())
	}

	if cause != nil {
		return cause
	}

	return fmt.Errorf("%w: batch %d (%s)", errBitcoinPreviousBatchNotIndexed, prevID, prev.TxHash())
}

// isSettlementOf reports whether tx is a transaction Blade expects to settle the batch: the batch, its
// cancel, or another version of it. A version carries the SKYB tag of the batch id and pays the same
// receivers as the record Blade confirmed (the same scripts and amounts, in any order); a cancel
// version carries the SKYC tag and pays no receiver. Outputs to the bridging address (change), to
// the fee address (fee change), the anchor and the tag are not receivers. Anything else, a tag copied
// by a transaction that pays someone else, is not a settlement.
//
// This is a deliberate HARD STOP (agent/05 section 4 and 6.4): only a version with the same receivers
// as the confirmed record is a normal settlement. A version with another receiver set (built from more
// or fewer confirmed transactions), or a consolidation version of the same id, means Blade's accounting
// of what was paid has diverged from the chain: the batcher raises the CRITICAL ALERT and stops, and an
// operator must investigate. How the oracle treats such a batch belongs to the batch-failure task
// (AD-1276).
func isSettlementOf(tx *indexer.Tx, previous *btcwallet.Batch, id uint64) bool {
	// the scripts of the record, not today's: the validator set may have changed since it was built
	bridge, fee := previous.Bridge.PkScript(), previous.Fee.PkScript()

	if tx.TxID == previous.TxHash() || (previous.Cancel != nil && tx.TxID == previous.Cancel.TxHash()) {
		return true
	}

	var tagged, cancelTagged bool

	for _, out := range tx.Outputs {
		if tag, ok := txbuilder.ParseBatchTag(out.PkScript); ok && tag == id {
			tagged = true
		}

		if tag, ok := txbuilder.ParseCancelTag(out.PkScript); ok && tag == id {
			cancelTagged = true
		}
	}

	receivers := func(outputs []receiverOut) map[string]int {
		set := map[string]int{}
		for _, o := range outputs {
			set[fmt.Sprintf("%x/%d", o.script, o.value)]++
		}

		return set
	}

	got := make([]receiverOut, 0, len(tx.Outputs))

	for _, out := range tx.Outputs {
		got = append(got, receiverOut{out.PkScript, out.Value})
	}

	switch {
	case tagged:
		recorded := make([]receiverOut, 0, len(previous.Tx.TxOut))
		for _, out := range previous.Tx.TxOut {
			recorded = append(recorded, receiverOut{out.PkScript, out.Value})
		}

		return maps.Equal(receivers(payoutsOf(got, bridge, fee)), receivers(payoutsOf(recorded, bridge, fee)))
	case cancelTagged:
		return len(payoutsOf(got, bridge, fee)) == 0
	default:
		return false
	}
}

type receiverOut struct {
	script []byte
	value  int64
}

// payoutsOf are the outputs that are neither change to the bridge, change to the fee address, the
// anchor nor a tag: the receivers.
func payoutsOf(outs []receiverOut, bridge, fee []byte) []receiverOut {
	var out []receiverOut

	for _, o := range outs {
		if bytes.Equal(o.script, bridge) || bytes.Equal(o.script, fee) ||
			bytes.Equal(o.script, txbuilder.AnchorScript()) {
			continue
		}

		if _, ok := txbuilder.ParseBatchTag(o.script); ok {
			continue
		}

		if _, ok := txbuilder.ParseCancelTag(o.script); ok {
			continue
		}

		out = append(out, o)
	}

	return out
}

// findSettlement returns the confirmed transaction that spent a fee input of the batch, nil when none
// did yet. Every version of a batch spends the same required fee input, so any of them is found by
// looking at all the fee inputs of this one; two different spenders are an inconsistent view.
func (bco *BitcoinChainOperations) findSettlement(batch *btcwallet.Batch, feeAddr string) (*indexer.Tx, error) {
	var found *indexer.Tx

	for i, in := range batch.Tx.TxIn {
		if batch.Groups[i] != btcwallet.GroupFee {
			continue
		}

		spender, err := bco.findSpender(in.PreviousOutPoint, feeAddr)
		if err != nil {
			return nil, err
		}

		switch {
		case spender == nil:
		case found == nil:
			found = spender
		case found.TxID != spender.TxID:
			bco.logger.Error("CRITICAL ALERT: two transactions spent the fee inputs of the previous Bitcoin batch",
				"first", found.TxID.String(), "second", spender.TxID.String())

			return nil, fmt.Errorf("%w: %s and %s", errBitcoinPreviousBatchConflict, found.TxID, spender.TxID)
		}
	}

	return found, nil
}

// findSpender returns the confirmed transaction that spent the fee address outpoint, nil while it is
// unspent in the confirmed view. See resolvePreviousBatch for how.
func (bco *BitcoinChainOperations) findSpender(op wire.OutPoint, feeAddr string) (*indexer.Tx, error) {
	created, err := bco.db.GetTx(op.Hash)
	if errors.Is(err, indexer.ErrNotFound) {
		return nil, fmt.Errorf("%w: the fee input %s is not indexed", errBitcoinPreviousBatchNotIndexed, op)
	}

	if err != nil {
		return nil, err
	}

	tip, err := bco.db.GetLatestConfirmedPoint()
	if err != nil {
		return nil, err
	}

	if tip == nil {
		return nil, errors.New("the indexer has no confirmed block")
	}

	unspentAt := func(height int64) (bool, error) {
		utxos, err := bco.db.GetUTXOsByAddress(feeAddr, height)
		if err != nil {
			return false, err
		}

		return slices.ContainsFunc(utxos, func(u *indexer.UTXO) bool {
			return u.TxID == op.Hash && u.Vout == op.Index
		}), nil
	}

	if still, err := unspentAt(tip.Height); err != nil || still {
		return nil, err
	}

	// the first height at which the outpoint is no longer unspent
	low, high := created.Height, tip.Height

	for low < high {
		mid := low + (high-low)/2

		still, err := unspentAt(mid)
		if err != nil {
			return nil, err
		}

		if still {
			low = mid + 1
		} else {
			high = mid
		}
	}

	block, err := bco.db.GetConfirmedBlockByHeight(low)
	if err != nil {
		return nil, fmt.Errorf("get block %d: %w", low, err)
	}

	for _, txid := range block.TxIDs {
		tx, err := bco.db.GetTx(txid)
		if err != nil {
			return nil, fmt.Errorf("get tx %s: %w", txid, err)
		}

		for _, in := range tx.Inputs {
			if in.TxID == op.Hash && in.Vout == op.Index {
				return tx, nil
			}
		}
	}

	return nil, fmt.Errorf("the fee input %s was spent in block %d but no indexed transaction of it spends it", op, low)
}

// pinnedFeeInput is the required fee input of the record this batcher built last, for batch batchID.
type pinnedFeeInput struct {
	batchID  uint64
	outPoint wire.OutPoint
}

// pinnedFeeInput returns the required fee input of the last record built for batchID, nil when the
// last record is of another batch (or none was built since the start).
func (bco *BitcoinChainOperations) pinnedFeeInput(batchID uint64) *wire.OutPoint {
	bco.mu.Lock()
	defer bco.mu.Unlock()

	if bco.pinned == nil || bco.pinned.batchID != batchID {
		return nil
	}

	op := bco.pinned.outPoint

	return &op
}

// requiredFeeInput picks the fee input every version of the batch must spend and returns it with
// the other fee UTXOs (as of H), sorted by value, largest first.
//
//   - batch N > 1: the fee change of the transaction that settled batch N-1; when it is not in the UTXO
//     set as of H the round is skipped;
//   - batch 1, once a record of it was built (pinned): the required fee input of that record. Blade keeps
//     the votes of every version, so an earlier version could still reach a quorum; it must conflict
//     with every later one. When the pinned input is not in the UTXO set as of H the round is skipped,
//     as for N > 1: it was spent, or a newer oldest coin would give a version that does not conflict;
//   - batch 1, first record: the oldest confirmed NON-coinbase fee UTXO by (height, txid, vout), which a
//     later top-up never changes. A coinbase coin is never the required input, even a mature one: it
//     would be required only from the block it matures in, so two versions of batch 1 built before and
//     after that block would require different inputs, might not conflict, and could pay out twice
//     (AD-1305). With only coinbase fee coins the fee pool counts as insufficient.
//
// Blade stores a record only once it has a quorum, and the next batch id is then the one after it, so
// while batch 1 is built the only record of it is the one this batcher built last. The pin lives in
// memory: after a restart the first record of batch 1 is chosen again by age.
//
// coinbase holds the outpoints of the coinbase UTXOs in feeUtxos (the immature ones are not there).
func (bco *BitcoinChainOperations) requiredFeeInput(
	prev *previousBatch, feeUtxos []provider.Utxo, coinbase map[wire.OutPoint]bool, pinned *wire.OutPoint,
) (required provider.Utxo, others []provider.Utxo, err error) {
	if len(feeUtxos) == 0 {
		return provider.Utxo{}, nil, fmt.Errorf("%w: the fee address has no UTXO", txbuilder.ErrFeePoolInsufficient)
	}

	var idx int

	if prev.feeChange == nil && pinned != nil {
		prev = &previousBatch{height: prev.height, feeChange: &provider.Utxo{OutPoint: *pinned}}
	}

	if prev.feeChange != nil {
		idx = slices.IndexFunc(feeUtxos, func(u provider.Utxo) bool { return u.OutPoint == prev.feeChange.OutPoint })
		if idx < 0 {
			return provider.Utxo{}, nil, fmt.Errorf("%w: %s is not in the fee UTXO set",
				errBitcoinRequiredFeeInputMissing, prev.feeChange.OutPoint)
		}
	} else {
		idx = -1

		for i, u := range feeUtxos {
			if coinbase[u.OutPoint] {
				continue
			}

			if idx < 0 || oldestFirst(u, feeUtxos[idx]) < 0 {
				idx = i
			}
		}

		if idx < 0 {
			return provider.Utxo{}, nil, fmt.Errorf("%w: the fee address has only coinbase UTXOs",
				txbuilder.ErrFeePoolInsufficient)
		}
	}

	required = feeUtxos[idx]
	others = slices.Concat(feeUtxos[:idx], feeUtxos[idx+1:])

	slices.SortFunc(others, func(a, b provider.Utxo) int {
		if c := cmp.Compare(b.Value, a.Value); c != 0 {
			return c
		}

		return compareOutPoints(a.OutPoint, b.OutPoint)
	})

	return required, others, nil
}

func oldestFirst(a, b provider.Utxo) int {
	if c := cmp.Compare(a.BlockHeight, b.BlockHeight); c != 0 {
		return c
	}

	return compareOutPoints(a.OutPoint, b.OutPoint)
}

// compareOutPoints orders outpoints as the library does: by the txid as displayed (the bytes of
// the hash, reversed), then by index.
func compareOutPoints(a, b wire.OutPoint) int {
	for i := len(a.Hash) - 1; i >= 0; i-- {
		if c := cmp.Compare(a.Hash[i], b.Hash[i]); c != 0 {
			return c
		}
	}

	return cmp.Compare(a.Index, b.Index)
}
