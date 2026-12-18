package response

import (
	"fmt"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/core"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/btcsuite/btcd/txscript/v2"
)

type SettingsResponse struct {
	// For each chain, the minimum fee required to cover the submission of the currency transaction
	// on the destination chain. Bitcoin: wei (a whole number of satoshis times 10^10)
	MinChainFeeForBridging map[string]string `json:"minChainFeeForBridging"`
	// For each chain, the minimum fee required to cover the submission of the native token transaction
	// on the destination chain
	MinChainFeeForBridgingTokens map[string]uint64 `json:"minChainFeeForBridgingTokens"`
	// For each chain, the minimum fee required to cover operational costs. Bitcoin: satoshis
	MinOperationFee map[string]string `json:"minOperationFee"`
	// For each chain, the minimum allowed UTXO value. Bitcoin: satoshis, the dust limit of the bridging (taproot) output
	MinUtxoChainValue map[string]uint64 `json:"minUtxoChainValue"`
	// For each chain, the direction config
	DirectionConfig map[string]common.DirectionConfig `json:"directionConfig"`
	// All defined tokens across the whole ecosystem
	EcosystemTokens []common.EcosystemToken `json:"ecosystemTokens"`
	// Minimum value allowed to be bridged
	MinValueToBridge uint64 `json:"minValueToBridge"`
	// Maximum amount of currency allowed to be bridged
	MaxAmountAllowedToBridge string `json:"maxAmountAllowedToBridge"`
	// Maximum amount of native tokens allowed to be bridged
	MaxTokenAmountAllowedToBridge string `json:"maxTokenAmountAllowedToBridge"`
	// Minimum amount of colored tokens allowed to be bridged for each chain. Bitcoin: satoshis
	MinColCoinsAllowedToBridge map[string]string `json:"minColCoinsAllowedToBridge"`
	// Maximum number of receivers allowed in a bridging request
	MaxReceiversPerBridgingRequest int `json:"maxReceiversPerBridgingRequest"`
	// For each Bitcoin chain, the number of blocks after which a deposit or a payout is confirmed
	BitcoinConfirmationBlockCount map[string]uint `json:"bitcoinConfirmationBlockCount"`
	// For each Bitcoin chain, the maximum amount, in satoshis, allowed to be bridged in one transfer
	BitcoinMaxAmountAllowedToBridgeSats map[string]uint64 `json:"bitcoinMaxAmountAllowedToBridgeSats"`
} // @name SettingsResponse

func NewSettingsResponse(
	appConfig *core.AppConfig,
) *SettingsResponse {
	minUtxoMap := make(map[string]uint64)
	minFeeForBridgingMap := make(map[string]string)
	minFeeForBridgingTokensMap := make(map[string]uint64)
	minOperationFeeMap := make(map[string]string)
	minColCoinsAllowedToBridgeMap := make(map[string]string)

	confirmationsMap := make(map[string]uint)
	maxAmountSatsMap := make(map[string]uint64)

	var maxUtxoValue uint64 = 0

	for chainID, chainConfig := range appConfig.CardanoChains {
		minUtxoMap[chainID] = chainConfig.UtxoMinAmount
		minFeeForBridgingMap[chainID] = fmt.Sprintf("%d", chainConfig.DefaultMinFeeForBridging)
		minFeeForBridgingTokensMap[chainID] = chainConfig.MinFeeForBridgingTokens
		minOperationFeeMap[chainID] = fmt.Sprintf("%d", chainConfig.MinOperationFee)
		minColCoinsAllowedToBridgeMap[chainID] = fmt.Sprintf("%d", chainConfig.MinColCoinsAllowedToBridge)

		if chainConfig.UtxoMinAmount > maxUtxoValue {
			maxUtxoValue = chainConfig.UtxoMinAmount
		}
	}

	for chainID, ethConfig := range appConfig.EthChains {
		minFeeForBridgingMap[chainID] = fmt.Sprintf("%v", ethConfig.MinFeeForBridging)
		minOperationFeeMap[chainID] = fmt.Sprintf("%v", ethConfig.MinOperationFee)
		minColCoinsAllowedToBridgeMap[chainID] = fmt.Sprintf("%v", ethConfig.MinColCoinsAllowedToBridge)
	}

	for chainID, solConfig := range appConfig.SolanaChains {
		minFeeForBridgingMap[chainID] = fmt.Sprintf("%v", solConfig.MinFeeForBridging)
		minOperationFeeMap[chainID] = fmt.Sprintf("%v", solConfig.MinOperationFee)
		minColCoinsAllowedToBridgeMap[chainID] = fmt.Sprintf("%v", solConfig.MinColCoinsAllowedToBridge)
	}

	// a Bitcoin chain: the minimum fees as configured (the bridging fee in wei, the operation fee and
	// the colored coins minimum in satoshis), the dust limit of the bridging (taproot) output as the
	// minimum UTXO value, and the confirmation depth
	for chainID, btcConfig := range appConfig.BitcoinChains {
		minFeeForBridgingMap[chainID] = fmt.Sprintf("%v", btcConfig.MinFeeForBridging)
		minOperationFeeMap[chainID] = fmt.Sprintf("%d", btcConfig.MinOperationFee)
		minColCoinsAllowedToBridgeMap[chainID] = fmt.Sprintf("%d", btcConfig.MinColCoinsAllowedToBridge)
		minUtxoMap[chainID] = uint64(BitcoinBridgeDustSats()) //nolint:gosec
		confirmationsMap[chainID] = btcConfig.ConfirmationBlockCount
		maxAmountSatsMap[chainID] = btcConfig.MaxAmountAllowedToBridgeSats
	}

	return &SettingsResponse{
		MinChainFeeForBridging:         minFeeForBridgingMap,
		MinChainFeeForBridgingTokens:   minFeeForBridgingTokensMap,
		MinOperationFee:                minOperationFeeMap,
		MinUtxoChainValue:              minUtxoMap,
		DirectionConfig:                appConfig.DirectionConfig,
		EcosystemTokens:                appConfig.EcosystemTokens,
		MinValueToBridge:               maxUtxoValue,
		MaxAmountAllowedToBridge:       appConfig.BridgingSettings.MaxAmountAllowedToBridge.String(),
		MaxTokenAmountAllowedToBridge:  appConfig.BridgingSettings.MaxTokenAmountAllowedToBridge.String(),
		MinColCoinsAllowedToBridge:     minColCoinsAllowedToBridgeMap,
		MaxReceiversPerBridgingRequest: appConfig.BridgingSettings.MaxReceiversPerBridgingRequest,

		BitcoinConfirmationBlockCount:       confirmationsMap,
		BitcoinMaxAmountAllowedToBridgeSats: maxAmountSatsMap,
	}
}

// BitcoinBridgeDustSats is the dust limit, in satoshis, of an output to the bridging address (a
// taproot output: 330).
func BitcoinBridgeDustSats() int64 {
	taprootScript := append([]byte{txscript.OP_1, txscript.OP_DATA_32}, make([]byte, 32)...) //nolint:mnd

	return txbuilder.DustThreshold(taprootScript)
}
