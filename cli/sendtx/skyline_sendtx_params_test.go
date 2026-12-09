package clisendtx

import (
	"math/big"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/stretchr/testify/require"
)

func TestSendSkylineTxParams_ReceiversInDfm(t *testing.T) {
	newParams := func(decimals uint8, amount *big.Int) *sendSkylineTxParams {
		return &sendSkylineTxParams{
			txType:          common.ChainTypeEVMStr,
			srcDecimals:     decimals,
			receiversParsed: []*receiverAmount{{ReceiverAddr: "addr", Amount: amount}},
		}
	}

	t.Run("18 decimals", func(t *testing.T) {
		oneAndHalf, _ := new(big.Int).SetString("1500000000000000000", 10)

		receivers := newParams(common.WeiDecimals, oneAndHalf).receiversInDfm()
		require.Equal(t, big.NewInt(1_500_000), receivers[0].Amount)
	})

	t.Run("6 decimals (tempo currency) are already dfm", func(t *testing.T) {
		receivers := newParams(6, big.NewInt(1_500_000)).receiversInDfm()
		require.Equal(t, big.NewInt(1_500_000), receivers[0].Amount)
	})
}

func TestDfmToChainAmount(t *testing.T) {
	oneAndHalfEther, _ := new(big.Int).SetString("1500000000000000000", 10)

	require.Equal(t, oneAndHalfEther, dfmToChainAmount(big.NewInt(1_500_000), common.WeiDecimals))
	require.Equal(t, big.NewInt(1_500_000), dfmToChainAmount(big.NewInt(1_500_000), 6))
	require.Equal(t, big.NewInt(15), dfmToChainAmount(big.NewInt(1_500_000), 1)) // rounded down
}

func TestChainAmountToDfm(t *testing.T) {
	require.Equal(t, big.NewInt(1), chainAmountToDfm(big.NewInt(1_999_999_999_999), common.WeiDecimals)) // rounded down
	require.Equal(t, big.NewInt(1_500_000), chainAmountToDfm(big.NewInt(1_500_000), 6))
	require.Equal(t, big.NewInt(1_500_000), chainAmountToDfm(big.NewInt(15), 1))
}
