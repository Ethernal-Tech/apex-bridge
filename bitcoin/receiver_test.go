package bitcointx

import (
	"bytes"
	"math/big"
	"strings"
	"testing"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/address/v2/bech32"
	"github.com/stretchr/testify/require"
)

func wei(sats int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(sats), big.NewInt(10_000_000_000))
}

func segwit(t *testing.T, hrp string, version byte, program []byte, bech32m bool) string {
	t.Helper()

	data, err := bech32.ConvertBits(program, 8, 5, true)
	require.NoError(t, err)

	data = append([]byte{version}, data...)

	var addr string
	if bech32m {
		addr, err = bech32.EncodeM(hrp, data)
	} else {
		addr, err = bech32.Encode(hrp, data)
	}

	require.NoError(t, err)

	return addr
}

func p2tr(t *testing.T, seed byte) (addr string, script []byte) {
	t.Helper()

	key, err := btcwallet.NewKey(append(make([]byte, 31), seed))
	require.NoError(t, err)

	addr, err = btcwallet.P2TRAddress(key.PublicKey(), btccommon.NetworkRegtest)
	require.NoError(t, err)

	return addr, btcwallet.P2TRPkScript(key.PublicKey())
}

// AD-1273: one predicate decides whether a receiver can be paid, for the batcher and the oracle.
func TestValidateBitcoinReceiver(t *testing.T) {
	t.Parallel()

	const network = btccommon.NetworkRegtest

	minFee := wei(1_000)
	bridgeAddr, bridgeScript := p2tr(t, 1)
	feeAddr, feeScript := p2tr(t, 2)
	userAddr, userScript := p2tr(t, 3)

	validate := func(addr string, w *big.Int, refund bool) (*ValidatedReceiver, error) {
		return ValidateBitcoinReceiver(addr, w, refund, network, minFee, bridgeScript, feeScript)
	}

	t.Run("a payout", func(t *testing.T) {
		t.Parallel()

		r, err := validate(userAddr, wei(50_000), false)
		require.NoError(t, err)
		require.Equal(t, userScript, r.PkScript)
		require.EqualValues(t, 50_000, r.PayoutSats)
		require.Zero(t, r.FeeSats)
	})

	t.Run("a refund keeps the minimum fee", func(t *testing.T) {
		t.Parallel()

		r, err := validate(userAddr, wei(50_000), true)
		require.NoError(t, err)
		require.EqualValues(t, 49_000, r.PayoutSats)
		require.EqualValues(t, 1_000, r.FeeSats)
	})

	t.Run("a refund that leaves less than dust is refused", func(t *testing.T) {
		t.Parallel()

		// 1,100 - 1,000 = 100 sat, below the 330 sat P2TR dust limit
		_, err := validate(userAddr, wei(1_100), true)
		require.ErrorContains(t, err, "dust")

		_, err = validate(userAddr, wei(1_000), true)
		require.ErrorContains(t, err, "minimum fee")
	})

	t.Run("an amount that is not whole sats", func(t *testing.T) {
		t.Parallel()

		_, err := validate(userAddr, new(big.Int).Add(wei(50_000), big.NewInt(1)), false)
		require.Error(t, err)
	})

	t.Run("below dust", func(t *testing.T) {
		t.Parallel()

		_, err := validate(userAddr, wei(329), false)
		require.ErrorContains(t, err, "dust")
	})

	t.Run("the bridging and the fee address, whatever the spelling", func(t *testing.T) {
		t.Parallel()

		for _, addr := range []string{bridgeAddr, feeAddr, strings.ToUpper(bridgeAddr), strings.ToUpper(feeAddr)} {
			_, err := validate(addr, wei(50_000), false)
			require.ErrorContains(t, err, "bridging or the fee address", addr)
		}
	})

	t.Run("a bech32m v1 address with a 20 byte program", func(t *testing.T) {
		t.Parallel()

		// the decoder would turn it into a v0 P2WPKH payout the sender never saw
		addr := segwit(t, "bcrt", 1, bytes.Repeat([]byte{0x11}, 20), true)
		_, err := validate(addr, wei(50_000), false)
		require.ErrorContains(t, err, "invalid bitcoin address")
	})

	t.Run("another network, garbage, non-standard", func(t *testing.T) {
		t.Parallel()

		for _, addr := range []string{
			"bc1qar0srrr7xfkvy5l643lydnw9re59gtzzwf5mdq", "", "not an address",
			"02" + strings.Repeat("ab", 32), // a public key (P2PK), not an address
			"bcrt1pfeesnyr2tx",              // pay to anchor
		} {
			_, err := validate(addr, wei(50_000), false)
			require.Error(t, err, addr)
		}
	})

	t.Run("no amount", func(t *testing.T) {
		t.Parallel()

		_, err := validate(userAddr, nil, false)
		require.Error(t, err)
	})
}
