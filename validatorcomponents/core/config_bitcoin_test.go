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

// AD-1272: token pairs to and from Bitcoin must track the Bitcoin side.
func TestValidateBitcoinPairsTracked(t *testing.T) {
	t.Parallel()

	const (
		btcID   = uint16(1)
		wbtcID  = uint16(2)
		adaID   = uint16(3)
		wadaID  = uint16(4)
		btc     = common.ChainIDStrBitcoin
		prime   = common.ChainIDStrPrime
		cardano = common.ChainIDStrCardano
	)

	newConfig := func(fromBTC, toBTC, other common.TokenPair) *AppConfig {
		return &AppConfig{
			BitcoinChains: map[string]*oracleCore.BitcoinChainConfig{btc: {ChainID: btc}},
			DirectionConfig: map[string]common.DirectionConfig{
				btc:   {DestinationChains: map[string]common.TokenPairs{prime: {fromBTC}}},
				prime: {DestinationChains: map[string]common.TokenPairs{btc: {toBTC}, cardano: {other}}},
			},
		}
	}

	tracked := func(src, dst uint16) common.TokenPair {
		return common.TokenPair{SourceTokenID: src, DestinationTokenID: dst, TrackSourceToken: true, TrackDestinationToken: true}
	}

	untrackedOther := common.TokenPair{SourceTokenID: adaID, DestinationTokenID: wadaID}

	t.Run("both directions track the bitcoin side", func(t *testing.T) {
		t.Parallel()

		require.NoError(t, newConfig(tracked(btcID, wbtcID), tracked(wbtcID, btcID), untrackedOther).validateBitcoinPairsTracked())
	})

	t.Run("only the bitcoin side has to be tracked", func(t *testing.T) {
		t.Parallel()

		require.NoError(t, newConfig(
			common.TokenPair{SourceTokenID: btcID, DestinationTokenID: wbtcID, TrackSourceToken: true},
			common.TokenPair{SourceTokenID: wbtcID, DestinationTokenID: btcID, TrackDestinationToken: true},
			untrackedOther).validateBitcoinPairsTracked())
	})

	t.Run("from bitcoin without tracking the source", func(t *testing.T) {
		t.Parallel()

		fromBTC := tracked(btcID, wbtcID)
		fromBTC.TrackSourceToken = false

		require.ErrorContains(t, newConfig(fromBTC, tracked(wbtcID, btcID), untrackedOther).validateBitcoinPairsTracked(),
			"must track the source token")
	})

	t.Run("toward bitcoin without tracking the destination", func(t *testing.T) {
		t.Parallel()

		toBTC := tracked(wbtcID, btcID)
		toBTC.TrackDestinationToken = false

		require.ErrorContains(t, newConfig(tracked(btcID, wbtcID), toBTC, untrackedOther).validateBitcoinPairsTracked(),
			"must track the destination token")
	})

	// AD-1272 review round 2: the error must not depend on map iteration order
	t.Run("the same pair is reported every time", func(t *testing.T) {
		t.Parallel()

		untracked := common.TokenPair{SourceTokenID: wbtcID, DestinationTokenID: btcID}
		cfg := &AppConfig{
			BitcoinChains: map[string]*oracleCore.BitcoinChainConfig{btc: {ChainID: btc}},
			DirectionConfig: map[string]common.DirectionConfig{
				cardano: {DestinationChains: map[string]common.TokenPairs{btc: {untracked}}},
				prime:   {DestinationChains: map[string]common.TokenPairs{btc: {untracked}}},
				"zeta":  {DestinationChains: map[string]common.TokenPairs{btc: {untracked}}},
			},
		}

		for range 30 {
			require.ErrorContains(t, cfg.validateBitcoinPairsTracked(), "from "+cardano+" to bitcoin chain")
		}
	})

	t.Run("checked by ValidateDirectionConfig", func(t *testing.T) {
		t.Parallel()

		cfg := bitcoinTestAppConfig()

		require.NoError(t, cfg.SetupDirectionConfig(&common.DirectionConfigFile{
			EcosystemTokens: []common.EcosystemToken{{ID: 1, Name: "BTC"}},
			Directions: map[string]common.DirectionConfig{
				btc: {
					Tokens: map[uint16]common.Token{1: {ChainSpecific: bitcointx.CurrencyTokenName}},
					DestinationChains: map[string]common.TokenPairs{
						btc: {{SourceTokenID: 1, DestinationTokenID: 1, TrackDestinationToken: true}},
					},
				},
			},
		}))

		require.ErrorContains(t, cfg.ValidateDirectionConfig(), "must track the source token")
	})
}

// AD-1280: until the batcher supports runes (AD-1281) a validator does not start with one.
func TestValidateDirectionConfigRefusesRune(t *testing.T) {
	t.Parallel()

	const btc = common.ChainIDStrBitcoin

	for chainSpecific, want := range map[string]string{
		"840000:3": "the batcher does not support runes yet",
		"lovelace": "invalid bitcoin token",
	} {
		cfg := bitcoinTestAppConfig()

		require.NoError(t, cfg.SetupDirectionConfig(&common.DirectionConfigFile{
			EcosystemTokens: []common.EcosystemToken{{ID: 1, Name: "BTC"}, {ID: 2, Name: "btcAP3X"}},
			Directions: map[string]common.DirectionConfig{
				btc: {Tokens: map[uint16]common.Token{
					1: {ChainSpecific: bitcointx.CurrencyTokenName},
					2: {ChainSpecific: chainSpecific, LockUnlock: true, IsWrappedCurrency: true},
				}},
			},
		}))

		require.ErrorContains(t, cfg.ValidateDirectionConfig(), want)
	}
}
