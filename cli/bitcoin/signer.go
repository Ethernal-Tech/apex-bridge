package clibitcoin

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	btcsendtx "github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// AddressType is the kind of address a local key pays from.
type AddressType string

const (
	// AddressTypeP2WPKH is a native segwit address (bech32).
	AddressTypeP2WPKH AddressType = "p2wpkh"
	// AddressTypeP2TR is a key-path-only taproot address (bech32m, BIP86 style).
	AddressTypeP2TR AddressType = "p2tr"
)

// ParseAddressType accepts "p2wpkh" and "p2tr" (and "" as p2wpkh).
func ParseAddressType(s string) (AddressType, error) {
	switch AddressType(s) {
	case "", AddressTypeP2WPKH:
		return AddressTypeP2WPKH, nil
	case AddressTypeP2TR:
		return AddressTypeP2TR, nil
	default:
		return "", fmt.Errorf("unsupported address type %q, use %s or %s", s, AddressTypeP2WPKH, AddressTypeP2TR)
	}
}

// Signer pays from one local key. The key is never printed: Signer has no String method that
// shows it and no error carries it.
type Signer struct {
	priv    *btcec.PrivateKey
	typ     AddressType
	network btccommon.Network

	addr   string
	script []byte
	tapKey []byte
}

// String keeps the key out of %v and %+v.
func (s *Signer) String() string { return "Signer{" + s.addr + "}" }

// GoString keeps the key out of %#v.
func (s *Signer) GoString() string { return s.String() }

// NewSigner imports a private key given as 64 hex characters.
func NewSigner(keyHex string, typ AddressType, network btccommon.Network) (*Signer, error) {
	// NewKeyFromHex rejects a malformed key, zero and values above the curve order
	if _, err := btcwallet.NewKeyFromHex(keyHex); err != nil {
		return nil, errors.New("invalid bitcoin private key: must be 32 bytes as 64 hex characters")
	}

	raw, err := hex.DecodeString(keyHex)
	if err != nil {
		return nil, errors.New("invalid bitcoin private key: must be 32 bytes as 64 hex characters")
	}

	priv, _ := btcec.PrivKeyFromBytes(raw)
	clear(raw)

	params, err := network.Params()
	if err != nil {
		return nil, err
	}

	s := &Signer{priv: priv, typ: typ, network: network}

	switch typ {
	case AddressTypeP2WPKH:
		pkh := address.Hash160(priv.PubKey().SerializeCompressed())

		a, err := address.NewAddressWitnessPubKeyHash(pkh, params)
		if err != nil {
			return nil, fmt.Errorf("p2wpkh address: %w", err)
		}

		s.addr = a.EncodeAddress()
	case AddressTypeP2TR:
		outputKey := schnorr.SerializePubKey(txscript.ComputeTaprootKeyNoScript(priv.PubKey()))

		pub, err := btcwallet.ParseXOnlyPubKey(outputKey)
		if err != nil {
			return nil, fmt.Errorf("p2tr output key: %w", err)
		}

		if s.addr, err = btcwallet.P2TRAddress(pub, network); err != nil {
			return nil, err
		}

		s.tapKey = schnorr.SerializePubKey(priv.PubKey())
	default:
		return nil, fmt.Errorf("unsupported address type %q", typ)
	}

	if s.script, err = btcwallet.PkScriptFromAddress(s.addr, network); err != nil {
		return nil, err
	}

	return s, nil
}

// Address is the address the key pays from, and receives change on.
func (s *Signer) Address() string { return s.addr }

// Script is the scriptPubKey of Address.
func (s *Signer) Script() []byte { return bytes.Clone(s.script) }

// TaprootKey is the x-only internal key of a P2TR signer, nil for other types.
func (s *Signer) TaprootKey() []byte { return bytes.Clone(s.tapKey) }

// Network is the network of the address.
func (s *Signer) Network() btccommon.Network { return s.network }

// Sign signs every input of the PSBT and returns the signed transaction. Every input must carry
// its witness UTXO and pay to the address of this key: an input that is not ours is refused
// rather than left unsigned, so a transaction that cannot be valid is never broadcast.
func (s *Signer) Sign(packet *psbt.Packet) (*wire.MsgTx, error) {
	if packet == nil || packet.UnsignedTx == nil || len(packet.UnsignedTx.TxIn) != len(packet.Inputs) {
		return nil, errors.New("malformed PSBT")
	}

	tx := packet.UnsignedTx.Copy()
	prevOuts := make(map[wire.OutPoint]*wire.TxOut, len(tx.TxIn))

	for i, in := range tx.TxIn {
		utxo := packet.Inputs[i].WitnessUtxo
		if utxo == nil {
			return nil, fmt.Errorf("input %d has no witness UTXO", i)
		}

		if !bytes.Equal(utxo.PkScript, s.script) {
			return nil, fmt.Errorf("input %d does not pay to the address of the key (%s)", i, s.addr)
		}

		prevOuts[in.PreviousOutPoint] = utxo
	}

	sigHashes := txscript.NewTxSigHashes(tx, txscript.NewMultiPrevOutFetcher(prevOuts))

	for i, in := range tx.TxIn {
		utxo := prevOuts[in.PreviousOutPoint]

		var (
			witness wire.TxWitness
			err     error
		)

		switch s.typ {
		case AddressTypeP2TR:
			witness, err = txscript.TaprootWitnessSignature(
				tx, sigHashes, i, utxo.Value, utxo.PkScript, txscript.SigHashDefault, s.priv)
		default:
			witness, err = txscript.WitnessSignature(
				tx, sigHashes, i, utxo.Value, p2wpkhScriptCode(s.script), txscript.SigHashAll, s.priv, true)
		}

		if err != nil {
			return nil, fmt.Errorf("sign input %d: %w", i, err)
		}

		in.Witness = witness
		in.SignatureScript = nil
	}

	return tx, nil
}

// p2wpkhScriptCode is the script code BIP143 signs for a P2WPKH input: the P2PKH script of the
// same key hash.
func p2wpkhScriptCode(p2wpkh []byte) []byte {
	// p2wpkh is OP_0 <20 bytes>
	return append(append([]byte{txscript.OP_DUP, txscript.OP_HASH160, txscript.OP_DATA_20}, p2wpkh[2:]...),
		txscript.OP_EQUALVERIFY, txscript.OP_CHECKSIG)
}

// SignAndBroadcast signs the PSBT with the key and broadcasts it. A transaction the node
// already has counts as sent.
func (s *Signer) SignAndBroadcast(
	ctx context.Context, p provider.ITxProvider, tx *btcsendtx.Tx,
) (chainhash.Hash, error) {
	signed, err := s.Sign(tx.Packet)
	if err != nil {
		return chainhash.Hash{}, err
	}

	txid, err := p.Broadcast(ctx, signed)
	if err != nil && !errors.Is(err, provider.ErrAlreadyKnown) && !errors.Is(err, provider.ErrAlreadyInChain) {
		return chainhash.Hash{}, fmt.Errorf("broadcast: %w", err)
	}

	return txid, nil
}
