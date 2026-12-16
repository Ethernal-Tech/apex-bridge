package bitcointx

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/Ethernal-Tech/cardano-infrastructure/secrets"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// RelayerSigner signs the CPFP children of the relayer: it spends the P2A anchor of the parent
// (no signature) and the relayer's key-path-only P2TR UTXOs (BIP341 key path, SIGHASH_DEFAULT).
// The private key lives only inside; no method returns it and String/GoString show the public key.
type RelayerSigner struct {
	// priv is the only copy of the private scalar the signer keeps
	priv     *btcec.PrivateKey
	pub      btcwallet.XOnlyPubKey
	pkScript []byte
}

// NewRelayerSigner builds a signer from the 32 byte private key of the relayer.
func NewRelayerSigner(privateKey []byte) (*RelayerSigner, error) {
	key, err := btcwallet.NewKey(privateKey) // validates the key; only its public half is kept
	if err != nil {
		return nil, errors.New("failed to decode relayer key") // the cause could echo key material
	}

	pub := key.PublicKey()

	priv, _ := btcec.PrivKeyFromBytes(privateKey)

	// the address uses the even-y lift of the x-only key (RelayerAddress); the BIP86 tweak of
	// the signature (TaprootWitnessSignature) negates the scalar when the public key has an odd
	// y, so both give the same output key
	internal, err := btcec.ParsePubKey(append([]byte{0x02}, pub.Bytes()...))
	if err != nil {
		return nil, fmt.Errorf("relayer key: %w", err)
	}

	pkScript, err := txscript.PayToTaprootScript(txscript.ComputeTaprootKeyNoScript(internal))
	if err != nil {
		return nil, fmt.Errorf("relayer script: %w", err)
	}

	return &RelayerSigner{priv: priv, pub: pub, pkScript: pkScript}, nil
}

// LoadRelayerSigner reads the relayer key from the secrets manager.
func LoadRelayerSigner(mngr secrets.SecretsManager, chain string) (*RelayerSigner, error) {
	name, err := GetKeyNameForRelayerBitcoin(chain)
	if err != nil {
		return nil, err
	}

	data, err := mngr.GetSecret(name)
	if err != nil {
		return nil, fmt.Errorf("failed to load relayer key: %w", err)
	}

	// data may be a buffer the secrets manager caches: it is read, never cleared
	raw, err := decodeHexKey(strings.TrimSpace(string(data)))
	if err != nil {
		return nil, err
	}

	defer clear(raw)

	return NewRelayerSigner(raw)
}

// PublicKey is the x-only public key of the relayer.
func (s *RelayerSigner) PublicKey() btcwallet.XOnlyPubKey { return s.pub }

// Address is the key-path-only P2TR address of the relayer on network (see RelayerAddress).
func (s *RelayerSigner) Address(network btccommon.Network) (string, error) {
	return relayerAddress(s.pub, network)
}

// PkScript is the script of the relayer's UTXOs.
func (s *RelayerSigner) PkScript() []byte { return bytes.Clone(s.pkScript) }

func (s *RelayerSigner) String() string { return "RelayerSigner(pub=" + s.pub.String() + ")" }

// GoString keeps %#v from printing the private key.
func (s *RelayerSigner) GoString() string { return s.String() }

// SignChild signs the inputs of tx that spend an output of the relayer's script; inputs that
// spend a pay-to-anchor output are left with an empty witness, any other input is an error:
// the relayer signs nothing but its own UTXOs. prevouts are the spent outputs in input order.
func (s *RelayerSigner) SignChild(tx *wire.MsgTx, prevouts []*wire.TxOut) (err error) {
	defer func() {
		// no half-signed transaction is left behind
		if err != nil && tx != nil {
			for _, in := range tx.TxIn {
				in.Witness = nil
			}
		}
	}()

	if tx == nil || len(prevouts) != len(tx.TxIn) {
		return errors.New("a prevout is needed for every input")
	}

	fetcher := txscript.NewMultiPrevOutFetcher(nil)

	for i, in := range tx.TxIn {
		if prevouts[i] == nil {
			return fmt.Errorf("input %d has no prevout", i)
		}

		fetcher.AddPrevOut(in.PreviousOutPoint, prevouts[i])
	}

	hashes := txscript.NewTxSigHashes(tx, fetcher)

	for i, prev := range prevouts {
		switch {
		case txbuilder.IsAnchorScript(prev.PkScript):
			tx.TxIn[i].Witness = nil
		case bytes.Equal(prev.PkScript, s.pkScript):
			witness, err := txscript.TaprootWitnessSignature(
				tx, hashes, i, prev.Value, prev.PkScript, txscript.SigHashDefault, s.priv)
			if err != nil {
				return fmt.Errorf("sign input %d: %w", i, err)
			}

			tx.TxIn[i].Witness = witness
		default:
			return fmt.Errorf("input %d spends an output that is neither an anchor nor the relayer's", i)
		}
	}

	return nil
}

func decodeHexKey(s string) ([]byte, error) {
	raw, err := hex.DecodeString(s)
	if err != nil {
		return nil, errors.New("failed to decode relayer key") // the cause could echo key material
	}

	return raw, nil
}
