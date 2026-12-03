package common

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestToChainIDConverter_Tempo(t *testing.T) {
	config := ChainIDsConfigFile{
		ChainIDConfig: []ChainIDConfig{
			{ChainID: ChainIDStrTempo, ChainIDNum: ChainIDIntTempo, ChainType: ChainTypeEVMStr},
		},
	}

	converter := config.ToChainIDConverter()

	require.True(t, converter.IsEVMChainID(ChainIDStrTempo))
	require.Equal(t, ChainIDIntTempo, converter.ToChainIDNum(ChainIDStrTempo))
}

func TestGetChainConfig_Tempo(t *testing.T) {
	config := GetChainConfig(ChainIDStrTempo)

	// internal amounts are 18-decimal; the Tempo currency has 6 decimals (1 USD = 1_000_000)
	require.Equal(t, DfmToWei(big.NewInt(1_000_000)), config.MinFeeForBridging)
	require.Equal(t, DfmToWei(big.NewInt(1)), config.MinColCoinsAllowedToBridge)
	require.Equal(t, 0, config.MinOperationFee.Sign())
}
