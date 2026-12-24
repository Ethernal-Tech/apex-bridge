package telemetry

import (
	"fmt"

	"github.com/hashicorp/go-metrics"
)

const (
	oracleMetricsPrefix    = "oracle"
	batcherMetricsPrefix   = "batcher"
	indexersMetricsPrefix  = "indexers"
	hotWalletMetricsPrefix = "hotwallet"
	relayerMetricsPrefix   = "relayer"
)

func UpdateOracleTxsReceivedCounter(chain string, cnt int) {
	metrics.IncrCounter([]string{oracleMetricsPrefix, "txs_received_counter", chain}, float32(cnt))
}

func UpdateOracleClaimsSubmitCounter(cnt int) {
	metrics.IncrCounter([]string{oracleMetricsPrefix, "claims_submit_counter"}, float32(cnt))
}

func UpdateOracleClaimsSubmitFailedCounter(chain string, cnt int) {
	metrics.IncrCounter([]string{oracleMetricsPrefix, "claims_submit_failed_counter", chain}, float32(cnt))
}

func UpdateOracleClaimsInvalidCounter(chain string, cnt int) {
	metrics.IncrCounter([]string{oracleMetricsPrefix, "claims_invalid_counter", chain}, float32(cnt))
}

func UpdateOracleRefundRequestCounter(chain string, cnt int) {
	if cnt <= 0 {
		return
	}

	metrics.IncrCounter([]string{oracleMetricsPrefix, "refund_request_counter", chain}, float32(cnt))
}

func UpdateOracleRefundRetryCounter(chain string, cnt int) {
	if cnt <= 0 {
		return
	}

	metrics.IncrCounter([]string{oracleMetricsPrefix, "refund_retry_counter", chain}, float32(cnt))
}

func UpdateOracleClaimsInvalidMetaDataCounter(chain string, cnt int) {
	metrics.IncrCounter([]string{oracleMetricsPrefix, "claims_invalid_metadata_counter", chain}, float32(cnt))
}

func UpdateBatcherBatchSubmitSucceeded(chain string, id uint64) {
	metrics.SetGauge([]string{batcherMetricsPrefix, "batch_submit_succeeded", chain}, float32(id))
}

func UpdateBatcherBatchSubmitFailed(chain string, id uint64) {
	metrics.SetGauge([]string{batcherMetricsPrefix, "batch_submit_failed", chain}, float32(id))
}

// UpdateBatcherFeePoolInsufficient records the batch id for which the fee address of a Bitcoin
// chain could not pay the network fee (the batcher waits for a top up).
func UpdateBatcherFeePoolInsufficient(chain string, id uint64) {
	metrics.SetGauge([]string{batcherMetricsPrefix, "fee_pool_insufficient", chain}, float32(id))
}

// UpdateBatcherBitcoinPreviousBatchUnresolved records the id of a Bitcoin batch that Blade has moved
// past but that is still not settled in the confirmed view after several rounds.
func UpdateBatcherBitcoinPreviousBatchUnresolved(chain string, id uint64) {
	metrics.SetGauge([]string{batcherMetricsPrefix, "bitcoin_previous_batch_unresolved", chain}, float32(id))
}

// UpdateBatcherBitcoinSettlementUnexpected records the id of a Bitcoin batch whose fee input was spent
// by a transaction that is not that batch, its cancel or tagged with its id (critical).
func UpdateBatcherBitcoinSettlementUnexpected(chain string, id uint64) {
	metrics.SetGauge([]string{batcherMetricsPrefix, "bitcoin_settlement_unexpected", chain}, float32(id))
}

// UpdateBatcherBitcoinRequiredFeeInputMissing records the id of a Bitcoin batch that cannot be built because
// the fee input it must spend is not in the fee UTXO set (critical).
func UpdateBatcherBitcoinRequiredFeeInputMissing(chain string, id uint64) {
	metrics.SetGauge([]string{batcherMetricsPrefix, "bitcoin_required_fee_input_missing", chain}, float32(id))
}

func UpdateIndexersBlockCounter(chain string, cnt int) {
	metrics.IncrCounter([]string{indexersMetricsPrefix, "block_counter", chain}, float32(cnt))
}

func UpdateIndexersFinalizedBlockCounter(chain string, cnt int) {
	metrics.IncrCounter([]string{indexersMetricsPrefix, "finalized_block_counter", chain}, float32(cnt))
}

// UpdateIndexersBitcoinHeights records the latest confirmed height of a Bitcoin indexer and the
// height of its head view (the newest block the fee statistics cover, at or above the confirmed one).
func UpdateIndexersBitcoinHeights(chain string, confirmed, head int64) {
	metrics.SetGauge([]string{indexersMetricsPrefix, "bitcoin_confirmed_height", chain}, float32(confirmed))
	metrics.SetGauge([]string{indexersMetricsPrefix, "bitcoin_head_height", chain}, float32(head))
}

// UpdateBitcoinBridgeUtxoCount records how many unspent outputs the bridging address of a Bitcoin
// chain has in the confirmed view.
func UpdateBitcoinBridgeUtxoCount(chain string, count int) {
	metrics.SetGauge([]string{batcherMetricsPrefix, "bitcoin_bridge_utxo_count", chain}, float32(count))
}

// UpdateBitcoinBaseRate records the base fee rate, in sat/kvB, the batcher of a Bitcoin chain
// builds its batches with.
func UpdateBitcoinBaseRate(chain string, satPerKvB int64) {
	metrics.SetGauge([]string{batcherMetricsPrefix, "bitcoin_base_rate_sat_per_kvb", chain}, float32(satPerKvB))
}

func UpdateHotWalletState(chain string, typeWallet string, val uint64) {
	stateLow := fmt.Sprintf("%s_%s_low", hotWalletMetricsPrefix, typeWallet)
	stateHigh := fmt.Sprintf("%s_%s_high", hotWalletMetricsPrefix, typeWallet)

	metrics.SetGauge([]string{batcherMetricsPrefix, stateHigh, chain}, float32(val>>32))
	metrics.SetGauge([]string{batcherMetricsPrefix, stateLow, chain}, float32(uint32(val))) //nolint:gosec
}

func UpdateRelayerBalance(chain string, val uint64) {
	metrics.SetGauge([]string{relayerMetricsPrefix, "balance_high", chain}, float32(val>>32))
	metrics.SetGauge([]string{relayerMetricsPrefix, "balance_low", chain}, float32(uint32(val))) //nolint:gosec
}

func UpdateRelayerSendTxFailed(chain string) {
	metrics.IncrCounter([]string{relayerMetricsPrefix, "send_tx_failed_counter", chain}, 1)
}

// UpdateRelayerBitcoinConflict counts a Bitcoin batch whose broadcast was refused because its
// inputs are missing or spent.
func UpdateRelayerBitcoinConflict(chain string) {
	metrics.IncrCounter([]string{relayerMetricsPrefix, "bitcoin_conflict_counter", chain}, 1)
}

// UpdateRelayerBitcoinCancelAssemblyFailed counts a Bitcoin batch whose cancel_b could not be assembled.
func UpdateRelayerBitcoinCancelAssemblyFailed(chain string) {
	metrics.IncrCounter([]string{relayerMetricsPrefix, "bitcoin_cancel_assembly_failed_counter", chain}, 1)
}

// Kinds of the Bitcoin oracle alert counter.
const (
	BitcoinAlertUnknownBridgeSpend   = "unknown_bridge_spend"
	BitcoinAlertBatchTxMismatch      = "batch_txid_mismatch"
	BitcoinAlertIgnoredPayment       = "ignored_payment"
	BitcoinAlertNonRefundableDeposit = "non_refundable_deposit"
	BitcoinAlertUnclassifiableTx     = "unclassifiable_tx"
	BitcoinAlertDeferredBridgeSpend  = "deferred_bridge_spend"
	BitcoinAlertDeferralExpired      = "deferral_expired"
	BitcoinAlertStaleExpectedTx      = "stale_expected_tx"
	BitcoinAlertBlockWaitsForTx      = "block_waits_for_tx"
	BitcoinAlertFeeAddressPayment    = "fee_address_payment"
	// BitcoinAlertForeignRunes counts payments that send another rune than the bridged one.
	BitcoinAlertForeignRunes = "foreign_runes"
	// BitcoinAlertHistoricalBatch counts executed older batches accepted without a txid check.
	BitcoinAlertHistoricalBatch = "historical_batch_unverified"
	// BitcoinAlertBatchAlreadyExecuted counts the tx of the last batch seen after the batch executed.
	BitcoinAlertBatchAlreadyExecuted = "batch_already_executed"
	// BitcoinAlertBatchAlreadyFailed counts the cancel of the last batch seen after the batch failed.
	BitcoinAlertBatchAlreadyFailed = "batch_already_failed"
	// BitcoinAlertBatchConflictingSpend counts confirmed txs that spend the required fee input of an
	// in-flight batch and are neither a version nor a cancel of it; the batch is claimed as failed.
	BitcoinAlertBatchConflictingSpend = "batch_conflicting_spend"
	// BitcoinAlertBatchConflictPaysReceiver counts such txs that also pay a receiver of the batch; no claim.
	BitcoinAlertBatchConflictPaysReceiver = "batch_conflict_pays_receiver"
	// BitcoinAlertBatchInputConflict counts confirmed txs that spend inputs of an in-flight batch other
	// than its required fee input and are not a version of it; no claim.
	BitcoinAlertBatchInputConflict = "batch_input_conflict"
	// BitcoinAlertUnconfirmedTx counts txs above the latest confirmed height handed to the oracle.
	BitcoinAlertUnconfirmedTx = "unconfirmed_tx"
	// BitcoinAlertBatchTagMismatch counts SKYB/SKYC tagged spends whose batch id is not an in-flight batch
	// they settle.
	BitcoinAlertBatchTagMismatch = "batch_tag_mismatch"
	// BitcoinAlertDoubleSettlement counts a second, different settlement of one batch (the batch and its
	// cancel both confirmed, or a batch confirmed after the bridge failed it).
	BitcoinAlertDoubleSettlement = "batch_double_settlement"
)

// UpdateOracleBitcoinAlertCounter counts an event of the Bitcoin oracle that needs attention, by kind.
func UpdateOracleBitcoinAlertCounter(chain, kind string) {
	metrics.IncrCounter([]string{oracleMetricsPrefix, "bitcoin_alert_counter", chain, kind}, 1)
}

// UpdateRelayerBitcoinStuckTx counts an event of the Bitcoin stuck-transaction routine
// (rebroadcast, boost, cancel, wallet_low, fee_cap, replacement_rejected).
func UpdateRelayerBitcoinStuckTx(chain, event string) {
	metrics.IncrCounter([]string{relayerMetricsPrefix, "bitcoin_stuck_tx_" + event + "_counter", chain}, 1)
}
