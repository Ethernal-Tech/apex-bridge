package common

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChainAmountToInternal(t *testing.T) {
	// 1.5 units of a 6-decimal token is 1.5 * 10^18 internally
	require.Equal(t, DfmToWei(big.NewInt(1_500_000)), ChainAmountToInternal(big.NewInt(1_500_000), 6))
	require.Equal(t, big.NewInt(123), ChainAmountToInternal(big.NewInt(123), 18))
	require.Nil(t, ChainAmountToInternal(nil, 6))
}

func TestInternalToChainAmount(t *testing.T) {
	require.Equal(t, big.NewInt(1_500_000), InternalToChainAmount(DfmToWei(big.NewInt(1_500_000)), 6))
	require.Equal(t, big.NewInt(123), InternalToChainAmount(big.NewInt(123), 18))

	t.Run("more decimals are rounded down", func(t *testing.T) {
		require.Equal(t, big.NewInt(1), InternalToChainAmount(big.NewInt(1_999_999_999_999), 6))
		require.Zero(t, InternalToChainAmount(big.NewInt(999_999_999_999), 6).Sign())
	})

	t.Run("round trip", func(t *testing.T) {
		original := big.NewInt(987_654_321)

		require.Equal(t, original, InternalToChainAmount(ChainAmountToInternal(original, 6), 6))
	})
}
