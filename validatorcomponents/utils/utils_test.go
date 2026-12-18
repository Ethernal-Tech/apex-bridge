package utils

import (
	"testing"

	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/core"
	"github.com/stretchr/testify/require"
)

func TestGetChainConfig(t *testing.T) {
	t.Parallel()

	cfg := &core.AppConfig{
		CardanoChains: map[string]*oCore.CardanoChainConfig{"prime": {}},
		EthChains:     map[string]*oCore.EthChainConfig{"nexus": {}},
		SolanaChains:  map[string]*oCore.SolanaChainConfig{"solana": {}},
		BitcoinChains: map[string]*oCore.BitcoinChainConfig{"bitcoin": {}},
	}

	c, e, s, b := GetChainConfig(cfg, "prime")
	require.True(t, c != nil && e == nil && s == nil && b == nil)

	c, e, s, b = GetChainConfig(cfg, "nexus")
	require.True(t, c == nil && e != nil && s == nil && b == nil)

	c, e, s, b = GetChainConfig(cfg, "solana")
	require.True(t, c == nil && e == nil && s != nil && b == nil)

	c, e, s, b = GetChainConfig(cfg, "bitcoin")
	require.True(t, c == nil && e == nil && s == nil && b != nil)

	c, e, s, b = GetChainConfig(cfg, "unknown")
	require.True(t, c == nil && e == nil && s == nil && b == nil)
}
