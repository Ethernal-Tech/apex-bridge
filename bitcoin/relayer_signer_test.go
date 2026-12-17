package bitcointx

import (
	"crypto/sha256"
	"fmt"
	"testing"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// keyWithParity finds a private key whose public key has an odd (or even) y.
func keyWithParity(t *testing.T, odd bool) []byte {
	t.Helper()

	for i := range 1000 {
		raw := sha256.Sum256([]byte(fmt.Sprintf("signer-test/%d", i)))
		priv, _ := btcec.PrivKeyFromBytes(raw[:])

		if (priv.PubKey().SerializeCompressed()[0] == 0x03) == odd {
			return raw[:]
		}
	}

	require.FailNow(t, "no key found")

	return nil
}

func TestRelayerSignerSignsForEveryKeyParity(t *testing.T) {
	t.Parallel()

	for name, odd := range map[string]bool{"even y": false, "odd y": true} {
		raw := keyWithParity(t, odd)

		signer, err := NewRelayerSigner(raw)
		require.NoError(t, err, name)

		// the script of the signer is the script of the address RelayerAddress derives
		key, err := btcwallet.NewKey(raw)
		require.NoError(t, err)

		want, err := RelayerAddress(key, btccommon.NetworkRegtest)
		require.NoError(t, err)

		got, err := signer.Address(btccommon.NetworkRegtest)
		require.NoError(t, err)
		require.Equal(t, want, got, name)

		wantScript, err := btcwallet.PkScriptFromAddress(want, btccommon.NetworkRegtest)
		require.NoError(t, err)
		require.Equal(t, wantScript, signer.PkScript(), name)

		// and what it signs verifies against that script
		h := chainhash.Hash(sha256.Sum256([]byte("parent")))
		tx := wire.NewMsgTx(3)
		tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&h, 1), nil, nil))
		tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&h, 2), nil, nil))
		tx.AddTxOut(wire.NewTxOut(1000, signer.PkScript()))

		prevs := []*wire.TxOut{
			wire.NewTxOut(240, txbuilder.AnchorScript()), wire.NewTxOut(5000, signer.PkScript()),
		}
		require.NoError(t, signer.SignChild(tx, prevs), name)

		fetcher := txscript.NewMultiPrevOutFetcher(nil)
		for i, in := range tx.TxIn {
			fetcher.AddPrevOut(in.PreviousOutPoint, prevs[i])
		}

		vm, err := txscript.NewEngine(prevs[1].PkScript, tx, 1, txscript.StandardVerifyFlags, nil,
			txscript.NewTxSigHashes(tx, fetcher), prevs[1].Value, fetcher)
		require.NoError(t, err)
		require.NoError(t, vm.Execute(), name)

		require.NotContains(t, fmt.Sprintf("%v %+v %#v", signer, signer, signer), fmt.Sprintf("%x", raw))
	}
}

func TestRelayerSignerLeavesNoWitnessOnError(t *testing.T) {
	t.Parallel()

	signer, err := NewRelayerSigner(keyWithParity(t, false))
	require.NoError(t, err)

	h := chainhash.Hash(sha256.Sum256([]byte("parent")))
	tx := wire.NewMsgTx(3)
	tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&h, 1), nil, nil))
	tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&h, 2), nil, nil))
	tx.AddTxOut(wire.NewTxOut(1000, signer.PkScript()))

	// the first input is the relayer's and gets signed, the second is foreign: the error leaves
	// no half-signed transaction
	prevs := []*wire.TxOut{wire.NewTxOut(5000, signer.PkScript()), wire.NewTxOut(5000, []byte{txscript.OP_TRUE})}

	require.Error(t, signer.SignChild(tx, prevs))

	for _, in := range tx.TxIn {
		require.Empty(t, in.Witness)
	}
}
