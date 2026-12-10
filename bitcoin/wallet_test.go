package bitcointx

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/Ethernal-Tech/cardano-infrastructure/secrets"
	secretsHelper "github.com/Ethernal-Tech/cardano-infrastructure/secrets/helper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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

// faultyManager wraps a manager to inject read errors and a failing first write.
type faultyManager struct {
	secrets.SecretsManager
	getErr       error
	failFirstSet bool
	writes       int
}

func (f *faultyManager) GetSecret(name string) ([]byte, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}

	return f.SecretsManager.GetSecret(name)
}

func (f *faultyManager) SetSecret(name string, v []byte) error {
	f.writes++

	if f.failFirstSet {
		f.failFirstSet = false

		return errors.New("injected write failure")
	}

	return f.SecretsManager.SetSecret(name, v)
}

func (f *faultyManager) RemoveSecret(name string) error {
	f.writes++

	return f.SecretsManager.RemoveSecret(name)
}

// AD-1268: a read error that is not "not found" must never lead to an overwrite.
func TestReadErrorWritesNothing(t *testing.T) {
	t.Parallel()

	inner := newSecrets(t)
	require.NoError(t, ImportBatcherBitcoinWallet(inner, "bitcoin", key(1), key(2), false))
	require.NoError(t, ImportRelayerBitcoinKey(inner, "bitcoin", key(5), false))

	f := &faultyManager{SecretsManager: inner, getErr: errors.New("permission denied")}

	require.ErrorContains(t, ImportBatcherBitcoinWallet(f, "bitcoin", key(3), key(4), true), "permission denied")
	require.ErrorContains(t, ImportRelayerBitcoinKey(f, "bitcoin", key(6), true), "permission denied")

	_, err := GenerateAndStoreRelayerBitcoinKey(f, "bitcoin", true)
	require.ErrorContains(t, err, "permission denied")

	// not even a fresh name is written when the read fails
	require.ErrorContains(t, ImportBatcherBitcoinWallet(f, "fresh", key(3), key(4), false), "permission denied")
	assert.Zero(t, f.writes)

	f.getErr = nil
	w, err := LoadBatcherBitcoinWallet(inner, "bitcoin")
	require.NoError(t, err)

	want, err := btcwallet.NewWallet(key(1), key(2))
	require.NoError(t, err)
	assert.Equal(t, want.MultiSig.PublicKey(), w.MultiSig.PublicKey())

	// only not-found errors count as "absent"
	assert.True(t, secretMissing(os.ErrNotExist))
	assert.True(t, secretMissing(fmt.Errorf("wrapped: %w", secrets.ErrSecretNotFound)))
	assert.True(t, secretMissing(status.Error(codes.NotFound, "x")))
	assert.False(t, secretMissing(errors.New("permission denied")))
	assert.False(t, secretMissing(status.Error(codes.PermissionDenied, "x")))
}

// AD-1268: a failed forced replacement restores the previous secret.
func TestForcedReplacementRestoresOldSecret(t *testing.T) {
	t.Parallel()

	inner := newSecrets(t)
	require.NoError(t, ImportBatcherBitcoinWallet(inner, "bitcoin", key(1), key(2), false))
	require.NoError(t, ImportRelayerBitcoinKey(inner, "bitcoin", key(5), false))

	f := &faultyManager{SecretsManager: inner, failFirstSet: true}

	err := ImportBatcherBitcoinWallet(f, "bitcoin", key(3), key(4), true)
	require.ErrorContains(t, err, "previous secret was restored")

	w, err := LoadBatcherBitcoinWallet(inner, "bitcoin")
	require.NoError(t, err)

	want, err := btcwallet.NewWallet(key(1), key(2))
	require.NoError(t, err)
	assert.Equal(t, want.MultiSig.PublicKey(), w.MultiSig.PublicKey())
	assert.Equal(t, want.Fee.PublicKey(), w.Fee.PublicKey())

	f.failFirstSet = true

	_, err = GenerateAndStoreRelayerBitcoinKey(f, "bitcoin", true)
	require.ErrorContains(t, err, "previous secret was restored")

	f.failFirstSet = true
	require.ErrorContains(t, ImportRelayerBitcoinKey(f, "bitcoin", key(6), true), "previous secret was restored")

	k, err := LoadRelayerBitcoinKey(inner, "bitcoin")
	require.NoError(t, err)

	wantKey, err := btcwallet.NewKey(key(5))
	require.NoError(t, err)
	assert.Equal(t, wantKey.PublicKey(), k.PublicKey())
}
