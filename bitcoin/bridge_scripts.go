package bitcointx

import (
	"errors"
	"fmt"
	"math/big"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"

	"github.com/Ethernal-Tech/apex-bridge/eth"
)

// BridgeScripts are the two validator-controlled scripts of a Bitcoin chain, the analogue of the
// Cardano multisig and fee multisig addresses (bridging_addresses_manager.GetFeeMultisigAddress):
//
//   - Bridge is multi_a(k, payment keys), the bridging address that holds the bridged coins;
//   - Fee is multi_a(k, fee keys), the fee address that pays every network fee.
//
// Both use the quorum k = btcwallet.Threshold(n), which must equal the quorum of the Validators
// contract for the same set.
type BridgeScripts struct {
	Bridge *btcwallet.MultiATaprootScript
	Fee    *btcwallet.MultiATaprootScript
}

// DeriveBridgeScripts builds the bridging and the fee script from the validators' on-chain keys
// (Validators.getValidatorsChainData): Key[0] is the x-only payment key and Key[1] the x-only fee
// key, Key[2] and Key[3] are unused on Bitcoin and must be zero. The order of the validators does
// not matter, the library sorts the keys. A malformed key, a key outside 32 bytes, a repeated key
// or more validators than the library supports is an error: no address is derived from a
// registration that cannot be right.
func DeriveBridgeScripts(validators []eth.ValidatorChainData) (*BridgeScripts, error) {
	if len(validators) == 0 {
		return nil, errors.New("no validators registered for the chain")
	}

	paymentKeys := make([]btcwallet.XOnlyPubKey, 0, len(validators))
	feeKeys := make([]btcwallet.XOnlyPubKey, 0, len(validators))

	for i, v := range validators {
		if isSet(v.Key[2]) || isSet(v.Key[3]) {
			return nil, fmt.Errorf("validator %d: key[2] and key[3] must be zero on a Bitcoin chain", i)
		}

		payment, err := keyFromBigInt(v.Key[0])
		if err != nil {
			return nil, fmt.Errorf("validator %d payment key: %w", i, err)
		}

		fee, err := keyFromBigInt(v.Key[1])
		if err != nil {
			return nil, fmt.Errorf("validator %d fee key: %w", i, err)
		}

		paymentKeys = append(paymentKeys, payment)
		feeKeys = append(feeKeys, fee)
	}

	bridge, err := btcwallet.NewBridgeMultiATaprootScript(paymentKeys)
	if err != nil {
		return nil, fmt.Errorf("bridging script: %w", err)
	}

	fee, err := btcwallet.NewBridgeMultiATaprootScript(feeKeys)
	if err != nil {
		return nil, fmt.Errorf("fee script: %w", err)
	}

	// a key in both scripts would let one compromised key sign for both addresses
	for _, k := range paymentKeys {
		if fee.KeyIndex(k) >= 0 {
			return nil, errors.New("a payment key is also a fee key")
		}
	}

	return &BridgeScripts{Bridge: bridge, Fee: fee}, nil
}

// Addresses returns the bech32m bridging and fee address on the network.
func (s *BridgeScripts) Addresses(network btccommon.Network) (bridge, fee string, err error) {
	if bridge, err = s.Bridge.Address(network); err != nil {
		return "", "", fmt.Errorf("bridging address: %w", err)
	}

	if fee, err = s.Fee.Address(network); err != nil {
		return "", "", fmt.Errorf("fee address: %w", err)
	}

	return bridge, fee, nil
}

func isSet(v *big.Int) bool {
	return v != nil && v.Sign() != 0
}

// keyFromBigInt turns a contract key (a uint256 that holds the 32 bytes of the x-only key) back
// into the key, with its leading zero bytes.
func keyFromBigInt(v *big.Int) (btcwallet.XOnlyPubKey, error) {
	if v == nil || v.Sign() <= 0 || v.BitLen() > 8*btcwallet.XOnlyPubKeySize {
		return btcwallet.XOnlyPubKey{}, errors.New("not a 32 byte key")
	}

	return btcwallet.ParseXOnlyPubKey(v.FillBytes(make([]byte, btcwallet.XOnlyPubKeySize)))
}
