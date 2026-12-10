package bitcointx

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"

	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/Ethernal-Tech/cardano-infrastructure/secrets"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Keys of a Bitcoin chain, all BIP340 (x-only Schnorr) secp256k1 keys:
//
//   - batcher-bitcoin: a btcwallet.Wallet with two distinct keys, MultiSig (member of the
//     bridging multisig script) and Fee (member of the fee address script). It is stored by the
//     bitcoin-infrastructure wallet package under btcwallet.SecretName(chain), that is
//     "other_bitcoin_<chain>_key", as JSON {"multisig": hex, "fee": hex}.
//   - relayer-bitcoin: a single key that owns the relayer's UTXOs (used to pay for CPFP boosts).
//     It is stored under GetKeyNameForRelayerBitcoin(chain) as the hex of the 32 byte key.
//
// Private keys are never logged or returned in errors.

// ApexBitcoinWallet is the batcher wallet of one validator for one Bitcoin chain.
type ApexBitcoinWallet = btcwallet.Wallet

// GetKeyNameForBatcherBitcoin returns the secrets-manager name of the batcher wallet.
func GetKeyNameForBatcherBitcoin(chain string) (string, error) {
	return btcwallet.SecretName(chain)
}

// GetKeyNameForRelayerBitcoin returns the secrets-manager name of the relayer key. The chain
// must match the same rule as the batcher wallet name, so that it is a safe file name.
func GetKeyNameForRelayerBitcoin(chain string) (string, error) {
	if _, err := btcwallet.SecretName(chain); err != nil {
		return "", err
	}

	return fmt.Sprintf("%s%s_relayer_bitcoin_key", secrets.OtherKeyLocalPrefix, chain), nil
}

// GenerateAndStoreBatcherBitcoinWallet loads the stored batcher wallet or creates one. With
// forceRegenerate the keys are replaced (rotate the old ones out of the validator set first).
func GenerateAndStoreBatcherBitcoinWallet(
	mngr secrets.SecretsManager, chain string, forceRegenerate bool,
) (*ApexBitcoinWallet, error) {
	return btcwallet.GenerateAndStoreWallet(mngr, chain, forceRegenerate)
}

// LoadBatcherBitcoinWallet reads the batcher wallet.
func LoadBatcherBitcoinWallet(mngr secrets.SecretsManager, chain string) (*ApexBitcoinWallet, error) {
	return btcwallet.LoadWallet(mngr, chain)
}

// secretMissing reports whether a GetSecret error means that the secret does not exist, as
// opposed to a read that failed (ported from the bitcoin-infrastructure wallet package, where it
// is not exported). HasSecret is not used for this: on every backend it is GetSecret()==nil, so
// a transient or permission error would look like "absent" and a custody key could be overwritten.
//
// Backend limit: the AWS SSM backend of cardano-infrastructure returns ErrSecretNotFound for ANY
// GetParameter error, so a transient error reads as "absent" there. That is still safe: its
// SetSecret uses Overwrite: false, so an existing parameter is never replaced, and the force path
// removes a secret only when the read found it.
func secretMissing(err error) bool {
	if errors.Is(err, secrets.ErrSecretNotFound) || errors.Is(err, os.ErrNotExist) {
		return true
	}

	st, ok := status.FromError(err)

	return ok && st.Code() == codes.NotFound
}

// readSecret returns the stored secret. exists is false only when the secret is reported as
// missing; any other read error is returned and the caller must write nothing.
func readSecret(mngr secrets.SecretsManager, name string) (data []byte, exists bool, err error) {
	data, err = mngr.GetSecret(name)
	if err == nil {
		return data, true, nil
	}

	if secretMissing(err) {
		return nil, false, nil
	}

	return nil, false, fmt.Errorf("read secret %s: %w", name, err)
}

// restoreSecret writes the previous secret back after a failed replacement and returns the
// replacement error together with the outcome of the restore.
func restoreSecret(mngr secrets.SecretsManager, name string, old []byte, storeErr error) error {
	_ = mngr.RemoveSecret(name) // the failed store may have left a partial secret

	if err := mngr.SetSecret(name, old); err != nil {
		return fmt.Errorf("%w; restoring the previous secret failed too: %w", storeErr, err)
	}

	return fmt.Errorf("%w; the previous secret was restored", storeErr)
}

// ImportBatcherBitcoinWallet stores existing keys (32 bytes each, distinct) as the batcher
// wallet. Importing the wallet that is already stored is a no-op; a different one is replaced
// only when force is set, and the old one is restored when the replacement fails. A read error
// other than "not found" aborts without writing.
func ImportBatcherBitcoinWallet(
	mngr secrets.SecretsManager, chain string, multiSigKey, feeKey []byte, force bool,
) error {
	w, err := btcwallet.NewWallet(multiSigKey, feeKey)
	if err != nil {
		return err
	}

	name, err := btcwallet.SecretName(chain)
	if err != nil {
		return err
	}

	old, exists, err := readSecret(mngr, name)
	if err != nil {
		return err
	}

	defer clear(old)

	if exists {
		existing, loadErr := btcwallet.LoadWallet(mngr, chain)
		if loadErr == nil && existing.MultiSig.PublicKey() == w.MultiSig.PublicKey() &&
			existing.Fee.PublicKey() == w.Fee.PublicKey() {
			return nil
		}

		if !force {
			if loadErr != nil {
				return fmt.Errorf("secret %s already exists and cannot be decoded (%w); use force to replace it",
					name, loadErr)
			}

			return fmt.Errorf("secret %s already holds a different wallet (multisig key %s); use force to replace it",
				name, existing.MultiSig.PublicKey())
		}

		if err := mngr.RemoveSecret(name); err != nil {
			return fmt.Errorf("remove existing wallet: %w", err)
		}
	}

	if err := btcwallet.StoreWallet(mngr, chain, w); err != nil {
		if exists {
			return restoreSecret(mngr, name, old, err)
		}

		return err
	}

	return nil
}

// GenerateAndStoreRelayerBitcoinKey loads the stored relayer key or creates one. With
// forceRegenerate the new key is generated first, and the old secret is restored if storing it
// fails. A read error other than "not found" aborts without writing.
func GenerateAndStoreRelayerBitcoinKey(
	mngr secrets.SecretsManager, chain string, forceRegenerate bool,
) (*btcwallet.Key, error) {
	name, err := GetKeyNameForRelayerBitcoin(chain)
	if err != nil {
		return nil, err
	}

	old, exists, err := readSecret(mngr, name)
	if err != nil {
		return nil, err
	}

	defer clear(old)

	if exists && !forceRegenerate {
		return LoadRelayerBitcoinKey(mngr, chain)
	}

	raw := make([]byte, btcwallet.PrivateKeySize)
	defer clear(raw)

	// NewKey rejects the (practically impossible) invalid scalars, so retry a few times
	for range 8 {
		if _, err := rand.Read(raw); err != nil {
			return nil, fmt.Errorf("failed to generate relayer key: %w", err)
		}

		key, err := btcwallet.NewKey(raw)
		if err != nil {
			continue
		}

		if err := replaceRelayerKey(mngr, chain, name, raw, key, old, exists); err != nil {
			return nil, err
		}

		return key, nil
	}

	return nil, errors.New("failed to generate a valid relayer key")
}

// ImportRelayerBitcoinKey stores an existing 32 byte key as the relayer key, with the same
// no-op / force / restore semantics as ImportBatcherBitcoinWallet.
func ImportRelayerBitcoinKey(mngr secrets.SecretsManager, chain string, privateKey []byte, force bool) error {
	name, err := GetKeyNameForRelayerBitcoin(chain)
	if err != nil {
		return err
	}

	key, err := btcwallet.NewKey(privateKey)
	if err != nil {
		return fmt.Errorf("invalid relayer key: %w", err)
	}

	old, exists, err := readSecret(mngr, name)
	if err != nil {
		return err
	}

	defer clear(old)

	if exists {
		existing, loadErr := LoadRelayerBitcoinKey(mngr, chain)
		if loadErr == nil && existing.PublicKey() == key.PublicKey() {
			return nil
		}

		if !force {
			return fmt.Errorf("secret %s already exists with a different or unreadable key; use force to replace it", name)
		}
	}

	return replaceRelayerKey(mngr, chain, name, privateKey, key, old, exists)
}

// replaceRelayerKey removes the old secret (when there is one), stores and verifies the new one,
// and restores the old one if that fails.
func replaceRelayerKey(
	mngr secrets.SecretsManager, chain, name string, raw []byte, key *btcwallet.Key, old []byte, exists bool,
) error {
	if exists {
		if err := mngr.RemoveSecret(name); err != nil {
			return fmt.Errorf("remove existing relayer key: %w", err)
		}
	}

	if err := storeRelayerKey(mngr, chain, name, raw, key); err != nil {
		if exists {
			return restoreSecret(mngr, name, old, err)
		}

		return err
	}

	return nil
}

// LoadRelayerBitcoinKey reads the relayer key.
func LoadRelayerBitcoinKey(mngr secrets.SecretsManager, chain string) (*btcwallet.Key, error) {
	name, err := GetKeyNameForRelayerBitcoin(chain)
	if err != nil {
		return nil, err
	}

	data, err := mngr.GetSecret(name)
	if err != nil {
		return nil, fmt.Errorf("failed to load relayer key: %w", err)
	}

	defer clear(data)

	key, err := btcwallet.NewKeyFromHex(strings.TrimSpace(string(data)))
	if err != nil {
		return nil, errors.New("failed to decode relayer key") // the cause could echo key material
	}

	return key, nil
}

func storeRelayerKey(mngr secrets.SecretsManager, chain, name string, raw []byte, key *btcwallet.Key) error {
	encoded := []byte(hex.EncodeToString(raw))
	defer clear(encoded)

	if err := mngr.SetSecret(name, encoded); err != nil {
		return fmt.Errorf("failed to store relayer key: %w", err)
	}

	stored, err := LoadRelayerBitcoinKey(mngr, chain)
	if err != nil {
		return fmt.Errorf("verify stored relayer key: %w", err)
	}

	if stored.PublicKey() != key.PublicKey() {
		return errors.New("verify stored relayer key: stored key differs")
	}

	return nil
}
