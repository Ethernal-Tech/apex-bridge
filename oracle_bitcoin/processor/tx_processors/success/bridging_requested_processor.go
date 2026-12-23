package successtxprocessors

import (
	"errors"
	"fmt"
	"math/big"

	cardanotx "github.com/Ethernal-Tech/apex-bridge/cardano"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	oChain "github.com/Ethernal-Tech/apex-bridge/oracle_common/chain"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	oUtils "github.com/Ethernal-Tech/apex-bridge/oracle_common/utils"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	cardanowallet "github.com/Ethernal-Tech/cardano-infrastructure/wallet"
	goEthCommon "github.com/ethereum/go-ethereum/common"
	"github.com/hashicorp/go-hclog"
)

var _ core.BitcoinTxSuccessProcessor = (*BridgingRequestedProcessorImpl)(nil)

// minUtxoFn returns the minimum currency (DFM) a Cardano output with the tokens needs.
type minUtxoFn func(config *oCore.CardanoChainConfig, receiverAddr string, tokens map[uint16]*big.Int) (uint64, error)

type BridgingRequestedProcessorImpl struct {
	refundRequestProcessor core.BitcoinTxSuccessRefundProcessor
	logger                 hclog.Logger

	cardanoChainInfos map[string]*oChain.CardanoChainInfo
	calculateMinUtxo  minUtxoFn
}

// bridgingPlan is what a valid deposit turns into. Amounts are in wei.
// sourceTotal is what the bridging claim tracks on the source chain, in wei: the receiver amount
// (after the rounding) only when the path tracks the source token, plus the whole bridging fee
// (the note fee, the rounding remainder and the amount of a fee address receiver) and the operation
// fee. A refund after a failed batch gives back exactly this amount.
//
// For a deposit of the rune it is the bitcoin of the deposit: the fees and the postage. The rune is
// sourceRunes.
func (plan *bridgingPlan) sourceTotal() *big.Int {
	total := new(big.Int).Add(plan.bridgingFee, plan.operationFee)

	if plan.runes != nil {
		return total.Add(total, plan.postage)
	}

	if !plan.isFeeReceiver && plan.tokenPair != nil && plan.tokenPair.TrackSourceToken {
		total.Add(total, plan.receiverAmount)
	}

	return total
}

// sourceRunes is what the bridging claim tracks of the rune on the source chain, in wei: all that arrived.
func (plan *bridgingPlan) sourceRunes() *big.Int {
	if plan.runes == nil || !plan.tokenPair.TrackSourceToken {
		return big.NewInt(0)
	}

	return new(big.Int).Set(plan.runes)
}

type bridgingPlan struct {
	srcConfig     *oCore.BitcoinChainConfig
	destChain     oUtils.ChainConfigResult
	destInfo      *oUtils.DestChainInfo
	currencySrcID uint16

	receiver *core.BridgingRequestBtcMetadataTransaction
	// isFeeReceiver is true when the receiver is the fee address of the destination chain: its
	// amount is then a bridging fee and nothing is paid out.
	isFeeReceiver bool
	tokenPair     *common.TokenPair
	// receiverAmount is what the receiver is credited: the amount of the deposit, rounded down to
	// what the destination chain can represent.
	receiverAmount *big.Int
	// bridgingFee is the fee of the note plus the rounding remainder (and the amount of a fee
	// address receiver).
	bridgingFee *big.Int
	// noteFee is the fee of the note (plus the amount of a fee receiver): the part of the fee the
	// minimum bridging fee is checked on.
	noteFee      *big.Int
	operationFee *big.Int

	// runes is what arrived of the bridged rune, nil for a deposit of bitcoin. The part of it that the
	// destination cannot represent stays in the bridge.
	runes *big.Int
	// postage is the bitcoin the runes travel on. It stays in the bridge.
	postage *big.Int
}

func NewBitcoinBridgingRequestedProcessor(
	refundRequestProcessor core.BitcoinTxSuccessRefundProcessor,
	logger hclog.Logger,
	cardanoChainInfos map[string]*oChain.CardanoChainInfo,
) *BridgingRequestedProcessorImpl {
	p := &BridgingRequestedProcessorImpl{
		refundRequestProcessor: refundRequestProcessor,
		logger:                 logger.Named("bitcoin_bridging_requested_processor"),
		cardanoChainInfos:      cardanoChainInfos,
	}
	p.calculateMinUtxo = p.cardanoMinUtxo

	return p
}

func (*BridgingRequestedProcessorImpl) GetType() common.BridgingTxType {
	return common.BridgingTxTypeBridgingRequest
}

func (*BridgingRequestedProcessorImpl) PreValidate(tx *core.BitcoinTx, appConfig *oCore.AppConfig) error {
	return nil
}

func (p *BridgingRequestedProcessorImpl) ValidateAndAddClaim(
	claims *oCore.BridgeClaims, tx *core.BitcoinTx, appConfig *oCore.AppConfig,
) error {
	metadata, err := core.UnmarshalBtcMetadata[core.BridgingRequestBtcMetadata](tx.Metadata)
	if err != nil {
		return p.refundRequestProcessor.HandleBridgingProcessorError(
			claims, tx, appConfig, err, "failed to unmarshal btc metadata")
	}

	if metadata.BridgingTxType != p.GetType() {
		return p.refundRequestProcessor.HandleBridgingProcessorError(
			claims, tx, appConfig, nil, "ValidateAndAddClaim called for irrelevant tx")
	}

	p.logger.Debug("Validating relevant tx", "txHash", common.BitcoinTxHashBytesToString(tx.TxID[:]), "metadata", metadata)

	plan, err := p.validate(tx, metadata, appConfig)
	if err != nil {
		return p.refundRequestProcessor.HandleBridgingProcessorError(
			claims, tx, appConfig, err, "validation failed for tx")
	}

	return p.addBridgingRequestClaim(claims, tx, plan, appConfig)
}

func (p *BridgingRequestedProcessorImpl) validate(
	tx *core.BitcoinTx, metadata *core.BridgingRequestBtcMetadata, appConfig *oCore.AppConfig,
) (*bridgingPlan, error) {
	if err := p.refundRequestProcessor.HandleBridgingProcessorPreValidate(tx, appConfig); err != nil {
		return nil, err
	}

	return p.plan(tx, metadata, appConfig)
}

// plan validates the request and works out what it credits and tracks. It does not depend on the
// processor's state, so the refund processor uses it to find the source total of a request whose
// bridging claim was valid.
func (p *BridgingRequestedProcessorImpl) plan(
	tx *core.BitcoinTx, metadata *core.BridgingRequestBtcMetadata, appConfig *oCore.AppConfig,
) (*bridgingPlan, error) {
	srcChain := oUtils.GetChainConfigResult(appConfig, tx.OriginChainID)
	if srcChain.IsNone() || srcChain.Bitcoin == nil {
		return nil, fmt.Errorf("unsupported chain id found in tx. chain id: %v", tx.OriginChainID)
	}

	destChain := oUtils.GetChainConfigResult(appConfig, metadata.DestinationChainID)
	if destChain.IsNone() {
		return nil, fmt.Errorf("unsupported chain id found in tx. chain id: %v", metadata.DestinationChainID)
	}

	if metadata.DestinationChainID == tx.OriginChainID {
		return nil, fmt.Errorf("destination chain is the origin chain: %v", metadata.DestinationChainID)
	}

	// a bitcoin destination (bitcoin to bitcoin) is not supported: the oracle does not credit it
	if destChain.Bitcoin != nil {
		return nil, fmt.Errorf("bitcoin destination is not supported: %v", metadata.DestinationChainID)
	}

	destInfo, err := oUtils.GetDestChainInfoResult(metadata.DestinationChainID, destChain, appConfig)
	if err != nil {
		return nil, err
	}

	currencySrcID, err := srcChain.Bitcoin.GetCurrencyID()
	if err != nil {
		return nil, err
	}

	plan := &bridgingPlan{
		srcConfig:     srcChain.Bitcoin,
		destChain:     destChain,
		destInfo:      destInfo,
		currencySrcID: currencySrcID,
	}

	if err := p.validateShape(tx, metadata, plan); err != nil {
		return nil, err
	}

	if err := p.validateReceiver(metadata, plan); err != nil {
		return nil, err
	}

	if err := p.validateAmounts(tx, metadata, plan, appConfig); err != nil {
		return nil, err
	}

	return plan, nil
}

// validateShape checks what a SKY note always satisfies: one receiver of the currency, or of the rune when
// runes arrived, fees and the minimum operation fee.
func (p *BridgingRequestedProcessorImpl) validateShape(
	tx *core.BitcoinTx, metadata *core.BridgingRequestBtcMetadata, plan *bridgingPlan,
) error {
	if len(metadata.Transactions) != 1 {
		return fmt.Errorf("a bitcoin deposit has exactly one receiver, found %d: %v",
			len(metadata.Transactions), metadata)
	}

	receiver := metadata.Transactions[0]

	if receiver.Amount == nil || receiver.Amount.Sign() <= 0 ||
		metadata.BridgingFee == nil || metadata.BridgingFee.Sign() < 0 ||
		metadata.OperationFee == nil || metadata.OperationFee.Sign() < 0 {
		return fmt.Errorf("amounts missing or out of range in metadata: %v", metadata)
	}

	if err := plan.setToken(tx, &receiver); err != nil {
		return fmt.Errorf("%w. metadata: %v", err, metadata)
	}

	minOperationFee, err := common.SatsToWei(new(big.Int).SetUint64(plan.srcConfig.MinOperationFee))
	if err != nil {
		return err
	}

	if metadata.OperationFee.Cmp(minOperationFee) < 0 {
		return fmt.Errorf("operation fee in metadata is less than minimum: %v", metadata)
	}

	plan.receiver = &receiver
	plan.operationFee = new(big.Int).Set(metadata.OperationFee)

	return nil
}

// setToken checks that the request is for what the deposit brought: the rune when runes arrived, else the
// currency.
func (plan *bridgingPlan) setToken(tx *core.BitcoinTx, receiver *core.BridgingRequestBtcMetadataTransaction) error {
	if tx.Runes == nil {
		if receiver.TokenID != plan.currencySrcID {
			return errors.New("only the currency can be bridged from bitcoin without runes")
		}

		return nil
	}

	runeToken, err := plan.srcConfig.GetRuneToken()
	if err != nil {
		return err
	}

	if runeToken == nil || receiver.TokenID != runeToken.TokenID || receiver.Amount.Cmp(tx.Runes) != 0 {
		return fmt.Errorf("the request does not bridge the %v wei of the rune that arrived", tx.Runes)
	}

	plan.runes = new(big.Int).Set(tx.Runes)

	plan.postage, err = common.SatsToWei(big.NewInt(txbuilder.RunePostage))

	return err
}

func (p *BridgingRequestedProcessorImpl) validateReceiver(
	metadata *core.BridgingRequestBtcMetadata, plan *bridgingPlan,
) error {
	receiver := plan.receiver
	plan.receiverAmount = new(big.Int).Set(receiver.Amount)
	plan.bridgingFee = new(big.Int).Set(metadata.BridgingFee)
	// the minimum bridging fee is checked on the fee of the note (and on the amount of a fee
	// receiver, which is a fee too), never on the rounding remainder added below
	plan.noteFee = new(big.Int).Set(metadata.BridgingFee)

	if oUtils.NormalizeAddr(receiver.Address) == oUtils.NormalizeAddr(plan.destInfo.FeeAddress) {
		if plan.runes != nil {
			return fmt.Errorf("runes cannot be a bridging fee. metadata: %v", metadata)
		}

		// the amount is a fee: nothing is paid to a receiver
		plan.isFeeReceiver = true
		plan.bridgingFee.Add(plan.bridgingFee, receiver.Amount)
		plan.noteFee.Add(plan.noteFee, receiver.Amount)
		plan.receiverAmount = big.NewInt(0)

		return nil
	}

	tokenPair, err := oUtils.GetTokenPair(
		plan.srcConfig.DestinationChains, plan.srcConfig.ChainID, metadata.DestinationChainID, receiver.TokenID)
	if err != nil {
		return fmt.Errorf("invalid receiver. metadata: %v, receiver: %v, err: %w", metadata, receiver, err)
	}

	plan.tokenPair = tokenPair

	if plan.runes != nil {
		return p.validateRuneReceiver(metadata, plan)
	}

	switch {
	case plan.destChain.Cardano != nil:
		return p.validateReceiverCardano(metadata, plan)
	case plan.destChain.Eth != nil:
		if !goEthCommon.IsHexAddress(receiver.Address) {
			return fmt.Errorf("found an invalid eth receiver addr in metadata. metadata: %v, receiver: %v",
				metadata, receiver)
		}
	case plan.destChain.Solana != nil:
		if !common.IsValidSolanaReceiverAddress(receiver.Address) {
			return fmt.Errorf("found an invalid receiver addr in metadata. metadata: %v, receiver: %v",
				metadata, receiver)
		}
	default:
		return fmt.Errorf("invalid destination chain config")
	}

	return nil
}

// validateRuneReceiver checks the receiver of a deposit of the rune. The rune is AP3X, so it is bridged only
// to a chain with that currency. The amount is rounded down to what the chain can represent; the rest is not
// credited and stays in the bridge.
func (p *BridgingRequestedProcessorImpl) validateRuneReceiver(
	metadata *core.BridgingRequestBtcMetadata, plan *bridgingPlan,
) error {
	destConfig := plan.destChain.Cardano

	if destConfig == nil || plan.tokenPair.DestinationTokenID != plan.destInfo.CurrencyTokenID {
		return fmt.Errorf("the rune can be bridged only to the currency of a cardano chain. metadata: %v", metadata)
	}

	if !cardanotx.IsValidReceiverAddress(plan.receiver.Address, destConfig.NetworkID) {
		return fmt.Errorf("found an invalid receiver addr in metadata. metadata: %v, receiver: %v",
			metadata, plan.receiver)
	}

	dfm := common.WeiToDfm(plan.runes)
	if dfm.Cmp(new(big.Int).SetUint64(destConfig.UtxoMinAmount)) < 0 {
		return fmt.Errorf("found an utxo value below minimum value in metadata receivers: %v", metadata)
	}

	plan.receiverAmount = common.DfmToWei(dfm)

	return nil
}

// validateReceiverCardano checks the address and rounds the amount to what a 6 decimal chain
// represents: floor(amount / 100 sat) * 100 sat is credited and the remainder is added to the
// bridging fee, so what the oracle tracks stays exact.
func (p *BridgingRequestedProcessorImpl) validateReceiverCardano(
	metadata *core.BridgingRequestBtcMetadata, plan *bridgingPlan,
) error {
	receiver := plan.receiver
	destConfig := plan.destChain.Cardano

	if !cardanotx.IsValidReceiverAddress(receiver.Address, destConfig.NetworkID) {
		return fmt.Errorf("found an invalid receiver addr in metadata. metadata: %v, receiver: %v", metadata, receiver)
	}

	sats, err := common.WeiToSats(receiver.Amount)
	if err != nil {
		return fmt.Errorf("receiver amount is not a whole number of satoshis: %w", err)
	}

	bridgedSats, remainderSats, err := common.SplitSatsForDfm(sats)
	if err != nil {
		return err
	}

	bridgedWei, err := common.SatsToWei(bridgedSats)
	if err != nil {
		return err
	}

	remainderWei, err := common.SatsToWei(remainderSats)
	if err != nil {
		return err
	}

	plan.receiverAmount = bridgedWei
	plan.bridgingFee.Add(plan.bridgingFee, remainderWei)

	if plan.tokenPair.DestinationTokenID == plan.destInfo.CurrencyTokenID {
		utxoMinWeiDest := common.DfmToWei(new(big.Int).SetUint64(destConfig.UtxoMinAmount))
		if bridgedWei.Cmp(utxoMinWeiDest) < 0 {
			return fmt.Errorf("found an utxo value below minimum value in metadata receivers: %v", metadata)
		}
	}

	return nil
}

// validateAmounts applies the amount rules:
//   - the minimum amount is checked on the delivered amount (after the Cardano rounding);
//   - the minimum bridging fee is checked on the fee of the note alone;
//   - the per transfer cap is checked on the paid value V, in satoshis (the chain's own cap) and
//     in wei (the shared cap);
//   - V is exactly amount + bridging fee + operation fee as written in the note, with the postage in place
//     of the amount for a deposit of the rune;
//   - the rune has the shared cap of tokens, and no minimum of the source chain, which is in satoshis.
func (p *BridgingRequestedProcessorImpl) validateAmounts(
	tx *core.BitcoinTx, metadata *core.BridgingRequestBtcMetadata, plan *bridgingPlan, appConfig *oCore.AppConfig,
) error {
	receiver := plan.receiver

	if !plan.isFeeReceiver {
		minColCoinsSrc, err := common.SatsToWei(new(big.Int).SetUint64(plan.srcConfig.MinColCoinsAllowedToBridge))
		if err != nil {
			return err
		}

		minAmount := plan.destInfo.MinColCoinsAllowedToBridge
		if plan.runes == nil {
			minAmount = oUtils.MaxBigInt(minColCoinsSrc, minAmount)
		}

		if plan.receiverAmount.Cmp(minAmount) < 0 {
			return fmt.Errorf("receiver amount %v is below minimum allowed %v: %v", plan.receiverAmount, minAmount, metadata)
		}
	}

	if plan.noteFee.Cmp(plan.srcConfig.MinFeeForBridging) < 0 {
		return fmt.Errorf("bridging fee in metadata is less than minimum: %v", metadata)
	}

	// V = amount + bridging fee + operation fee, as written in the note; the rounding does not
	// change the sum
	paid := receiver.Amount
	if plan.runes != nil {
		paid = plan.postage

		maxAmount := appConfig.BridgingSettings.MaxTokenAmountAllowedToBridge
		if maxAmount != nil && maxAmount.Sign() > 0 && plan.runes.Cmp(maxAmount) > 0 {
			return fmt.Errorf("rune amount %v is greater than the maximum allowed: %v", plan.runes, maxAmount)
		}
	}

	expected := new(big.Int).Add(paid, metadata.BridgingFee)
	expected.Add(expected, metadata.OperationFee)

	if tx.Value == nil || tx.Value.Cmp(expected) != 0 {
		return fmt.Errorf("tx value is not equal to receiver amount + bridging fee + operation fee: expected %v but got %v",
			expected, tx.Value)
	}

	return validateCap(tx.Value, plan.srcConfig, appConfig)
}

// validateCap checks the paid value against the per transfer caps: the per chain cap in satoshis
// (required) and the shared cap in wei when it is set.
func validateCap(paidWei *big.Int, config *oCore.BitcoinChainConfig, appConfig *oCore.AppConfig) error {
	paidSats, err := common.WeiToSats(paidWei)
	if err != nil {
		return fmt.Errorf("paid value is not a whole number of satoshis: %w", err)
	}

	if config.MaxAmountAllowedToBridgeSats == 0 {
		return fmt.Errorf("chain %s has no maximum amount allowed to bridge", config.ChainID)
	}

	if !paidSats.IsUint64() || paidSats.Uint64() > config.MaxAmountAllowedToBridgeSats {
		return fmt.Errorf("paid value %v sat is greater than the maximum allowed: %d sat",
			paidSats, config.MaxAmountAllowedToBridgeSats)
	}

	maxAmount := appConfig.BridgingSettings.MaxAmountAllowedToBridge
	if maxAmount != nil && maxAmount.Sign() > 0 && paidWei.Cmp(maxAmount) > 0 {
		return fmt.Errorf("paid value %v is greater than the maximum allowed: %v", paidWei, maxAmount)
	}

	return nil
}

func (p *BridgingRequestedProcessorImpl) addBridgingRequestClaim(
	claims *oCore.BridgeClaims, tx *core.BitcoinTx, plan *bridgingPlan, appConfig *oCore.AppConfig,
) error {
	chainIDConverter := appConfig.ChainIDConverter

	var (
		receivers         = make([]oCore.BridgingRequestReceiver, 0, 2)
		totalTokensAmount = oCore.NewTotalTokensAmount()
		destinationChain  string
	)

	switch {
	case plan.destChain.Cardano != nil:
		destinationChain = plan.destChain.Cardano.ChainID
	case plan.destChain.Eth != nil:
		destinationChain = plan.destChain.Eth.ChainID
	case plan.destChain.Solana != nil:
		destinationChain = plan.destChain.Solana.ChainID
	case plan.destChain.Bitcoin != nil:
		destinationChain = plan.destChain.Bitcoin.ChainID
	default:
		return fmt.Errorf("unknown destination chain type: %s", plan.destChain.GetChainType())
	}

	if !plan.isFeeReceiver {
		var (
			brReceiver *oCore.BridgingRequestReceiver
			err        error
		)

		switch {
		case plan.destChain.Cardano != nil:
			brReceiver, err = p.processReceiverCardano(plan, totalTokensAmount)
		case plan.destChain.Eth != nil:
			brReceiver, err = p.processReceiverAccount(
				plan, plan.destChain.Eth.AlwaysTrackCurrencyAndWrappedCurrency, plan.destChain.Eth.Tokens, totalTokensAmount)
		case plan.destChain.Solana != nil:
			brReceiver, err = p.processReceiverAccount(
				plan, plan.destChain.Solana.AlwaysTrackCurrencyAndWrappedCurrency, plan.destChain.Solana.Tokens, totalTokensAmount)
		default:
			brReceiver, err = p.processReceiverAccount(plan, false, plan.destChain.Bitcoin.Tokens, totalTokensAmount)
		}

		if err != nil {
			return fmt.Errorf("failed to process receiver (chain %s, receiver address: %v): %w",
				destinationChain, plan.receiver.Address, err)
		}

		receivers = append(receivers, *brReceiver)
	}

	// everything the transaction pays is accounted on the source chain: the fees, the rounding
	// remainder and the operation fee stay in the bridge address (see bridgingPlan.sourceTotal)
	totalTokensAmount.TotalAmountCurrencySrc = new(big.Int).Add(
		totalTokensAmount.TotalAmountCurrencySrc, plan.bridgingFee)
	totalTokensAmount.TotalAmountCurrencySrc.Add(totalTokensAmount.TotalAmountCurrencySrc, plan.operationFee)

	if plan.runes != nil {
		totalTokensAmount.TotalAmountCurrencySrc.Add(totalTokensAmount.TotalAmountCurrencySrc, plan.postage)
	}

	totalTokensAmount.TotalAmountCurrencyDst = new(big.Int).Add(
		totalTokensAmount.TotalAmountCurrencyDst, plan.destInfo.FeeAddrBridgingWei)

	receivers = append(receivers, oCore.BridgingRequestReceiver{
		DestinationAddress: plan.destInfo.FeeAddress,
		Amount:             plan.destInfo.FeeAddrBridgingWei,
		AmountWrapped:      big.NewInt(0),
		TokenId:            0,
	})

	claim := oCore.BridgingRequestClaim{
		ObservedTransactionHash:         tx.TxID[:],
		SourceChainId:                   chainIDConverter.ToChainIDNum(tx.OriginChainID),
		DestinationChainId:              chainIDConverter.ToChainIDNum(destinationChain),
		Receivers:                       receivers,
		NativeCurrencyAmountSource:      totalTokensAmount.TotalAmountCurrencySrc,
		NativeCurrencyAmountDestination: totalTokensAmount.TotalAmountCurrencyDst,
		WrappedTokenAmountSource:        totalTokensAmount.TotalAmountWrappedSrc,
		WrappedTokenAmountDestination:   totalTokensAmount.TotalAmountWrappedDst,
		RetryCounter:                    big.NewInt(int64(tx.BatchTryCount)),
	}

	claims.BridgingRequestClaims = append(claims.BridgingRequestClaims, claim)

	p.logger.Info("Added BridgingRequestClaim", "txHash", common.BitcoinTxHashBytesToString(tx.TxID[:]),
		"claim", oCore.BridgingRequestClaimString(claim, chainIDConverter))

	return nil
}

func (p *BridgingRequestedProcessorImpl) processReceiverCardano(
	plan *bridgingPlan, totalTokensAmount *oCore.TotalTokensAmount,
) (*oCore.BridgingRequestReceiver, error) {
	var (
		receiverCurrency *big.Int
		receiverTokens   = big.NewInt(0)
		destConfig       = plan.destChain.Cardano
		tokenPair        = plan.tokenPair
		receiverAmount   = plan.receiverAmount
	)

	if tokenPair.DestinationTokenID == plan.destInfo.CurrencyTokenID {
		// currency on destination
		receiverCurrency = receiverAmount

		if destConfig.AlwaysTrackCurrencyAndWrappedCurrency || tokenPair.TrackDestinationToken {
			totalTokensAmount.TrackDestTokenAmount(receiverAmount, big.NewInt(0))
		}
	} else {
		nativeTokensSum := map[uint16]*big.Int{
			tokenPair.DestinationTokenID: common.WeiToDfm(receiverAmount),
		}

		dstMinUtxo, err := p.calculateMinUtxo(destConfig, plan.receiver.Address, nativeTokensSum)
		if err != nil {
			return nil, fmt.Errorf("failed to calculate destination minUtxo for chainID: %s. err: %w",
				destConfig.ChainID, err)
		}

		receiverCurrency = common.DfmToWei(new(big.Int).SetUint64(dstMinUtxo))
		totalTokensAmount.TrackDestTokenAmount(receiverCurrency, big.NewInt(0))

		receiverTokens = receiverAmount

		// wrapped token on destination
		if (destConfig.AlwaysTrackCurrencyAndWrappedCurrency || tokenPair.TrackDestinationToken) &&
			destConfig.Tokens[tokenPair.DestinationTokenID].IsWrappedCurrency {
			totalTokensAmount.TrackDestTokenAmount(big.NewInt(0), receiverAmount)
		}
	}

	p.trackSource(plan, totalTokensAmount)

	return &oCore.BridgingRequestReceiver{
		DestinationAddress: plan.receiver.Address,
		Amount:             receiverCurrency,
		AmountWrapped:      receiverTokens,
		TokenId:            tokenPair.DestinationTokenID,
	}, nil
}

// processReceiverAccount is the receiver of an account based destination (EVM, Solana).
func (p *BridgingRequestedProcessorImpl) processReceiverAccount(
	plan *bridgingPlan,
	destAlwaysTrackCurrencyAndWrappedCurrency bool,
	destTokens map[uint16]common.Token,
	totalTokensAmount *oCore.TotalTokensAmount,
) (*oCore.BridgingRequestReceiver, error) {
	var (
		amount        = big.NewInt(0)
		amountWrapped = big.NewInt(0)
		tokenPair     = plan.tokenPair
	)

	if tokenPair.DestinationTokenID == plan.destInfo.CurrencyTokenID {
		amount = plan.receiverAmount

		if destAlwaysTrackCurrencyAndWrappedCurrency || tokenPair.TrackDestinationToken {
			totalTokensAmount.TrackDestTokenAmount(plan.receiverAmount, big.NewInt(0))
		}
	} else {
		amountWrapped = plan.receiverAmount

		if (destAlwaysTrackCurrencyAndWrappedCurrency || tokenPair.TrackDestinationToken) &&
			destTokens[tokenPair.DestinationTokenID].IsWrappedCurrency {
			totalTokensAmount.TrackDestTokenAmount(big.NewInt(0), plan.receiverAmount)
		}
	}

	p.trackSource(plan, totalTokensAmount)

	return &oCore.BridgingRequestReceiver{
		DestinationAddress: plan.receiver.Address,
		Amount:             amount,
		AmountWrapped:      amountWrapped,
		TokenId:            tokenPair.DestinationTokenID,
	}, nil
}

func (p *BridgingRequestedProcessorImpl) trackSource(plan *bridgingPlan, totalTokensAmount *oCore.TotalTokensAmount) {
	amount := plan.receiverAmount
	if plan.runes != nil {
		amount = plan.sourceRunes()
	}

	if plan.tokenPair.TrackSourceToken {
		totalTokensAmount.TrackSourceTokenAmount(
			plan.tokenPair.SourceTokenID,
			plan.currencySrcID,
			amount,
			plan.srcConfig.Tokens,
		)
	}
}

func (p *BridgingRequestedProcessorImpl) cardanoMinUtxo(
	config *oCore.CardanoChainConfig, receiverAddr string, nativeTokensSum map[uint16]*big.Int,
) (uint64, error) {
	builder, err := cardanowallet.NewTxBuilder(cardanowallet.ResolveCardanoCliBinary(config.CardanoCliBinaryName))
	if err != nil {
		return 0, err
	}

	defer builder.Dispose()

	chainInfo, exists := p.cardanoChainInfos[config.ChainID]
	if !exists {
		return 0, fmt.Errorf("chain info not found for chainID: %s", config.ChainID)
	}

	builder.SetProtocolParameters(chainInfo.GetProtocolParams())

	tokenAmounts := make([]cardanowallet.TokenAmount, 0, len(nativeTokensSum))

	for tokenID, tokenAmount := range nativeTokensSum {
		nativeToken, err := cardanowallet.NewTokenWithFullNameTry(config.Tokens[tokenID].ChainSpecific)
		if err != nil {
			return 0, err
		}

		if !tokenAmount.IsUint64() {
			return 0, errors.New("token amount out of range")
		}

		tokenAmounts = append(tokenAmounts, cardanowallet.NewTokenAmount(nativeToken, tokenAmount.Uint64()))
	}

	potentialTokenCost, err := cardanowallet.GetMinUtxoForSumMap(
		builder, receiverAddr, cardanowallet.GetTokensSumMap(tokenAmounts...), nil)
	if err != nil {
		return 0, err
	}

	return max(config.UtxoMinAmount, potentialTokenCost), nil
}
