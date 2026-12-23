package core

import (
	"math/big"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/stretchr/testify/require"
)

func TestEthChainConfig_Decimals(t *testing.T) {
	t.Run("not configured means 18", func(t *testing.T) {
		config := EthChainConfig{}

		require.Equal(t, uint8(common.WeiDecimals), config.GetDecimals())
		require.Equal(t, big.NewInt(5), config.ToInternal(big.NewInt(5)))
	})

	t.Run("6 decimals", func(t *testing.T) {
		config := EthChainConfig{Decimals: 6}

		require.Equal(t, uint8(6), config.GetDecimals())
		require.Equal(t, common.DfmToWei(big.NewInt(5)), config.ToInternal(big.NewInt(5)))
	})
}
