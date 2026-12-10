package bitcointx

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/stretchr/testify/require"
)

// BIP86 test vector, account 0, first receiving address (m/86'/0'/0'/0/0).
const (
	bip86PrivKey     = "41f41d69260df4cf277826a9b65a3717e4eeddbeedf637f212ca096576479361"
	bip86InternalKey = "cc8a4bc64d897bddc5fbc2f670f7a8ba0b386779106cf1223c6fc5d7cd6fc115"
	bip86OutputKey   = "a60869f0dbcf1dc659c9cecbaf8050135ea9e8cdc487053f1dc6880949dc684c"
	bip86Address     = "bc1p5cyxnuxmeuwuvkwfem96lqzszd02n6xdcjrs20cac6yqjjwudpxqkedrcr"
)

// AD-1270: the relayer address is the BIP86 key-path-only P2TR address of the relayer key.
func TestRelayerAddress_BIP86KnownAnswer(t *testing.T) {
	t.Parallel()

	key, err := btcwallet.NewKeyFromHex(bip86PrivKey)
	require.NoError(t, err)
	require.Equal(t, bip86InternalKey, key.PublicKey().String())

	addr, err := RelayerAddress(key, btccommon.NetworkMainnet)
	require.NoError(t, err)
	require.Equal(t, bip86Address, addr)

	decoded, err := address.DecodeAddress(addr, mustParams(t, btccommon.NetworkMainnet))
	require.NoError(t, err)

	segwit, ok := decoded.(*address.AddressTaproot)
	require.True(t, ok)
	require.Equal(t, bip86OutputKey, hexOf(segwit.WitnessProgram()))
}

// AD-1270: a key-path spend signed with the BIP86 tweaked private key verifies against the
// witness program of the printed address, so the funds sent there are spendable by the relayer.
func TestRelayerAddress_KeyPathSignatureVerifies(t *testing.T) {
	t.Parallel()

	// the private key never leaves the wallet type, so build it from known bytes
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = byte(i + 1)
	}

	key, err := btcwallet.NewKey(raw)
	require.NoError(t, err)

	addr, err := RelayerAddress(key, btccommon.NetworkRegtest)
	require.NoError(t, err)

	decoded, err := address.DecodeAddress(addr, mustParams(t, btccommon.NetworkRegtest))
	require.NoError(t, err)

	program := decoded.(*address.AddressTaproot).WitnessProgram()

	priv, _ := btcec.PrivKeyFromBytes(raw)
	tweaked := txscript.TweakTaprootPrivKey(*priv, nil)
	digest := sha256.Sum256([]byte("relayer spend"))

	sig, err := schnorr.Sign(tweaked, digest[:])
	require.NoError(t, err)

	pub, err := schnorr.ParsePubKey(program)
	require.NoError(t, err)
	require.True(t, sig.Verify(digest[:], pub))
}

func TestRelayerAddress_NilKeyAndNetworks(t *testing.T) {
	t.Parallel()

	_, err := RelayerAddress(nil, btccommon.NetworkMainnet)
	require.Error(t, err)

	key, err := btcwallet.NewKeyFromHex(bip86PrivKey)
	require.NoError(t, err)

	for network, prefix := range map[btccommon.Network]string{
		btccommon.NetworkMainnet:  "bc1p",
		btccommon.NetworkTestnet4: "tb1p",
		btccommon.NetworkSignet:   "tb1p",
		btccommon.NetworkRegtest:  "bcrt1p",
	} {
		addr, err := RelayerAddress(key, network)
		require.NoError(t, err)
		require.Contains(t, addr, prefix)
		require.Equal(t, prefix, addr[:len(prefix)])
	}

	// the same key gives a different address per network family
	main, _ := RelayerAddress(key, btccommon.NetworkMainnet)
	reg, _ := RelayerAddress(key, btccommon.NetworkRegtest)
	require.NotEqual(t, main, reg)
}

func mustParams(t *testing.T, n btccommon.Network) *chaincfg.Params {
	t.Helper()

	p, err := n.Params()
	require.NoError(t, err)

	return p
}

func hexOf(b []byte) string { return hex.EncodeToString(b) }
