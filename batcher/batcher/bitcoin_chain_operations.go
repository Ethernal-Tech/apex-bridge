package batcher

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"

	"github.com/Ethernal-Tech/apex-bridge/batcher/core"
	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	btcoracle "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/telemetry"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/Ethernal-Tech/cardano-infrastructure/secrets"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"
)

var (
	_ core.ChainOperations = (*BitcoinChainOperations)(nil)

	// errBitcoinFeeBlockNotOnBestChain means the block the fee rate was taken from is not the block
	// of our own node's best chain at that height (a reorg of the head). The round is skipped: a
	// validator that signed under another block would not reach the quorum anyway.
	errBitcoinFeeBlockNotOnBestChain = errors.New("fee reference block is not on the best chain")
	// errBitcoinFeePoolInsufficient means the fee address cannot pay the network fee of the batch
	// and of its cancel. The batcher waits until it is topped up, and alerts.
	errBitcoinFeePoolInsufficient = errors.New("bitcoin fee pool is insufficient, waiting for a top up")
	// errBitcoinPreviousBatchNotIndexed means the transaction that settled the previous batch (the
	// batch or its cancel) is not in the confirmed view yet: the UTXO set would not contain its
	// change. Transient.
	errBitcoinPreviousBatchNotIndexed = errors.New("the previous batch is not in the confirmed view yet")
	// errBitcoinPreviousBatchIDMismatch means the last batch Blade confirmed is not batch N-1.
	errBitcoinPreviousBatchIDMismatch = errors.New("the last confirmed batch is not the predecessor")
	// errBitcoinPreviousBatchConflict means more than one transaction spent the fee inputs of the
	// previous batch: the confirmed view is inconsistent.
	errBitcoinPreviousBatchConflict = errors.New("several transactions spent the previous batch's fee inputs")
	// errBitcoinUnexpectedSettlement means the transaction that spent the fee input of the previous
	// batch is neither its b, its cancel_b nor a transaction that carries the tag of that batch.
	errBitcoinUnexpectedSettlement = errors.New("the previous batch's fee input was spent by an unknown transaction")
	// errBitcoinOracleMismatch means what this batcher holds (its pin, or the spender it found) differs
	// from the settlement the oracle of the same validator stored: nothing is built until it is looked at.
	errBitcoinOracleMismatch = errors.New("the batcher and the oracle disagree on the previous batch's settlement")
	// errBitcoinRequiredFeeInputMissing means the fee change of the previous batch (the input batch N
	// must spend) is not in the UTXO set as of H; the round is skipped.
	errBitcoinRequiredFeeInputMissing = errors.New("the fee input the batch must spend is not available")
)

// BitcoinIndexerStore is the part of the Bitcoin indexer database the batcher reads: the confirmed
// view (UTXO set as of a height, transactions) and the fee statistics of the head view.
type BitcoinIndexerStore interface {
	indexer.StorageHandler
	indexer.FeeStatsStorage
}

// bitcoinFeeRateSource is indexer.FeeRateSource as the batcher uses it.
type bitcoinFeeRateSource interface {
	Reference(ctx context.Context) (*indexer.FeeReference, error)
}

// bitcoinChainSource is the node the fee reference is checked against.
type bitcoinChainSource interface {
	GetBlockHash(ctx context.Context, height int64) (chainhash.Hash, error)
}

// BitcoinChainOperations builds, signs and submits the batches of a Bitcoin chain.
//
// Every validator must build the same batch (b and its pre-signed cancel_b, one record) from the
// same view of the chain, so a batch depends only on:
//
//   - the confirmed view of the indexer as of the reference height H (UTXOs, previous batch),
//   - the fee rate of the head block H_fee, which decides the fee and nothing else,
//   - the confirmed transactions from Blade,
//   - the chain configuration (all IDENTICAL fields of bitcointx.BitcoinChainConfig).
type BitcoinChainOperations struct {
	config           *bitcointx.BitcoinChainConfig
	network          btccommon.Network
	chainIDConverter *common.ChainIDConverter
	wallet           *btcwallet.Wallet
	db               BitcoinIndexerStore
	feeSource        bitcoinFeeRateSource
	chain            bitcoinChainSource
	bridge           eth.IBridgeSmartContract
	gasLimiter       eth.GasLimitHolder
	minFeeSats       int64
	logger           hclog.Logger

	// mu guards the fields below
	mu sync.Mutex
	// lastRecord is the record GenerateBatchTransaction built last: the only one that is signed
	lastRecord []byte
	// pinned is the required fee input of the record built last, with its batch id. Every later
	// version of batch 1 must spend it too (see requiredFeeInput)
	pinned *pinnedFeeInput
	// alerted holds the last batch id each kind of ALERT was logged for, so a stuck batch alerts once
	alerted map[string]uint64
	// unresolved holds, per previous batch id, the confirmed tip height at which it was first found
	// unsettled; unresolvedAlertBlocks is the number of confirmed blocks after which it escalates
	unresolved            map[uint64]int64
	unresolvedAlertBlocks int64
	// settled caches the settlement of the previous batch, which is confirmed history
	settled *settledCache
	// settlements is the oracle's store of settled batches (nil: not wired, see SetSettledBatchLookup)
	settlements BitcoinSettledBatchLookup
}

// BitcoinSettledBatchLookup is the read-only part of the Bitcoin oracle's database the batcher needs: the
// settlement the oracle of the same validator stored for a batch (its record and the settling tx), nil when
// there is none yet. It is the authority for the required fee input of a batch the batcher did not build
// itself (after a restart): the bridge creates batch N only after the oracle quorum settled N-1, so the
// local oracle has it or will have it soon, and the batcher waits for it, never guesses.
type BitcoinSettledBatchLookup interface {
	GetSettledBatch(chainID string, batchID uint64) (*btcoracle.SettledBatch, error)
}

// SettledBatchLookup is what SetSettledBatchLookup set, nil when none.
func (bco *BitcoinChainOperations) SettledBatchLookup() BitcoinSettledBatchLookup {
	bco.mu.Lock()
	defer bco.mu.Unlock()

	return bco.settlements
}

// SetSettledBatchLookup sets the oracle's settlements the batcher follows after a restart. Without it
// (nil) a batch whose required fee input cannot be derived from its own record waits.
func (bco *BitcoinChainOperations) SetSettledBatchLookup(l BitcoinSettledBatchLookup) {
	bco.mu.Lock()
	defer bco.mu.Unlock()

	bco.settlements = l
}

// bitcoinUnresolvedAlertBlocks is how many confirmed blocks the previous batch may stay unsettled
// before the batcher escalates with a distinct alert and metric. Rounds do not count: a validator
// that polls every few seconds would escalate within one block.
const bitcoinUnresolvedAlertBlocks = 3

func NewBitcoinChainOperations(
	jsonConfig json.RawMessage,
	chainIDConverter *common.ChainIDConverter,
	db BitcoinIndexerStore,
	secretsManager secrets.SecretsManager,
	chainID string,
	bridge eth.IBridgeSmartContract,
	logger hclog.Logger,
) (*BitcoinChainOperations, error) {
	cfg, err := bitcointx.NewBitcoinChainConfig(jsonConfig)
	if err != nil {
		return nil, err
	}

	network, err := cfg.ParsedNetwork()
	if err != nil {
		return nil, err
	}

	wallet, err := bitcointx.LoadBatcherBitcoinWallet(secretsManager, chainID)
	if err != nil {
		return nil, err
	}

	// MaxFeeRate of the node client is in sat/vB. It only has to admit every rate the fee reference
	// can give.
	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		URL:        cfg.NodeRPC.URL,
		User:       cfg.NodeRPC.User,
		Password:   cfg.NodeRPC.Password,
		CookieFile: cfg.NodeRPC.CookieFile,
		Network:    network,
		MaxFeeRate: provider.FeeRate(float64(cfg.FeeRate.MaxFeeRateSatPerKvB) / 1000), //nolint:mnd
	})
	if err != nil {
		return nil, fmt.Errorf("bitcoin node client: %w", err)
	}

	feeSource, err := indexer.NewFeeRateSource(db, client, indexer.FeeRateConfig{
		HeightRoundingThreshold: cfg.FeeRate.HeightRoundingThreshold,
		TipOffset:               cfg.FeeRate.TipOffset,
		NoBatchPeriodPercent:    cfg.FeeRate.NoBatchPeriodPercent,
		Window:                  cfg.FeeRate.Window,
		MaxTipLag:               cfg.FeeRate.MaxTipLag,
		MinFeeRate:              indexer.FeeRateSatPerKvB(cfg.FeeRate.MinFeeRateSatPerKvB),
		MaxFeeRate:              indexer.FeeRateSatPerKvB(cfg.FeeRate.MaxFeeRateSatPerKvB),
	})
	if err != nil {
		return nil, fmt.Errorf("fee rate source: %w", err)
	}

	return newBitcoinChainOperations(cfg, chainIDConverter, db, wallet, feeSource, client, bridge, logger)
}

func newBitcoinChainOperations(
	cfg *bitcointx.BitcoinChainConfig,
	chainIDConverter *common.ChainIDConverter,
	db BitcoinIndexerStore,
	wallet *btcwallet.Wallet,
	feeSource bitcoinFeeRateSource,
	chain bitcoinChainSource,
	bridge eth.IBridgeSmartContract,
	logger hclog.Logger,
) (*BitcoinChainOperations, error) {
	network, err := cfg.ParsedNetwork()
	if err != nil {
		return nil, err
	}

	minFee, err := common.WeiToSats(cfg.MinFeeForBridging)
	if err != nil {
		return nil, fmt.Errorf("minFeeForBridging: %w", err)
	}

	return &BitcoinChainOperations{
		config:           cfg,
		network:          network,
		chainIDConverter: chainIDConverter,
		wallet:           wallet,
		db:               db,
		feeSource:        feeSource,
		chain:            chain,
		bridge:           bridge,
		gasLimiter: eth.NewGasLimitHolder(submitBatchMinGasLimit,
			submitBatchMaxGasLimit, submitBatchStepsGasLimit),
		minFeeSats: minFee.Int64(),
		logger:     logger,

		alerted:               map[string]uint64{},
		unresolved:            map[uint64]int64{},
		unresolvedAlertBlocks: bitcoinUnresolvedAlertBlocks,
	}, nil
}

// GenerateBatchTransaction implements core.ChainOperations. TxRaw is the batch record (b, the
// amount and group of every input, both scripts and cancel_b) and TxHash the txid of b.
//
// Every version of batch N must conflict with every other version of it (ADR-6: versions differ by
// H, fee rate or receivers' order of arrival; Blade accepts one, but a relayer holding another
// could broadcast it too, and two confirmed versions would pay out twice). So batch N spends, as a
// fee input, the fee change of whichever transaction settled batch N-1 (its b, its cancel_b or
// another version of it, all pay the fee script); batch 1 spends the oldest confirmed fee UTXO.
// When that output is not available as of H the round is skipped.
func (bco *BitcoinChainOperations) GenerateBatchTransaction(
	ctx context.Context, destinationChain string, confirmedTransactions []eth.ConfirmedTransaction, batchNonceID uint64,
) (*core.GeneratedBatchTxData, error) {
	// the cheapest checks first: the rounding window needs nothing but the confirmed tip
	rounded, err := bco.getRoundedHeight()
	if err != nil {
		return nil, err
	}

	scripts, err := bco.getScripts(ctx, destinationChain)
	if err != nil {
		return nil, err
	}

	bridgeAddr, feeAddr, err := scripts.Addresses(bco.network)
	if err != nil {
		return nil, err
	}

	prev, err := bco.resolvePreviousBatch(ctx, destinationChain, batchNonceID)
	if err != nil {
		return nil, err
	}

	// H is never below the block that settled the previous batch, or its change would be missing, nor below
	// the block that created the chosen F: after a settlement that drained the fee pool F is the first top-up
	// after it, which can be above the settlement and above the rounded tip. Every validator picks the same
	// coin (the first one by height, txid and vout in its confirmed view) and one whose view does not have it
	// yet waits, so a validator that builds uses the same H and builds the same batch.
	height := max(rounded, prev.height)
	if prev.feeChange != nil && prev.feeChange.BlockHeight > 0 {
		height = max(height, uint64(prev.feeChange.BlockHeight))
	}

	if height > math.MaxUint32 {
		return nil, fmt.Errorf("reference height %d is not a block height", height)
	}

	refHeight := uint32(height)

	receivers, feeReceivers, err := bco.getReceivers(batchNonceID, confirmedTransactions, scripts)
	if err != nil {
		return nil, err
	}

	fee, err := bco.getFeeReference(ctx)
	if err != nil {
		return nil, err
	}

	// UTXOs come from the confirmed view as of H, never from the head: H_fee decides the fee only
	bridgingUtxos, _, err := bco.getUtxos(bridgeAddr, refHeight)
	if err != nil {
		return nil, err
	}

	feeUtxos, feeCoinbase, err := bco.getUtxos(feeAddr, refHeight)
	if err != nil {
		return nil, err
	}

	required, others, err := bco.requiredFeeInput(prev, feeUtxos, feeCoinbase, bco.pinnedFeeInput(batchNonceID))
	if errors.Is(err, errBitcoinRequiredFeeInputMissing) {
		// F (the pinned oldest coin of batch 1, the fee change of the previous batch, or the oldest fee coin
		// after an unexpected settlement) is not among the fee UTXOs as of H: spent after the settlement,
		// or at another fee address (rotation). Every round derives the same coin, so the batch is never
		// built.
		telemetry.UpdateBatcherBitcoinRequiredFeeInputMissing(destinationChain, batchNonceID)
		bco.alertOnce("feeInputMissing", batchNonceID, "CRITICAL ALERT: the fee input that Bitcoin batch must "+
			"spend is not in the fee UTXO set as of its reference height (it was spent by a transaction that is "+
			"not the batch, or the fee address changed): the batch cannot be built until an upgrade, see the "+
			"runbook (nextFeeInput)", "batchID", batchNonceID, "err", err)
	}

	if err != nil {
		return nil, bco.wrapBuildError(destinationChain, batchNonceID, err)
	}

	params := bco.newBatchParams(batchNonceID, refHeight, fee, scripts)
	params.BridgingUtxos = bridgingUtxos
	// Every version of the batch spends the required fee input, whatever its value; the library adds
	// the largest of the others (a top-up) only when it alone cannot pay the batch and its cancel.
	params.RequiredFeeInputs = []provider.Utxo{required}
	params.FeeUtxos = others
	params.Receivers = receivers
	params.FeeReceivers = feeReceivers

	batchType := eth.BatchTypeNormal

	batch, err := txbuilder.BuildBatch(params)
	if err == nil && bco.exceedsInputCap(batch) {
		err = fmt.Errorf("%w: the batch would spend %d bridging inputs, the configured maximum is %d",
			txbuilder.ErrTooManyInputs, countGroup(batch, btcwallet.GroupBridging), bco.config.MaxInputsPerBatch)
	}

	if errors.Is(err, txbuilder.ErrTooManyInputs) {
		batch, err = bco.retryWithLargestCoins(params, bridgingUtxos, len(receivers), scripts, err)
	}

	if errors.Is(err, txbuilder.ErrTooManyInputs) {
		bco.logger.Warn("consolidation batch generation started", "batchID", batchNonceID, "err", err)

		batchType = eth.BatchTypeConsolidation
		batch, err = txbuilder.BuildConsolidation(params, bco.config.MaxInputsPerBatch)
	}

	if err != nil {
		return nil, bco.wrapBuildError(destinationChain, batchNonceID, err)
	}

	if err := validateBatchGroups(batch); err != nil {
		return nil, err
	}

	if !spendsOutpoint(batch, required.OutPoint) {
		return nil, fmt.Errorf("%w: the batch does not spend %s", errBitcoinRequiredFeeInputMissing, required.OutPoint)
	}

	record, err := btcwallet.EncodeBatch(batch)
	if err != nil {
		return nil, fmt.Errorf("encode batch record: %w", err)
	}

	txHash := batch.TxHash()

	bco.mu.Lock()
	bco.lastRecord = record
	bco.pinned = &pinnedFeeInput{batchID: batchNonceID, outPoint: required.OutPoint}
	bco.mu.Unlock()

	// the fee address is not short of coins: clear the gauge a failed round set
	telemetry.UpdateBatcherFeePoolInsufficient(destinationChain, 0)
	bco.resetAlerts()

	bco.logger.Info("Bitcoin batch built", "batchID", batchNonceID, "txid", txHash.String(),
		"type", batchType, "height", refHeight, "feeHeight", fee.Height,
		"baseRate", int64(fee.BaseRate), "inputs", len(batch.Tx.TxIn), "outputs", len(batch.Tx.TxOut))

	return &core.GeneratedBatchTxData{
		BatchType:           batchType,
		IsPaymentSignNeeded: true,
		TxRaw:               record,
		TxHash:              txHash.String(),
	}, nil
}

// retryWithLargestCoins is the second try of a payout that needs more bridging inputs than allowed. The
// library walks the UTXOs in outpoint order and does not know the configured cap, so it may pick many
// small coins although the largest ones would do (after a consolidation, the merged coin). Only the
// largest coins the limit allows are offered (the configured maximum, else the TRUC size limit): if
// they pay, that is the payout. It falls through to consolidation (ErrTooManyInputs) only when the
// retry itself fails with ErrTooManyInputs or ErrInsufficientFunds; any other error (a fee pool, dust,
// outputs) is returned unchanged, because a consolidation would not fix it.
func (bco *BitcoinChainOperations) retryWithLargestCoins(
	params txbuilder.BatchParams, bridging []provider.Utxo, receivers int, scripts *bitcointx.BridgeScripts,
	first error,
) (*btcwallet.Batch, error) {
	limit := bco.config.MaxInputsPerBatch
	if limit <= 0 {
		// receivers, the two changes, the anchor and the tag; BuildBatch has the final say
		limit = txbuilder.MaxInputsPerBatch(receivers+4, scripts.Bridge)
	}

	capped := params
	capped.BridgingUtxos = largestUtxos(bridging, limit)

	retry, err := txbuilder.BuildBatch(capped)

	switch {
	case err == nil && !bco.exceedsInputCap(retry):
		return retry, nil
	case err == nil:
		return nil, fmt.Errorf("%w: the batch would spend %d bridging inputs, the configured maximum is %d",
			txbuilder.ErrTooManyInputs, countGroup(retry, btcwallet.GroupBridging), bco.config.MaxInputsPerBatch)
	case errors.Is(err, txbuilder.ErrTooManyInputs), errors.Is(err, txbuilder.ErrInsufficientFunds):
		// not payable within the limit: the consolidation is the way out
		return nil, fmt.Errorf("%w: %w", txbuilder.ErrTooManyInputs, first)
	default:
		return nil, err
	}
}

// largestUtxos returns the n largest UTXOs, ties by outpoint, so the choice does not depend on the order
// the indexer returned them in.
func largestUtxos(utxos []provider.Utxo, n int) []provider.Utxo {
	sorted := slices.Clone(utxos)
	slices.SortFunc(sorted, func(a, b provider.Utxo) int {
		if c := cmp.Compare(b.Value, a.Value); c != 0 {
			return c
		}

		return bitcointx.CompareOutPoints(a.OutPoint, b.OutPoint)
	})

	return sorted[:min(n, len(sorted))]
}

// BatchKey implements core.BatchKeyer: the identity the batcher compares to skip a re-sign is the
// hash of the whole record, not only the txid of b. The txid does not cover cancel_b, so a changed
// cancel (or prevout data) with the same b would otherwise never be submitted.
func (bco *BitcoinChainOperations) BatchKey(data *core.GeneratedBatchTxData) string {
	sum := sha256.Sum256(data.TxRaw)

	return hex.EncodeToString(sum[:])
}

func spendsOutpoint(batch *btcwallet.Batch, op wire.OutPoint) bool {
	for _, in := range batch.Tx.TxIn {
		if in.PreviousOutPoint == op {
			return true
		}
	}

	return false
}

// SignBatchTransaction implements core.ChainOperations. Multisig is the BitcoinKeyWitness of the
// payment key over the bridging inputs, Fee the one of the fee key over the fee inputs of b and
// every input of cancel_b; MultsigStake stays empty (no staking on Bitcoin).
func (bco *BitcoinChainOperations) SignBatchTransaction(
	generatedBatchData *core.GeneratedBatchTxData,
) (*core.BatchSignatures, error) {
	// the wallet signs what the record pays out: sign only the record this process built last
	bco.mu.Lock()
	built := bco.lastRecord
	bco.mu.Unlock()

	if built == nil || !bytes.Equal(built, generatedBatchData.TxRaw) {
		return nil, errors.New("the batch record is not the one this batcher built")
	}

	batch, err := btcwallet.DecodeBatch(generatedBatchData.TxRaw)
	if err != nil {
		return nil, fmt.Errorf("decode batch record: %w", err)
	}

	// the wallet signs whatever the record pays out, and DecodeBatch accepts only a canonical record
	// (no trailing bytes); sign only a record that is the one this process built
	if txid := batch.TxHash(); txid.String() != generatedBatchData.TxHash {
		return nil, fmt.Errorf("batch hash %s does not match the record (txid %s)", generatedBatchData.TxHash, txid)
	}

	if err := validateBatchGroups(batch); err != nil {
		return nil, err
	}

	payment, fee, err := btcwallet.CreateTxWitness(batch, bco.wallet)
	if err != nil {
		return nil, err
	}

	paymentRaw, err := payment.Encode()
	if err != nil {
		return nil, fmt.Errorf("encode payment witness: %w", err)
	}

	feeRaw, err := fee.Encode()
	if err != nil {
		return nil, fmt.Errorf("encode fee witness: %w", err)
	}

	return &core.BatchSignatures{Multisig: paymentRaw, Fee: feeRaw}, nil
}

// IsSynchronized implements core.ChainOperations: the confirmed view of the indexer must have
// reached the height Blade has observed on the chain.
func (bco *BitcoinChainOperations) IsSynchronized(
	ctx context.Context, bridgeSmartContract eth.IBridgeSmartContract, chainID string,
) (bool, error) {
	lastObservedBlockBridge, err := bridgeSmartContract.GetLastObservedBlock(ctx, chainID)
	if err != nil {
		return false, err
	}

	if lastObservedBlockBridge.BlockSlot == nil || !lastObservedBlockBridge.BlockSlot.IsUint64() {
		return false, errors.New("bridge returned no valid last observed block")
	}

	point, err := bco.db.GetLatestConfirmedPoint()
	if err != nil {
		return false, err
	}

	return point != nil && point.Height >= 0 &&
		uint64(point.Height) >= lastObservedBlockBridge.BlockSlot.Uint64(), nil
}

// Submit implements core.ChainOperations.
func (bco *BitcoinChainOperations) Submit(
	ctx context.Context, bridgeSmartContract eth.IBridgeSmartContract, batch eth.SignedBatch,
) error {
	err := bridgeSmartContract.SubmitSignedBatchBitcoin(ctx, batch, bco.gasLimiter.GetGasLimit())

	bco.gasLimiter.Update(err)

	return err
}

func (bco *BitcoinChainOperations) getScripts(
	ctx context.Context, chainID string,
) (*bitcointx.BridgeScripts, error) {
	validators, err := bco.bridge.GetValidatorsChainData(ctx, chainID)
	if err != nil {
		return nil, fmt.Errorf("get validators chain data: %w", err)
	}

	return bitcointx.DeriveBridgeScripts(validators)
}

// getRoundedHeight returns the confirmed tip rounded down to a multiple of the rounding threshold.
// errNonActiveBatchPeriod is returned near the rounding boundary.
func (bco *BitcoinChainOperations) getRoundedHeight() (uint64, error) {
	point, err := bco.db.GetLatestConfirmedPoint()
	if err != nil {
		return 0, err
	}

	if point == nil || point.Height <= 0 {
		return 0, errors.New("the indexer has no confirmed block")
	}

	rounded, err := getNumberWithRoundingThresholdRoundDown(
		uint64(point.Height), bco.config.FeeRate.HeightRoundingThreshold, bco.config.FeeRate.NoBatchPeriodPercent)
	if err != nil {
		return 0, err
	}

	bco.logger.Debug("calculated the rounded height", "confirmed", point.Height, "rounded", rounded)

	return rounded, nil
}

// getFeeReference returns the fee reference of the head view. It is used for the fee only.
func (bco *BitcoinChainOperations) getFeeReference(ctx context.Context) (*indexer.FeeReference, error) {
	ref, err := bco.feeSource.Reference(ctx)
	if err != nil {
		if errors.Is(err, indexer.ErrNonActiveFeePeriod) {
			return nil, fmt.Errorf("%w: %w", errNonActiveBatchPeriod, err)
		}

		return nil, fmt.Errorf("fee rate: %w", err)
	}

	if ref.Height < 0 {
		return nil, fmt.Errorf("fee reference height %d", ref.Height)
	}

	// every block the rate comes from must be on our own best chain, or this validator would sign a
	// fee the others (on the other branch) do not
	for _, point := range append(append([]indexer.BlockPoint{}, ref.Window...),
		indexer.BlockPoint{Height: ref.Height, Hash: ref.Hash}) {
		hash, err := bco.chain.GetBlockHash(ctx, point.Height)
		if err != nil {
			return nil, fmt.Errorf("get the block hash at %d: %w", point.Height, err)
		}

		if hash != point.Hash {
			return nil, fmt.Errorf("%w: height %d, statistics of %s, node has %s",
				errBitcoinFeeBlockNotOnBestChain, point.Height, point.Hash, hash)
		}
	}

	if ref.BaseRate <= 0 {
		return nil, fmt.Errorf("fee rate %d is not positive", int64(ref.BaseRate))
	}

	return ref, nil
}

// coinbaseMaturity is the number of blocks a coinbase output must be buried under before it can be spent
// (consensus: a spend in block b needs b - h >= 100).
const coinbaseMaturity = 100

// getUtxos returns the confirmed UTXOs of the address as of the height H, without the immature coinbase
// ones, and the outpoints of the coinbase UTXOs it kept (mature ones).
//
// A coinbase output created at height h is spendable in block h+100 at the earliest. The batch is
// broadcast only once the tip is at H or later, so it is mined in block H+1 or later, and the coin is
// usable when h+100 <= H+1, that is h <= H-99. A coinbase UTXO with h > H-99 is left out: a batch that
// spent it would be rejected (bad-txns-premature-spend-of-coinbase) and stall with its cancel. The
// bound depends only on H, so every validator filters the same way.
func (bco *BitcoinChainOperations) getUtxos(
	address string, height uint32,
) ([]provider.Utxo, map[wire.OutPoint]bool, error) {
	utxos, err := bco.db.GetUTXOsByAddress(address, int64(height))
	if err != nil {
		return nil, nil, fmt.Errorf("get UTXOs of %s as of %d: %w", address, height, err)
	}

	result := make([]provider.Utxo, 0, len(utxos))
	coinbase := map[wire.OutPoint]bool{}

	var skipped int

	var skippedValue int64

	for _, u := range utxos {
		op := wire.OutPoint{Hash: u.TxID, Index: u.Vout}

		if u.Coinbase {
			if u.Height > int64(height)-(coinbaseMaturity-1) {
				skipped++
				skippedValue += u.Value

				continue
			}

			coinbase[op] = true
		}

		result = append(result, provider.Utxo{OutPoint: op, Value: u.Value, Confirmed: true, BlockHeight: u.Height})
	}

	if skipped > 0 {
		bco.logger.Debug("immature coinbase UTXOs left out", "address", address, "height", height,
			"count", skipped, "sats", skippedValue)
	}

	return result, coinbase, nil
}

func (bco *BitcoinChainOperations) newBatchParams(
	batchID uint64, refHeight uint32, fee *indexer.FeeReference, scripts *bitcointx.BridgeScripts,
) txbuilder.BatchParams {
	// H_b, the head height at signing, is the rounded tip: it is not below the reference height, as
	// cancel_b must not be final before b
	signingHeight := max(uint64(fee.Height)+ //nolint:gosec // checked not negative in getFeeReference
		bco.config.FeeRate.TipOffset, uint64(refHeight))

	return txbuilder.BatchParams{
		BatchID:                batchID,
		Height:                 refHeight,
		SigningHeight:          uint32(min(signingHeight, math.MaxUint32)),
		BaseFeeRate:            int64(fee.BaseRate),
		MinRelayFee:            bco.config.FeeRate.MinRelayFeeSatPerKvB,
		IncrementalRelayFee:    bco.config.FeeRate.IncrementalRelayFeeSatPerKvB,
		BatchFeeMultiplierPct:  bco.config.FeeRate.BatchMultiplierPct,
		CancelFeeMultiplierPct: bco.config.FeeRate.CancelMultiplierPct,
		CancelAfterBlocks:      bco.config.StuckTx.CancelAfterBlocks,
		MaxFeeUtxoCount:        bco.config.MaxFeeUtxoCount,
		MinBridgingInputs:      bco.config.MinBridgingInputs,
		Bridge:                 scripts.Bridge,
		Fee:                    scripts.Fee,
	}
}

// getReceivers turns the confirmed transactions into payouts (sats) and the amounts that move to
// the fee address. Bitcoin pays BTC only, so a wrapped amount is refused.
//
//   - a receiver at the zero address, or at the canonical fee address string, is a fee amount (the
//     bridging fee of a request): it is not an output but joins the fee change;
//   - every other receiver must pass bitcointx.ValidateBitcoinReceiver (valid address of the
//     network, standard script, whole sats, at or above dust, not the bridging or the fee script);
//   - a refund keeps MinFeeForBridging for the fee address and pays the rest to the user. A refund
//     has exactly one receiver (the oracle puts the currency in the first one), so a refund receiver
//     at another index fails the round.
//
// A receiver that fails fails the whole round (Blade fixes the set of transactions, the batcher cannot
// skip one) and logs an ALERT naming the batch and the receiver. AD-1272 (the oracle's request
// validation) must call the same predicate and cap the receivers of a request, or one bad request
// stops every Bitcoin payout.
func (bco *BitcoinChainOperations) getReceivers(
	batchID uint64, txs []eth.ConfirmedTransaction, scripts *bitcointx.BridgeScripts,
) ([]txbuilder.Receiver, []int64, error) {
	_, feeAddress, err := scripts.Addresses(bco.network)
	if err != nil {
		return nil, nil, err
	}

	var (
		receivers    []txbuilder.Receiver
		feeReceivers []int64
	)

	fail := func(tx eth.ConfirmedTransaction, index int, err error) error {
		bco.alertOnce("receiver", batchID, "ALERT: a confirmed transaction cannot be paid on Bitcoin, "+
			"the oracle should not have admitted it", "batchID", batchID, "tx", tx.Nonce, "receiver", index, "err", err)

		return fmt.Errorf("batch %d, tx %d, receiver %d: %w", batchID, tx.Nonce, index, err)
	}

	for _, tx := range txs {
		isRefund := tx.TransactionType == uint8(common.RefundConfirmedTxType)

		for i, recv := range tx.Receivers {
			if recv.AmountWrapped != nil && recv.AmountWrapped.Sign() != 0 {
				return nil, nil, fail(tx, i, errors.New("bitcoin pays BTC only, got a wrapped amount"))
			}

			if recv.Amount == nil {
				return nil, nil, fail(tx, i, errors.New("no amount"))
			}

			if recv.Amount.Sign() == 0 {
				continue
			}

			if recv.DestinationAddress == common.EthZeroAddr || recv.DestinationAddress == feeAddress {
				sats, err := common.WeiToSats(recv.Amount)
				if err != nil {
					return nil, nil, fail(tx, i, err)
				}

				feeReceivers = append(feeReceivers, sats.Int64())

				continue
			}

			if isRefund && i != 0 {
				return nil, nil, fail(tx, i, errors.New("a refund has one receiver"))
			}

			valid, err := bitcointx.ValidateBitcoinReceiver(recv.DestinationAddress, recv.Amount, isRefund,
				bco.network, bco.config.MinFeeForBridging, scripts.Bridge.PkScript(), scripts.Fee.PkScript())
			if err != nil {
				return nil, nil, fail(tx, i, err)
			}

			if valid.FeeSats > 0 {
				feeReceivers = append(feeReceivers, valid.FeeSats)
			}

			receivers = append(receivers, txbuilder.Receiver{PkScript: valid.PkScript, Amount: valid.PayoutSats})
		}
	}

	if len(receivers) == 0 {
		return nil, nil, errors.New("the confirmed transactions pay no receiver")
	}

	return receivers, feeReceivers, nil
}

// resetAlerts forgets which alerts were logged: after a successful build a problem that comes back is
// news again, even for the same batch id.
func (bco *BitcoinChainOperations) resetAlerts() {
	bco.mu.Lock()
	clear(bco.alerted)
	bco.mu.Unlock()
}

// alertOnce logs an ALERT for the kind once per batch id, so a batch that stays stuck does not flood
// the log every round.
func (bco *BitcoinChainOperations) alertOnce(kind string, batchID uint64, msg string, kv ...any) {
	bco.mu.Lock()
	last, seen := bco.alerted[kind]
	bco.alerted[kind] = batchID
	bco.mu.Unlock()

	if seen && last == batchID {
		return
	}

	bco.logger.Error(msg, kv...)
}

// wrapBuildError tells the operator what to do about the errors of the builders.
func (bco *BitcoinChainOperations) wrapBuildError(chainID string, batchID uint64, err error) error {
	switch {
	case errors.Is(err, txbuilder.ErrFeePoolInsufficient):
		telemetry.UpdateBatcherFeePoolInsufficient(chainID, batchID)
		bco.alertOnce("feePool", batchID, "ALERT: the Bitcoin fee address cannot pay the batch, top it up",
			"batchID", batchID, "err", err)

		return fmt.Errorf("%w: %w", errBitcoinFeePoolInsufficient, err)
	case errors.Is(err, txbuilder.ErrBridgingChangeDust):
		// The bridging address would be left with a remainder below dust, which can be neither an
		// output nor a fee, and the library has already tried to add another bridging coin. The same
		// request set fails the same way every round, so this is a stuck state, not a transient
		// error. The way out: a new deposit to the bridging address gives the selection a coin that
		// makes the change dust-free; the next round then builds. A manual top-up of the bridging
		// address works too, but ChainTokens does not track it (the bridge counts only deposits), so
		// wait for a deposit when you can.
		bco.alertOnce("dust", batchID, "ALERT: the bridging address cannot pay the batch without a dust "+
			"remainder: it needs a new deposit (preferred); a manual top-up of the bridging address also "+
			"works but is not tracked in ChainTokens",
			"batchID", batchID, "err", err)

		return fmt.Errorf("batch %d cannot be built until the bridging address gets new UTXOs: %w", batchID, err)
	case errors.Is(err, txbuilder.ErrTooManyOutputs):
		bco.alertOnce("outputs", batchID, "ALERT: the receivers do not fit one Bitcoin batch, lower "+
			"MaxNumberOfTransactions and have the oracle cap the receivers of a request",
			"batchID", batchID, "err", err)

		return err
	default:
		return err
	}
}

// exceedsInputCap reports whether the batch has more bridging inputs than the configured maximum.
func (bco *BitcoinChainOperations) exceedsInputCap(batch *btcwallet.Batch) bool {
	return bco.config.MaxInputsPerBatch > 0 && countGroup(batch, btcwallet.GroupBridging) > bco.config.MaxInputsPerBatch
}

func countGroup(batch *btcwallet.Batch, group btcwallet.InputGroup) int {
	n := 0

	for _, g := range batch.Groups {
		if g == group {
			n++
		}
	}

	return n
}

// validateBatchGroups refuses a batch that has no bridging input or no fee input. A record with an
// empty input group can never reach the quorum on Blade (there is nothing for that key to sign),
// so it would stall the chain: the batcher must never produce, or sign, one.
func validateBatchGroups(batch *btcwallet.Batch) error {
	if countGroup(batch, btcwallet.GroupBridging) == 0 {
		return errors.New("the batch has no bridging input")
	}

	if countGroup(batch, btcwallet.GroupFee) == 0 {
		return errors.New("the batch has no fee input")
	}

	return nil
}
