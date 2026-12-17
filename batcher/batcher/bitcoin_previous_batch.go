package batcher

import (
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

	if prev := bco.cachedSettlement(last.ID); prev != nil {
		// a cached spender is confirmed history, but another tx may have spent a fee input of the record
		// since (one that was not indexed yet when the cache was filled): look again, and on any difference
		// drop the cache and resolve from scratch, which ends in the conflict hard stop
		again, err := bco.findSettlement(previous, recordFeeAddr)
		if err == nil && again != nil && again.TxID == bco.cachedSpender() {
			return prev, nil
		}

		bco.dropSettlementCache()

		if errors.Is(err, errBitcoinPreviousBatchConflict) {
			return nil, err
		}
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

	if spender.Height < 0 {
		return nil, fmt.Errorf("transaction %s has height %d", spender.TxID, spender.Height)
	}

	// the very classification the oracle settles the batch with, so that the batcher moves on exactly
	// when the oracle sent its claim
	required, err := bco.previousRequiredFeeInput(previous, last.ID, spender)
	if err != nil {
		return nil, err
	}

	kind := bitcointx.ClassifySettlement(spender, previous, last.ID, required)

	switch kind { //nolint:exhaustive
	case bitcointx.SettledExecuted, bitcointx.SettledCancelled, bitcointx.SettledForeign:
	case bitcointx.UnknownRequired:
		// not even the candidates for F of the previous record can be listed (see previousRequiredFeeInput):
		// the batcher waits for them with the unresolved alert, nothing is guessed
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

func (bco *BitcoinChainOperations) cachedSpender() chainhash.Hash {
	bco.mu.Lock()
	defer bco.mu.Unlock()

	if bco.settled == nil {
		return chainhash.Hash{}
	}

	return bco.settled.spender
}

func (bco *BitcoinChainOperations) dropSettlementCache() {
	bco.mu.Lock()
	bco.settled = nil
	bco.mu.Unlock()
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
	if err == nil && tx.Height == cached.height && tx.BlockHash == cached.block {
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

// previousRequiredFeeInput is F of the previous record, the fee input every version of it spends: the
// one this batcher pinned when it built the record, else what can be derived from the record alone (one
// fee input, or batch 1).
//
// For a batch N > 1 that this batcher did not build (after a restart, or a validator that was down) F
// depends on the settlement of the batch before, whose record the batcher cannot get (the bridge gives
// the last batch's record only). It still has the candidates for F (bitcointx.FeeInputCandidates: the
// oldest fee input and the fee change of a tagged settlement, F is one of them) and the spender found
// through the fee inputs: the spender counts as spending F when it spends a candidate, else the first
// candidate stands for F (so the spend is an input conflict). The oracle settled the batch before the
// bridge moved on to this one, so the batcher only follows it: what it must get right is the spender
// and the F of the next batch, and both come from the spender (nextFeeInput), not from this choice. When
// the candidates cannot be listed (a creator is not in the indexer store yet), F is nil and the spend
// waits (UnknownRequired) until it is.
func (bco *BitcoinChainOperations) previousRequiredFeeInput(
	previous *btcwallet.Batch, id uint64, spender *indexer.Tx,
) (*wire.OutPoint, error) {
	if pinned := bco.pinnedFeeInput(id); pinned != nil {
		return pinned, nil
	}

	f, err := bitcointx.RequiredFeeInput(previous, id, bco.db, nil)
	if err != nil {
		return nil, fmt.Errorf("required fee input of batch %d: %w", id, err)
	}

	if f != nil {
		return f, nil
	}

	candidates, err := bitcointx.FeeInputCandidates(previous, id, bco.db)
	if err != nil {
		return nil, fmt.Errorf("fee input candidates of batch %d: %w", id, err)
	}

	for _, c := range candidates {
		if bitcointx.SpendsOutPoint(spender, c) {
			return &c, nil
		}
	}

	if len(candidates) > 0 {
		return &candidates[0], nil
	}

	return nil, nil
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
//     When the settlement left no such coin (it drained the fee pool), the first top-up confirmed after H.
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
		// The settlement drained the fee pool: no non-coinbase fee coin existed at H, and none ever will
		// (a coin that exists at H stays in that view whatever happens later). The first top-up after H is
		// F then: the first non-coinbase fee coin by (height, txid as displayed, vout) among the confirmed
		// coins, which is the oldest of everything the fee address has, so it is also the oldest fee input
		// of the record of batch id+1 that the oracle uses (every coin from before H is spent). A view that
		// has not confirmed it yet finds none and waits. It is looked up in the latest confirmed block: a
		// coin from after H that is already spent is a fee-key spend outside the batcher, and then F is
		// missing in the build, which is the F-missing alert.
		tip, tipErr := bco.db.GetLatestConfirmedPoint()
		if tipErr != nil {
			return nil, fmt.Errorf("the latest confirmed block, for the fee pool drained by %s: %w", spender.TxID, tipErr)
		}

		if tip != nil && tip.Height > spender.Height {
			utxos, coins, idx, err = bco.oldestFeeCoinAsOf(feeAddr, tip.Height)
			if err != nil {
				return nil, err
			}
		}
	}

	if idx < 0 {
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
