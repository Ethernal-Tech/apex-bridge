package successtxprocessors

import (
	"fmt"
	"math/big"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	btcutils "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/utils"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	oUtils "github.com/Ethernal-Tech/apex-bridge/oracle_common/utils"
	"github.com/hashicorp/go-hclog"
)

var _ core.BitcoinTxSuccessRefundProcessor = (*RefundRequestProcessorImpl)(nil)

type RefundRequestProcessorImpl struct {
	logger hclog.Logger
}

func NewRefundRequestProcessor(logger hclog.Logger) *RefundRequestProcessorImpl {
	return &RefundRequestProcessorImpl{
		logger: logger.Named("bitcoin_refund_request_processor"),
	}
}

func (*RefundRequestProcessorImpl) GetType() common.BridgingTxType {
	return common.TxTypeRefundRequest
}

func (*RefundRequestProcessorImpl) PreValidate(tx *core.BitcoinTx, appConfig *oCore.AppConfig) error {
	return nil
}

func (*RefundRequestProcessorImpl) HandleBridgingProcessorPreValidate(
	tx *core.BitcoinTx, appConfig *oCore.AppConfig,
) error {
	if tx.BatchTryCount > appConfig.TryCountLimits.MaxBatchTryCount ||
		tx.SubmitTryCount > appConfig.TryCountLimits.MaxSubmitTryCount {
		return fmt.Errorf(
			"try count exceeded. BatchTryCount: (current, max)=(%d, %d), SubmitTryCount: (current, max)=(%d, %d)",
			tx.BatchTryCount, appConfig.TryCountLimits.MaxBatchTryCount,
			tx.SubmitTryCount, appConfig.TryCountLimits.MaxSubmitTryCount)
	}

	return nil
}

func (p *RefundRequestProcessorImpl) HandleBridgingProcessorError(
	claims *oCore.BridgeClaims, tx *core.BitcoinTx, appConfig *oCore.AppConfig,
	err error, errContext string,
) error {
	p.logger.Warn(fmt.Sprintf("%s. handing over to refund processor", errContext),
		"txHash", common.BitcoinTxHashBytesToString(tx.TxID[:]), "err", err)

	return p.ValidateAndAddClaim(claims, tx, appConfig)
}

func (p *RefundRequestProcessorImpl) ValidateAndAddClaim(
	claims *oCore.BridgeClaims, tx *core.BitcoinTx, appConfig *oCore.AppConfig,
) error {
	metadata, err := core.UnmarshalBtcMetadata[core.RefundBridgingRequestBtcMetadata](tx.Metadata)
	if err != nil {
		return fmt.Errorf("failed to unmarshal metadata: tx: %v, err: %w", tx, err)
	}

	if err := p.validate(tx, metadata, appConfig); err != nil {
		return fmt.Errorf("refund validation failed for tx: %v, err: %w", tx, err)
	}

	p.addRefundRequestClaim(claims, tx, metadata, appConfig)

	return nil
}

func (p *RefundRequestProcessorImpl) addRefundRequestClaim(
	claims *oCore.BridgeClaims, tx *core.BitcoinTx,
	metadata *core.RefundBridgingRequestBtcMetadata, appConfig *oCore.AppConfig,
) {
	chainConfig := appConfig.BitcoinChains[tx.OriginChainID]
	currencyID, _ := chainConfig.GetCurrencyID()
	chainIDConverter := appConfig.ChainIDConverter

	// the whole paid value goes back to the sender (less the bridging fee the batcher keeps), and
	// is tracked on the source chain only when the requested bridging path tracks its currency
	// (the same rule as the source total of a bridging claim: the fees always, the rest only on a
	// tracked path). When the tx is a valid bridging request the total is taken from the same plan
	// as the claim, so what a failed batch gives back is exactly what the claim added.
	originAmount, originRunes := p.originAmounts(tx, metadata, appConfig)

	// one entry for a deposit of the rune as well: the batcher pays the runes and the bitcoin of it with
	// bitcointx.ValidateRuneRefund
	tokenAmount := oCore.RefundTokenAmount{
		TokenId:        currencyID,
		AmountCurrency: new(big.Int).Set(tx.Value),
		AmountTokens:   big.NewInt(0),
	}

	if tx.Runes != nil {
		runeToken, _ := chainConfig.GetRuneToken() // checked by validate
		tokenAmount.TokenId = runeToken.TokenID
		tokenAmount.AmountTokens.Set(tx.Runes)
	}

	claim := oCore.RefundRequestClaim{
		OriginChainId:            chainIDConverter.ToChainIDNum(tx.OriginChainID),
		DestinationChainId:       chainIDConverter.ToChainIDNum(metadata.DestinationChainID), // unused for RefundRequestClaim
		OriginTransactionHash:    tx.TxID[:],
		OriginSenderAddress:      metadata.SenderAddr,
		OriginAmount:             originAmount,
		OriginWrappedAmount:      originRunes,
		OutputIndexes:            []byte{},
		ShouldDecrementHotWallet: tx.BatchTryCount > 0,
		RetryCounter:             uint64(tx.RefundTryCount),
		TokenAmounts:             []oCore.RefundTokenAmount{tokenAmount},
	}

	claims.RefundRequestClaims = append(claims.RefundRequestClaims, claim)

	p.logger.Info("Added RefundRequestClaim",
		"txHash", common.BitcoinTxHashBytesToString(tx.TxID[:]),
		"claim", oCore.RefundRequestClaimString(claim, chainIDConverter))
}

func (*RefundRequestProcessorImpl) validate(
	tx *core.BitcoinTx, metadata *core.RefundBridgingRequestBtcMetadata, appConfig *oCore.AppConfig,
) error {
	if tx.RefundTryCount > appConfig.TryCountLimits.MaxRefundTryCount {
		return fmt.Errorf("try count exceeded. RefundTryCount: (current, max)=(%d, %d)",
			tx.RefundTryCount, appConfig.TryCountLimits.MaxRefundTryCount)
	}

	chainConfig := appConfig.BitcoinChains[tx.OriginChainID]
	if chainConfig == nil {
		return fmt.Errorf("unsupported chain id found in tx. chain id: %v", tx.OriginChainID)
	}

	if _, err := chainConfig.GetCurrencyID(); err != nil {
		return err
	}

	if tx.Value == nil {
		return fmt.Errorf("tx value is not set")
	}

	if tx.Runes != nil {
		runeToken, err := chainConfig.GetRuneToken()
		if err != nil {
			return err
		}

		if runeToken == nil {
			return fmt.Errorf("runes in a deposit of chain %s, which has no rune", chainConfig.ChainID)
		}

		return btcutils.ValidateRuneRefundTarget(chainConfig, appConfig, metadata.SenderAddr, tx.Value, tx.Runes)
	}

	// the sender address is the script of the first input: the refund goes only to a standard
	// script, and only when what is left after the bridging fee is above the dust limit
	if err := btcutils.ValidateRefundTarget(chainConfig, metadata.SenderAddr, tx.Value); err != nil {
		return err
	}

	for _, receiver := range metadata.Transactions {
		if _, exists := chainConfig.Tokens[receiver.TokenID]; !exists {
			return fmt.Errorf("token with ID %d is not registered in chain %s", receiver.TokenID, chainConfig.ChainID)
		}
	}

	return nil
}

// originAmounts are the amounts of bitcoin and of the rune the refund tracks at the source chain.
func (*RefundRequestProcessorImpl) originAmounts(
	tx *core.BitcoinTx, metadata *core.RefundBridgingRequestBtcMetadata, appConfig *oCore.AppConfig,
) (originAmount, originRunes *big.Int) {
	if bridging, err := core.UnmarshalBtcMetadata[core.BridgingRequestBtcMetadata](tx.Metadata); err == nil &&
		bridging.BridgingTxType == common.BridgingTxTypeBridgingRequest {
		if plan, err := (&BridgingRequestedProcessorImpl{}).plan(tx, bridging, appConfig); err == nil {
			return plan.sourceTotal(), plan.sourceRunes()
		}
	}

	// not a valid bridging request (a request that failed validation, or a payment without a note):
	// the whole value on a tracked path, else the fees of the request when it states them
	chainConfig := appConfig.BitcoinChains[tx.OriginChainID]
	tokenID, _ := chainConfig.GetCurrencyID()
	originAmount, originRunes = new(big.Int), new(big.Int)

	if tx.Runes != nil {
		runeToken, _ := chainConfig.GetRuneToken() // checked by validate
		tokenID = runeToken.TokenID
	}

	if tokenPair, err := oUtils.GetTokenPair(
		chainConfig.DestinationChains, chainConfig.ChainID, metadata.DestinationChainID, tokenID,
	); err == nil && tokenPair.TrackSourceToken {
		if tx.Runes != nil {
			originRunes.Set(tx.Runes)
		}

		return originAmount.Set(tx.Value), originRunes
	}

	for _, fee := range []*big.Int{metadata.BridgingFee, metadata.OperationFee} {
		if fee != nil && fee.Sign() > 0 {
			originAmount.Add(originAmount, fee)
		}
	}

	if originAmount.Cmp(tx.Value) > 0 {
		originAmount.Set(tx.Value)
	}

	return originAmount, originRunes
}
