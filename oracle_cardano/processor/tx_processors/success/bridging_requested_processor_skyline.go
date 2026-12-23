package successtxprocessors

import (
	"fmt"
	"math/big"
	"strings"

	cardanotx "github.com/Ethernal-Tech/apex-bridge/cardano"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_cardano/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_cardano/utils"
	cChain "github.com/Ethernal-Tech/apex-bridge/oracle_common/chain"
	cCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	cUtils "github.com/Ethernal-Tech/apex-bridge/oracle_common/utils"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/cardano-infrastructure/indexer"
	"github.com/Ethernal-Tech/cardano-infrastructure/sendtx"
	cardanowallet "github.com/Ethernal-Tech/cardano-infrastructure/wallet"
	goEthCommon "github.com/ethereum/go-ethereum/common"
	"github.com/hashicorp/go-hclog"
)

var _ core.CardanoTxSuccessProcessor = (*BridgingRequestedProcessorSkylineImpl)(nil)

type BridgingRequestedProcessorSkylineImpl struct {
	refundRequestProcessor core.CardanoTxSuccessRefundProcessor
	logger                 hclog.Logger

	chainInfos map[string]*cChain.CardanoChainInfo
}

type receiverValidationCtxCardanoSrc struct {
	cCore.ReceiverValidationContext
	cardanoSrcConfig *cCore.CardanoChainConfig
	metadata         *common.BridgingRequestMetadata
	feeSum           uint64
	// bitcoinRule is set for a Bitcoin destination
	bitcoinRule *cUtils.BitcoinReceiverRule
}

func NewSkylineBridgingRequestedProcessor(
	refundRequestProcessor core.CardanoTxSuccessRefundProcessor,
	logger hclog.Logger, chainInfos map[string]*cChain.CardanoChainInfo,
) *BridgingRequestedProcessorSkylineImpl {
	return &BridgingRequestedProcessorSkylineImpl{
		refundRequestProcessor: refundRequestProcessor,
		logger:                 logger.Named("bridging_requested_processor"),
		chainInfos:             chainInfos,
	}
}

func (*BridgingRequestedProcessorSkylineImpl) GetType() common.BridgingTxType {
	return common.BridgingTxTypeBridgingRequest
}

func (*BridgingRequestedProcessorSkylineImpl) PreValidate(tx *core.CardanoTx, appConfig *cCore.AppConfig) error {
	return nil
}

func (p *BridgingRequestedProcessorSkylineImpl) ValidateAndAddClaim(
	claims *cCore.BridgeClaims, tx *core.CardanoTx, appConfig *cCore.AppConfig,
) error {
	chainConfig := appConfig.CardanoChains[tx.OriginChainID]
	if chainConfig == nil {
		return fmt.Errorf("unsupported chain id found in tx. chain id: %v", tx.OriginChainID)
	}

	metadata, err := unmarshalBridgingRequestMetadata(chainConfig, tx.Metadata)
	if err != nil {
		return p.refundRequestProcessor.HandleBridgingProcessorError(
			claims, tx, appConfig, err, "failed to unmarshal metadata")
	}

	if common.BridgingTxType(metadata.BridgingTxType) != p.GetType() {
		return p.refundRequestProcessor.HandleBridgingProcessorError(
			claims, tx, appConfig, nil, "ValidateAndAddClaim called for irrelevant tx")
	}

	p.logger.Debug("Validating relevant tx", "txHash", tx.Hash, "metadata", metadata)

	err = p.validate(tx, metadata, appConfig)
	if err == nil {
		return p.addBridgingRequestClaim(claims, tx, metadata, appConfig)
	} else {
		return p.refundRequestProcessor.HandleBridgingProcessorError(
			claims, tx, appConfig, err, "validation failed for tx")
	}
}

func (p *BridgingRequestedProcessorSkylineImpl) addBridgingRequestClaim(
	claims *cCore.BridgeClaims, tx *core.CardanoTx,
	metadata *common.BridgingRequestMetadata, appConfig *cCore.AppConfig,
) error {
	chainIDConverter := appConfig.ChainIDConverter

	cardanoSrcConfig, _ := cUtils.GetChainConfig(appConfig, tx.OriginChainID)

	srcChain := cUtils.GetChainConfigResult(appConfig, tx.OriginChainID)
	if srcChain.IsNone() {
		return fmt.Errorf("origin chain not registered: %v", tx.OriginChainID)
	}

	destChain := cUtils.GetChainConfigResult(appConfig, metadata.DestinationChainID)
	if destChain.IsNone() {
		return fmt.Errorf("destination chain not registered and is none: %v", metadata.DestinationChainID)
	}

	destChainInfo, err := cUtils.GetDestChainInfoResult(
		metadata.DestinationChainID, destChain, appConfig)
	if err != nil {
		return err
	}

	var (
		receivers         = make([]cCore.BridgingRequestReceiver, 0, len(metadata.Transactions))
		totalTokensAmount = cCore.NewTotalTokensAmount()
	)

	currencySrcID, err := cardanoSrcConfig.GetCurrencyID()
	if err != nil {
		return err
	}

	processReceiver := func(
		receiver *sendtx.BridgingRequestMetadataTransaction,
	) (*cCore.BridgingRequestReceiver, error) {
		switch destChain.GetChainType() {
		case common.ChainTypeCardanoStr:
			return p.processReceiverCardano(
				cardanoSrcConfig,
				destChain.Cardano,
				receiver,
				currencySrcID,
				destChainInfo.CurrencyTokenID,
				totalTokensAmount,
			)
		case common.ChainTypeEVMStr:
			return p.processReceiverEthOrSol(
				cardanoSrcConfig,
				metadata.DestinationChainID,
				receiver,
				currencySrcID,
				destChainInfo.CurrencyTokenID,
				destChain.Eth.AlwaysTrackCurrencyAndWrappedCurrency,
				destChain.Eth.Tokens,
				totalTokensAmount,
			)
		case common.ChainTypeSolanaStr:
			return p.processReceiverEthOrSol(
				cardanoSrcConfig,
				metadata.DestinationChainID,
				receiver,
				currencySrcID,
				destChainInfo.CurrencyTokenID,
				destChain.Solana.AlwaysTrackCurrencyAndWrappedCurrency,
				destChain.Solana.Tokens,
				totalTokensAmount,
			)
		case common.ChainTypeBitcoinStr:
			return p.processReceiverBitcoin(
				cardanoSrcConfig,
				destChain.Bitcoin,
				receiver,
				currencySrcID,
				destChainInfo.CurrencyTokenID,
				totalTokensAmount,
			)
		default:
			return nil, fmt.Errorf("unknown destination chain type: %s", destChain.GetChainType())
		}
	}

	for _, receiver := range metadata.Transactions {
		receiverAddr := strings.Join(receiver.Address, "")

		if cUtils.NormalizeAddr(receiverAddr) == cUtils.NormalizeAddr(destChainInfo.FeeAddress) {
			// Match validateReceiver: fee aliases must not become payout receivers.
			// The canonical fee address will be added at the end.
			continue
		}

		brReceiver, err := processReceiver(&receiver)
		if err != nil {
			return fmt.Errorf(
				"failed to process receiver (chain %s, receiver address: %v): %w",
				metadata.DestinationChainID,
				receiver.Address,
				err,
			)
		}

		receivers = append(receivers, *brReceiver)
	}

	// wTODO: think about whether we should always track all currency amounts,
	// regardless of .TrackSource and .TrackDestination
	totalTokensAmount.TotalAmountCurrencySrc = new(big.Int).Add(
		totalTokensAmount.TotalAmountCurrencySrc, common.DfmToWei(new(big.Int).SetUint64(metadata.BridgingFee)))

	totalTokensAmount.TotalAmountCurrencyDst = new(big.Int).Add(
		totalTokensAmount.TotalAmountCurrencyDst, destChainInfo.FeeAddrBridgingWei)

	receivers = append(receivers, cCore.BridgingRequestReceiver{
		DestinationAddress: destChainInfo.FeeAddress,
		Amount:             destChainInfo.FeeAddrBridgingWei,
		AmountWrapped:      big.NewInt(0),
		TokenId:            0,
	})

	claim := cCore.BridgingRequestClaim{
		ObservedTransactionHash:         tx.Hash[:],
		SourceChainId:                   chainIDConverter.ToChainIDNum(tx.OriginChainID),
		DestinationChainId:              chainIDConverter.ToChainIDNum(metadata.DestinationChainID),
		Receivers:                       receivers,
		NativeCurrencyAmountDestination: totalTokensAmount.TotalAmountCurrencyDst,
		NativeCurrencyAmountSource:      totalTokensAmount.TotalAmountCurrencySrc,
		WrappedTokenAmountSource:        totalTokensAmount.TotalAmountWrappedSrc,
		WrappedTokenAmountDestination:   totalTokensAmount.TotalAmountWrappedDst,
		RetryCounter:                    big.NewInt(int64(tx.BatchTryCount)),
	}

	claims.BridgingRequestClaims = append(claims.BridgingRequestClaims, claim)

	p.logger.Info("Added BridgingRequestClaim",
		"txHash", tx.Hash, "metadata", metadata, "claim", cCore.BridgingRequestClaimString(claim, chainIDConverter))

	return nil
}

func (p *BridgingRequestedProcessorSkylineImpl) validate(
	tx *core.CardanoTx, metadata *common.BridgingRequestMetadata, appConfig *cCore.AppConfig,
) error {
	srcChain := cUtils.GetChainConfigResult(appConfig, tx.OriginChainID)
	if srcChain.IsNone() || srcChain.Cardano == nil {
		return fmt.Errorf("unsupported chain id found in tx. chain id: %v", tx.OriginChainID)
	}

	if err := p.preValidate(tx, appConfig); err != nil {
		return err
	}

	destChain := cUtils.GetChainConfigResult(appConfig, metadata.DestinationChainID)
	if destChain.IsNone() {
		return fmt.Errorf("unsupported chain id found in tx. chain id: %v", metadata.DestinationChainID)
	}

	destChainInfo, err := cUtils.GetDestChainInfoResult(metadata.DestinationChainID, destChain, appConfig)
	if err != nil {
		return err
	}

	multisigUtxo, treasuryUtxoAmount, err := utils.ValidateTxOutputs(tx, appConfig, false, true)
	if err != nil {
		return err
	}

	if err := p.validateOperationAndReceiverLimits(metadata, srcChain.Cardano, appConfig); err != nil {
		return err
	}

	currencySrcID, err := srcChain.Cardano.GetCurrencyID()
	if err != nil {
		return err
	}

	receiverCtx := &receiverValidationCtxCardanoSrc{
		cardanoSrcConfig: srcChain.Cardano,
		metadata:         metadata,
		ReceiverValidationContext: cCore.ReceiverValidationContext{
			CardanoDestConfig: destChain.Cardano,
			EthDestConfig:     destChain.Eth,
			SolanaDestConfig:  destChain.Solana,
			BitcoinDestConfig: destChain.Bitcoin,
			DestFeeAddress:    destChainInfo.FeeAddress,
			BridgingSettings:  &appConfig.BridgingSettings,
			MinColCoinsAllowedToBridge: cUtils.MaxBigInt(
				common.DfmToWei(new(big.Int).SetUint64(srcChain.Cardano.MinColCoinsAllowedToBridge)),
				destChainInfo.MinColCoinsAllowedToBridge),
			AmountsSums:    make(map[uint16]*big.Int),
			CurrencySrcID:  currencySrcID,
			CurrencyDestID: destChainInfo.CurrencyTokenID,
		},
	}

	if destChain.Bitcoin != nil {
		// The receivers of a batch must fit one TRUC transaction: MaxNumberOfTransactions x
		// MaxReceiversPerBridgingRequest x 43 vB (a P2TR/P2WSH output) within
		// txbuilder.ReceiverOutputBudget, or the batcher alerts ErrTooManyOutputs. The batch size
		// is set on Blade, so this is an operator rule (README, bridge-admin), not checked here.
		receiverCtx.bitcoinRule, err = cUtils.NewBitcoinReceiverRule(destChain.Bitcoin, appConfig)
		if err != nil {
			return err
		}
	}

	for _, receiver := range metadata.Transactions {
		if err := p.validateReceiver(&receiver, receiverCtx); err != nil {
			return err
		}
	}

	if receiverCtx.bitcoinRule != nil {
		// at least one payout, and the per transfer cap of the Bitcoin chain
		if err := receiverCtx.bitcoinRule.ValidatePayouts(); err != nil {
			return err
		}
	}

	if err := p.validateTokenAmounts(
		multisigUtxo, treasuryUtxoAmount, receiverCtx,
	); err != nil {
		return err
	}

	return nil
}

func (p *BridgingRequestedProcessorSkylineImpl) preValidate(
	tx *core.CardanoTx,
	appConfig *cCore.AppConfig,
) error {
	if err := p.refundRequestProcessor.HandleBridgingProcessorPreValidate(tx, appConfig); err != nil {
		return err
	}

	if err := utils.ValidateOutputsHaveUnknownTokens(tx, appConfig, false); err != nil {
		return err
	}

	return nil
}

func (p *BridgingRequestedProcessorSkylineImpl) validateOperationAndReceiverLimits(
	metadata *common.BridgingRequestMetadata,
	cardanoSrcConfig *cCore.CardanoChainConfig,
	appConfig *cCore.AppConfig,
) error {
	if metadata.OperationFee < cardanoSrcConfig.MinOperationFee {
		return fmt.Errorf("operation fee in metadata receivers is less than minimum: fee %d, minFee %d, metadata %v",
			metadata.OperationFee, cardanoSrcConfig.MinOperationFee, metadata)
	}

	if len(metadata.Transactions) > appConfig.BridgingSettings.MaxReceiversPerBridgingRequest {
		return fmt.Errorf("number of receivers in metadata greater than maximum allowed - no: %v, max: %v, metadata: %v",
			len(metadata.Transactions), appConfig.BridgingSettings.MaxReceiversPerBridgingRequest, metadata)
	}

	if appConfig.ChainIDConverter.IsSolanaChainID(metadata.DestinationChainID) && len(metadata.Transactions) > 1 {
		return fmt.Errorf("solana destination chain does not support multiple receivers: %v", metadata)
	}

	return nil
}

func (p *BridgingRequestedProcessorSkylineImpl) validateReceiver(
	receiver *sendtx.BridgingRequestMetadataTransaction,
	ctx *receiverValidationCtxCardanoSrc,
) error {
	receiverAddr := strings.Join(receiver.Address, "")

	if cUtils.NormalizeAddr(receiverAddr) == cUtils.NormalizeAddr(ctx.DestFeeAddress) {
		if ctx.CurrencySrcID != receiver.TokenID {
			return fmt.Errorf("fee receiver metadata invalid. metadata: %v, receiver: %v", ctx.metadata, receiver)
		}

		ctx.feeSum += receiver.Amount

		return nil
	}

	tokenPair, err := cUtils.GetTokenPair(
		ctx.cardanoSrcConfig.DestinationChains,
		ctx.cardanoSrcConfig.ChainID,
		ctx.metadata.DestinationChainID,
		receiver.TokenID,
	)
	if err != nil {
		return fmt.Errorf("invalid receiver. metadata: %v, receiver: %v, err: %w", ctx.metadata, receiver, err)
	}

	switch {
	case ctx.CardanoDestConfig != nil:
		return p.validateReceiverCardano(ctx, receiver, tokenPair)
	case ctx.EthDestConfig != nil:
		return p.validateReceiverEth(ctx, receiver, tokenPair)
	case ctx.SolanaDestConfig != nil:
		return p.validateReceiverSolana(ctx, receiver, tokenPair)
	case ctx.BitcoinDestConfig != nil:
		return p.validateReceiverBitcoin(ctx, receiver, tokenPair)
	default:
		return fmt.Errorf("invalid destination chain config")
	}
}

// validateReceiverBitcoin admits wrapped BTC toward BTC and AP3X toward the rune only, and a receiver the
// Bitcoin batcher can pay: the amount (DFM, 1 DFM = 100 sat) goes through the batcher's receiver rule in wei.
func (p *BridgingRequestedProcessorSkylineImpl) validateReceiverBitcoin(
	ctx *receiverValidationCtxCardanoSrc,
	receiver *sendtx.BridgingRequestMetadataTransaction,
	tokenPair *common.TokenPair,
) error {
	if ctx.bitcoinRule == nil {
		return fmt.Errorf("no bitcoin receiver rule for destination %s", ctx.metadata.DestinationChainID)
	}

	validatePair, validateAddr := ctx.bitcoinRule.ValidateTokenPair, ctx.bitcoinRule.ValidateReceiver
	if ctx.bitcoinRule.IsRunePair(tokenPair) {
		validatePair, validateAddr = ctx.bitcoinRule.ValidateRuneTokenPair, ctx.bitcoinRule.ValidateRuneReceiver
	}

	if err := validatePair(tokenPair, ctx.cardanoSrcConfig.ChainID, ctx.CurrencySrcID); err != nil {
		return fmt.Errorf("invalid receiver. metadata: %v, receiver: %v, err: %w", ctx.metadata, receiver, err)
	}

	receiverAddr := strings.Join(receiver.Address, "")
	amountWei := common.DfmToWei(new(big.Int).SetUint64(receiver.Amount))

	if err := validateAddr(receiverAddr, amountWei); err != nil {
		return fmt.Errorf("invalid bitcoin receiver. metadata: %v, receiver: %v, err: %w", ctx.metadata, receiver, err)
	}

	return p.validateReceiverEthOrSol(ctx, receiver, tokenPair, ctx.CurrencySrcID)
}

func (p *BridgingRequestedProcessorSkylineImpl) validateReceiverEthOrSol(
	ctx *receiverValidationCtxCardanoSrc,
	receiver *sendtx.BridgingRequestMetadataTransaction,
	tokenPair *common.TokenPair,
	currencyTokenID uint16,
) error {
	if tokenPair.SourceTokenID == currencyTokenID {
		// check min utxo when currency on source
		if receiver.Amount < ctx.cardanoSrcConfig.UtxoMinAmount {
			return fmt.Errorf(
				"found an utxo value below minimum value in metadata receivers. metadata: %v, receiver: %v",
				ctx.metadata, receiver)
		}
	} else {
		minColCoinsDfm := common.WeiToDfm(ctx.MinColCoinsAllowedToBridge)
		if new(big.Int).SetUint64(receiver.Amount).Cmp(minColCoinsDfm) < 0 {
			// check colored coin min amount
			return fmt.Errorf(
				"receiver amount of token with ID %d too low: got %d, minimum allowed %v (%v wei); metadata: %v, receiver: %v",
				receiver.TokenID,
				receiver.Amount,
				minColCoinsDfm,
				ctx.MinColCoinsAllowedToBridge,
				ctx.metadata,
				receiver,
			)
		}
	}

	if nativeTokensSum, ok := ctx.AmountsSums[tokenPair.SourceTokenID]; ok {
		nativeTokensSum.Add(nativeTokensSum, new(big.Int).SetUint64(receiver.Amount))
	} else {
		ctx.AmountsSums[tokenPair.SourceTokenID] = new(big.Int).SetUint64(receiver.Amount)
	}

	return nil
}

func (p *BridgingRequestedProcessorSkylineImpl) validateReceiverSolana(
	ctx *receiverValidationCtxCardanoSrc,
	receiver *sendtx.BridgingRequestMetadataTransaction,
	tokenPair *common.TokenPair,
) error {
	receiverAddr := strings.Join(receiver.Address, "")

	if !common.IsValidSolanaReceiverAddress(receiverAddr) {
		return fmt.Errorf(
			"found an invalid receiver addr in metadata. metadata: %v, receiver: %v", ctx.metadata, receiver)
	}

	return p.validateReceiverEthOrSol(ctx, receiver, tokenPair, ctx.CurrencyDestID)
}

func (p *BridgingRequestedProcessorSkylineImpl) validateReceiverCardano(
	ctx *receiverValidationCtxCardanoSrc,
	receiver *sendtx.BridgingRequestMetadataTransaction,
	tokenPair *common.TokenPair,
) error {
	receiverAddr := strings.Join(receiver.Address, "")

	if !cardanotx.IsValidReceiverAddress(receiverAddr, ctx.CardanoDestConfig.NetworkID) {
		return fmt.Errorf(
			"found an invalid receiver addr in metadata. metadata: %v, receiver: %v", ctx.metadata, receiver)
	}

	// check min utxo when on destination
	if tokenPair.DestinationTokenID == ctx.CurrencyDestID {
		if receiver.Amount < ctx.CardanoDestConfig.UtxoMinAmount {
			return fmt.Errorf(
				"found an utxo value below minimum value in metadata receivers. metadata: %v, receiver: %v",
				ctx.metadata, receiver)
		}
	}

	if tokenPair.SourceTokenID == ctx.CurrencySrcID {
		// check min utxo when currency on source
		if receiver.Amount < ctx.cardanoSrcConfig.UtxoMinAmount {
			return fmt.Errorf(
				"found an utxo value below minimum value in metadata receivers. metadata: %v, receiver: %v",
				ctx.metadata, receiver)
		}
	}

	if tokenPair.SourceTokenID != ctx.CurrencySrcID &&
		tokenPair.DestinationTokenID != ctx.CurrencyDestID {
		// source token is not currency and is not wrapped token - it's colored coin on source
		minColCoinsDfm := common.WeiToDfm(ctx.MinColCoinsAllowedToBridge)
		if new(big.Int).SetUint64(receiver.Amount).Cmp(minColCoinsDfm) < 0 {
			return fmt.Errorf(
				"receiver amount of token with ID %d too low: got %d, minimum allowed %v (%v wei); metadata: %v, receiver: %v",
				receiver.TokenID,
				receiver.Amount,
				minColCoinsDfm,
				ctx.MinColCoinsAllowedToBridge,
				ctx.metadata,
				receiver,
			)
		}
	}

	if nativeTokensSum, ok := ctx.AmountsSums[tokenPair.SourceTokenID]; ok {
		nativeTokensSum.Add(nativeTokensSum, new(big.Int).SetUint64(receiver.Amount))
	} else {
		ctx.AmountsSums[tokenPair.SourceTokenID] = new(big.Int).SetUint64(receiver.Amount)
	}

	return nil
}

func (p *BridgingRequestedProcessorSkylineImpl) validateReceiverEth(
	ctx *receiverValidationCtxCardanoSrc,
	receiver *sendtx.BridgingRequestMetadataTransaction,
	tokenPair *common.TokenPair,
) error {
	receiverAddr := strings.Join(receiver.Address, "")

	if !goEthCommon.IsHexAddress(receiverAddr) {
		return fmt.Errorf(
			"found an invalid eth receiver addr in metadata. metadata: %v, receiver: %v",
			ctx.metadata, receiver)
	}

	return p.validateReceiverEthOrSol(ctx, receiver, tokenPair, ctx.CurrencySrcID)
}

func (p *BridgingRequestedProcessorSkylineImpl) validateTokenAmounts(
	multisigUtxo *indexer.TxOutput, treasuryUtxoAmount uint64,
	receiverCtx *receiverValidationCtxCardanoSrc,
) error {
	cardanoSrcConfig := receiverCtx.cardanoSrcConfig
	metadata := receiverCtx.metadata

	nativeCurrencySum, ok := receiverCtx.AmountsSums[receiverCtx.CurrencySrcID]
	if !ok {
		nativeCurrencySum = new(big.Int).SetInt64(0)
	}

	// Remove currency entry from the map
	delete(receiverCtx.AmountsSums, receiverCtx.CurrencySrcID)

	maxCurrAmt := receiverCtx.BridgingSettings.MaxAmountAllowedToBridge
	if maxCurrAmt != nil && maxCurrAmt.Sign() > 0 && nativeCurrencySum.Cmp(common.WeiToDfm(maxCurrAmt)) == 1 {
		return fmt.Errorf("sum of receiver amounts: %v greater than maximum allowed: %v (%v wei)",
			nativeCurrencySum, common.WeiToDfm(maxCurrAmt), maxCurrAmt)
	}

	// update fee amount if needed with sum of fee address receivers
	metadata.BridgingFee += receiverCtx.feeSum
	nativeCurrencySum.Add(nativeCurrencySum, new(big.Int).SetUint64(metadata.BridgingFee))

	minBridgingFee := cardanoSrcConfig.GetMinBridgingFee(
		len(receiverCtx.AmountsSums) > 0 || len(multisigUtxo.Tokens) > 0,
	)

	if metadata.BridgingFee < minBridgingFee {
		return fmt.Errorf("bridging fee in metadata receivers is less than minimum: fee %d, minFee %d, metadata %v",
			metadata.BridgingFee, minBridgingFee, metadata)
	}

	if treasuryUtxoAmount != metadata.OperationFee {
		return fmt.Errorf("treasury utxo amount %d does not match operation fee %d in metadata",
			treasuryUtxoAmount, metadata.OperationFee)
	}

	nativeTokensNamesInMetadata := make(map[string]struct{}, len(receiverCtx.AmountsSums))

	for tokenID, tokenAmount := range receiverCtx.AmountsSums {
		tokenName := cardanoSrcConfig.Tokens[tokenID].ChainSpecific

		nativeToken, err := cardanowallet.NewTokenWithFullNameTry(tokenName)
		if err != nil {
			return err
		}

		nativeTokensNamesInMetadata[nativeToken.String()] = struct{}{}

		multisigTokenAmount := new(big.Int).SetUint64(cardanotx.GetTokenAmount(multisigUtxo, nativeToken.String()))

		if tokenAmount.Cmp(multisigTokenAmount) != 0 {
			return fmt.Errorf("multisig native token with ID: %d amount mismatch: expected %v but got %v",
				tokenID, tokenAmount, multisigTokenAmount)
		}
	}

	for _, tokenAmount := range multisigUtxo.Tokens {
		if _, ok := nativeTokensNamesInMetadata[tokenAmount.TokenName()]; !ok {
			tokFullAmnt := cardanotx.GetTokenAmount(multisigUtxo, tokenAmount.TokenName())

			return fmt.Errorf("multisig native token: %s amount mismatch: expected 0 but got %v",
				tokenAmount.TokenName(), tokFullAmnt)
		}
	}

	var err error

	srcMinUtxo := cardanoSrcConfig.UtxoMinAmount
	if len(receiverCtx.AmountsSums) > 0 {
		srcMinUtxo, err = p.calculateMinUtxo(
			cardanoSrcConfig, multisigUtxo.Address, receiverCtx.AmountsSums)
		if err != nil {
			return fmt.Errorf("failed to calculate src minUtxo for chainID: %s. err: %w",
				cardanoSrcConfig.ChainID, err)
		}
	}

	minCurrency := srcMinUtxo + minBridgingFee
	if new(big.Int).SetUint64(minCurrency).Cmp(nativeCurrencySum) == 1 {
		return fmt.Errorf("sum of receiver amounts+fee is under the minimum allowed: min %v but got %v",
			minCurrency, nativeCurrencySum)
	}

	maxTokenAmt := receiverCtx.BridgingSettings.MaxTokenAmountAllowedToBridge
	if maxTokenAmt != nil && maxTokenAmt.Sign() > 0 {
		maxTokenAmtDfm := common.WeiToDfm(maxTokenAmt)
		for tokenID, tokenAmount := range receiverCtx.AmountsSums {
			if tokenAmount.Cmp(maxTokenAmtDfm) == 1 {
				return fmt.Errorf("sum of native token with ID %d: %v greater than maximum allowed: %v (%v wei)",
					tokenID, tokenAmount, maxTokenAmtDfm, maxTokenAmt)
			}
		}
	}

	if nativeCurrencySum.Cmp(new(big.Int).SetUint64(multisigUtxo.Amount)) != 0 {
		return fmt.Errorf(
			"multisig amount is not equal to sum of receiver amounts+fee: expected %v but got %v",
			multisigUtxo.Amount, nativeCurrencySum)
	}

	return nil
}

func (p *BridgingRequestedProcessorSkylineImpl) calculateMinUtxo(
	config *cCore.CardanoChainConfig, receiverAddr string, nativeTokensSum map[uint16]*big.Int,
) (uint64, error) {
	builder, err := cardanowallet.NewTxBuilder(cardanowallet.ResolveCardanoCliBinary(config.CardanoCliBinaryName))
	if err != nil {
		return 0, err
	}

	defer builder.Dispose()

	chainInfo, exists := p.chainInfos[config.ChainID]
	if !exists {
		return 0, fmt.Errorf("chain info not found for chainID: %s", config.ChainID)
	}

	protocolParams := chainInfo.GetProtocolParams()

	builder.SetProtocolParameters(protocolParams)

	tokenAmounts := make([]cardanowallet.TokenAmount, 0, len(nativeTokensSum))

	for tokenID, tokenAmount := range nativeTokensSum {
		tokenName := config.Tokens[tokenID].ChainSpecific

		nativeToken, err := cardanowallet.NewTokenWithFullNameTry(tokenName)
		if err != nil {
			return 0, err
		}

		tokenAmounts = append(tokenAmounts, cardanowallet.NewTokenAmount(nativeToken, tokenAmount.Uint64()))
	}

	potentialTokenCost, err := cardanowallet.GetMinUtxoForSumMap(
		builder,
		receiverAddr,
		cardanowallet.GetTokensSumMap(tokenAmounts...),
		nil,
	)
	if err != nil {
		return 0, err
	}

	return max(config.UtxoMinAmount, potentialTokenCost), nil
}

func (p *BridgingRequestedProcessorSkylineImpl) processReceiverCardano(
	cardanoSrcConfig *cCore.CardanoChainConfig,
	cardanoDestConfig *cCore.CardanoChainConfig,
	receiver *sendtx.BridgingRequestMetadataTransaction,
	currencySrcID, currencyDestID uint16,
	totalTokensAmount *cCore.TotalTokensAmount,
) (*cCore.BridgingRequestReceiver, error) {
	var (
		receiverCurrency *big.Int
		receiverTokens   = big.NewInt(0)
	)

	receiverAddr := strings.Join(receiver.Address, "")

	tokenPair, err := cUtils.GetTokenPair(
		cardanoSrcConfig.DestinationChains, cardanoSrcConfig.ChainID,
		cardanoDestConfig.ChainID, receiver.TokenID)
	if err != nil {
		return nil, err
	}

	receiverAmountWei := common.DfmToWei(new(big.Int).SetUint64(receiver.Amount))

	if tokenPair.DestinationTokenID == currencyDestID {
		// currency on destination
		receiverCurrency = receiverAmountWei

		if cardanoDestConfig.AlwaysTrackCurrencyAndWrappedCurrency || tokenPair.TrackDestinationToken {
			totalTokensAmount.TrackDestTokenAmount(receiverAmountWei, big.NewInt(0))
		}
	} else {
		nativeTokensSum := map[uint16]*big.Int{
			tokenPair.DestinationTokenID: new(big.Int).SetUint64(receiver.Amount),
		}

		dstMinUtxo, err := p.calculateMinUtxo(cardanoDestConfig, receiverAddr, nativeTokensSum)
		if err != nil {
			return nil, fmt.Errorf("failed to calculate destination minUtxo for chainID: %s. err: %w",
				cardanoDestConfig.ChainID, err)
		}

		receiverCurrency = common.DfmToWei(new(big.Int).SetUint64(dstMinUtxo))
		totalTokensAmount.TrackDestTokenAmount(receiverCurrency, big.NewInt(0))

		receiverTokens = receiverAmountWei

		// wrapped token on destination
		if (cardanoDestConfig.AlwaysTrackCurrencyAndWrappedCurrency || tokenPair.TrackDestinationToken) &&
			cardanoDestConfig.Tokens[tokenPair.DestinationTokenID].IsWrappedCurrency {
			totalTokensAmount.TrackDestTokenAmount(big.NewInt(0), receiverAmountWei)
		}
	}

	if cardanoSrcConfig.AlwaysTrackCurrencyAndWrappedCurrency || tokenPair.TrackSourceToken {
		totalTokensAmount.TrackSourceTokenAmount(
			tokenPair.SourceTokenID,
			currencySrcID,
			receiverAmountWei,
			cardanoSrcConfig.Tokens,
		)
	}

	return &cCore.BridgingRequestReceiver{
		DestinationAddress: receiverAddr,
		Amount:             receiverCurrency,
		AmountWrapped:      receiverTokens,
		TokenId:            tokenPair.DestinationTokenID,
	}, nil
}

func (p *BridgingRequestedProcessorSkylineImpl) processReceiverEthOrSol(
	cardanoSrcConfig *cCore.CardanoChainConfig,
	destinationChainID string,
	receiver *sendtx.BridgingRequestMetadataTransaction,
	currencySrcID, currencyDestID uint16,
	destAlwaysTrackCurrencyAndWrappedCurrency bool,
	destTokens map[uint16]common.Token,
	totalTokensAmount *cCore.TotalTokensAmount,
) (*cCore.BridgingRequestReceiver, error) {
	receiverAddr := strings.Join(receiver.Address, "")

	tokenPair, err := cUtils.GetTokenPair(
		cardanoSrcConfig.DestinationChains, cardanoSrcConfig.ChainID,
		destinationChainID, receiver.TokenID)
	if err != nil {
		return nil, err
	}

	amount := big.NewInt(0)
	amountWrapped := big.NewInt(0)
	receiverAmountWei := common.DfmToWei(new(big.Int).SetUint64(receiver.Amount))

	// currency on destination
	if tokenPair.DestinationTokenID == currencyDestID {
		amount = receiverAmountWei

		if destAlwaysTrackCurrencyAndWrappedCurrency || tokenPair.TrackDestinationToken {
			totalTokensAmount.TrackDestTokenAmount(
				receiverAmountWei, big.NewInt(0),
			)
		}
	} else {
		amountWrapped = receiverAmountWei

		// wrapped token on destination
		if (destAlwaysTrackCurrencyAndWrappedCurrency || tokenPair.TrackDestinationToken) &&
			destTokens[tokenPair.DestinationTokenID].IsWrappedCurrency {
			totalTokensAmount.TrackDestTokenAmount(
				big.NewInt(0),
				receiverAmountWei,
			)
		}
	}

	if cardanoSrcConfig.AlwaysTrackCurrencyAndWrappedCurrency || tokenPair.TrackSourceToken {
		totalTokensAmount.TrackSourceTokenAmount(
			tokenPair.SourceTokenID,
			currencySrcID,
			receiverAmountWei,
			cardanoSrcConfig.Tokens,
		)
	}

	return &cCore.BridgingRequestReceiver{
		DestinationAddress: receiverAddr,
		Amount:             amount,
		AmountWrapped:      amountWrapped,
		TokenId:            tokenPair.DestinationTokenID,
	}, nil
}

func unmarshalBridgingRequestMetadata(
	chainConfig *cCore.CardanoChainConfig, txMetadata []byte,
) (*common.BridgingRequestMetadata, error) {
	metadataBC, err := common.UnmarshalMetadata[common.BridgingRequestMetadataBC](
		common.MetadataEncodingTypeCbor, txMetadata)
	if err != nil {
		return nil, err
	}

	return mapBCMetadataToCurrent(chainConfig, metadataBC)
}

// backward compatible metadata version
func mapBCMetadataToCurrent(
	chainConfig *cCore.CardanoChainConfig, metadataBC *common.BridgingRequestMetadataBC,
) (*common.BridgingRequestMetadata, error) {
	txs := make([]sendtx.BridgingRequestMetadataTransaction, len(metadataBC.Transactions))

	for i, tx := range metadataBC.Transactions {
		var (
			err     error
			ok      bool
			tokenID = tx.TokenID
		)

		// Token should never be 0
		if tx.TokenID == 0 {
			if tx.IsNativeTokenOnSrc_Obsolete == 0 {
				tokenID, err = chainConfig.GetCurrencyID()
				if err != nil {
					return nil, err
				}
			} else {
				tokenID, ok = chainConfig.GetWrappedTokenID()
				if !ok {
					return nil, fmt.Errorf("wrapped currency not found in chain config")
				}
			}
		}

		txs[i] = sendtx.BridgingRequestMetadataTransaction{
			Address: tx.Address,
			Amount:  tx.Amount,
			TokenID: tokenID,
		}
	}

	return &common.BridgingRequestMetadata{
		BridgingTxType:     sendtx.BridgingRequestType(metadataBC.BridgingTxType),
		DestinationChainID: metadataBC.DestinationChainID,
		SenderAddr:         metadataBC.SenderAddr,
		Transactions:       txs,
		BridgingFee:        metadataBC.BridgingFee,
		OperationFee:       metadataBC.OperationFee,
	}, nil
}

// processReceiverBitcoin shapes a receiver toward a Bitcoin chain. It is the single place for
// Bitcoin-specific receiver shaping: today it pays the BTC currency only, as the Bitcoin batcher
// requires: Amount in wei of whole satoshis, AmountWrapped 0. A future path for wrapped tokens on
// Bitcoin (Runes), with its own checks, goes here. The destination is tracked only when the pair
// says so (TrackDestinationToken, which ValidateDirectionConfig requires toward Bitcoin), the
// source as on every other path.
func (p *BridgingRequestedProcessorSkylineImpl) processReceiverBitcoin(
	cardanoSrcConfig *cCore.CardanoChainConfig,
	destConfig *cCore.BitcoinChainConfig,
	receiver *sendtx.BridgingRequestMetadataTransaction,
	currencySrcID, currencyDestID uint16,
	totalTokensAmount *cCore.TotalTokensAmount,
) (*cCore.BridgingRequestReceiver, error) {
	destinationChainID := destConfig.ChainID

	tokenPair, err := cUtils.GetTokenPair(
		cardanoSrcConfig.DestinationChains, cardanoSrcConfig.ChainID, destinationChainID, receiver.TokenID)
	if err != nil {
		return nil, err
	}

	runeToken, err := destConfig.GetRuneToken()
	if err != nil {
		return nil, err
	}

	amountWei := common.DfmToWei(new(big.Int).SetUint64(receiver.Amount)) // 1 DFM = 100 sat or rune units
	trackSource := cardanoSrcConfig.AlwaysTrackCurrencyAndWrappedCurrency || tokenPair.TrackSourceToken

	if runeToken != nil && tokenPair.DestinationTokenID == runeToken.TokenID {
		postageWei, err := common.SatsToWei(big.NewInt(txbuilder.RunePostage))
		if err != nil {
			return nil, err
		}

		// the bridge pays the postage from its bitcoin, whether the pair is tracked or not
		totalTokensAmount.TrackDestTokenAmount(postageWei, big.NewInt(0))

		if tokenPair.TrackDestinationToken {
			totalTokensAmount.TrackDestTokenAmount(big.NewInt(0), amountWei)
		}

		if trackSource {
			totalTokensAmount.TrackSourceTokenAmount(
				tokenPair.SourceTokenID, currencySrcID, amountWei, cardanoSrcConfig.Tokens)
		}

		return &cCore.BridgingRequestReceiver{
			DestinationAddress: strings.Join(receiver.Address, ""),
			Amount:             postageWei,
			AmountWrapped:      amountWei,
			TokenId:            tokenPair.DestinationTokenID,
		}, nil
	}

	// validation (BitcoinReceiverRule.ValidateTokenPair) admits only the currency besides the rune; checked
	// again so that nothing else can ever be shaped as a BTC payout
	if tokenPair.DestinationTokenID != currencyDestID {
		return nil, fmt.Errorf("bitcoin chain %s pays BTC only: destination token %d is not its currency %d",
			destinationChainID, tokenPair.DestinationTokenID, currencyDestID)
	}

	if tokenPair.TrackDestinationToken {
		totalTokensAmount.TrackDestTokenAmount(amountWei, big.NewInt(0))
	}

	if trackSource {
		totalTokensAmount.TrackSourceTokenAmount(
			tokenPair.SourceTokenID, currencySrcID, amountWei, cardanoSrcConfig.Tokens)
	}

	return &cCore.BridgingRequestReceiver{
		DestinationAddress: strings.Join(receiver.Address, ""),
		Amount:             amountWei,
		AmountWrapped:      big.NewInt(0),
		TokenId:            tokenPair.DestinationTokenID,
	}, nil
}
