package clibitcoin

import (
	"context"
	"fmt"
	"testing"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	btcsendtx "github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

func TestSignerAddress(t *testing.T) {
	t.Parallel()

	// the well known address of private key 1 (BIP173 example)
	s, err := NewSigner(testKey, AddressTypeP2WPKH, btccommon.NetworkMainnet)
	require.NoError(t, err)
	require.Equal(t, "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4", s.Address())

	tr := newTestSigner(t, AddressTypeP2TR)
	require.Contains(t, tr.Address(), "bcrt1p")
	require.Len(t, tr.TaprootKey(), 32)
	require.Nil(t, newTestSigner(t, AddressTypeP2WPKH).TaprootKey())
}

func TestNewSignerRejectsBadKeys(t *testing.T) {
	t.Parallel()

	for _, key := range []string{
		"", "zz", testKey[:62], testKey + "00",
		"0000000000000000000000000000000000000000000000000000000000000000",
		// above the group order
		"ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
	} {
		_, err := NewSigner(key, AddressTypeP2WPKH, btccommon.NetworkRegtest)
		require.Error(t, err, key)

		// the key must not be echoed
		if key != "" {
			require.NotContains(t, err.Error(), key)
		}
	}
}

func TestSignerDoesNotPrintTheKey(t *testing.T) {
	t.Parallel()

	secret := "00000000000000000000000000000000000000000000000000000000000000aa"
	s, err := NewSigner(secret, AddressTypeP2TR, btccommon.NetworkRegtest)
	require.NoError(t, err)

	for _, out := range []string{fmt.Sprint(s), fmt.Sprintf("%+v", s), fmt.Sprintf("%#v", s), fmt.Sprintf("%v", *s)} {
		require.NotContains(t, out, "aa00")
		require.NotContains(t, out, secret)
	}
}

func TestSignedDepositSpendsEveryInput(t *testing.T) {
	t.Parallel()

	for _, typ := range []AddressType{AddressTypeP2WPKH, AddressTypeP2TR} {
		t.Run(string(typ), func(t *testing.T) {
			t.Parallel()

			s := newTestSigner(t, typ)
			prov := newFakeProvider()
			prov.fund(s.Address(), s.Script(), 60_000)
			prov.fund(s.Address(), s.Script(), 60_000)

			// 90_000 needs both inputs
			tx, err := btcsendtx.CreateSendTx(context.Background(), prov, btcsendtx.SendTxDto{
				Network: s.Network(), SenderAddr: s.Address(), SenderTaprootKey: s.TaprootKey(),
				Receivers: []btcsendtx.SendReceiver{{Addr: s.Address(), Amount: 90_000}},
			})
			require.NoError(t, err)
			require.Len(t, tx.Packet.UnsignedTx.TxIn, 2)

			signed, err := s.Sign(tx.Packet)
			require.NoError(t, err)

			prevOuts := map[wire.OutPoint]*wire.TxOut{}
			for i, in := range signed.TxIn {
				prevOuts[in.PreviousOutPoint] = tx.Packet.Inputs[i].WitnessUtxo
			}

			verifyScripts(t, signed, prevOuts)
		})
	}
}

// Guard: an input that is not the key's is refused, not left unsigned.
func TestSignRefusesForeignInput(t *testing.T) {
	t.Parallel()

	s := newTestSigner(t, AddressTypeP2WPKH)
	other, err := NewSigner("0000000000000000000000000000000000000000000000000000000000000002",
		AddressTypeP2WPKH, btccommon.NetworkRegtest)
	require.NoError(t, err)

	prov := newFakeProvider()
	prov.fund(other.Address(), other.Script(), 100_000)

	tx, err := btcsendtx.CreateSendTx(context.Background(), prov, btcsendtx.SendTxDto{
		Network: other.Network(), SenderAddr: other.Address(),
		Receivers: []btcsendtx.SendReceiver{{Addr: other.Address(), Amount: 50_000}},
	})
	require.NoError(t, err)

	_, err = s.Sign(tx.Packet)
	require.ErrorContains(t, err, "does not pay to the address of the key")
}

func TestSignRefusesPacketWithoutWitnessUtxo(t *testing.T) {
	t.Parallel()

	s := newTestSigner(t, AddressTypeP2WPKH)
	prov := newFakeProvider()
	prov.fund(s.Address(), s.Script(), 100_000)

	tx, err := btcsendtx.CreateSendTx(context.Background(), prov, btcsendtx.SendTxDto{
		Network: s.Network(), SenderAddr: s.Address(),
		Receivers: []btcsendtx.SendReceiver{{Addr: s.Address(), Amount: 50_000}},
	})
	require.NoError(t, err)

	tx.Packet.Inputs[0].WitnessUtxo = nil

	_, err = s.Sign(tx.Packet)
	require.ErrorContains(t, err, "no witness UTXO")

	_, err = s.Sign((*psbt.Packet)(nil))
	require.Error(t, err)
}

func TestParseAddressType(t *testing.T) {
	t.Parallel()

	typ, err := ParseAddressType("")
	require.NoError(t, err)
	require.Equal(t, AddressTypeP2WPKH, typ)

	typ, err = ParseAddressType("p2tr")
	require.NoError(t, err)
	require.Equal(t, AddressTypeP2TR, typ)

	_, err = ParseAddressType("p2pkh")
	require.Error(t, err)
}
