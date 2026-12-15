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

// TestDeriveBridgeScriptsGolden pins the derivation to fixed keys and addresses (AD-1283). The same
// vector is in blade-apex-bridge's e2e framework (e2e-polybft/btcfw, TestDeriveBridgeScriptsGolden),
// which derives the bridge addresses on its own: if either side changes, both tests must change
// together, or the e2e tests would fund addresses the validators do not control.
//
// The payment keys are the x-only public keys of the private keys 1..4 and the fee keys those of
// 101..104.
func TestDeriveBridgeScriptsGolden(t *testing.T) {
	t.Parallel()

	paymentKeys := []string{
		"79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798",
		"c6047f9441ed7d6d3045406e95c07cd85c778e4b8cef3ca7abac09b95c709ee5",
		"f9308a019258c31049344f85f89d5229b531c845836f99b08601f113bce036f9",
		"e493dbf1c10d80f3581e4904930b1404cc6c13900ee0758474fa94abe8c4cd13",
	}
	feeKeys := []string{
		"311091dd9860e8e20ee13473c1155f5f69635e394704eaa74009452246cfa9b3",
		"3049f7ffc71d744bd9bed6f42dc6a28974e3a1b9d30671f800e5d46389103c7e",
		"34c1fd04d301be89b31c0442d3e6ac24883928b45a9340781867d4232ec2dbdf",
		"1880c9ad32fbb07e1fb52a688d9d6fe6db0df90ecd4c9483203f636ee00926dc",
	}

	const (
		wantBridge = "bcrt1p3hpfcudfen6ysnrzm7vhjyjulauvgmnfk94xnd9r4s2patknrszq35j3aw"
		wantFee    = "bcrt1pvf2j36eet535dde6k5t4at5vx8fel5sw6nw9cpkg6975quujtxfqv2t6v9"
		wantK      = 3
	)

	keyInt := func(hexKey string) *big.Int {
		v, ok := new(big.Int).SetString(hexKey, 16)
		require.True(t, ok)

		return v
	}

	data := make([]eth.ValidatorChainData, len(paymentKeys))
	for i := range data {
		data[i] = eth.ValidatorChainData{Key: [4]*big.Int{
			keyInt(paymentKeys[i]), keyInt(feeKeys[i]), big.NewInt(0), big.NewInt(0),
		}}
	}

	scripts, err := DeriveBridgeScripts(data)
	require.NoError(t, err)

	bridge, fee, err := scripts.Addresses(btccommon.NetworkRegtest)
	require.NoError(t, err)
	assert.Equal(t, wantBridge, bridge)
	assert.Equal(t, wantFee, fee)
	assert.EqualValues(t, wantK, scripts.Bridge.K())
	assert.EqualValues(t, wantK, scripts.Fee.K())
}
