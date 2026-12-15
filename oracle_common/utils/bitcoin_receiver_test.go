package utils

import (
	"math/big"
	"strings"
	"testing"

	brAddrManager "github.com/Ethernal-Tech/apex-bridge/bridging_addresses_manager"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	"github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/stretchr/testify/require"
)

// bitcoinRuleConfig is the fixture app config with the bridging and fee addresses of the Bitcoin
// chain replaced by the given ones.
func bitcoinRuleConfig(t *testing.T, bridging []string, fee string) (*core.AppConfig, *core.BitcoinChainConfig) {
	t.Helper()

	appConfig := testutil.NewTestAppConfig(t, testutil.NewTestAddresses(t))

	mgr := &brAddrManager.BridgingAddressesManagerMock{}
	mgr.On("GetAllPaymentAddresses", common.ChainIDIntBitcoin).Return(bridging, nil)
	mgr.On("GetFeeMultisigAddress", common.ChainIDIntBitcoin).Return(fee)
	appConfig.BridgingAddressesManager = mgr

	return appConfig, appConfig.BitcoinChains[common.ChainIDStrBitcoin]
}

func p2pkhRegtest(t *testing.T, seed byte) string {
	t.Helper()

	hash := make([]byte, 20)
	hash[0] = seed

	addr, err := address.NewAddressPubKeyHash(hash, &chaincfg.RegressionNetParams)
	require.NoError(t, err)

	return addr.EncodeAddress()
}

func TestBitcoinReceiverRule(t *testing.T) {
	addrs := testutil.NewTestAddresses(t)
	oldBridge, _ := testutil.P2WPKH(t, 0x77)
	appConfig, config := bitcoinRuleConfig(t, []string{oldBridge, addrs.Bridge}, addrs.Fee)

	rule, err := NewBitcoinReceiverRule(config, appConfig)
	require.NoError(t, err)

	wpkh, _ := testutil.P2WPKH(t, 9)
	pkh := p2pkhRegtest(t, 9)

	mainnetHash := make([]byte, 20)
	mainnetHash[0] = 9
	mainnet, err := address.NewAddressWitnessPubKeyHash(mainnetHash, &chaincfg.MainNetParams)
	require.NoError(t, err)

	cases := []struct {
		name    string
		addr    string
		wei     *big.Int
		wantErr string
	}{
		{"P2WPKH at its dust limit", wpkh, testutil.SatsWei(294), ""},
		{"P2WPKH below its dust limit", wpkh, testutil.SatsWei(293), "dust"},
		{"P2PKH at its dust limit", pkh, testutil.SatsWei(546), ""},
		{"P2PKH below its dust limit", pkh, testutil.SatsWei(545), "dust"},
		{"P2TR user address", mustP2TR(t), testutil.SatsWei(330), ""},
		{"address of another network", mainnet.EncodeAddress(), testutil.SatsWei(10_000), "invalid bitcoin address"},
		{"not an address", "bcrt1qnotanaddress", testutil.SatsWei(10_000), "invalid bitcoin address"},
		{"EVM address", testutil.TestEthAddr, testutil.SatsWei(10_000), "invalid bitcoin address"},
		{"sub-satoshi remainder", wpkh, new(big.Int).Add(testutil.SatsWei(10_000), big.NewInt(1)), "whole"},
		{"current bridging address", addrs.Bridge, testutil.SatsWei(10_000), "bridging or the fee address"},
		{"older bridging address", oldBridge, testutil.SatsWei(10_000), "bridging or the fee address"},
		{"fee address", addrs.Fee, testutil.SatsWei(10_000), "bridging or the fee address"},
		{"fee address in upper case", strings.ToUpper(addrs.Fee), testutil.SatsWei(10_000), "bridging or the fee address"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := rule.ValidateReceiver(tc.addr, tc.wei)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
}

// mustP2TR is a regtest P2TR address that is not the bridge's.
func mustP2TR(t *testing.T) string {
	t.Helper()

	key := make([]byte, 32)
	key[0], key[31] = 0x42, 0x01

	addr, err := address.NewAddressTaproot(key, &chaincfg.RegressionNetParams)
	require.NoError(t, err)

	return addr.EncodeAddress()
}

func TestBitcoinReceiverRule_TokenPair(t *testing.T) {
	addrs := testutil.NewTestAddresses(t)
	appConfig, config := bitcoinRuleConfig(t, []string{addrs.Bridge}, addrs.Fee)

	rule, err := NewBitcoinReceiverRule(config, appConfig)
	require.NoError(t, err)

	// the fixture maps bitcoin BTC to TestPrimeBTCTokenID on Prime (the reverse pair)
	const primeCurrency, otherToken, otherDest = testutil.TestPrimeTokenID, uint16(77), uint16(99)

	btc := testutil.TestBitcoinCurrencyID
	prime := common.ChainIDStrPrime

	require.NoError(t, rule.ValidateTokenPair(
		&common.TokenPair{SourceTokenID: testutil.TestPrimeBTCTokenID, DestinationTokenID: btc}, prime, primeCurrency))

	require.ErrorContains(t, rule.ValidateTokenPair(
		&common.TokenPair{SourceTokenID: testutil.TestPrimeBTCTokenID, DestinationTokenID: otherDest}, prime, primeCurrency),
		"pays BTC only")

	require.ErrorContains(t, rule.ValidateTokenPair(
		&common.TokenPair{SourceTokenID: primeCurrency, DestinationTokenID: btc}, prime, primeCurrency),
		"currency of the source chain")

	// another token mapped to BTC: bitcoin does not map BTC back to it
	require.ErrorContains(t, rule.ValidateTokenPair(
		&common.TokenPair{SourceTokenID: otherToken, DestinationTokenID: btc}, prime, primeCurrency),
		"is not the wrapped BTC")

	// wrapped BTC of Prime presented as a token of a chain bitcoin has no reverse pair with
	require.ErrorContains(t, rule.ValidateTokenPair(
		&common.TokenPair{SourceTokenID: testutil.TestPrimeBTCTokenID, DestinationTokenID: btc},
		common.ChainIDStrSolana, primeCurrency),
		"is not the wrapped BTC")
}

// AD-1272: a request toward Bitcoin pays at least one receiver and at most the chain cap.
func TestBitcoinReceiverRule_Payouts(t *testing.T) {
	addrs := testutil.NewTestAddresses(t)
	wpkh, _ := testutil.P2WPKH(t, 9)

	newRule := func(t *testing.T, maxSats uint64) *BitcoinReceiverRule {
		t.Helper()

		appConfig, config := bitcoinRuleConfig(t, []string{addrs.Bridge}, addrs.Fee)
		config.MaxAmountAllowedToBridgeSats = maxSats

		rule, err := NewBitcoinReceiverRule(config, appConfig)
		require.NoError(t, err)

		return rule
	}

	t.Run("no payout receiver", func(t *testing.T) {
		require.ErrorContains(t, newRule(t, 1_000_000).ValidatePayouts(), "pays no receiver")
	})

	t.Run("a refused receiver is not a payout", func(t *testing.T) {
		rule := newRule(t, 1_000_000)
		require.Error(t, rule.ValidateReceiver(wpkh, testutil.SatsWei(1)))
		require.ErrorContains(t, rule.ValidatePayouts(), "pays no receiver")
	})

	t.Run("at the cap", func(t *testing.T) {
		rule := newRule(t, 1_000_000)
		require.NoError(t, rule.ValidateReceiver(wpkh, testutil.SatsWei(600_000)))
		require.NoError(t, rule.ValidateReceiver(wpkh, testutil.SatsWei(400_000)))
		require.NoError(t, rule.ValidatePayouts())
	})

	t.Run("one receiver above the cap", func(t *testing.T) {
		rule := newRule(t, 1_000_000)
		require.NoError(t, rule.ValidateReceiver(wpkh, testutil.SatsWei(1_000_001)))
		require.ErrorContains(t, rule.ValidatePayouts(), "greater than the maximum allowed")
	})

	t.Run("the sum of receivers above the cap", func(t *testing.T) {
		rule := newRule(t, 1_000_000)
		require.NoError(t, rule.ValidateReceiver(wpkh, testutil.SatsWei(600_000)))
		require.NoError(t, rule.ValidateReceiver(wpkh, testutil.SatsWei(400_001)))
		require.ErrorContains(t, rule.ValidatePayouts(), "greater than the maximum allowed")
	})
}

func TestNewBitcoinReceiverRule_FailsClosed(t *testing.T) {
	addrs := testutil.NewTestAddresses(t)

	t.Run("no bridging address", func(t *testing.T) {
		appConfig, config := bitcoinRuleConfig(t, nil, addrs.Fee)
		_, err := NewBitcoinReceiverRule(config, appConfig)
		require.ErrorContains(t, err, "no bridging address")
	})

	t.Run("no fee address", func(t *testing.T) {
		appConfig, config := bitcoinRuleConfig(t, []string{addrs.Bridge}, "")
		_, err := NewBitcoinReceiverRule(config, appConfig)
		require.ErrorContains(t, err, "fee address")
	})

	t.Run("fee address not in the batcher's spelling", func(t *testing.T) {
		appConfig, config := bitcoinRuleConfig(t, []string{addrs.Bridge}, strings.ToUpper(addrs.Fee))
		_, err := NewBitcoinReceiverRule(config, appConfig)
		require.ErrorContains(t, err, "not a canonical address")
	})

	t.Run("bridging address of another network", func(t *testing.T) {
		mainnetHash := make([]byte, 20)
		mainnet, err := address.NewAddressWitnessPubKeyHash(mainnetHash, &chaincfg.MainNetParams)
		require.NoError(t, err)

		appConfig, config := bitcoinRuleConfig(t, []string{mainnet.EncodeAddress()}, addrs.Fee)
		_, err = NewBitcoinReceiverRule(config, appConfig)
		require.ErrorContains(t, err, "bridging or fee address")
	})

	t.Run("unknown network", func(t *testing.T) {
		appConfig, config := bitcoinRuleConfig(t, []string{addrs.Bridge}, addrs.Fee)
		config.Network = "mainet"
		_, err := NewBitcoinReceiverRule(config, appConfig)
		require.Error(t, err)
	})

	t.Run("no minimum bridging fee", func(t *testing.T) {
		appConfig, config := bitcoinRuleConfig(t, []string{addrs.Bridge}, addrs.Fee)
		config.MinFeeForBridging = nil
		_, err := NewBitcoinReceiverRule(config, appConfig)
		require.ErrorContains(t, err, "minimum bridging fee")
	})

	t.Run("no maximum amount allowed to bridge", func(t *testing.T) {
		appConfig, config := bitcoinRuleConfig(t, []string{addrs.Bridge}, addrs.Fee)
		config.MaxAmountAllowedToBridgeSats = 0
		_, err := NewBitcoinReceiverRule(config, appConfig)
		require.ErrorContains(t, err, "no maximum amount allowed to bridge")
	})

	t.Run("no config", func(t *testing.T) {
		_, err := NewBitcoinReceiverRule(nil, &core.AppConfig{})
		require.Error(t, err)
	})
}
