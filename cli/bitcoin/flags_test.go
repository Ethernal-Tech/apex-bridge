package clibitcoin

import (
	"context"
	"testing"

	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/apex-bridge/common"
)

func TestBladeFlagsValidate(t *testing.T) {
	t.Parallel()

	good := func() BladeFlags {
		return BladeFlags{
			BridgeNodeURL: "http://127.0.0.1:10001", BridgeSCAddr: DefaultBridgeSCAddress,
			ChainID: "bitcoin", ChainIDsConfig: chainIDsFile(t),
		}
	}

	b := good()
	require.NoError(t, b.Validate())
	require.True(t, b.Converter.IsBitcoinChainID("bitcoin"))

	b = good()
	b.BridgeNodeURL = "nope"
	require.ErrorContains(t, b.Validate(), "--bridge-url")

	b = good()
	b.BridgeSCAddr = "0x12"
	require.ErrorContains(t, b.Validate(), "--bridge-addr")

	b = good()
	b.ChainIDsConfig = ""
	require.ErrorContains(t, b.Validate(), "--chain-ids-config")

	b = good()
	b.ChainID = "prime"
	require.ErrorContains(t, b.Validate(), "not a bitcoin chain")

	b = good()
	b.ChainID = "unknown"
	require.ErrorContains(t, b.Validate(), "not a bitcoin chain")
}

func TestBladeFlagsResolveUsesTheReader(t *testing.T) {
	t.Parallel()

	b := BladeFlags{
		BridgeNodeURL: "http://127.0.0.1:10001", BridgeSCAddr: DefaultBridgeSCAddress,
		ChainID: "bitcoin", ChainIDsConfig: chainIDsFile(t),
		NewReader: func(url string, addr ethcommon.Address) (ChainReader, error) {
			require.Equal(t, "http://127.0.0.1:10001", url)
			require.Equal(t, ethcommon.HexToAddress(DefaultBridgeSCAddress), addr)

			return &fakeReader{
				validators: validatorData(t, 4), registered: true,
				chain: RegisteredChain{ChainType: common.ChainTypeBitcoin},
			}, nil
		},
	}
	require.NoError(t, b.Validate())

	p := &getBridgeAddressParams{blade: b}

	res, err := p.Execute(nil)
	require.NoError(t, err)
	require.Contains(t, res.GetOutput(), "Bridging Address")
	require.Contains(t, res.GetOutput(), "bcrt1p")

	_, err = (&verifyAddressParams{blade: b}).Execute(nil)
	require.ErrorContains(t, err, "not set", "Blade has no addresses stored in this fake")

	_ = context.Background()
}

func TestHotWalletIncrementValidate(t *testing.T) {
	t.Parallel()

	p := &hotWalletIncrementParams{
		blade: BladeFlags{
			BridgeNodeURL: "http://127.0.0.1:10001", BridgeSCAddr: DefaultBridgeSCAddress,
			ChainID: "bitcoin", ChainIDsConfig: chainIDsFile(t),
		},
		node:        NodeFlags{URL: "http://127.0.0.1:18443"},
		key:         KeyFlags{Key: testKey},
		fee:         FeeFlags{MaxFeeRate: DefaultMaxFeeRateSatPerVB},
		addressType: "p2wpkh",
		amount:      MinHotWalletIncrementSats,
	}
	require.NoError(t, p.validateFlags())
	require.NotNil(t, p.signer)
	require.Contains(t, p.signer.Address(), "bcrt1q")

	q := *p
	q.amount = MinHotWalletIncrementSats - 1
	require.ErrorContains(t, q.validateFlags(), "--amount")

	q = *p
	q.key = KeyFlags{}
	require.ErrorContains(t, q.validateFlags(), "--key")

	q = *p
	q.key = KeyFlags{Key: "zz"}
	err := q.validateFlags()
	require.ErrorContains(t, err, "--key")
	require.NotContains(t, err.Error(), "zz\"")

	q = *p
	q.addressType = "p2pkh"
	require.ErrorContains(t, q.validateFlags(), "--address-type")

	q = *p
	q.node = NodeFlags{}
	require.ErrorContains(t, q.validateFlags(), "--btc-node-url")
}
