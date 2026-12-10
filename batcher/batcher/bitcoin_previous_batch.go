package batcher

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/telemetry"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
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
// It returns errBitcoinPreviousBatchNotIndexed while nothing spent the fee inputs yet (counting the
// rounds and escalating when that lasts), and a critical alert when the spender is neither b,
// cancel_b nor a transaction tagged with the batch id.
func (bco *BitcoinChainOperations) resolvePreviousBatch(
	ctx context.Context, chainID string, batchID uint64, scripts *bitcointx.BridgeScripts, feeAddr string,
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

	spender, err := bco.findSettlement(previous, feeAddr)
	if err != nil {
		return nil, err
	}

	if spender == nil {
		return nil, bco.previousUnresolved(chainID, last.ID, previous)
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

	feeScript := scripts.Fee.PkScript()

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

	return &previousBatch{height: uint64(spender.Height), feeChange: change}, nil
}

// previousUnresolved counts a round in which the previous batch is not settled and escalates after
// unresolvedAlertRounds of them: Blade moved on to batch N, so its predecessor should be settled in
// the confirmed view of every validator within a few blocks.
func (bco *BitcoinChainOperations) previousUnresolved(chainID string, prevID uint64, prev *btcwallet.Batch) error {
	bco.mu.Lock()
	bco.unresolved[prevID]++
	rounds := bco.unresolved[prevID]
	limit := bco.unresolvedAlertRounds
	bco.mu.Unlock()

	if rounds > limit {
		telemetry.UpdateBatcherBitcoinPreviousBatchUnresolved(chainID, prevID)
		bco.logger.Error("ALERT: the previous Bitcoin batch is still not settled in the confirmed view",
			"batchID", prevID, "rounds", rounds, "txid", prev.TxHash().String())
	}

	return fmt.Errorf("%w: batch %d (%s)", errBitcoinPreviousBatchNotIndexed, prevID, prev.TxHash())
}

// isSettlementOf reports whether tx is the batch, the cancel, or carries the SKYB / SKYC tag of the
// batch id (another version of it, or its consolidation).
func isSettlementOf(tx *indexer.Tx, previous *btcwallet.Batch, id uint64) bool {
	if tx.TxID == previous.TxHash() || (previous.Cancel != nil && tx.TxID == previous.Cancel.TxHash()) {
		return true
	}

	for _, out := range tx.Outputs {
		if tag, ok := txbuilder.ParseBatchTag(out.PkScript); ok && tag == id {
			return true
		}

		if tag, ok := txbuilder.ParseCancelTag(out.PkScript); ok && tag == id {
			return true
		}
	}

	return false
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

// requiredFeeInput picks the fee input every version of the batch must spend and returns it with
// the other fee UTXOs (as of H), sorted by value, largest first.
//
//   - batch N > 1: the fee change of the transaction that settled batch N-1; when it is not in the UTXO
//     set as of H the round is skipped;
//   - batch 1: the oldest confirmed fee UTXO by (height, txid, vout), which a later top-up never
//     changes.
func (bco *BitcoinChainOperations) requiredFeeInput(
	prev *previousBatch, feeUtxos []provider.Utxo,
) (required provider.Utxo, others []provider.Utxo, err error) {
	if len(feeUtxos) == 0 {
		return provider.Utxo{}, nil, fmt.Errorf("%w: the fee address has no UTXO", txbuilder.ErrFeePoolInsufficient)
	}

	var idx int

	if prev.feeChange != nil {
		idx = slices.IndexFunc(feeUtxos, func(u provider.Utxo) bool { return u.OutPoint == prev.feeChange.OutPoint })
		if idx < 0 {
			return provider.Utxo{}, nil, fmt.Errorf("%w: %s is not in the fee UTXO set",
				errBitcoinRequiredFeeInputMissing, prev.feeChange.OutPoint)
		}
	} else {
		for i, u := range feeUtxos {
			if oldestFirst(u, feeUtxos[idx]) < 0 {
				idx = i
			}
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
