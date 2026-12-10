package successtxprocessors

import (
	"errors"
	"fmt"
	"math/big"

	cardanotx "github.com/Ethernal-Tech/apex-bridge/cardano"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	btcutils "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/utils"
	oChain "github.com/Ethernal-Tech/apex-bridge/oracle_common/chain"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	oUtils "github.com/Ethernal-Tech/apex-bridge/oracle_common/utils"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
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
	bridgingFee  *big.Int
	operationFee *big.Int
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

	if err := p.validateShape(metadata, plan); err != nil {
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

// validateShape checks what a SKY note always satisfies: one receiver of the currency, fees and
// the minimum operation fee.
func (p *BridgingRequestedProcessorImpl) validateShape(
	metadata *core.BridgingRequestBtcMetadata, plan *bridgingPlan,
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

	if receiver.TokenID != plan.currencySrcID {
		return fmt.Errorf("only the currency can be bridged from bitcoin. metadata: %v", metadata)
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

func (p *BridgingRequestedProcessorImpl) validateReceiver(
	metadata *core.BridgingRequestBtcMetadata, plan *bridgingPlan,
) error {
	receiver := plan.receiver
	plan.receiverAmount = new(big.Int).Set(receiver.Amount)
	plan.bridgingFee = new(big.Int).Set(metadata.BridgingFee)

	if oUtils.NormalizeAddr(receiver.Address) == oUtils.NormalizeAddr(plan.destInfo.FeeAddress) {
		// the amount is a fee: nothing is paid to a receiver
		plan.isFeeReceiver = true
		plan.bridgingFee.Add(plan.bridgingFee, receiver.Amount)
		plan.receiverAmount = big.NewInt(0)

		return nil
	}

	tokenPair, err := oUtils.GetTokenPair(
		plan.srcConfig.DestinationChains, plan.srcConfig.ChainID, metadata.DestinationChainID, receiver.TokenID)
	if err != nil {
		return fmt.Errorf("invalid receiver. metadata: %v, receiver: %v, err: %w", metadata, receiver, err)
	}

	plan.tokenPair = tokenPair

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
	case plan.destChain.Bitcoin != nil:
		return validateReceiverBitcoin(receiver.Address, receiver.Amount, plan.destChain.Bitcoin)
	default:
		return fmt.Errorf("invalid destination chain config")
	}

	return nil
}

func validateReceiverBitcoin(addr string, amountWei *big.Int, config *oCore.BitcoinChainConfig) error {
	network, err := btcutils.Network(config)
	if err != nil {
		return err
	}

	if !common.IsValidBitcoinAddress(addr, network) {
		return fmt.Errorf("found an invalid bitcoin receiver addr: %q", addr)
	}

	script, err := wallet.PkScriptFromAddress(addr, network)
	if err != nil {
		return err
	}

	sats, err := common.WeiToSats(amountWei)
	if err != nil {
		return fmt.Errorf("receiver amount is not a whole number of satoshis: %w", err)
	}

	if !sats.IsInt64() {
		return fmt.Errorf("receiver amount out of range: %v", sats)
	}

	// the batch builder applies the same rule to every payout, so a request that passes here
	// cannot make a batch that fails to build
	return txbuilder.ValidateOutput(script, sats.Int64())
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

func (p *BridgingRequestedProcessorImpl) validateAmounts(
	tx *core.BitcoinTx, metadata *core.BridgingRequestBtcMetadata, plan *bridgingPlan, appConfig *oCore.AppConfig,
) error {
	receiver := plan.receiver

	if !plan.isFeeReceiver {
		minColCoinsSrc, err := common.SatsToWei(new(big.Int).SetUint64(plan.srcConfig.MinColCoinsAllowedToBridge))
		if err != nil {
			return err
		}

		minAmount := oUtils.MaxBigInt(minColCoinsSrc, plan.destInfo.MinColCoinsAllowedToBridge)
		if plan.receiverAmount.Cmp(minAmount) < 0 {
			return fmt.Errorf("receiver amount %v is below minimum allowed %v: %v", plan.receiverAmount, minAmount, metadata)
		}

		// per transfer cap, on what the user asked to bridge
		maxAmount := appConfig.BridgingSettings.MaxAmountAllowedToBridge
		if maxAmount != nil && maxAmount.Sign() > 0 && receiver.Amount.Cmp(maxAmount) > 0 {
			return fmt.Errorf("receiver amount %v greater than maximum allowed: %v", receiver.Amount, maxAmount)
		}
	}

	if plan.bridgingFee.Cmp(plan.srcConfig.MinFeeForBridging) < 0 {
		return fmt.Errorf("bridging fee in metadata is less than minimum: %v", metadata)
	}

	// V = amount + bridging fee + operation fee, as written in the note; the rounding does not
	// change the sum
	expected := new(big.Int).Add(receiver.Amount, metadata.BridgingFee)
	expected.Add(expected, metadata.OperationFee)

	if tx.Value == nil || tx.Value.Cmp(expected) != 0 {
		return fmt.Errorf("tx value is not equal to receiver amount + bridging fee + operation fee: expected %v but got %v",
			expected, tx.Value)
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
	// remainder and the operation fee stay in the bridge address
	totalTokensAmount.TotalAmountCurrencySrc = new(big.Int).Add(
		totalTokensAmount.TotalAmountCurrencySrc, plan.bridgingFee)
	totalTokensAmount.TotalAmountCurrencySrc.Add(totalTokensAmount.TotalAmountCurrencySrc, plan.operationFee)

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
	if plan.tokenPair.TrackSourceToken {
		totalTokensAmount.TrackSourceTokenAmount(
			plan.tokenPair.SourceTokenID,
			plan.currencySrcID,
			plan.receiverAmount,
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
