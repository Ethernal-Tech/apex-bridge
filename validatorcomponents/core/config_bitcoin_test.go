package core

import (
	"math/big"
	"testing"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	oracleCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func bitcoinTestAppConfig() *AppConfig {
	chainIDs := &common.ChainIDsConfigFile{ChainIDConfig: []common.ChainIDConfig{
		{ChainID: common.ChainIDStrBitcoin, ChainIDNum: common.ChainIDIntBitcoin,
			ChainType: common.ChainTypeBitcoinStr, BitcoinNetwork: "regtest"},
	}}

	cfg := &AppConfig{
		BitcoinChains: map[string]*oracleCore.BitcoinChainConfig{
			common.ChainIDStrBitcoin: {BitcoinChainConfig: bitcointx.BitcoinChainConfig{
				MinFeeForBridging: new(big.Int).Mul(big.NewInt(1000), big.NewInt(10_000_000_000)),
				Network:           "regtest",
				NodeRPC:           bitcointx.NodeRPC{URL: "http://127.0.0.1:18443"},
				FeeRate:           bitcointx.FeeRate{MaxFeeRateSatPerKvB: 100_000},
				StuckTx:           bitcointx.StuckTx{MaxBoostFeeRateSatPerKvB: 100_000, MaxBoostFeeSats: 1000},
			}, ChainID: common.ChainIDStrBitcoin},
		},
	}
	cfg.SetupChainIDs(chainIDs)

	return cfg
}

func TestBitcoinDirectionConfig(t *testing.T) {
	t.Parallel()

	cfg := bitcoinTestAppConfig()

	require.NoError(t, cfg.SetupDirectionConfig(&common.DirectionConfigFile{
		EcosystemTokens: []common.EcosystemToken{{ID: 1, Name: "BTC"}},
		Directions: map[string]common.DirectionConfig{
			common.ChainIDStrBitcoin: {Tokens: map[uint16]common.Token{1: {ChainSpecific: bitcointx.CurrencyTokenName}}},
		},
	}))

	assert.Len(t, cfg.BitcoinChains[common.ChainIDStrBitcoin].Tokens, 1)
	require.NoError(t, cfg.ValidateDirectionConfig())

	oracleCfg, batcherCfg := cfg.SeparateConfigs()
	assert.Contains(t, oracleCfg.BitcoinChains, common.ChainIDStrBitcoin)
	require.Len(t, batcherCfg.Chains, 1)
	assert.Equal(t, common.ChainTypeBitcoinStr, batcherCfg.Chains[0].ChainType)

	id, err := oracleCfg.BitcoinChains[common.ChainIDStrBitcoin].GetCurrencyID()
	require.NoError(t, err)
	assert.Equal(t, uint16(1), id)

	// a lovelace token is not the Bitcoin currency
	cfg.DirectionConfig[common.ChainIDStrBitcoin] = common.DirectionConfig{
		Tokens: map[uint16]common.Token{1: {ChainSpecific: "lovelace"}},
	}
	require.Error(t, cfg.ValidateDirectionConfig())
}
