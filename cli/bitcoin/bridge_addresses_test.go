package clibitcoin

import (
	"context"
	"testing"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/stretchr/testify/require"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
)

func TestResolveBridgeAddressesIsWhatTheBatcherDerives(t *testing.T) {
	t.Parallel()

	data := validatorData(t, 5)
	reader := &fakeReader{validators: data, registered: true, chain: RegisteredChain{ChainType: common.ChainTypeBitcoin}}

	got, err := ResolveBridgeAddresses(context.Background(), reader, testConverter(t), "bitcoin")
	require.NoError(t, err)

	// the batcher derives with bitcointx.DeriveBridgeScripts and the network of the chain
	scripts, err := bitcointx.DeriveBridgeScripts(data)
	require.NoError(t, err)

	bridge, fee, err := scripts.Addresses(btccommon.NetworkRegtest)
	require.NoError(t, err)

	require.Equal(t, bridge, got.Bridge)
	require.Equal(t, fee, got.Fee)
	require.Equal(t, 5, got.Validators)
	require.Equal(t, 4, got.Threshold)
	require.Equal(t, btccommon.NetworkRegtest, got.Network)
	require.NotEqual(t, got.Bridge, got.Fee)
}

func TestResolveBridgeAddressesRejects(t *testing.T) {
	t.Parallel()

	conv := testConverter(t)
	data := validatorData(t, 3)

	// not a bitcoin chain in the config
	_, err := ResolveBridgeAddresses(context.Background(), &fakeReader{}, conv, "prime")
	require.ErrorContains(t, err, "not a bitcoin chain")

	// not registered on Blade
	_, err = ResolveBridgeAddresses(context.Background(), &fakeReader{validators: data}, conv, "bitcoin")
	require.ErrorContains(t, err, "not registered")

	// registered with another chain type: its keys are not x-only bitcoin keys
	_, err = ResolveBridgeAddresses(context.Background(), &fakeReader{
		validators: data, registered: true, chain: RegisteredChain{ChainType: common.ChainTypeCardano},
	}, conv, "bitcoin")
	require.ErrorContains(t, err, "not bitcoin")

	// no validators
	_, err = ResolveBridgeAddresses(context.Background(), &fakeReader{
		registered: true, chain: RegisteredChain{ChainType: common.ChainTypeBitcoin},
	}, conv, "bitcoin")
	require.Error(t, err)
}

func TestRequireConsistent(t *testing.T) {
	t.Parallel()

	a := &BridgeAddresses{Bridge: "b", Fee: "f"}
	require.NoError(t, a.RequireConsistent(), "not set on Blade yet is fine")

	a.RegisteredBridge, a.RegisteredFee = "b", "f"
	require.NoError(t, a.RequireConsistent())

	a.RegisteredBridge = "other"
	require.ErrorContains(t, a.RequireConsistent(), "bridging address on Blade")

	a.RegisteredBridge, a.RegisteredFee = "b", "other"
	require.ErrorContains(t, a.RequireConsistent(), "fee address on Blade")
}

func TestVerify(t *testing.T) {
	t.Parallel()

	addrs := &BridgeAddresses{Bridge: "b", Fee: "f", RegisteredBridge: "b", RegisteredFee: "f"}

	res, err := verify(addrs, "", "")
	require.NoError(t, err)
	require.Contains(t, res.GetOutput(), "OK")

	res, err = verify(addrs, "b", "f")
	require.NoError(t, err)
	require.NotContains(t, res.GetOutput(), "MISMATCH")

	_, err = verify(addrs, "x", "")
	require.ErrorContains(t, err, "differs from the derived b")

	// the fee address given where the bridging one is expected is a mismatch
	_, err = verify(addrs, "f", "")
	require.Error(t, err)

	// Blade has no address yet
	_, err = verify(&BridgeAddresses{Bridge: "b", Fee: "f"}, "", "")
	require.ErrorContains(t, err, "not set")
}
