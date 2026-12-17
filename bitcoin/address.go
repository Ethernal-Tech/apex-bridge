package bitcointx

import (
	"errors"
	"fmt"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/txscript/v2"
)

// RelayerAddress returns the address that funds the relayer boost wallet: the key-path-only
// (BIP86, no script tree) P2TR address of the relayer key, the Taproot input type the CPFP
// builder supports ("P2TR key path").
func RelayerAddress(key *btcwallet.Key, network btccommon.Network) (string, error) {
	if key == nil {
		return "", errors.New("relayer key is not set")
	}

	return relayerAddress(key.PublicKey(), network)
}

func relayerAddress(pub btcwallet.XOnlyPubKey, network btccommon.Network) (string, error) {
	internal, err := btcec.ParsePubKey(append([]byte{0x02}, pub.Bytes()...))
	if err != nil {
		return "", fmt.Errorf("relayer key: %w", err)
	}

	outputKey, err := btcwallet.ParseXOnlyPubKey(schnorr.SerializePubKey(txscript.ComputeTaprootKeyNoScript(internal)))
	if err != nil {
		return "", fmt.Errorf("relayer output key: %w", err)
	}

	return btcwallet.P2TRAddress(outputKey, network)
}
