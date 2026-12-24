package core

import (
	"fmt"
	"maps"
	"slices"

	apiCore "github.com/Ethernal-Tech/apex-bridge/api/core"
	batcherCore "github.com/Ethernal-Tech/apex-bridge/batcher/core"
	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	cardanotx "github.com/Ethernal-Tech/apex-bridge/cardano"
	"github.com/Ethernal-Tech/apex-bridge/common"
	oracleCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/apex-bridge/telemetry"
	"github.com/Ethernal-Tech/cardano-infrastructure/wallet"
	solanawallet "github.com/Ethernal-Tech/solana-infrastructure/wallet"
	goEthCommon "github.com/ethereum/go-ethereum/common"
)

type AppConfig struct {
	RunMode                      common.VCRunMode                          `json:"runMode"`
	RefundEnabled                bool                                      `json:"refundEnabled"`
	ValidatorDataDir             string                                    `json:"validatorDataDir"`
	ValidatorConfigPath          string                                    `json:"validatorConfigPath"`
	ChainIDConverter             *common.ChainIDConverter                  `json:"-"`
	CardanoChains                map[string]*oracleCore.CardanoChainConfig `json:"cardanoChains"`
	EthChains                    map[string]*oracleCore.EthChainConfig     `json:"ethChains"`
	SolanaChains                 map[string]*oracleCore.SolanaChainConfig  `json:"solanaChains"`
	BitcoinChains                map[string]*oracleCore.BitcoinChainConfig `json:"bitcoinChains"`
	DirectionConfig              map[string]common.DirectionConfig         `json:"directionConfig"`
	Bridge                       oracleCore.BridgeConfig                   `json:"bridge"`
	BridgingSettings             oracleCore.BridgingSettings               `json:"bridgingSettings"`
	Settings                     oracleCore.AppSettings                    `json:"appSettings"`
	RelayerImitatorPullTimeMilis uint64                                    `json:"relayerImitatorPullTime"`
	BatcherPullTimeMilis         uint64                                    `json:"batcherPullTime"`
	APIConfig                    apiCore.APIConfig                         `json:"api"`
	Telemetry                    telemetry.TelemetryConfig                 `json:"telemetry"`
	RetryUnprocessedSettings     oracleCore.RetryUnprocessedSettings       `json:"retryUnprocessedSettings"`
	TryCountLimits               oracleCore.TryCountLimits                 `json:"tryCountLimits"`
	EcosystemTokens              []common.EcosystemToken                   `json:"ecosystemTokens"`
}

func (appConfig *AppConfig) SetupChainIDs(chainIDsConfig *common.ChainIDsConfigFile) {
	appConfig.ChainIDConverter = chainIDsConfig.ToChainIDConverter()
}

func (appConfig *AppConfig) SetupDirectionConfig(directionConfig *common.DirectionConfigFile) error {
	appConfig.DirectionConfig = directionConfig.Directions
	appConfig.EcosystemTokens = directionConfig.EcosystemTokens

	for chainID, directionConfig := range directionConfig.Directions {
		switch {
		case appConfig.ChainIDConverter.IsEVMChainID(chainID):
			if _, ok := appConfig.EthChains[chainID]; !ok {
				// skip if no configuration for registered chain
				continue
			}

			data := appConfig.EthChains[chainID]
			data.AlwaysTrackCurrencyAndWrappedCurrency = directionConfig.AlwaysTrackCurrencyAndWrappedCurrency
			data.DestinationChains = directionConfig.DestinationChains
			data.Tokens = directionConfig.Tokens
			appConfig.EthChains[chainID] = data
		case appConfig.ChainIDConverter.IsCardanoChainID(chainID):
			if _, ok := appConfig.CardanoChains[chainID]; !ok {
				// skip if no configuration for registered chain
				continue
			}

			data := appConfig.CardanoChains[chainID]
			data.CardanoChainConfig.DestinationChains = directionConfig.DestinationChains
			data.CardanoChainConfig.Tokens = directionConfig.Tokens
			data.CardanoChainConfig.AlwaysTrackCurrencyAndWrappedCurrency = directionConfig.AlwaysTrackCurrencyAndWrappedCurrency
			appConfig.CardanoChains[chainID] = data
		case appConfig.ChainIDConverter.IsSolanaChainID(chainID):
			if _, ok := appConfig.SolanaChains[chainID]; !ok {
				// skip if no configuration for registered chain
				continue
			}

			data := appConfig.SolanaChains[chainID]
			data.DestinationChains = directionConfig.DestinationChains
			data.Tokens = directionConfig.Tokens
			appConfig.SolanaChains[chainID] = data
		case appConfig.ChainIDConverter.IsBitcoinChainID(chainID):
			if _, ok := appConfig.BitcoinChains[chainID]; !ok {
				// skip if no configuration for registered chain
				continue
			}

			data := appConfig.BitcoinChains[chainID]
			data.DestinationChains = directionConfig.DestinationChains
			data.Tokens = directionConfig.Tokens
			appConfig.BitcoinChains[chainID] = data
		default:
			return fmt.Errorf("invalid chain while setting up direction config. %s", chainID)
		}
	}

	return nil
}

func (appConfig *AppConfig) SeparateConfigs() (
	*oracleCore.AppConfig, *batcherCore.BatcherManagerConfiguration,
) {
	oracleCardanoChains := make(map[string]*oracleCore.CardanoChainConfig, len(appConfig.CardanoChains))
	batcherChains := make(
		[]batcherCore.ChainConfig, 0, len(appConfig.CardanoChains)+len(appConfig.EthChains)+
			len(appConfig.SolanaChains)+len(appConfig.BitcoinChains))
	oracleEthChains := make(map[string]*oracleCore.EthChainConfig, len(appConfig.EthChains))
	oracleSolanaChains := make(map[string]*oracleCore.SolanaChainConfig, len(appConfig.SolanaChains))
	oracleBitcoinChains := make(map[string]*oracleCore.BitcoinChainConfig, len(appConfig.BitcoinChains))

	for _, ccConfig := range appConfig.CardanoChains {
		oracleCardanoChains[ccConfig.ChainID] = ccConfig

		chainSpecificJSONRaw, _ := ccConfig.CardanoChainConfig.Serialize()

		batcherChains = append(batcherChains, batcherCore.ChainConfig{
			ChainID:       ccConfig.ChainID,
			ChainType:     common.ChainTypeCardanoStr,
			ChainSpecific: chainSpecificJSONRaw,
		})
	}

	for _, ecConfig := range appConfig.EthChains {
		oracleEthChains[ecConfig.ChainID] = ecConfig

		chainSpecificJSONRaw, _ := (cardanotx.BatcherEVMChainConfig{
			GatewayAddress:         ecConfig.BridgingAddresses.BridgingAddress,
			EVMChainID:             ecConfig.EVMChainID,
			TTLBlockNumberInc:      ecConfig.TTLBlockNumberInc,
			BlockRoundingThreshold: ecConfig.BlockRoundingThreshold,
			NoBatchPeriodPercent:   ecConfig.NoBatchPeriodPercent,
			MinFeeForBridging:      ecConfig.MinFeeForBridging,
			TestMode:               ecConfig.TestMode,
			DestinationChains:      ecConfig.DestinationChains,
			Tokens:                 ecConfig.Tokens,
		}).Serialize()

		batcherChains = append(batcherChains, batcherCore.ChainConfig{
			ChainID:       ecConfig.ChainID,
			ChainType:     common.ChainTypeEVMStr,
			ChainSpecific: chainSpecificJSONRaw,
		})
	}

	for _, scConfig := range appConfig.SolanaChains {
		oracleSolanaChains[scConfig.ChainID] = scConfig

		chainSpecificJSONRaw, _ := scConfig.SolanaChainConfig.Serialize()
		batcherChains = append(batcherChains, batcherCore.ChainConfig{
			ChainID:       scConfig.ChainID,
			ChainType:     common.ChainTypeSolanaStr,
			ChainSpecific: chainSpecificJSONRaw,
		})
	}

	for _, bcConfig := range appConfig.BitcoinChains {
		oracleBitcoinChains[bcConfig.ChainID] = bcConfig

		chainSpecificJSONRaw, _ := bcConfig.BitcoinChainConfig.Serialize()
		batcherChains = append(batcherChains, batcherCore.ChainConfig{
			ChainID:       bcConfig.ChainID,
			ChainType:     common.ChainTypeBitcoinStr,
			ChainSpecific: chainSpecificJSONRaw,
		})
	}

	oracleConfig := &oracleCore.AppConfig{
		RunMode:                  appConfig.RunMode,
		RefundEnabled:            appConfig.RefundEnabled,
		ValidatorDataDir:         appConfig.ValidatorDataDir,
		ValidatorConfigPath:      appConfig.ValidatorConfigPath,
		Bridge:                   appConfig.Bridge,
		Settings:                 appConfig.Settings,
		BridgingSettings:         appConfig.BridgingSettings,
		RetryUnprocessedSettings: appConfig.RetryUnprocessedSettings,
		TryCountLimits:           appConfig.TryCountLimits,
		CardanoChains:            oracleCardanoChains,
		EthChains:                oracleEthChains,
		SolanaChains:             oracleSolanaChains,
		BitcoinChains:            oracleBitcoinChains,
		ChainIDConverter:         appConfig.ChainIDConverter,
	}

	batcherConfig := &batcherCore.BatcherManagerConfiguration{
		PullTimeMilis:    appConfig.BatcherPullTimeMilis,
		Chains:           batcherChains,
		ChainIDConverter: appConfig.ChainIDConverter,
	}

	return oracleConfig, batcherConfig
}

func (appConfig *AppConfig) ValidateDirectionConfig() error {
	if len(appConfig.EcosystemTokens) == 0 {
		return fmt.Errorf("no ecosystem tokens")
	}

	ecosystemTokensMap := make(map[uint16]string, len(appConfig.EcosystemTokens))

	for _, tok := range appConfig.EcosystemTokens {
		if tok.ID == 0 {
			return fmt.Errorf("found ecosystem token with id zero")
		}

		ecosystemTokensMap[tok.ID] = tok.Name
	}

	allChains := make([]string, 0, len(appConfig.CardanoChains)+len(appConfig.EthChains)+
		len(appConfig.SolanaChains)+len(appConfig.BitcoinChains))
	for _, cc := range appConfig.CardanoChains {
		allChains = append(allChains, cc.ChainID)
	}

	for _, ec := range appConfig.EthChains {
		allChains = append(allChains, ec.ChainID)
	}

	for _, sc := range appConfig.SolanaChains {
		allChains = append(allChains, sc.ChainID)
	}

	for _, bc := range appConfig.BitcoinChains {
		allChains = append(allChains, bc.ChainID)
	}

	for _, chainID := range allChains {
		dirConfig, ok := appConfig.DirectionConfig[chainID]
		if !ok {
			return fmt.Errorf("direction config not found for chain: %s", chainID)
		}

		if len(dirConfig.Tokens) == 0 {
			return fmt.Errorf("direction config for chain: %s, has no tokens defined", chainID)
		}

		var foundCurrency bool

		currencyName := wallet.AdaTokenName
		if _, isBitcoin := appConfig.BitcoinChains[chainID]; isBitcoin {
			currencyName = bitcointx.CurrencyTokenName
		}

		for tokID, tok := range dirConfig.Tokens {
			if tok.ChainSpecific == currencyName {
				foundCurrency = true
			}

			if _, ok := ecosystemTokensMap[tokID]; !ok {
				return fmt.Errorf("tokenID: %v for chain %s not found in ecosystem tokens", tokID, chainID)
			}
		}

		if !foundCurrency {
			return fmt.Errorf("currency token not found in direction config for chain: %s", chainID)
		}
	}

	for _, cc := range appConfig.CardanoChains {
		dirConfig := appConfig.DirectionConfig[cc.ChainID]

		for _, tok := range dirConfig.Tokens {
			if tok.ChainSpecific != wallet.AdaTokenName {
				if _, err := wallet.NewTokenWithFullNameTry(tok.ChainSpecific); err != nil {
					return fmt.Errorf("invalid cardano token %s in direction config for chain: %s",
						tok.ChainSpecific, cc.ChainID)
				}
			}
		}
	}

	for _, ec := range appConfig.EthChains {
		dirConfig := appConfig.DirectionConfig[ec.ChainID]

		for _, tok := range dirConfig.Tokens {
			if tok.ChainSpecific != wallet.AdaTokenName {
				if len(tok.ChainSpecific) == 0 || !goEthCommon.IsHexAddress(tok.ChainSpecific) {
					return fmt.Errorf("invalid eth token contract addr %s in direction config for chain: %s",
						tok.ChainSpecific, ec.ChainID)
				}
			}
		}
	}

	for _, sc := range appConfig.SolanaChains {
		dirConfig := appConfig.DirectionConfig[sc.ChainID]

		for _, tok := range dirConfig.Tokens {
			if tok.ChainSpecific != wallet.AdaTokenName {
				err := solanawallet.ValidateAddress(tok.ChainSpecific, true)
				if len(tok.ChainSpecific) == 0 || err != nil {
					return fmt.Errorf("invalid solana token address %s in direction config for chain: %s",
						tok.ChainSpecific, sc.ChainID)
				}
			}
		}
	}

	for _, bc := range appConfig.BitcoinChains {
		dirConfig := appConfig.DirectionConfig[bc.ChainID]

		for _, tok := range dirConfig.Tokens {
			if tok.ChainSpecific == bitcointx.CurrencyTokenName {
				continue
			}

			if _, err := bitcointx.ParseRuneToken(tok); err != nil {
				return fmt.Errorf("invalid bitcoin token %s in direction config for chain: %s: %w",
					tok.ChainSpecific, bc.ChainID, err)
			}

			// the oracle would accept deposits of the rune, and the batcher would lose them: it neither pays
			// runes nor keeps their UTXOs out of bitcoin batches. AD-1281 adds that and removes this check.
			return fmt.Errorf("rune %s in direction config for chain: %s: the batcher does not support runes yet",
				tok.ChainSpecific, bc.ChainID)
		}
	}

	if err := appConfig.validateBitcoinPairsTracked(); err != nil {
		return err
	}

	for _, srcChainID := range allChains {
		srcDirConfig := appConfig.DirectionConfig[srcChainID]

		for dstChainID, tokenPairs := range srcDirConfig.DestinationChains {
			dstDirConfig, ok := appConfig.DirectionConfig[dstChainID]
			if !ok {
				return fmt.Errorf("direction config not found for chain: %s", dstChainID)
			}

			for _, tokenPair := range tokenPairs {
				if _, ok := ecosystemTokensMap[tokenPair.SourceTokenID]; !ok {
					return fmt.Errorf("tokenPair tokenID: %v not found in ecosystem tokens",
						tokenPair.SourceTokenID)
				}

				if _, ok := ecosystemTokensMap[tokenPair.DestinationTokenID]; !ok {
					return fmt.Errorf("tokenPair tokenID: %v not found in ecosystem tokens",
						tokenPair.DestinationTokenID)
				}

				if _, ok := srcDirConfig.Tokens[tokenPair.SourceTokenID]; !ok {
					return fmt.Errorf(
						"tokenPair tokenID: %v not found in direction config tokens for chain: %s",
						tokenPair.SourceTokenID, srcChainID)
				}

				if _, ok := dstDirConfig.Tokens[tokenPair.DestinationTokenID]; !ok {
					return fmt.Errorf(
						"tokenPair tokenID: %v not found in direction config tokens for chain: %s",
						tokenPair.DestinationTokenID, dstChainID)
				}
			}
		}
	}

	return nil
}

// validateBitcoinPairsTracked requires every token pair to and from a Bitcoin chain to track the
// Bitcoin side: TrackSourceToken on a pair from Bitcoin, TrackDestinationToken on a pair toward
// it. The bridge counts the BTC a Bitcoin chain holds from both; with one side untracked the count
// only grows (or only shrinks) and stops matching the bridging address.
func (appConfig *AppConfig) validateBitcoinPairsTracked() error {
	// sorted, so that the same config always reports the same pair
	for _, srcChainID := range slices.Sorted(maps.Keys(appConfig.DirectionConfig)) {
		srcDirConfig := appConfig.DirectionConfig[srcChainID]
		_, srcIsBitcoin := appConfig.BitcoinChains[srcChainID]

		for _, dstChainID := range slices.Sorted(maps.Keys(srcDirConfig.DestinationChains)) {
			_, dstIsBitcoin := appConfig.BitcoinChains[dstChainID]

			for _, tokenPair := range srcDirConfig.DestinationChains[dstChainID] {
				if srcIsBitcoin && !tokenPair.TrackSourceToken {
					return fmt.Errorf("token pair %d -> %d from bitcoin chain %s to %s must track the source token",
						tokenPair.SourceTokenID, tokenPair.DestinationTokenID, srcChainID, dstChainID)
				}

				if dstIsBitcoin && !tokenPair.TrackDestinationToken {
					return fmt.Errorf("token pair %d -> %d from %s to bitcoin chain %s must track the destination token",
						tokenPair.SourceTokenID, tokenPair.DestinationTokenID, srcChainID, dstChainID)
				}
			}
		}
	}

	return nil
}
