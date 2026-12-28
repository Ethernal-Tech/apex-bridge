package cligenerateconfigs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	vcCore "github.com/Ethernal-Tech/apex-bridge/validatorcomponents/core"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func bitcoinTestAddress(t *testing.T, network btccommon.Network) string {
	t.Helper()

	key, err := btcwallet.GenerateKey()
	require.NoError(t, err)

	addr, err := bitcointx.RelayerAddress(key, network)
	require.NoError(t, err)

	return addr
}

// newBitcoinParams parses the flags of a regtest bitcoin-chain command; args override/extend them.
func newBitcoinParams(t *testing.T, dir string, args ...string) *bitcoinChainGenerateConfigsParams {
	t.Helper()

	require.NoError(t, os.WriteFile(filepath.Join(dir, "vc.json"), []byte(`{}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "relayer.json"), []byte(`{}`), 0o600))

	p := &bitcoinChainGenerateConfigsParams{}
	cmd := &cobra.Command{}

	p.setFlags(cmd)
	require.NoError(t, cmd.ParseFlags(append([]string{
		"--" + chainIDStringFlag, "bitcoin",
		"--" + btcNodeURLFlag, "http://127.0.0.1:18443",
		"--" + btcNodeAuthFlag, "rpcuser:rpcpass",
		"--" + btcNetworkFlag, "regtest",
		"--" + btcMaxFeeRateFlag, "100000",
		"--" + btcMaxBoostFeeSatsFlag, "50000",
		"--" + treasuryAddressFlag, bitcoinTestAddress(t, btccommon.NetworkRegtest),
		"--" + outputDirFlag, dir,
		"--" + outputValidatorComponentsFileNameFlag, "vc.json",
		"--" + outputRelayerFileNameFlag, "relayer.json",
	}, args...)))

	return p
}

func TestBitcoinChainParams_DefaultsAndOutput(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	p := newBitcoinParams(t, dir, "--"+chainIDsConfigFlag, filepath.Join(dir, "chain_ids.json"))
	require.NoError(t, p.validateFlags())

	_, err := p.Execute(nil)
	require.NoError(t, err)

	vc := readJSONFile(t, filepath.Join(dir, "vc.json"))
	chain := vc["bitcoinChains"].(map[string]any)["bitcoin"].(map[string]any)

	require.Equal(t, "regtest", chain["network"])
	require.EqualValues(t, 6, chain["confirmationBlockCount"])
	require.EqualValues(t, 1, chain["maxFeeUtxoCount"])
	require.EqualValues(t, 10_000_000_000_000, chain["minFeeForBridging"])     // 1000 sat in wei
	require.EqualValues(t, 100_000_000, chain["maxAmountAllowedToBridgeSats"]) // 1 BTC
	require.EqualValues(t, 1, chain["minColCoinsAllowedToBridge"])

	feeRate := chain["feeRate"].(map[string]any)
	require.EqualValues(t, 120, feeRate["batchMultiplierPct"])
	require.EqualValues(t, 175, feeRate["cancelMultiplierPct"])
	require.EqualValues(t, 1, feeRate["window"])
	require.EqualValues(t, 100000, feeRate["maxFeeRateSatPerKvB"])

	stuck := chain["stuckTx"].(map[string]any)
	require.EqualValues(t, 3, stuck["boostAfterBlocks"])
	require.EqualValues(t, 6, stuck["cancelAfterBlocks"])
	require.EqualValues(t, 100000, stuck["maxBoostFeeRateSatPerKvB"], "defaults to the max fee rate")
	require.EqualValues(t, 50000, stuck["maxBoostFeeSats"])

	rConfig := readJSONFile(t, filepath.Join(dir, "relayer.json"))
	rChain := rConfig["chains"].(map[string]any)["bitcoin"].(map[string]any)
	require.Equal(t, common.ChainTypeBitcoinStr, rChain["type"])

	_, err = bitcointx.NewBitcoinChainConfig(mustMarshal(t, rChain["config"]))
	require.NoError(t, err, "relayer chain specific config is a valid bitcoin config")

	ids, err := common.LoadChainIDsConfig(filepath.Join(dir, "chain_ids.json"), "")
	require.NoError(t, err)
	require.Equal(t, btccommon.NetworkRegtest, ids.ToChainIDConverter().BitcoinNetworks["bitcoin"])
	require.Equal(t, common.ChainIDIntBitcoin, ids.ChainIDConfig[0].ChainIDNum)

	// running it again is idempotent for the chain ids entry
	_, err = p.Execute(nil)
	require.NoError(t, err)

	ids, err = common.LoadChainIDsConfig(filepath.Join(dir, "chain_ids.json"), "")
	require.NoError(t, err)
	require.Len(t, ids.ChainIDConfig, 1)
}

func TestBitcoinChainParams_Validation(t *testing.T) {
	t.Parallel()

	regtestAddr := bitcoinTestAddress(t, btccommon.NetworkRegtest)

	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"missing max fee rate", []string{"--" + btcMaxFeeRateFlag, "0"}, "maxFeeRateSatPerKvB is required"},
		{"max fee rate above ceiling", []string{"--" + btcMaxFeeRateFlag, "20000000"}, "above"},
		{"cancel x max fee over ceiling", []string{"--" + btcMaxFeeRateFlag, "9000000"}, "cancelMultiplierPct"},
		{"unknown network", []string{"--" + btcNetworkFlag, "bogus"}, btcNetworkFlag},
		{"mainnet needs 6 confirmations", []string{"--" + btcNetworkFlag, "mainnet", "--" + btcConfirmationsFlag, "3"}, "mainnet"},
		{"node url", []string{"--" + btcNodeURLFlag, "ftp://x"}, "nodeRpc.url"},
		{"auth without password", []string{"--" + btcNodeAuthFlag, "user"}, btcNodeAuthFlag},
		{"auth empty cookie", []string{"--" + btcNodeAuthFlag, "cookie:"}, btcNodeAuthFlag},
		{"treasury of other network", []string{"--" + treasuryAddressFlag, "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"}, treasuryAddressFlag},
		{"treasury empty", []string{"--" + treasuryAddressFlag, ""}, treasuryAddressFlag},
		{"cancel below batch multiplier", []string{"--" + btcBatchMultiplierFlag, "200", "--" + btcCancelMultiplierFlag, "150"}, "cancelMultiplierPct"},
		{"boost not before cancel", []string{"--" + btcBoostAfterBlocksFlag, "6"}, "boostAfterBlocks"},
		{"max boost fee required", []string{"--" + btcMaxBoostFeeSatsFlag, "0"}, "maxBoostFeeSats"},
		{"anchor hash without height", []string{"--" + btcAnchorHashFlag, "00"}, "anchorConfig"},
		{"min fee zero", []string{"--" + btcMinFeeForBridgingFlag, "0"}, btcMinFeeForBridgingFlag},
		{"chain id num needed", []string{"--" + chainIDStringFlag, "btc2", "--" + chainIDsConfigFlag, "x.json"}, chainIDNumFlag},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			p := newBitcoinParams(t, t.TempDir(), tt.args...)
			require.ErrorContains(t, p.validateFlags(), tt.wantErr)
		})
	}

	t.Run("valid variants", func(t *testing.T) {
		t.Parallel()

		for _, args := range [][]string{
			{"--" + btcNodeAuthFlag, "cookie:/data/bitcoin/regtest/.cookie"},
			{"--" + btcNodeAuthFlag, ""},
			{"--" + treasuryAddressFlag, regtestAddr},
		} {
			require.NoError(t, newBitcoinParams(t, t.TempDir(), args...).validateFlags())
		}
	})
}

func TestBitcoinChainParams_NodeAuth(t *testing.T) {
	t.Parallel()

	p := newBitcoinParams(t, t.TempDir())
	require.NoError(t, p.validateFlags())
	require.Equal(t, "rpcuser", p.chainConfig.NodeRPC.User)
	require.Equal(t, "rpcpass", p.chainConfig.NodeRPC.Password)

	p = newBitcoinParams(t, t.TempDir(), "--"+btcNodeAuthFlag, "cookie:/tmp/x/.cookie")
	require.NoError(t, p.validateFlags())
	require.Equal(t, "/tmp/x/.cookie", p.chainConfig.NodeRPC.CookieFile)
	require.Empty(t, p.chainConfig.NodeRPC.User)

	// an error never echoes the credentials
	p = newBitcoinParams(t, t.TempDir(), "--"+btcNodeAuthFlag, "secretuser")
	require.NotContains(t, p.validateFlags().Error(), "secretuser")
}

// AD-1274: a node on a private network over plain http needs --btc-node-insecure, which the
// generated config carries as nodeRpc.allowInsecureHttp.
func TestBitcoinChainParams_NodeInsecure(t *testing.T) {
	t.Parallel()

	const privateURL = "http://bitcoind:8332"

	p := newBitcoinParams(t, t.TempDir(), "--"+btcNodeURLFlag, privateURL)
	require.ErrorContains(t, p.validateFlags(), "allowInsecureHttp")

	p = newBitcoinParams(t, t.TempDir(), "--"+btcNodeURLFlag, privateURL, "--"+btcNodeInsecureFlag)
	require.NoError(t, p.validateFlags())
	require.True(t, p.chainConfig.NodeRPC.AllowInsecureHTTP)

	// loopback needs no flag, and the default leaves it off
	p = newBitcoinParams(t, t.TempDir())
	require.NoError(t, p.validateFlags())
	require.False(t, p.chainConfig.NodeRPC.AllowInsecureHTTP)
}

func writeChainIDs(t *testing.T, dir, content string) string {
	t.Helper()

	path := filepath.Join(dir, "chain_ids.json")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	return path
}

const existingChainIDs = `{"chainIDs":[
	{"chainID":"prime","chainIDNum":1,"chainType":"cardano"},
	{"chainID":"bitcoin","chainIDNum":13,"chainType":"bitcoin","bitcoinNetwork":"testnet4"}]}`

// AD-1270: the chain ids file is checked in validateFlags, so a conflict stops the command
// before any config file is written.
func TestBitcoinChainParams_ChainIDsConflicts(t *testing.T) {
	t.Parallel()

	t.Run("network change is refused without the flag and writes nothing", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		idsPath := writeChainIDs(t, dir, existingChainIDs)
		p := newBitcoinParams(t, dir, "--"+chainIDsConfigFlag, idsPath)
		require.ErrorContains(t, p.validateFlags(), btcAllowNetworkChangeFlag)

		require.Equal(t, "{}", string(mustReadFile(t, filepath.Join(dir, "vc.json"))))
		require.Equal(t, existingChainIDs, string(mustReadFile(t, idsPath)))
	})

	t.Run("network change with the flag keeps the other entries", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		idsPath := writeChainIDs(t, dir, existingChainIDs)
		p := newBitcoinParams(t, dir, "--"+chainIDsConfigFlag, idsPath, "--"+btcAllowNetworkChangeFlag)
		require.NoError(t, p.validateFlags())

		_, err := p.Execute(nil)
		require.NoError(t, err)

		ids, err := common.LoadChainIDsConfig(idsPath, "")
		require.NoError(t, err)
		require.Len(t, ids.ChainIDConfig, 2)
		require.Equal(t, btccommon.NetworkRegtest, ids.ToChainIDConverter().BitcoinNetworks["bitcoin"])
	})

	t.Run("same network is idempotent", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		idsPath := writeChainIDs(t, dir, strings.ReplaceAll(existingChainIDs, "testnet4", "regtest"))
		p := newBitcoinParams(t, dir, "--"+chainIDsConfigFlag, idsPath)
		require.NoError(t, p.validateFlags())
	})

	t.Run("id number of another chain", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		p := newBitcoinParams(t, dir, "--"+chainIDStringFlag, "btc2", "--"+chainIDNumFlag, "1",
			"--"+chainIDsConfigFlag, writeChainIDs(t, dir, existingChainIDs))
		require.ErrorContains(t, p.validateFlags(), "already used")
	})

	t.Run("id number of a chain is not changed", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		p := newBitcoinParams(t, dir, "--"+chainIDNumFlag, "20", "--"+btcAllowNetworkChangeFlag,
			"--"+chainIDsConfigFlag, writeChainIDs(t, dir, existingChainIDs))
		require.ErrorContains(t, p.validateFlags(), "already has chain id num")
	})

	t.Run("entry of another chain type is not overwritten", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		idsPath := writeChainIDs(t, dir, `{"chainIDs":[{"chainID":"bitcoin","chainIDNum":13,"chainType":"evm"}]}`)
		p := newBitcoinParams(t, dir, "--"+chainIDsConfigFlag, idsPath, "--"+btcAllowNetworkChangeFlag)
		require.ErrorContains(t, p.validateFlags(), "not a bitcoin chain")
	})
}

// AD-1270: configs that can hold the node credentials are owner-only, also when the file existed
// with a wider mode, and are replaced atomically (no temporary file is left behind).
func TestBitcoinChainParams_FileModes(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	idsPath := filepath.Join(dir, "chain_ids.json")
	p := newBitcoinParams(t, dir, "--"+chainIDsConfigFlag, idsPath)

	for _, name := range []string{"vc.json", "relayer.json"} {
		require.NoError(t, os.Chmod(filepath.Join(dir, name), 0o644))
	}

	require.NoError(t, p.validateFlags())

	_, err := p.Execute(nil)
	require.NoError(t, err)

	for _, name := range []string{"vc.json", "relayer.json", "chain_ids.json"} {
		info, err := os.Stat(filepath.Join(dir, name))
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm(), name)
	}

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 3, "no temporary file is left")
}

// AD-1270: the node auth can come from the environment or from a file.
func TestBitcoinChainParams_NodeAuthSources(t *testing.T) {
	t.Setenv("BTC_TEST_NODE_AUTH", "envuser:envpass")
	t.Setenv("BTC_TEST_NODE_AUTH_EMPTY", "")

	dir := t.TempDir()

	p := newBitcoinParams(t, dir, "--"+btcNodeAuthFlag, "env:BTC_TEST_NODE_AUTH")
	require.NoError(t, p.validateFlags())
	require.Equal(t, "envuser", p.chainConfig.NodeRPC.User)
	require.Equal(t, "envpass", p.chainConfig.NodeRPC.Password)

	for _, v := range []string{"env:BTC_TEST_NODE_AUTH_EMPTY", "env:BTC_TEST_NODE_AUTH_UNSET", "env:"} {
		require.ErrorContains(t, newBitcoinParams(t, dir, "--"+btcNodeAuthFlag, v).validateFlags(), "environment variable")
	}

	authFile := filepath.Join(dir, "auth")
	require.NoError(t, os.WriteFile(authFile, []byte("fileuser:filepass\n"), 0o600))

	p = newBitcoinParams(t, dir, "--"+btcNodeAuthFlag, "", "--"+btcNodeAuthFileFlag, authFile)
	require.NoError(t, p.validateFlags())
	require.Equal(t, "fileuser", p.chainConfig.NodeRPC.User)
	require.Equal(t, "filepass", p.chainConfig.NodeRPC.Password)

	require.NoError(t, os.WriteFile(authFile, []byte("cookie:/data/.cookie\n"), 0o600))

	p = newBitcoinParams(t, dir, "--"+btcNodeAuthFlag, "", "--"+btcNodeAuthFileFlag, authFile)
	require.NoError(t, p.validateFlags())
	require.Equal(t, "/data/.cookie", p.chainConfig.NodeRPC.CookieFile)

	// both sources at once, a missing file and a malformed file are refused without echoing the secret
	require.ErrorContains(t, newBitcoinParams(t, dir, "--"+btcNodeAuthFileFlag, authFile).validateFlags(), "only one")
	require.Error(t, newBitcoinParams(t, dir, "--"+btcNodeAuthFlag, "", "--"+btcNodeAuthFileFlag,
		filepath.Join(dir, "missing")).validateFlags())
	require.NoError(t, os.WriteFile(authFile, []byte("topsecret"), 0o600))

	err := newBitcoinParams(t, dir, "--"+btcNodeAuthFlag, "", "--"+btcNodeAuthFileFlag, authFile).validateFlags()
	require.Error(t, err)
	require.NotContains(t, err.Error(), "topsecret")
}

func TestBitcoinChainParams_FeeAddrBridgingAmount(t *testing.T) {
	t.Parallel()

	require.ErrorContains(t, newBitcoinParams(t, t.TempDir(), "--"+btcFeeAddrBridgingAmountFlag, "0").validateFlags(),
		btcFeeAddrBridgingAmountFlag)
	require.ErrorContains(t, newBitcoinParams(t, t.TempDir(), "--"+btcFeeAddrBridgingAmountFlag, "329").validateFlags(),
		btcFeeAddrBridgingAmountFlag)
	require.NoError(t, newBitcoinParams(t, t.TempDir(), "--"+btcFeeAddrBridgingAmountFlag, "330").validateFlags())
}

// AD-1287: the oracle refused to start because generate-configs never wrote the per-transfer cap.
func TestBitcoinChainParams_MaxAmountSats(t *testing.T) {
	t.Parallel()

	require.ErrorContains(t, newBitcoinParams(t, t.TempDir(), "--"+btcMaxAmountSatsFlag, "0").validateFlags(),
		btcMaxAmountSatsFlag)

	dir := t.TempDir()
	p := newBitcoinParams(t, dir, "--"+btcMaxAmountSatsFlag, "2500000")
	require.NoError(t, p.validateFlags())

	_, err := p.Execute(nil)
	require.NoError(t, err)

	vc := readJSONFile(t, filepath.Join(dir, "vc.json"))
	chain := vc["bitcoinChains"].(map[string]any)["bitcoin"].(map[string]any)
	require.EqualValues(t, 2_500_000, chain["maxAmountAllowedToBridgeSats"])
}

// AD-1313: cardano-api refuses every transfer from a chain whose minimum is 0, which is what
// generate-configs wrote for Bitcoin.
func TestBitcoinChainParams_MinAmountSats(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"--" + btcMinAmountSatsFlag, "0"},
		{"--" + btcMinAmountSatsFlag, "2001", "--" + btcMaxAmountSatsFlag, "2000"},
	} {
		require.ErrorContains(t, newBitcoinParams(t, t.TempDir(), args...).validateFlags(), btcMinAmountSatsFlag, args)
	}

	dir := t.TempDir()
	p := newBitcoinParams(t, dir, "--"+btcMinAmountSatsFlag, "1000")
	require.NoError(t, p.validateFlags())

	_, err := p.Execute(nil)
	require.NoError(t, err)

	vc := readJSONFile(t, filepath.Join(dir, "vc.json"))
	chain := vc["bitcoinChains"].(map[string]any)["bitcoin"].(map[string]any)
	require.EqualValues(t, 1000, chain["minColCoinsAllowedToBridge"])
}

// AD-1270: the output loads through the validator components loader and passes the network
// cross-check against the chain ids config (the one prepareBitcoinChain does at startup).
func TestBitcoinChainParams_OutputLoadsInValidatorComponents(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	idsPath := filepath.Join(dir, "chain_ids.json")
	p := newBitcoinParams(t, dir, "--"+chainIDsConfigFlag, idsPath)
	require.NoError(t, p.validateFlags())

	_, err := p.Execute(nil)
	require.NoError(t, err)

	cfg, err := common.LoadConfig[vcCore.AppConfig](filepath.Join(dir, "vc.json"), "")
	require.NoError(t, err)

	ids, err := common.LoadChainIDsConfig(idsPath, "")
	require.NoError(t, err)

	cfg.SetupChainIDs(ids)

	btc := cfg.BitcoinChains["bitcoin"]
	require.NotNil(t, btc)

	btc.ApplyDefaults()
	require.NoError(t, btc.Validate())
	require.NoError(t, btc.ValidateOracleSettings(), "the Bitcoin oracle starts with the generated config")

	network, err := btc.ParsedNetwork()
	require.NoError(t, err)
	require.Equal(t, cfg.ChainIDConverter.BitcoinNetworks["bitcoin"], network)
	require.True(t, cfg.ChainIDConverter.IsBitcoinChainID("bitcoin"))
	require.Equal(t, "rpcuser", btc.NodeRPC.User)
}

// AD-1270: an existing config keeps its mode unless it holds node credentials; new files are 0600.
func TestBitcoinChainParams_ConfigModeRules(t *testing.T) {
	t.Parallel()

	modeOf := func(dir, name string) os.FileMode {
		info, err := os.Stat(filepath.Join(dir, name))
		require.NoError(t, err)

		return info.Mode().Perm()
	}

	t.Run("cookie auth keeps the existing mode", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		p := newBitcoinParams(t, dir, "--"+btcNodeAuthFlag, "cookie:/data/.cookie")

		for _, name := range []string{"vc.json", "relayer.json"} {
			require.NoError(t, os.Chmod(filepath.Join(dir, name), 0o640))
		}

		require.NoError(t, p.validateFlags())

		_, err := p.Execute(nil)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o640), modeOf(dir, "vc.json"))
		require.Equal(t, os.FileMode(0o640), modeOf(dir, "relayer.json"))
	})

	t.Run("user and password force 0600", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		p := newBitcoinParams(t, dir)

		for _, name := range []string{"vc.json", "relayer.json"} {
			require.NoError(t, os.Chmod(filepath.Join(dir, name), 0o644))
		}

		require.NoError(t, p.validateFlags())

		_, err := p.Execute(nil)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), modeOf(dir, "vc.json"))
		require.Equal(t, os.FileMode(0o600), modeOf(dir, "relayer.json"))
	})

	t.Run("a symlinked config is replaced at its target path", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		p := newBitcoinParams(t, dir, "--"+btcNodeAuthFlag, "cookie:/data/.cookie")
		target := filepath.Join(dir, "target.json")
		link := filepath.Join(dir, "vc.json")

		require.NoError(t, os.Rename(link, target))
		require.NoError(t, os.Symlink(target, link))
		require.NoError(t, p.validateFlags())

		_, err := p.Execute(nil)
		require.NoError(t, err)

		info, err := os.Lstat(link)
		require.NoError(t, err)
		require.NotZero(t, info.Mode()&os.ModeSymlink, "the link stays")
		require.Contains(t, string(mustReadFile(t, target)), "bitcoinChains")
	})
}
