package cligenerateconfigs

import (
	"os"
	"path/filepath"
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
	require.EqualValues(t, 10_000_000_000_000, chain["minFeeForBridging"]) // 1000 sat in wei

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

func TestBitcoinChainParams_ChainIDsConflicts(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	idsPath := filepath.Join(dir, "chain_ids.json")
	require.NoError(t, os.WriteFile(idsPath, []byte(`{"chainIDs":[
		{"chainID":"prime","chainIDNum":1,"chainType":"cardano"},
		{"chainID":"bitcoin","chainIDNum":13,"chainType":"bitcoin","bitcoinNetwork":"testnet4"}]}`), 0o600))

	// the existing bitcoin entry is updated to the network of the config, prime stays
	p := newBitcoinParams(t, dir, "--"+chainIDsConfigFlag, idsPath)
	require.NoError(t, p.validateFlags())
	_, err := p.Execute(nil)
	require.NoError(t, err)

	ids, err := common.LoadChainIDsConfig(idsPath, "")
	require.NoError(t, err)
	require.Len(t, ids.ChainIDConfig, 2)
	require.Equal(t, btccommon.NetworkRegtest, ids.ToChainIDConverter().BitcoinNetworks["bitcoin"])

	// the id number of another chain is not taken over
	p = newBitcoinParams(t, dir, "--"+chainIDStringFlag, "btc2", "--"+chainIDNumFlag, "1",
		"--"+chainIDsConfigFlag, idsPath)
	require.NoError(t, p.validateFlags())
	_, err = p.Execute(nil)
	require.ErrorContains(t, err, "already used")

	// the id number of a chain is not changed
	p = newBitcoinParams(t, dir, "--"+chainIDNumFlag, "20", "--"+chainIDsConfigFlag, idsPath)
	require.NoError(t, p.validateFlags())
	_, err = p.Execute(nil)
	require.ErrorContains(t, err, "already has chain id num")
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

	network, err := btc.ParsedNetwork()
	require.NoError(t, err)
	require.Equal(t, cfg.ChainIDConverter.BitcoinNetworks["bitcoin"], network)
	require.True(t, cfg.ChainIDConverter.IsBitcoinChainID("bitcoin"))
	require.Equal(t, "rpcuser", btc.NodeRPC.User)
}
