package utils

import (
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/core"
)

// GetChainConfig returns the config of chainID in the slot of its chain type; the other slots are
// nil, and all are nil for an unknown chain.
func GetChainConfig(
	appConfig *core.AppConfig, chainID string,
) (*oCore.CardanoChainConfig, *oCore.EthChainConfig, *oCore.SolanaChainConfig, *oCore.BitcoinChainConfig) {
	if cardanoChainConfig, exists := appConfig.CardanoChains[chainID]; exists {
		return cardanoChainConfig, nil, nil, nil
	}

	if ethChainConfig, exists := appConfig.EthChains[chainID]; exists {
		return nil, ethChainConfig, nil, nil
	}

	if solanaChainConfig, exists := appConfig.SolanaChains[chainID]; exists {
		return nil, nil, solanaChainConfig, nil
	}

	if bitcoinChainConfig, exists := appConfig.BitcoinChains[chainID]; exists {
		return nil, nil, nil, bitcoinChainConfig
	}

	return nil, nil, nil, nil
}
