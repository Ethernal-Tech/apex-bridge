package utils

import (
	"math/big"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/stretchr/testify/require"
)

const p2wpkhDust = int64(294) // the dust limit of a P2WPKH output

func TestNetworkAndPkScripts(t *testing.T) {
	t.Parallel()

	addrs := testutil.NewTestAddresses(t)
	cfg := testutil.NewTestAppConfig(t, addrs).BitcoinChains[common.ChainIDStrBitcoin]

	network, err := Network(cfg)
	require.NoError(t, err)
	require.Equal(t, btccommon.NetworkRegtest, network)

	cfg.Network = "nonsense"
	_, err = Network(cfg)
	require.ErrorContains(t, err, cfg.ChainID)

	scripts, err := PkScripts(btccommon.NetworkRegtest, addrs.Bridge, "", addrs.Fee)
	require.NoError(t, err)
	require.Equal(t, [][]byte{addrs.BridgeScript, addrs.FeeScript}, scripts) // empty addresses are skipped

	// an address that does not decode is an error: dropping it would miss deposits
	_, err = PkScripts(btccommon.NetworkRegtest, addrs.Bridge, "not-an-address")
	require.Error(t, err)

	// an address of another network does not decode on this one
	_, err = PkScripts(btccommon.NetworkMainnet, addrs.Bridge)
	require.Error(t, err)
}

func TestMinFeeAndMinHotWalletIncrementSats(t *testing.T) {
	t.Parallel()

	cfg := testutil.NewTestAppConfig(t, testutil.NewTestAddresses(t)).BitcoinChains[common.ChainIDStrBitcoin]

	minFee, err := MinFeeForBridgingSats(cfg)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(testutil.TestMinFeeSats), minFee)

	// the default of the minimum fund is the minimum bridging fee
	minFund, err := MinHotWalletIncrementSats(cfg)
	require.NoError(t, err)
	require.Equal(t, minFee, minFund)

	cfg.MinHotWalletIncrementSats = 12_345
	minFund, err = MinHotWalletIncrementSats(cfg)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(12_345), minFund)

	// a minimum fee that is not a whole number of satoshis is an error
	cfg.MinFeeForBridging = big.NewInt(1)
	_, err = MinFeeForBridgingSats(cfg)
	require.Error(t, err)

	cfg.MinHotWalletIncrementSats = 0
	_, err = MinHotWalletIncrementSats(cfg)
	require.Error(t, err)

	cfg.MinFeeForBridging = nil
	_, err = MinFeeForBridgingSats(cfg)
	require.ErrorContains(t, err, "no minimum bridging fee")

	_, err = MinHotWalletIncrementSats(cfg)
	require.Error(t, err)
}

func TestValidateRefundTarget(t *testing.T) {
	t.Parallel()

	cfg := testutil.NewTestAppConfig(t, testutil.NewTestAddresses(t)).BitcoinChains[common.ChainIDStrBitcoin]
	user, _ := testutil.P2WPKH(t, 7)
	minFee := testutil.TestMinFeeSats

	t.Run("refund above the dust limit", func(t *testing.T) {
		t.Parallel()

		require.NoError(t, ValidateRefundTarget(cfg, user, testutil.SatsWei(minFee+p2wpkhDust)))
		require.NoError(t, ValidateRefundTarget(cfg, user, testutil.SatsWei(minFee+50_000)))
	})

	t.Run("refund below the dust limit", func(t *testing.T) {
		t.Parallel()

		require.Error(t, ValidateRefundTarget(cfg, user, testutil.SatsWei(minFee+p2wpkhDust-1)))
	})

	t.Run("value that does not cover the minimum fee", func(t *testing.T) {
		t.Parallel()

		require.ErrorContains(t, ValidateRefundTarget(cfg, user, testutil.SatsWei(minFee)), "not above")
		require.Error(t, ValidateRefundTarget(cfg, user, testutil.SatsWei(minFee-1)))
		require.Error(t, ValidateRefundTarget(cfg, user, testutil.SatsWei(0)))
	})

	t.Run("value that is not a whole number of satoshis", func(t *testing.T) {
		t.Parallel()

		require.ErrorContains(t,
			ValidateRefundTarget(cfg, user, new(big.Int).Add(testutil.SatsWei(minFee+50_000), big.NewInt(1))),
			"invalid tx value")
	})

	t.Run("invalid or foreign address", func(t *testing.T) {
		t.Parallel()

		for _, addr := range []string{"", "not-an-address", "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"} {
			require.ErrorContains(t, ValidateRefundTarget(cfg, addr, testutil.SatsWei(minFee+50_000)),
				"invalid refund address", addr)
		}
	})

	t.Run("chain without a network or a minimum fee", func(t *testing.T) {
		t.Parallel()

		bad := *cfg
		bad.Network = "nonsense"
		require.Error(t, ValidateRefundTarget(&bad, user, testutil.SatsWei(minFee+50_000)))

		bad = *cfg
		bad.MinFeeForBridging = nil
		require.Error(t, ValidateRefundTarget(&bad, user, testutil.SatsWei(minFee+50_000)))
	})
}
