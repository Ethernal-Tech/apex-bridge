package batcher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"

	"github.com/Ethernal-Tech/apex-bridge/batcher/core"
	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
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
	// errBitcoinNothingToConsolidate means there are too few bridging UTXOs to consolidate.
	errBitcoinNothingToConsolidate = errors.New("not enough bridging UTXOs to consolidate")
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
}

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
	}, nil
}

// GenerateBatchTransaction implements core.ChainOperations. TxRaw is the batch record (b, the
// amount and group of every input, both scripts and cancel_b) and TxHash the txid of b.
func (bco *BitcoinChainOperations) GenerateBatchTransaction(
	ctx context.Context, destinationChain string, confirmedTransactions []eth.ConfirmedTransaction, batchNonceID uint64,
) (*core.GeneratedBatchTxData, error) {
	// the cheapest checks first: the rounding window needs nothing but the confirmed tip
	refHeight, err := bco.getReferenceHeight(ctx, destinationChain, batchNonceID)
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

	receivers, feeReceivers, err := bco.getReceivers(confirmedTransactions, feeAddr)
	if err != nil {
		return nil, err
	}

	fee, err := bco.getFeeReference(ctx)
	if err != nil {
		return nil, err
	}

	// UTXOs come from the confirmed view as of H, never from the head: H_fee decides the fee only
	bridgingUtxos, err := bco.getUtxos(bridgeAddr, refHeight)
	if err != nil {
		return nil, err
	}

	feeUtxos, err := bco.getUtxos(feeAddr, refHeight)
	if err != nil {
		return nil, err
	}

	params := bco.newBatchParams(batchNonceID, refHeight, fee, scripts)
	params.BridgingUtxos = bridgingUtxos
	params.FeeUtxos = feeUtxos
	params.Receivers = receivers
	params.FeeReceivers = feeReceivers

	batchType := eth.BatchTypeNormal

	batch, err := txbuilder.BuildBatch(params)
	if err == nil && bco.exceedsInputCap(batch) {
		err = fmt.Errorf("%w: the batch would spend %d bridging inputs, the configured maximum is %d",
			txbuilder.ErrTooManyInputs, countGroup(batch, btcwallet.GroupBridging), bco.config.MaxInputsPerBatch)
	}

	if errors.Is(err, txbuilder.ErrTooManyInputs) {
		bco.logger.Warn("consolidation batch generation started", "batchID", batchNonceID, "err", err)

		batchType = eth.BatchTypeConsolidation
		batch, err = bco.buildConsolidation(params)
	}

	if err != nil {
		return nil, bco.wrapBuildError(destinationChain, batchNonceID, err)
	}

	if err := validateBatchGroups(batch); err != nil {
		return nil, err
	}

	record, err := btcwallet.EncodeBatch(batch)
	if err != nil {
		return nil, fmt.Errorf("encode batch record: %w", err)
	}

	txHash := batch.TxHash()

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

// SignBatchTransaction implements core.ChainOperations. Multisig is the BitcoinKeyWitness of the
// payment key over the bridging inputs, Fee the one of the fee key over the fee inputs of b and
// every input of cancel_b; MultsigStake stays empty (no staking on Bitcoin).
func (bco *BitcoinChainOperations) SignBatchTransaction(
	generatedBatchData *core.GeneratedBatchTxData,
) (*core.BatchSignatures, error) {
	batch, err := btcwallet.DecodeBatch(generatedBatchData.TxRaw)
	if err != nil {
		return nil, fmt.Errorf("decode batch record: %w", err)
	}

	// the wallet signs whatever the record pays out: sign only a record that is the canonical
	// encoding of a batch this process built
	if again, err := btcwallet.EncodeBatch(batch); err != nil || !bytes.Equal(again, generatedBatchData.TxRaw) {
		return nil, errors.New("the batch record is not in its canonical encoding")
	}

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

// getReferenceHeight returns H: the confirmed tip rounded down to a multiple of the rounding
// threshold, never below the block that settled the previous batch (so the change of that batch
// is part of the UTXO set). errNonActiveBatchPeriod is returned near the rounding boundary.
func (bco *BitcoinChainOperations) getReferenceHeight(
	ctx context.Context, chainID string, batchID uint64,
) (uint32, error) {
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

	floor, err := bco.getPreviousBatchHeight(ctx, chainID, batchID)
	if err != nil {
		return 0, err
	}

	height := max(rounded, floor)
	if height > math.MaxUint32 {
		return 0, fmt.Errorf("reference height %d is not a block height", height)
	}

	bco.logger.Debug("calculated the reference height", "confirmed", point.Height, "rounded", rounded,
		"previousBatch", floor, "height", height)

	return uint32(height), nil
}

// getPreviousBatchHeight returns the height of the confirmed block that holds the transaction that
// settled the previous batch: its b, or its cancel when the batch was cancelled. 0 for the first
// batch of the chain.
func (bco *BitcoinChainOperations) getPreviousBatchHeight(
	ctx context.Context, chainID string, batchID uint64,
) (uint64, error) {
	last, err := bco.bridge.GetConfirmedBatch(ctx, chainID)
	if err != nil {
		return 0, fmt.Errorf("get the last confirmed batch: %w", err)
	}

	if last == nil || last.ID == 0 {
		if batchID > 1 {
			return 0, fmt.Errorf("batch %d has no confirmed predecessor", batchID)
		}

		return 0, nil
	}

	if last.ID+1 != batchID {
		return 0, fmt.Errorf("the last confirmed batch is %d, expected %d", last.ID, batchID-1)
	}

	previous, err := btcwallet.DecodeBatch(last.RawTransaction)
	if err != nil {
		return 0, fmt.Errorf("decode the previous batch record: %w", err)
	}

	txids := []chainhash.Hash{previous.TxHash()}
	if previous.Cancel != nil {
		txids = append(txids, previous.Cancel.TxHash())
	}

	for _, txid := range txids {
		tx, err := bco.db.GetTx(txid)
		if errors.Is(err, indexer.ErrNotFound) {
			continue
		}

		if err != nil {
			return 0, err
		}

		if tx.Height < 0 {
			return 0, fmt.Errorf("transaction %s has height %d", txid, tx.Height)
		}

		return uint64(tx.Height), nil
	}

	return 0, fmt.Errorf("%w: batch %d (%s)", errBitcoinPreviousBatchNotIndexed, last.ID, txids[0])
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

// getUtxos returns the confirmed UTXOs of the address as of the height.
func (bco *BitcoinChainOperations) getUtxos(address string, height uint32) ([]provider.Utxo, error) {
	utxos, err := bco.db.GetUTXOsByAddress(address, int64(height))
	if err != nil {
		return nil, fmt.Errorf("get UTXOs of %s as of %d: %w", address, height, err)
	}

	result := make([]provider.Utxo, 0, len(utxos))

	for _, u := range utxos {
		result = append(result, provider.Utxo{
			OutPoint:    wire.OutPoint{Hash: u.TxID, Index: u.Vout},
			Value:       u.Value,
			Confirmed:   true,
			BlockHeight: u.Height,
		})
	}

	return result, nil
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
//   - a receiver at the zero address (or the fee address) is a fee amount (the bridging fee of a
//     request): it is not an output but joins the fee change;
//   - a refund keeps MinFeeForBridging for the fee address and pays the rest to the user.
func (bco *BitcoinChainOperations) getReceivers(
	txs []eth.ConfirmedTransaction, feeAddress string,
) ([]txbuilder.Receiver, []int64, error) {
	var (
		receivers    []txbuilder.Receiver
		feeReceivers []int64
	)

	for _, tx := range txs {
		isRefund := tx.TransactionType == uint8(common.RefundConfirmedTxType)

		for i, recv := range tx.Receivers {
			if recv.AmountWrapped != nil && recv.AmountWrapped.Sign() != 0 {
				return nil, nil, fmt.Errorf("tx %d: bitcoin pays BTC only, got a wrapped amount for %s",
					tx.Nonce, recv.DestinationAddress)
			}

			amount, err := weiToSats(recv.Amount)
			if err != nil {
				return nil, nil, fmt.Errorf("tx %d receiver %d: %w", tx.Nonce, i, err)
			}

			if amount == 0 {
				continue
			}

			if recv.DestinationAddress == common.EthZeroAddr || recv.DestinationAddress == feeAddress {
				feeReceivers = append(feeReceivers, amount)

				continue
			}

			if isRefund {
				// the currency is in the first receiver of a refund (as on the other chains)
				if i != 0 {
					return nil, nil, fmt.Errorf("tx %d: a refund has one receiver", tx.Nonce)
				}

				if amount <= bco.minFeeSats {
					return nil, nil, fmt.Errorf("tx %d: refund of %d sat does not cover the minimum fee of %d sat",
						tx.Nonce, amount, bco.minFeeSats)
				}

				feeReceivers = append(feeReceivers, bco.minFeeSats)
				amount -= bco.minFeeSats
			}

			pkScript, err := btcwallet.PkScriptFromAddress(recv.DestinationAddress, bco.network)
			if err != nil {
				return nil, nil, fmt.Errorf("tx %d receiver %d: invalid address %q: %w",
					tx.Nonce, i, recv.DestinationAddress, err)
			}

			receivers = append(receivers, txbuilder.Receiver{PkScript: pkScript, Amount: amount})
		}
	}

	if len(receivers) == 0 {
		return nil, nil, errors.New("the confirmed transactions pay no receiver")
	}

	return receivers, feeReceivers, nil
}

func weiToSats(wei *big.Int) (int64, error) {
	if wei == nil {
		return 0, nil
	}

	sats, err := common.WeiToSats(wei)
	if err != nil {
		return 0, err
	}

	return sats.Int64(), nil
}

// wrapBuildError tells the operator what to do about the errors of the builders.
func (bco *BitcoinChainOperations) wrapBuildError(chainID string, batchID uint64, err error) error {
	switch {
	case errors.Is(err, txbuilder.ErrFeePoolInsufficient):
		telemetry.UpdateBatcherFeePoolInsufficient(chainID, batchID)
		bco.logger.Error("ALERT: the Bitcoin fee address cannot pay the batch, top it up",
			"batchID", batchID, "err", err)

		return fmt.Errorf("%w: %w", errBitcoinFeePoolInsufficient, err)
	case errors.Is(err, txbuilder.ErrBridgingChangeDust):
		// retrying the same request set gives the same error: it needs new bridging UTXOs
		bco.logger.Error("ALERT: the bridging address cannot pay the batch without a dust remainder",
			"batchID", batchID, "err", err)

		return fmt.Errorf("batch %d cannot be built until the bridging address gets new UTXOs: %w", batchID, err)
	case errors.Is(err, txbuilder.ErrTooManyOutputs):
		bco.logger.Error("ALERT: the receivers do not fit one Bitcoin batch, lower MaxNumberOfTransactions",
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
