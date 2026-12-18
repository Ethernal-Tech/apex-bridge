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

// settledCache is the settlement of batch id, kept because it is confirmed history: the classification
// and the choice of the next fee input run once. Later rounds check that the settling transaction is
// still confirmed in the same block (a reorg drops it) and, with findSettlement, that no other
// transaction has spent a fee input of the record meanwhile.
type settledCache struct {
	id      uint64
	spender chainhash.Hash
	// block is the block of the settling tx: a reorg that puts it in another block at the same height
	// drops the cache too
	block  chainhash.Hash
	height int64
	prev   *previousBatch
}

// resolvePreviousBatch finds the transaction that settled batch N-1 in the confirmed view.
//
// The bridge creates batch N only after batch N-1 was executed or failed by the claims of the oracle
// (Claims.sol shouldCreateBatch returns false while the current batch block is set, and the block is
// cleared by the BEC or BEFC of the batch), so the previous batch is already settled for the oracle when
// this runs: the batcher follows that settlement, it does not decide it.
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
// bridge breaks that chain. The CRITICAL ALERT below means exactly that: a spender of the fee input
// that the batcher did not build. Batching recovers by itself (nextFeeInput), but both cases need a
// quorum of the fee keys, so: investigate the compromise of the fee keys, rotate them, find the
// transaction, and top the fee address up with new UTXOs instead of moving the ones that are there.
//
// The spender settles the batch when the oracle does (bitcointx.ClassifySettlement): b, cancel_b or a
// tagged version or cancel, but also an untagged exact payout of the receivers, and a foreign spend of
// the required fee input that pays none of them. The last two raise the CRITICAL ALERT (the fee keys
// were used outside the batcher) and batching goes on; see nextFeeInput for the fee input then.
//
// It returns errBitcoinPreviousBatchNotIndexed while nothing spent the fee inputs yet (counting the
// rounds and escalating when that lasts), and a hard stop with a critical alert when the spender does
// not settle the batch for the oracle (it pays only some of the receivers, or spends no required fee
// input): nothing is claimed for it, the batch is still in flight.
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

	recordFeeAddr, err := previous.Fee.Address(bco.network)
	if err != nil {
		return nil, fmt.Errorf("fee address of the previous record: %w", err)
	}

	spender, required, err := bco.locateSettlement(chainID, previous, last.ID, recordFeeAddr)
	if spender == nil {
		// nothing settles it in the confirmed view now: a cached settlement is stale
		bco.mu.Lock()
		bco.settled = nil
		bco.mu.Unlock()
	}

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

	if spender.Height < 0 {
		return nil, fmt.Errorf("transaction %s has height %d", spender.TxID, spender.Height)
	}

	// the settlement was looked up again (the spender of F and the oracle's row can differ from what was
	// cached, a reorg can have moved the tx): the cache only spares the classification and the next F
	if prev := bco.cachedSettlement(last.ID, spender); prev != nil {
		return prev, nil
	}

	// the very classification the oracle settles the batch with, so that the batcher moves on exactly
	// when the oracle sent its claim
	kind := bitcointx.ClassifySettlement(spender, previous, last.ID, required)

	switch kind { //nolint:exhaustive
	case bitcointx.SettledExecuted, bitcointx.SettledCancelled, bitcointx.SettledForeign:
	case bitcointx.UnknownRequired:
		// F of the previous record is not known yet (see previousRequiredFeeInput): the batcher waits for the
		// oracle's settlement of the batch before it with the unresolved alert, nothing is guessed
		return nil, bco.previousUnresolved(chainID, last.ID, previous, fmt.Errorf(
			"%w: batch %d: %s spends a fee input of it but its required fee input cannot be told",
			errBitcoinPreviousBatchNotIndexed, last.ID, spender.TxID))
	default:
		bco.mu.Lock()
		delete(bco.unresolved, last.ID)
		bco.mu.Unlock()

		telemetry.UpdateBatcherBitcoinSettlementUnexpected(chainID, last.ID)
		bco.logger.Error("CRITICAL ALERT: the fee input of the previous Bitcoin batch was spent by a "+
			"transaction that does not settle it for the oracle ("+unsettledReason(kind)+"): Bitcoin batching "+
			"stops, the batch stays in flight",
			"batchID", last.ID, "spender", spender.TxID.String(), "height", spender.Height, "kind", kind.String())

		return nil, fmt.Errorf("%w: batch %d, transaction %s: %s",
			errBitcoinUnexpectedSettlement, last.ID, spender.TxID, kind)
	}

	bco.mu.Lock()
	delete(bco.unresolved, last.ID)
	bco.mu.Unlock()

	// the tx can be signed by the batcher only when it is b, its cancel or a tagged version of it with one
	// fee change; anything else was signed with the fee keys outside the batcher
	if _, ok := bitcointx.NextFeeChange(bitcointx.PreviousSettlement{Batch: previous, Tx: spender}, last.ID); !ok {
		telemetry.UpdateBatcherBitcoinSettlementUnexpected(chainID, last.ID)
		bco.logger.Error("CRITICAL ALERT: the previous Bitcoin batch was settled by a transaction the batcher "+
			"cannot have built (not its batch, its cancel or a version of it tagged with its id and with one "+
			"fee change); batching goes on. Operators: investigate the compromise of the fee keys (see the "+
			"runbook)",
			"batchID", last.ID, "spender", spender.TxID.String(), "height", spender.Height, "kind", kind.String())
	}

	change, err := bco.nextFeeInput(previous, recordFeeAddr, spender, last.ID)
	if err != nil {
		return nil, err
	}

	prev := &previousBatch{height: uint64(spender.Height), feeChange: change}

	bco.mu.Lock()
	bco.settled = &settledCache{
		id: last.ID, spender: spender.TxID, block: spender.BlockHash, height: spender.Height, prev: prev,
	}
	bco.mu.Unlock()

	return prev, nil
}

// cachedSettlement returns the cached settlement of batch id when it is the one of the spender found now:
// the same tx in the same block at the same height. It drops the cache otherwise.
func (bco *BitcoinChainOperations) cachedSettlement(id uint64, spender *indexer.Tx) *previousBatch {
	bco.mu.Lock()
	defer bco.mu.Unlock()

	cached := bco.settled
	if cached == nil || cached.id != id {
		return nil
	}

	if cached.spender == spender.TxID && cached.height == spender.Height && cached.block == spender.BlockHash {
		return cached.prev
	}

	bco.settled = nil

	return nil
}

// locateSettlement finds the tx that settled the previous batch (nil while it is not in the confirmed view)
// and the required fee input F of the previous record (nil when it cannot be told yet).
//
//   - When the oracle of this validator stored the settlement of the batch and its tx is in the confirmed view,
//     that tx is the settlement. It must be the spender of F when F is known: the oracle's row disagreeing with
//     the spender of F is a CRITICAL ALERT and a stop.
//   - Otherwise F is resolved (the pin, the derivation from the record or from the oracle's settlement of the
//     batch before it) and its spender is the settlement. While F is not known nothing is guessed: waits.
//   - The spender of any other fee input of the record, a top-up the fee keys moved outside the batcher, is a
//     CRITICAL ALERT (once per batch) and changes nothing: it does not settle the batch, F decides.
//
// A fee input that is spent only once, by a single tx, cannot have two spenders: no conflict exists for F.
func (bco *BitcoinChainOperations) locateSettlement(
	chainID string, previous *btcwallet.Batch, id uint64, feeAddr string,
) (*indexer.Tx, *wire.OutPoint, error) {
	required, err := bco.previousRequiredFeeInput(chainID, previous, id)
	if err != nil {
		return nil, nil, err
	}

	row, err := bco.oracleSettlement(chainID, id)
	if err != nil {
		return nil, nil, err
	}

	var spender *indexer.Tx

	switch {
	case row != nil:
		spender = row.Tx

		if required != nil {
			fSpender, err := bco.findSpender(*required, feeAddr)
			if err != nil {
				return nil, nil, err
			}

			if fSpender != nil && fSpender.TxID != spender.TxID {
				telemetry.UpdateBatcherBitcoinSettlementUnexpected(chainID, id)
				bco.logger.Error("CRITICAL ALERT: the oracle settled the previous Bitcoin batch with another "+
					"transaction than the one that spent its required fee input in the indexer: Bitcoin batching stops",
					"batchID", id, "spender", fSpender.TxID.String(), "oracle", spender.TxID.String())

				return nil, nil, fmt.Errorf("%w: batch %d, spender of F %s, oracle %s",
					errBitcoinOracleMismatch, id, fSpender.TxID, spender.TxID)
			}
		}
	case required != nil:
		if spender, err = bco.findSpender(*required, feeAddr); err != nil {
			return nil, nil, err
		}
	}

	if err := bco.alertOnOtherFeeSpends(previous, id, feeAddr, spender); err != nil {
		return nil, nil, err
	}

	return spender, required, nil
}

// alertOnOtherFeeSpends raises the CRITICAL ALERT for a tx that is not the settlement and spent a fee input
// of the record. It only watches: it stops nothing and settles nothing.
func (bco *BitcoinChainOperations) alertOnOtherFeeSpends(
	previous *btcwallet.Batch, id uint64, feeAddr string, settlement *indexer.Tx, // nil: none found yet
) error {
	for i, in := range previous.Tx.TxIn {
		if previous.Groups[i] != btcwallet.GroupFee {
			continue
		}

		other, err := bco.findSpender(in.PreviousOutPoint, feeAddr)
		if errors.Is(err, errBitcoinPreviousBatchNotIndexed) {
			continue
		}

		if err != nil {
			return err
		}

		if other != nil && (settlement == nil || other.TxID != settlement.TxID) {
			bco.alertOnce("unexpectedFeeInputSpend", id, "CRITICAL ALERT: unexpected fee input spend: a transaction "+
				"that does not settle the previous Bitcoin batch spent one of its fee inputs (the fee keys were used "+
				"outside the batcher), it is ignored; investigate the compromise of the fee keys",
				"batchID", id, "spender", other.TxID.String(), "input", in.PreviousOutPoint.String())
		}
	}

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

// oracleSettlement is the settlement the oracle of this validator stored for batch id: its record and the
// confirmed tx that settled it. nil when the lookup is not wired, the oracle has no row yet, or the tx is
// not in the indexer store yet.
func (bco *BitcoinChainOperations) oracleSettlement(chainID string, id uint64) (*bitcointx.PreviousSettlement, error) {
	bco.mu.Lock()
	lookup := bco.settlements
	bco.mu.Unlock()

	if lookup == nil || id == 0 {
		return nil, nil
	}

	settled, err := lookup.GetSettledBatch(chainID, id)
	if err != nil {
		return nil, fmt.Errorf("the oracle's settlement of batch %d: %w", id, err)
	}

	if settled == nil || settled.Expected == nil || settled.Processed == nil || len(settled.Expected.Record) == 0 {
		return nil, nil
	}

	record, err := btcwallet.DecodeBatch(settled.Expected.Record)
	if err != nil {
		return nil, fmt.Errorf("the oracle's record of batch %d: %w", id, err)
	}

	tx, err := bco.db.GetTx(chainhash.Hash(settled.Processed.TxID))
	if errors.Is(err, indexer.ErrNotFound) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("the settling tx of batch %d: %w", id, err)
	}

	return &bitcointx.PreviousSettlement{Batch: record, Tx: tx}, nil
}

// previousRequiredFeeInput is F of the previous record, the fee input every version of it spends: what is
// derived from the record alone (one fee input, or batch 1), else from the settlement of the batch before it
// that the oracle stored (the very derivation the oracle settles with, bitcointx.RequiredFeeInput), and the
// one this batcher pinned when it built the record as the fast path.
//
// A batch N > 1 that this batcher did not build (after a restart, or a validator that was down) has no
// record of N-1 settlement in the batcher: the bridge gives the last batch's record only, and no tag-based
// guess is made. When the oracle's settlement is not there (not wired, or not stored yet) F is nil and the
// spend waits (UnknownRequired): liveness only. A pin that differs from what the oracle derives is a
// CRITICAL ALERT and a stop.
func (bco *BitcoinChainOperations) previousRequiredFeeInput(
	chainID string, previous *btcwallet.Batch, id uint64,
) (*wire.OutPoint, error) {
	var before *bitcointx.PreviousSettlement

	if id > 1 {
		var err error

		if before, err = bco.oracleSettlement(chainID, id-1); err != nil {
			return nil, err
		}
	}

	derived, err := bitcointx.RequiredFeeInput(previous, id, bco.db, before)
	if err != nil {
		return nil, fmt.Errorf("required fee input of batch %d: %w", id, err)
	}

	pinned := bco.pinnedFeeInput(id)
	if pinned == nil {
		return derived, nil
	}

	if derived != nil && *derived != *pinned {
		bco.logger.Error("CRITICAL ALERT: the fee input this batcher pinned for the previous Bitcoin batch is not "+
			"the one the oracle derives from its stored settlement: Bitcoin batching stops",
			"batchID", id, "pinned", pinned.String(), "oracle", derived.String())

		return nil, fmt.Errorf("%w: batch %d requires %s, the oracle derives %s",
			errBitcoinOracleMismatch, id, pinned, derived)
	}

	return pinned, nil
}

// nextFeeInput is the fee input batch id+1 must spend, derived from the settling tx of batch id and
// its record, never from a tag alone (the oracle derives the same from what it stored when it settled
// the batch, bitcointx.RequiredFeeInput):
//
//   - the settling tx is b, cancel_b or a tagged version or cancel of the record and has exactly one
//     output to the fee script (bitcointx.NextFeeChange): that output, the fee change;
//   - any other settling tx (an untagged payout, a foreign spend, a tagged one with no fee output or two):
//     the fee change is not trusted, and F is what batch 1 uses, the oldest confirmed non-coinbase UTXO
//     of the fee address, as of the height H of the settling tx (never the later height of the batch being
//     built), so every validator and every version derives the same coin from the indexer's confirmed view.
//     When the settlement left no such coin (it drained the fee pool), the first top-up confirmed after H,
//     also if it was spent since (firstFeeOutputAfter).
//
// Runbook, for the second case: the fee keys were used outside the batcher. The CRITICAL ALERT in
// resolvePreviousBatch is the signal: investigate how a quorum of fee keys signed a transaction the
// batcher did not build. Batching recovers by itself, but the alert is not to be ignored. Do NOT rotate
// the fee keys (the fee address) before the next batch has settled: its F lives at the fee address of
// the record, N+1 is built from the current one, and after a rotation F is missing and the batcher
// stalls (see the F-missing alert in GenerateBatchTransaction). Rotation needs a planned address change.
// If F is spent by a later fee-key tx before the batch is built, no code path recovers: every version of
// the batch must spend F, so batching for the chain stays stopped until an upgrade, as for a partial
// overlap.
func (bco *BitcoinChainOperations) nextFeeInput(
	previous *btcwallet.Batch, feeAddr string, spender *indexer.Tx, id uint64,
) (*provider.Utxo, error) {
	if op, ok := bitcointx.NextFeeChange(bitcointx.PreviousSettlement{Batch: previous, Tx: spender}, id); ok {
		return &provider.Utxo{
			OutPoint: op, Value: spender.Outputs[op.Index].Value, Confirmed: true, BlockHeight: spender.Height,
		}, nil
	}

	utxos, coins, idx, err := bco.oldestFeeCoinAsOf(feeAddr, spender.Height)
	if err != nil {
		return nil, err
	}

	if idx < 0 {
		// The settlement drained the fee pool: no non-coinbase fee coin existed at H. F is then the first
		// non-coinbase output to the fee script that the chain confirmed after H, by (height, txid as
		// displayed, vout), also when it was spent since: it is the oldest fee input of every record of batch
		// id+1 (all pre-H coins are spent), which is the oracle's rule, and it stays F whatever happens to
		// it later. A top-up spent before the batch is built is the missing-F alert, never another coin. A
		// view that has not confirmed a top-up yet waits.
		first, firstErr := bco.firstFeeOutputAfter(previous.Fee.PkScript(), spender.Height)
		if firstErr != nil {
			return nil, firstErr
		}

		if first != nil {
			bco.logger.Warn("the settlement of the previous Bitcoin batch drained the fee pool: the first top-up "+
				"after it is the required fee input of the next batch",
				"batchID", id, "spender", spender.TxID.String(), "feeInput", first.OutPoint.String())

			return first, nil
		}

		return nil, fmt.Errorf("%w: no non-coinbase fee UTXO as of %d to follow the settlement %s of batch %d: "+
			"top up the fee address, the first top-up is the required fee input",
			txbuilder.ErrFeePoolInsufficient, spender.Height, spender.TxID, id)
	}

	bco.logger.Warn("the settlement of the previous Bitcoin batch has no single tagged fee change: "+
		"the oldest fee UTXO as of its height is the required fee input of the next batch",
		"batchID", id, "spender", spender.TxID.String(), "feeInput", coins[idx].OutPoint.String())

	return &provider.Utxo{
		OutPoint: coins[idx].OutPoint, Value: utxos[idx].Value, Confirmed: true, BlockHeight: utxos[idx].Height,
	}, nil
}

// firstFeeOutputAfter scans the confirmed blocks after height, in order, for the first non-coinbase output to
// the fee script, ordered inside a block by (txid as displayed, vout) like every other choice of a fee
// coin. nil when there is none in the confirmed view yet. The indexer keeps the transactions that touch
// the fee address, so a coin that was created and spent since is found too.
func (bco *BitcoinChainOperations) firstFeeOutputAfter(feeScript []byte, height int64) (*provider.Utxo, error) {
	tip, err := bco.db.GetLatestConfirmedPoint()
	if err != nil {
		return nil, fmt.Errorf("the latest confirmed block: %w", err)
	}

	if tip == nil {
		return nil, nil
	}

	for h := height + 1; h <= tip.Height; h++ {
		block, err := bco.db.GetConfirmedBlockByHeight(h)
		if err != nil {
			return nil, fmt.Errorf("confirmed block %d: %w", h, err)
		}

		var first *provider.Utxo

		for _, txid := range block.TxIDs {
			tx, err := bco.db.GetTx(txid)
			if errors.Is(err, indexer.ErrNotFound) || (err == nil && tx.Coinbase) {
				continue
			}

			if err != nil {
				return nil, fmt.Errorf("tx %s of block %d: %w", txid, h, err)
			}

			for i, out := range tx.Outputs {
				if !bytes.Equal(out.PkScript, feeScript) {
					continue
				}

				op := wire.OutPoint{Hash: tx.TxID, Index: uint32(i)}

				if first == nil || bitcointx.CompareOutPoints(op, first.OutPoint) < 0 {
					first = &provider.Utxo{OutPoint: op, Value: out.Value, Confirmed: true, BlockHeight: h}
				}
			}
		}

		if first != nil {
			return first, nil
		}
	}

	return nil, nil
}

// oldestFeeCoinAsOf is the oldest non-coinbase fee coin (bitcointx.OldestFeeCoin) among the UTXOs of the
// address as of the height, with the UTXOs and their coins; idx is -1 when there is none.
func (bco *BitcoinChainOperations) oldestFeeCoinAsOf(
	feeAddr string, height int64,
) ([]*indexer.UTXO, []bitcointx.FeeCoin, int, error) {
	utxos, err := bco.db.GetUTXOsByAddress(feeAddr, height)
	if err != nil {
		return nil, nil, -1, fmt.Errorf("get UTXOs of %s as of %d: %w", feeAddr, height, err)
	}

	coins := make([]bitcointx.FeeCoin, len(utxos))
	for i, u := range utxos {
		coins[i] = bitcointx.FeeCoin{
			OutPoint: wire.OutPoint{Hash: u.TxID, Index: u.Vout}, Height: u.Height, Coinbase: u.Coinbase,
		}
	}

	return utxos, coins, bitcointx.OldestFeeCoin(coins), nil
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
		coins := make([]bitcointx.FeeCoin, len(feeUtxos))
		for i, u := range feeUtxos {
			coins[i] = bitcointx.FeeCoin{OutPoint: u.OutPoint, Height: u.BlockHeight, Coinbase: coinbase[u.OutPoint]}
		}

		idx = bitcointx.OldestFeeCoin(coins)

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

		return bitcointx.CompareOutPoints(a.OutPoint, b.OutPoint)
	})

	return required, others, nil
}

// unsettledReason says in words why the oracle does not settle the batch with such a spend.
func unsettledReason(kind bitcointx.Settlement) string {
	switch kind { //nolint:exhaustive
	case bitcointx.ForeignOverlap:
		return "it pays only some of the receivers of the batch"
	case bitcointx.InputConflict:
		return "it does not spend the required fee input, a version of the batch may still confirm"
	default:
		return "it is no settlement: " + kind.String()
	}
}
