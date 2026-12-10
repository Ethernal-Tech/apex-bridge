package cliwalletcreate

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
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

	// a second run loads the same keys, --force replaces them
	res2, err := newBitcoinParams(dir, batcherBitcoinKeyType, nil).Execute(nopOutputter{})
	require.NoError(t, err)
	require.Equal(t, out, res2.GetOutput())

	res3, err := newBitcoinParams(dir, batcherBitcoinKeyType, func(p *walletCreateParams) { p.forceRegenerate = true }).
		Execute(nopOutputter{})
	require.NoError(t, err)
	require.NotEqual(t, out, res3.GetOutput())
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
