package core

import (
	"encoding/json"
	"testing"

	cardanotx "github.com/Ethernal-Tech/apex-bridge/cardano"
	"github.com/Ethernal-Tech/apex-bridge/common"
	oracleCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/cardano-infrastructure/wallet"
	"github.com/stretchr/testify/require"
)

func TestSeparateConfigs_EVMDestination(t *testing.T) {
	const (
		evmChainID = uint64(9070)
		gateway    = "0x2222222222222222222222222222222222222222"
	)

	appConfig := &AppConfig{
		EthChains: map[string]*oracleCore.EthChainConfig{
			"nexus": {
				ChainID:           "nexus",
				EVMChainID:        evmChainID,
				BridgingAddresses: oracleCore.EthBridgingAddresses{BridgingAddress: gateway},
				Decimals:          6,
			},
		},
	}

	_, batcherConfig := appConfig.SeparateConfigs()

	var found bool

	for _, chain := range batcherConfig.Chains {
		if chain.ChainID != "nexus" {
			continue
		}

		found = true

		var cfg cardanotx.BatcherEVMChainConfig

		require.NoError(t, json.Unmarshal(chain.ChainSpecific, &cfg))
		require.Equal(t, evmChainID, cfg.EVMChainID)
		require.Equal(t, gateway, cfg.GatewayAddress)
		require.Equal(t, uint8(6), cfg.Decimals)
	}

	require.True(t, found)
}

func TestValidateDirectionConfig_EthDecimals(t *testing.T) {
	newAppConfig := func(decimals uint8) *AppConfig {
		return &AppConfig{
			EthChains: map[string]*oracleCore.EthChainConfig{
				"tempo": {ChainID: "tempo", Decimals: decimals},
			},
			EcosystemTokens: []common.EcosystemToken{{ID: 1, Name: "USD"}},
			DirectionConfig: map[string]common.DirectionConfig{
				"tempo": {Tokens: map[uint16]common.Token{1: {ChainSpecific: wallet.AdaTokenName}}},
			},
		}
	}

	for _, decimals := range []uint8{0, 6, common.WeiDecimals} {
		require.NoError(t, newAppConfig(decimals).ValidateDirectionConfig())
	}

	require.ErrorContains(t, newAppConfig(common.WeiDecimals+1).ValidateDirectionConfig(), "decimals 19 for chain tempo")
}
