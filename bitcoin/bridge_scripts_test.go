package bitcointx

import (
	"math/big"
	"testing"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/apex-bridge/eth"
)

func chainData(t *testing.T, n int) ([]eth.ValidatorChainData, []*btcwallet.Wallet) {
	t.Helper()

	wallets := make([]*btcwallet.Wallet, n)
	data := make([]eth.ValidatorChainData, n)

	for i := range wallets {
		w, err := btcwallet.GenerateWallet()
		require.NoError(t, err)

		wallets[i] = w
		data[i] = eth.ValidatorChainData{Key: [4]*big.Int{
			new(big.Int).SetBytes(w.MultiSig.PublicKey().Bytes()),
			new(big.Int).SetBytes(w.Fee.PublicKey().Bytes()),
			big.NewInt(0), big.NewInt(0),
		}}
	}

	return data, wallets
}

func TestDeriveBridgeScripts(t *testing.T) {
	t.Parallel()

	data, wallets := chainData(t, 5)

	scripts, err := DeriveBridgeScripts(data)
	require.NoError(t, err)

	assert.Equal(t, 5, scripts.Bridge.N())
	assert.Equal(t, btcwallet.Threshold(5), scripts.Bridge.K())
	assert.Equal(t, btcwallet.Threshold(5), scripts.Fee.K())
	assert.GreaterOrEqual(t, scripts.Bridge.KeyIndex(wallets[0].MultiSig.PublicKey()), 0)
	assert.GreaterOrEqual(t, scripts.Fee.KeyIndex(wallets[0].Fee.PublicKey()), 0)
	assert.Negative(t, scripts.Bridge.KeyIndex(wallets[0].Fee.PublicKey()), "the scripts share no key")

	bridge, fee, err := scripts.Addresses(btccommon.NetworkRegtest)
	require.NoError(t, err)
	assert.NotEqual(t, bridge, fee)
	assert.Contains(t, bridge, "bcrt1p")

	t.Run("validator order does not matter", func(t *testing.T) {
		t.Parallel()

		reversed := make([]eth.ValidatorChainData, len(data))
		for i := range data {
			reversed[len(data)-1-i] = data[i]
		}

		other, err := DeriveBridgeScripts(reversed)
		require.NoError(t, err)
		assert.Equal(t, scripts.Bridge.PkScript(), other.Bridge.PkScript())
		assert.Equal(t, scripts.Fee.PkScript(), other.Fee.PkScript())
	})
}

func TestDeriveBridgeScripts_Errors(t *testing.T) {
	t.Parallel()

	data, _ := chainData(t, 4)

	clone := func() []eth.ValidatorChainData {
		out := make([]eth.ValidatorChainData, len(data))
		copy(out, data)

		return out
	}

	cases := map[string]func([]eth.ValidatorChainData) []eth.ValidatorChainData{
		"no validators": func([]eth.ValidatorChainData) []eth.ValidatorChainData { return nil },
		"key 2 set": func(d []eth.ValidatorChainData) []eth.ValidatorChainData {
			d[1].Key[2] = big.NewInt(1)

			return d
		},
		"nil payment key": func(d []eth.ValidatorChainData) []eth.ValidatorChainData {
			d[0].Key[0] = nil

			return d
		},
		"zero fee key": func(d []eth.ValidatorChainData) []eth.ValidatorChainData {
			d[2].Key[1] = big.NewInt(0)

			return d
		},
		"key over 32 bytes": func(d []eth.ValidatorChainData) []eth.ValidatorChainData {
			d[0].Key[0] = new(big.Int).Lsh(big.NewInt(1), 256)

			return d
		},
		"key not on the curve": func(d []eth.ValidatorChainData) []eth.ValidatorChainData {
			d[0].Key[0] = big.NewInt(5)

			return d
		},
		"repeated payment key": func(d []eth.ValidatorChainData) []eth.ValidatorChainData {
			d[1].Key[0] = d[0].Key[0]

			return d
		},
		"payment key reused as fee key": func(d []eth.ValidatorChainData) []eth.ValidatorChainData {
			d[1].Key[1] = d[0].Key[0]

			return d
		},
	}

	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := DeriveBridgeScripts(mutate(clone()))
			require.Error(t, err)
		})
	}
}
