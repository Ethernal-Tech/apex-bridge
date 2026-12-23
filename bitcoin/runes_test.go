package bitcointx

import (
	"math/big"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/runes"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/stretchr/testify/require"
)

func runeToken(id string) common.Token {
	return common.Token{ChainSpecific: id, LockUnlock: true, IsWrappedCurrency: true}
}

func units(n uint64) *big.Int { return RunesToWei(runes.NewUint128(n)) }

func TestGetRuneToken(t *testing.T) {
	t.Parallel()

	btc := common.Token{ChainSpecific: CurrencyTokenName, LockUnlock: true}

	token, err := BitcoinChainConfig{Tokens: map[uint16]common.Token{1: btc}}.GetRuneToken()
	require.NoError(t, err)
	require.Nil(t, token)

	config := BitcoinChainConfig{Tokens: map[uint16]common.Token{1: btc, 7: runeToken("840000:3")}}

	token, err = config.GetRuneToken()
	require.NoError(t, err)
	require.Equal(t, &RuneToken{TokenID: 7, ID: runes.RuneID{Block: 840_000, Tx: 3}}, token)

	require.ErrorContains(t, config.validateTokens(), "runeRefundFee")

	config.RuneRefundFee = big.NewInt(0)
	require.ErrorContains(t, config.validateTokens(), "must be positive")

	config.RuneRefundFee = big.NewInt(1)
	require.ErrorContains(t, config.validateTokens(), "whole number")

	config.RuneRefundFee = units(1)
	require.NoError(t, config.validateTokens())

	for name, tokens := range map[string]map[uint16]common.Token{
		"two runes":       {7: runeToken("840000:3"), 8: runeToken("840000:4")},
		"not a rune id":   {7: runeToken("wBTC")},
		"block 0":         {7: runeToken("0:0")},
		"not locked":      {7: {ChainSpecific: "840000:3", IsWrappedCurrency: true}},
		"not as currency": {7: {ChainSpecific: "840000:3", LockUnlock: true}},
	} {
		_, err := BitcoinChainConfig{Tokens: tokens}.GetRuneToken()
		require.Error(t, err, name)
	}
}

func TestRunesWei(t *testing.T) {
	t.Parallel()

	for _, amount := range []runes.Uint128{
		{}, runes.NewUint128(1), runes.NewUint128(312_000_000_000_000_000), {Lo: 5, Hi: 7}, {Lo: ^uint64(0), Hi: ^uint64(0)},
	} {
		got, err := WeiToRunes(RunesToWei(amount))
		require.NoError(t, err)
		require.Equal(t, amount, got)
	}

	require.Equal(t, "1000000000000000000", units(100_000_000).String()) // 1.00000000 is 10^18 wei

	tooLarge := new(big.Int).Add(RunesToWei(runes.Uint128{Lo: ^uint64(0), Hi: ^uint64(0)}), units(1))

	for _, wei := range []*big.Int{nil, big.NewInt(-1), big.NewInt(1), tooLarge} {
		_, err := WeiToRunes(wei)
		require.Error(t, err)
	}
}

func TestValidateRuneRefund(t *testing.T) {
	t.Parallel()

	taproot := func(seed byte) (string, []byte) {
		raw := make([]byte, 32)
		raw[31] = seed

		key, err := btcwallet.NewKey(raw)
		require.NoError(t, err)

		pub := key.PublicKey()

		addr, err := address.NewAddressTaproot(pub[:], &chaincfg.RegressionNetParams)
		require.NoError(t, err)

		return addr.EncodeAddress(), btcwallet.P2TRPkScript(pub)
	}

	user, script := taproot(1)
	bridge, bridgeScript := taproot(2)

	segwit, err := address.NewAddressWitnessPubKeyHash(make([]byte, 20), &chaincfg.RegressionNetParams)
	require.NoError(t, err)

	config := BitcoinChainConfig{MinFeeForBridging: units(1_000), RuneRefundFee: units(50)}

	for _, tc := range []struct {
		name        string
		addr        string
		sats, runes uint64
		wantRunes   uint64
		wantSats    int64
		wantErr     string
	}{
		{name: "only the postage", addr: user, sats: 330, runes: 200, wantRunes: 150},
		{name: "one satoshi below the fee", addr: user, sats: 1_329, runes: 200, wantRunes: 150},
		{name: "the fee in bitcoin", addr: user, sats: 1_330, runes: 200, wantRunes: 200},
		{name: "the rest is dust", addr: user, sats: 1_330 + 329, runes: 200, wantRunes: 200},
		{name: "the rest goes back", addr: user, sats: 1_330 + 330, runes: 200, wantRunes: 200, wantSats: 330},
		{name: "few runes, the fee in bitcoin", addr: user, sats: 1_330, runes: 1, wantRunes: 1},
		{name: "runes that only cover the fee", addr: user, sats: 330, runes: 50, wantErr: "does not cover"},
		{name: "runes below the fee", addr: user, sats: 330, runes: 49, wantErr: "does not cover"},
		{name: "no runes", addr: user, sats: 330, wantErr: "gets no runes"},
		{name: "not taproot", addr: segwit.EncodeAddress(), sats: 330, runes: 200, wantErr: "not a taproot"},
		{name: "the bridging address", addr: bridge, sats: 330, runes: 200, wantErr: "bridging or the fee"},
		{name: "no address", sats: 330, runes: 200, wantErr: "invalid bitcoin address"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			refund, err := config.ValidateRuneRefund(
				tc.addr, units(tc.sats), units(tc.runes), btccommon.NetworkRegtest, bridgeScript)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)

				return
			}

			require.NoError(t, err)
			require.Equal(t, &RuneRefund{PkScript: script, Runes: runes.NewUint128(tc.wantRunes), Sats: tc.wantSats}, refund)
		})
	}
}
