package bitcointx

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/Ethernal-Tech/cardano-infrastructure/secrets"
	secretsHelper "github.com/Ethernal-Tech/cardano-infrastructure/secrets/helper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newSecrets(t *testing.T) secrets.SecretsManager {
	t.Helper()

	mngr, err := secretsHelper.CreateSecretsManager(&secrets.SecretsManagerConfig{
		Path: filepath.Join(t.TempDir(), "w"),
		Type: secrets.Local,
	})
	require.NoError(t, err)

	return mngr
}

func key(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func TestKeyNames(t *testing.T) {
	t.Parallel()

	b, err := GetKeyNameForBatcherBitcoin("bitcoin")
	require.NoError(t, err)
	assert.Equal(t, "other_bitcoin_bitcoin_key", b)

	r, err := GetKeyNameForRelayerBitcoin("bitcoin")
	require.NoError(t, err)
	assert.Equal(t, "other_bitcoin_relayer_bitcoin_key", r)

	_, err = GetKeyNameForRelayerBitcoin("../evil")
	require.Error(t, err)
}

func TestBatcherWallet(t *testing.T) {
	t.Parallel()

	mngr := newSecrets(t)

	w, err := GenerateAndStoreBatcherBitcoinWallet(mngr, "bitcoin", false)
	require.NoError(t, err)
	assert.NotEqual(t, w.MultiSig.PublicKey(), w.Fee.PublicKey(), "two distinct keys")

	loaded, err := LoadBatcherBitcoinWallet(mngr, "bitcoin")
	require.NoError(t, err)
	assert.Equal(t, w.MultiSig.PublicKey(), loaded.MultiSig.PublicKey())
	assert.Equal(t, w.Fee.PublicKey(), loaded.Fee.PublicKey())

	// idempotent
	again, err := GenerateAndStoreBatcherBitcoinWallet(mngr, "bitcoin", false)
	require.NoError(t, err)
	assert.Equal(t, w.MultiSig.PublicKey(), again.MultiSig.PublicKey())

	regenerated, err := GenerateAndStoreBatcherBitcoinWallet(mngr, "bitcoin", true)
	require.NoError(t, err)
	assert.NotEqual(t, w.MultiSig.PublicKey(), regenerated.MultiSig.PublicKey())

	_, err = LoadBatcherBitcoinWallet(mngr, "other")
	require.Error(t, err)
}

func TestImportBatcherWallet(t *testing.T) {
	t.Parallel()

	mngr := newSecrets(t)

	require.Error(t, ImportBatcherBitcoinWallet(mngr, "bitcoin", key(1), key(1), false), "same key twice")
	require.Error(t, ImportBatcherBitcoinWallet(mngr, "bitcoin", key(1)[:31], key(2), false))
	require.NoError(t, ImportBatcherBitcoinWallet(mngr, "bitcoin", key(1), key(2), false))
	require.NoError(t, ImportBatcherBitcoinWallet(mngr, "bitcoin", key(1), key(2), false), "same wallet is a no-op")
	require.Error(t, ImportBatcherBitcoinWallet(mngr, "bitcoin", key(3), key(4), false), "different without force")
	require.NoError(t, ImportBatcherBitcoinWallet(mngr, "bitcoin", key(3), key(4), true))

	want, err := btcwallet.NewWallet(key(3), key(4))
	require.NoError(t, err)

	got, err := LoadBatcherBitcoinWallet(mngr, "bitcoin")
	require.NoError(t, err)
	assert.Equal(t, want.MultiSig.PublicKey(), got.MultiSig.PublicKey())
	assert.Equal(t, want.Fee.PublicKey(), got.Fee.PublicKey())
}

func TestRelayerKey(t *testing.T) {
	t.Parallel()

	mngr := newSecrets(t)

	k, err := GenerateAndStoreRelayerBitcoinKey(mngr, "bitcoin", false)
	require.NoError(t, err)

	loaded, err := LoadRelayerBitcoinKey(mngr, "bitcoin")
	require.NoError(t, err)
	assert.Equal(t, k.PublicKey(), loaded.PublicKey())

	same, err := GenerateAndStoreRelayerBitcoinKey(mngr, "bitcoin", false)
	require.NoError(t, err)
	assert.Equal(t, k.PublicKey(), same.PublicKey())

	forced, err := GenerateAndStoreRelayerBitcoinKey(mngr, "bitcoin", true)
	require.NoError(t, err)
	assert.NotEqual(t, k.PublicKey(), forced.PublicKey())

	// relayer and batcher keys live under different names
	_, err = LoadBatcherBitcoinWallet(mngr, "bitcoin")
	require.Error(t, err)

	require.NoError(t, ImportRelayerBitcoinKey(mngr, "other", key(7), false))
	require.NoError(t, ImportRelayerBitcoinKey(mngr, "other", key(7), false))
	require.Error(t, ImportRelayerBitcoinKey(mngr, "other", key(8), false))
	require.NoError(t, ImportRelayerBitcoinKey(mngr, "other", key(8), true))
	require.Error(t, ImportRelayerBitcoinKey(mngr, "other", key(8)[:5], true))

	want, err := btcwallet.NewKey(key(8))
	require.NoError(t, err)

	got, err := LoadRelayerBitcoinKey(mngr, "other")
	require.NoError(t, err)
	assert.Equal(t, want.PublicKey(), got.PublicKey())
}

func TestRelayerKeyErrorsDoNotLeak(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "w")
	mngr, err := secretsHelper.CreateSecretsManager(&secrets.SecretsManagerConfig{Path: dir, Type: secrets.Local})
	require.NoError(t, err)

	require.NoError(t, mngr.SetSecret("other_bitcoin_relayer_bitcoin_key", []byte("zz-secret-not-hex")))

	_, err = LoadRelayerBitcoinKey(mngr, "bitcoin")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "zz-secret")

	_ = os.RemoveAll(dir)
}
