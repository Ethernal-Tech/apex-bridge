package cliwalletcreate

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/stretchr/testify/require"
)

func newBitcoinParams(dataDir, walletType string, mod func(*walletCreateParams)) *walletCreateParams {
	p := &walletCreateParams{validatorDataDir: dataDir, chainID: "bitcoin", walletType: walletType}
	if mod != nil {
		mod(p)
	}

	return p
}

func TestBatcherBitcoin_CreatesTwoDistinctKeys(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	p := newBitcoinParams(dir, batcherBitcoinKeyType, nil)
	require.NoError(t, p.validateFlags())

	res, err := p.Execute(nopOutputter{})
	require.NoError(t, err)

	stored, err := bitcointx.LoadBatcherBitcoinWallet(openSecrets(t, dir), "bitcoin")
	require.NoError(t, err)
	require.NotEqual(t, stored.MultiSig.PublicKey(), stored.Fee.PublicKey())

	out := res.GetOutput()
	require.Contains(t, out, "[SECRETS bitcoin]")
	require.Contains(t, out, "[Multisig]")
	require.Contains(t, out, "[MultisigFee]")
	require.Contains(t, out, stored.MultiSig.PublicKey().String())
	require.Contains(t, out, stored.Fee.PublicKey().String())

	// a second run loads the same keys
	res2, err := newBitcoinParams(dir, batcherBitcoinKeyType, nil).Execute(nopOutputter{})
	require.NoError(t, err)
	require.Equal(t, out, res2.GetOutput())
}

func TestRelayerBitcoin_AddressLineFormat(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	p := newBitcoinParams(dir, relayerBitcoinKeyType, func(p *walletCreateParams) { p.bitcoinNetwork = "regtest" })
	require.NoError(t, p.validateFlags())

	res, err := p.Execute(nopOutputter{})
	require.NoError(t, err)

	out := res.GetOutput()
	require.Contains(t, out, "[RELAYER SECRETS bitcoin]")
	// the e2e framework parses "Address = <value>" style lines (FormatKV)
	require.Regexp(t, regexp.MustCompile(`(?m)^Address\s+=\s+bcrt1p[a-z0-9]+$`), out)

	key, err := bitcointx.LoadRelayerBitcoinKey(openSecrets(t, dir), "bitcoin")
	require.NoError(t, err)
	require.Contains(t, out, key.PublicKey().String())

	// the wallet of the batcher is a different secret
	_, err = bitcointx.LoadBatcherBitcoinWallet(openSecrets(t, dir), "bitcoin")
	require.Error(t, err)
}

func TestBitcoinWalletFlagValidation(t *testing.T) {
	t.Parallel()

	idsPath := filepath.Join(t.TempDir(), "ids.json")
	require.NoError(t, os.WriteFile(idsPath, []byte(`{"chainIDs":[
		{"chainID":"bitcoin","chainIDNum":13,"chainType":"bitcoin","bitcoinNetwork":"signet"},
		{"chainID":"prime","chainIDNum":1,"chainType":"cardano"}]}`), 0o600))

	dir := t.TempDir()

	t.Run("relayer needs a network", func(t *testing.T) {
		t.Parallel()
		require.ErrorContains(t, newBitcoinParams(dir, relayerBitcoinKeyType, nil).validateFlags(), bitcoinNetworkFlag)
	})

	t.Run("unknown network", func(t *testing.T) {
		t.Parallel()
		require.Error(t, newBitcoinParams(dir, relayerBitcoinKeyType,
			func(p *walletCreateParams) { p.bitcoinNetwork = "bogus" }).validateFlags())
	})

	t.Run("network and chain ids config exclude each other", func(t *testing.T) {
		t.Parallel()
		require.ErrorContains(t, newBitcoinParams(dir, relayerBitcoinKeyType, func(p *walletCreateParams) {
			p.bitcoinNetwork, p.chainIDsConfig = "regtest", idsPath
		}).validateFlags(), "only one")
	})

	t.Run("network from chain ids config", func(t *testing.T) {
		t.Parallel()

		p := newBitcoinParams(t.TempDir(), relayerBitcoinKeyType, func(p *walletCreateParams) { p.chainIDsConfig = idsPath })
		require.NoError(t, p.validateFlags())

		res, err := p.Execute(nopOutputter{})
		require.NoError(t, err)
		require.Contains(t, res.GetOutput(), "tb1p") // signet uses the testnet prefix
	})

	t.Run("chain of another type in chain ids config", func(t *testing.T) {
		t.Parallel()
		require.ErrorContains(t, newBitcoinParams(dir, relayerBitcoinKeyType, func(p *walletCreateParams) {
			p.chainID, p.chainIDsConfig = "prime", idsPath
		}).validateFlags(), "not a bitcoin chain")
	})

	t.Run("private keys are never printed", func(t *testing.T) {
		t.Parallel()
		require.ErrorContains(t, newBitcoinParams(dir, batcherBitcoinKeyType,
			func(p *walletCreateParams) { p.showPrivateKey = true }).validateFlags(), showPrivateKeyFlag)
	})

	t.Run("network flag on other wallet types", func(t *testing.T) {
		t.Parallel()
		require.Error(t, newBitcoinParams(dir, "evm", func(p *walletCreateParams) { p.bitcoinNetwork = "regtest" }).validateFlags())
		require.Error(t, newBitcoinParams(dir, batcherBitcoinKeyType,
			func(p *walletCreateParams) { p.bitcoinNetwork = "regtest" }).validateFlags())
	})

	t.Run("no import of keys", func(t *testing.T) {
		t.Parallel()
		require.Error(t, newBitcoinParams(dir, batcherBitcoinKeyType, func(p *walletCreateParams) { p.key = "abc" }).validateFlags())
	})

	t.Run("invalid chain name is refused by the key name rule", func(t *testing.T) {
		t.Parallel()

		p := newBitcoinParams(t.TempDir(), batcherBitcoinKeyType, func(p *walletCreateParams) { p.chainID = "../x" })
		_, err := p.Execute(nopOutputter{})
		require.Error(t, err)
	})
}

func rotatedBackups(t *testing.T, dir string) []string {
	t.Helper()

	var found []string

	require.NoError(t, filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.Contains(d.Name(), "_rotated_") {
			found = append(found, path)
		}

		return err
	}))

	return found
}

// AD-1270: --force on a bitcoin wallet needs the old key confirmed, otherwise the keys stay
// unchanged; with the confirmation the old secret is backed up and new keys are created.
func TestBitcoinForceRotation(t *testing.T) {
	t.Parallel()

	for _, walletType := range []string{batcherBitcoinKeyType, relayerBitcoinKeyType} {
		t.Run(walletType, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			mod := func(confirm string) func(*walletCreateParams) {
				return func(p *walletCreateParams) {
					p.forceRegenerate, p.confirmRotate = true, confirm
					if walletType == relayerBitcoinKeyType {
						p.bitcoinNetwork = "regtest"
					}
				}
			}
			run := func(confirm string) (common.ICommandResult, error) {
				p := newBitcoinParams(dir, walletType, mod(confirm))
				require.NoError(t, p.validateFlags())

				return p.Execute(nopOutputter{})
			}

			first, err := run("") // nothing stored yet
			require.NoError(t, err)

			read := func() string {
				if walletType == batcherBitcoinKeyType {
					w, err := bitcointx.LoadBatcherBitcoinWallet(openSecrets(t, dir), "bitcoin")
					require.NoError(t, err)

					return w.MultiSig.PublicKey().String() + w.Fee.PublicKey().String()
				}

				k, err := bitcointx.LoadRelayerBitcoinKey(openSecrets(t, dir), "bitcoin")
				require.NoError(t, err)

				return k.PublicKey().String()
			}

			before := read()

			require.Empty(t, rotatedBackups(t, dir), "a first creation needs no backup")

			// without and with a wrong confirmation the keys stay
			for _, confirm := range []string{"", strings.Repeat("ab", 32)} {
				_, err := run(confirm)
				require.ErrorContains(t, err, confirmRotateFlag)
				require.Equal(t, before, read())
				require.Empty(t, rotatedBackups(t, dir))
			}

			// the confirmed key is the one printed by the first run
			oldKey := regexp.MustCompile(`Verifying Key\s+=\s+([0-9a-f]{64})`).FindStringSubmatch(first.GetOutput())[1]

			res, err := run(oldKey)
			require.NoError(t, err)
			require.NotEqual(t, before, read())
			require.Len(t, rotatedBackups(t, dir), 1)
			require.Contains(t, res.GetOutput(), "[REPLACED KEYS")
			require.Contains(t, res.GetOutput(), oldKey)

			// AD-1270: the backup decodes with the normal loaders and holds the OLD keys, so it can be
			// restored by copying it back to the secret name
			backup, err := os.ReadFile(rotatedBackups(t, dir)[0])
			require.NoError(t, err)

			restoreDir := t.TempDir()
			restored := openSecrets(t, restoreDir)

			if walletType == batcherBitcoinKeyType {
				name, err := bitcointx.GetKeyNameForBatcherBitcoin("bitcoin")
				require.NoError(t, err)
				require.NoError(t, restored.SetSecret(name, backup))

				w, err := bitcointx.LoadBatcherBitcoinWallet(restored, "bitcoin")
				require.NoError(t, err)
				require.Equal(t, before, w.MultiSig.PublicKey().String()+w.Fee.PublicKey().String())
			} else {
				name, err := bitcointx.GetKeyNameForRelayerBitcoin("bitcoin")
				require.NoError(t, err)
				require.NoError(t, restored.SetSecret(name, backup))

				k, err := bitcointx.LoadRelayerBitcoinKey(restored, "bitcoin")
				require.NoError(t, err)
				require.Equal(t, before, k.PublicKey().String())
			}
		})
	}
}

func TestConfirmRotateNeedsForceAndBitcoin(t *testing.T) {
	t.Parallel()

	require.Error(t, newBitcoinParams(t.TempDir(), batcherBitcoinKeyType,
		func(p *walletCreateParams) { p.confirmRotate = "aa" }).validateFlags())
	require.Error(t, newBitcoinParams(t.TempDir(), "evm",
		func(p *walletCreateParams) { p.confirmRotate, p.forceRegenerate = "aa", true }).validateFlags())
}

// AD-1270: the chain id is lower-cased once, so wallet-create and register-chain (which lowers
// it too) address the same secrets.
func TestChainIDIsLowercased(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	p := newBitcoinParams(dir, batcherBitcoinKeyType, func(p *walletCreateParams) { p.chainID = "Bitcoin" })
	require.NoError(t, p.validateFlags())
	require.Equal(t, "bitcoin", p.chainID)

	_, err := p.Execute(nopOutputter{})
	require.NoError(t, err)

	_, err = bitcointx.LoadBatcherBitcoinWallet(openSecrets(t, dir), "bitcoin")
	require.NoError(t, err)
}
