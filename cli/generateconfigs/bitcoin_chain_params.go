package cligenerateconfigs

import (
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	rCore "github.com/Ethernal-Tech/apex-bridge/relayer/core"
	vcCore "github.com/Ethernal-Tech/apex-bridge/validatorcomponents/core"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/spf13/cobra"
)

const (
	btcNodeURLFlag               = "btc-node-url"
	btcNodeAuthFlag              = "btc-node-auth"
	btcNodeAuthFileFlag          = "btc-node-auth-file"
	btcNodeInsecureFlag          = "btc-node-insecure"
	btcAllowNetworkChangeFlag    = "btc-allow-network-change"
	btcNetworkFlag               = "btc-network"
	btcConfirmationsFlag         = "btc-confirmations"
	btcMaxFeeRateFlag            = "btc-max-fee-rate"
	btcMaxBoostFeeRateFlag       = "btc-max-boost-fee-rate"
	btcMaxBoostFeeSatsFlag       = "btc-max-boost-fee-sats"
	btcMinFeeForBridgingFlag     = "btc-min-fee-for-bridging"
	btcFeeAddrBridgingAmountFlag = "btc-fee-addr-bridging-amount"
	btcMaxAmountSatsFlag         = "btc-max-amount-allowed-to-bridge-sats"
	btcMinAmountSatsFlag         = "btc-min-amount-allowed-to-bridge-sats"
	btcBatchMultiplierFlag       = "btc-batch-multiplier-pct"
	btcCancelMultiplierFlag      = "btc-cancel-multiplier-pct"
	btcBoostAfterBlocksFlag      = "btc-boost-after-blocks"
	btcCancelAfterBlocksFlag     = "btc-cancel-after-blocks"
	btcFeeWindowFlag             = "btc-fee-window"
	btcMaxInputsPerBatchFlag     = "btc-max-inputs-per-batch"
	btcMinBridgingInputsFlag     = "btc-min-bridging-inputs"
	btcMaxFeeUtxoCountFlag       = "btc-max-fee-utxo-count"
	btcAnchorHeightFlag          = "btc-anchor-height"
	btcAnchorHashFlag            = "btc-anchor-hash"
	chainIDNumFlag               = "chain-id-num"
	chainIDsConfigFlag           = "chain-ids-config"

	btcCookiePrefix = "cookie:"
	btcEnvPrefix    = "env:"

	// btcMinFeeAddrBridgingAmount is the dust limit of a P2TR output (330 sats); the fee address is
	// P2TR, so a smaller bridging amount could never be paid out to it.
	btcMinFeeAddrBridgingAmount = uint64(330)

	btcNodeURLFlagDesc  = "(mandatory) bitcoin node JSON-RPC url (http(s)://host:port)"
	btcNodeAuthFlagDesc = "bitcoin node auth: cookie:<path to the node .cookie file> (recommended), " +
		"env:<VARIABLE holding user:password or cookie:<path>>, or user:password. " +
		"user:password on the command line ends up in shell history; the generated config file holds it in plain text"
	btcNodeAuthFileFlagDesc = "path to a file holding the node auth (user:password or cookie:<path>), " +
		"alternative to --" + btcNodeAuthFlag
	btcNodeInsecureFlagDesc = "allow the node auth over plain http to a host that is not loopback " +
		"(nodeRpc.allowInsecureHttp); it travels in clear text, so use it only on a trusted private network"
	btcAllowNetworkChangeFlagDesc = "allow --" + chainIDsConfigFlag + " to change the bitcoinNetwork of an " +
		"existing chain entry (the network fixes every address of the chain)"
	btcNetworkFlagDesc       = "(mandatory) bitcoin network: mainnet, testnet4, signet or regtest"
	btcConfirmationsFlagDesc = "confirmations after which a bitcoin deposit/payout is final (mainnet needs at least 6; 0 = default 6)" //nolint:lll
	btcMaxFeeRateFlagDesc    = "(mandatory) spending cap of the batch fee rate in sat/kvB (1000 = 1 sat/vB); " +
		"the cap after the multipliers must stay within 10000000"
	btcMaxBoostFeeRateFlagDesc = "highest target fee rate of a CPFP boost in sat/kvB (default: value of --" +
		btcMaxFeeRateFlag + ")"
	btcMaxBoostFeeSatsFlagDesc         = "(mandatory) most satoshis a single CPFP boost may pay"
	btcMinFeeForBridgingFlagDesc       = "minimal bridging fee for the bitcoin chain in satoshis"
	btcFeeAddrBridgingAmountFlagDesc   = "fee address bridging amount for the bitcoin chain in satoshis, at least 330 (P2TR dust limit)"  //nolint:lll
	btcMaxAmountSatsFlagDesc           = "per-transfer cap of the bitcoin chain in satoshis (maxAmountAllowedToBridgeSats), above 0"      //nolint:lll
	btcMinAmountSatsFlagDesc           = "minimal transfer amount of the bitcoin chain in satoshis (minColCoinsAllowedToBridge), above 0" //nolint:lll
	btcBatchMultiplierFlagDesc         = "batch fee rate multiplier in percent (0 = default 120)"
	btcCancelMultiplierFlagDesc        = "cancel fee rate multiplier in percent, not below the batch multiplier (0 = default 175)"      //nolint:lll
	btcBoostAfterBlocksFlagDesc        = "blocks after which the relayer boosts an unconfirmed batch with a CPFP child (0 = default 3)" //nolint:lll
	btcCancelAfterBlocksFlagDesc       = "blocks after which an unconfirmed batch can be cancelled (0 = default 6)"
	btcFeeWindowFlagDesc               = "number of blocks the base fee rate (fixed percentile P75) is taken over (0 = default 1)" //nolint:lll
	btcMaxInputsPerBatchFlagDesc       = "most bridging inputs of a batch (0 = only the transaction size limit)"
	btcMinBridgingInputsFlagDesc       = "a batch consolidates up to this many bridging UTXOs (0 = off)"
	btcMaxFeeUtxoCountFlagDesc         = "fee inputs a batch may add to its required one, 1..%d (0 = default 1)"
	btcAnchorHeightFlagDesc            = "block height the indexer starts from (needs --" + btcAnchorHashFlag + ")"
	btcAnchorHashFlagDesc              = "hash of the block the indexer starts from (needs --" + btcAnchorHeightFlag + ")"
	chainIDNumFlagDesc                 = "numeric chain id for the chain ids entry (default 13 for chain id bitcoin)"
	chainIDsConfigFlagDesc             = "path to the chain IDs config file to add (or update) the bitcoin chain entry with its bitcoinNetwork" //nolint:lll
	defaultBtcMinFeeForBridgingSats    = uint64(1000)
	defaultBtcFeeAddrBridgingAmountSat = uint64(10_000)
	defaultBtcMaxAmountSats            = uint64(100_000_000) // 1 BTC
	defaultBtcMinAmountSats            = uint64(1)           // like the other chains
)

type bitcoinChainGenerateConfigsParams struct {
	chainIDString string
	chainIDNum    uint8

	nodeURL      string
	nodeAuth     string
	nodeAuthFile string
	nodeInsecure bool
	network      string

	confirmations         uint
	maxFeeRate            int64
	maxBoostFeeRate       int64
	maxBoostFeeSats       int64
	minFeeForBridging     uint64
	feeAddrBridgingAmount uint64
	maxAmountSats         uint64
	minAmountSats         uint64

	batchMultiplierPct  int64
	cancelMultiplierPct int64
	boostAfterBlocks    uint
	cancelAfterBlocks   uint
	feeWindow           uint

	maxInputsPerBatch int
	minBridgingInputs int
	maxFeeUtxoCount   int

	anchorHeight uint64
	anchorHash   string

	emptyBlocksThreshold uint
	treasuryAddress      string

	outputDir                         string
	outputValidatorComponentsFileName string
	outputRelayerFileName             string
	chainIDsConfig                    string
	allowNetworkChange                bool

	dbsPath           string
	relayerDataDir    string
	relayerConfigPath string

	chainConfig *bitcointx.BitcoinChainConfig
	// chainIDsFile is the chain ids config to write (nil without --chain-ids-config), loaded and
	// checked in validateFlags so that nothing is written when it conflicts.
	chainIDsFile *common.ChainIDsConfigFile
}

// resolveNodeAuth returns the auth string of --btc-node-auth (a literal, or env:<VAR>) or of
// --btc-node-auth-file. Values are never echoed in an error.
func (p *bitcoinChainGenerateConfigsParams) resolveNodeAuth() (string, error) {
	if p.nodeAuth != "" && p.nodeAuthFile != "" {
		return "", fmt.Errorf("specify only one of --%s or --%s", btcNodeAuthFlag, btcNodeAuthFileFlag)
	}

	switch {
	case p.nodeAuthFile != "":
		content, err := os.ReadFile(filepath.Clean(p.nodeAuthFile))
		if err != nil {
			return "", fmt.Errorf("--%s: %w", btcNodeAuthFileFlag, err)
		}

		return strings.TrimSpace(string(content)), nil
	case strings.HasPrefix(p.nodeAuth, btcEnvPrefix):
		name := strings.TrimPrefix(p.nodeAuth, btcEnvPrefix)

		value := strings.TrimSpace(os.Getenv(name))
		if name == "" || value == "" {
			return "", fmt.Errorf("--%s: environment variable %q is empty or not set", btcNodeAuthFlag, name)
		}

		return value, nil
	default:
		return p.nodeAuth, nil
	}
}

// parseBitcoinNodeAuth reads the auth string. The value is never echoed in an error.
func parseBitcoinNodeAuth(auth string) (user, password, cookieFile string, err error) {
	switch {
	case auth == "":
		return "", "", "", nil
	case strings.HasPrefix(auth, btcCookiePrefix):
		cookieFile = filepath.Clean(strings.TrimPrefix(auth, btcCookiePrefix))
		if cookieFile == "." {
			return "", "", "", fmt.Errorf("%s: empty cookie file path", btcNodeAuthFlag)
		}

		return "", "", cookieFile, nil
	}

	user, password, ok := strings.Cut(auth, ":")
	if !ok || user == "" || password == "" {
		return "", "", "", fmt.Errorf("%s must be user:password or %s<path>", btcNodeAuthFlag, btcCookiePrefix)
	}

	return user, password, "", nil
}

func (p *bitcoinChainGenerateConfigsParams) validateFlags() error {
	if p.chainIDString == "" {
		return fmt.Errorf("missing %s", chainIDStringFlag)
	}

	network, err := btccommon.ParseNetwork(p.network)
	if err != nil {
		return fmt.Errorf("invalid %s: %w", btcNetworkFlag, err)
	}

	auth, err := p.resolveNodeAuth()
	if err != nil {
		return err
	}

	user, password, cookieFile, err := parseBitcoinNodeAuth(auth)
	if err != nil {
		return err
	}

	// a flag that is absent keeps its zero value, which the validator reports as missing
	if p.maxBoostFeeRate == 0 {
		p.maxBoostFeeRate = p.maxFeeRate
	}

	cfg := &bitcointx.BitcoinChainConfig{
		ConfirmationBlockCount: p.confirmations,
		MaxInputsPerBatch:      p.maxInputsPerBatch,
		MinBridgingInputs:      p.minBridgingInputs,
		MaxFeeUtxoCount:        p.maxFeeUtxoCount,
		Network:                network.String(),
		NodeRPC: bitcointx.NodeRPC{
			URL: p.nodeURL, User: user, Password: password, CookieFile: cookieFile, AllowInsecureHTTP: p.nodeInsecure,
		},
		AnchorConfig: bitcointx.AnchorConfig{Height: p.anchorHeight, BlockHash: p.anchorHash},
		FeeRate: bitcointx.FeeRate{
			Window:              p.feeWindow,
			MaxFeeRateSatPerKvB: p.maxFeeRate,
			BatchMultiplierPct:  p.batchMultiplierPct,
			CancelMultiplierPct: p.cancelMultiplierPct,
		},
		StuckTx: bitcointx.StuckTx{
			BoostAfterBlocks:         uint32(p.boostAfterBlocks),  //nolint:gosec
			CancelAfterBlocks:        uint32(p.cancelAfterBlocks), //nolint:gosec
			MaxBoostFeeRateSatPerKvB: p.maxBoostFeeRate,
			MaxBoostFeeSats:          p.maxBoostFeeSats,
		},
	}

	minFee, err := common.SatsToWei(new(big.Int).SetUint64(p.minFeeForBridging))
	if err != nil || minFee.Sign() == 0 {
		return fmt.Errorf("invalid %s", btcMinFeeForBridgingFlag)
	}

	cfg.MinFeeForBridging = minFee

	cfg.ApplyDefaults()

	if err := cfg.Validate(); err != nil {
		return err
	}

	if !common.IsValidBitcoinAddress(p.treasuryAddress, network) {
		return fmt.Errorf("invalid %s for network %s", treasuryAddressFlag, network)
	}

	if p.feeAddrBridgingAmount < btcMinFeeAddrBridgingAmount {
		return fmt.Errorf("invalid %s: below the P2TR dust limit of %d sats",
			btcFeeAddrBridgingAmountFlag, btcMinFeeAddrBridgingAmount)
	}

	// the oracle refuses to start without a per-transfer cap
	if p.maxAmountSats == 0 {
		return fmt.Errorf("invalid %s: must be above 0", btcMaxAmountSatsFlag)
	}

	// cardano-api takes 0 as "not set" and refuses every transfer from the chain
	if p.minAmountSats == 0 || p.minAmountSats > p.maxAmountSats {
		return fmt.Errorf("invalid %s: must be above 0 and at most %s (%d)",
			btcMinAmountSatsFlag, btcMaxAmountSatsFlag, p.maxAmountSats)
	}

	p.chainIDsFile = nil

	if p.chainIDsConfig != "" {
		if err := p.resolveChainIDNum(); err != nil {
			return err
		}

		if err := p.prepareChainIDs(network); err != nil {
			return err
		}
	}

	p.chainConfig = cfg

	return nil
}

func (p *bitcoinChainGenerateConfigsParams) resolveChainIDNum() error {
	if p.chainIDNum == 0 {
		if p.chainIDString != common.ChainIDStrBitcoin {
			return fmt.Errorf("--%s is mandatory with --%s for chain %s", chainIDNumFlag, chainIDsConfigFlag, p.chainIDString)
		}

		p.chainIDNum = common.ChainIDIntBitcoin
	}

	return nil
}

func (p *bitcoinChainGenerateConfigsParams) setFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&p.chainIDString, chainIDStringFlag, "", chainIDStringFlagDesc)
	cmd.Flags().Uint8Var(&p.chainIDNum, chainIDNumFlag, 0, chainIDNumFlagDesc)
	cmd.Flags().StringVar(&p.nodeURL, btcNodeURLFlag, "", btcNodeURLFlagDesc)
	cmd.Flags().StringVar(&p.nodeAuth, btcNodeAuthFlag, "", btcNodeAuthFlagDesc)
	cmd.Flags().StringVar(&p.nodeAuthFile, btcNodeAuthFileFlag, "", btcNodeAuthFileFlagDesc)
	cmd.Flags().BoolVar(&p.nodeInsecure, btcNodeInsecureFlag, false, btcNodeInsecureFlagDesc)
	cmd.Flags().BoolVar(&p.allowNetworkChange, btcAllowNetworkChangeFlag, false, btcAllowNetworkChangeFlagDesc)
	cmd.Flags().StringVar(&p.network, btcNetworkFlag, "", btcNetworkFlagDesc)
	cmd.Flags().UintVar(&p.confirmations, btcConfirmationsFlag, bitcointx.DefaultConfirmationBlockCount,
		btcConfirmationsFlagDesc)
	cmd.Flags().Int64Var(&p.maxFeeRate, btcMaxFeeRateFlag, 0, btcMaxFeeRateFlagDesc)
	cmd.Flags().Int64Var(&p.maxBoostFeeRate, btcMaxBoostFeeRateFlag, 0, btcMaxBoostFeeRateFlagDesc)
	cmd.Flags().Int64Var(&p.maxBoostFeeSats, btcMaxBoostFeeSatsFlag, 0, btcMaxBoostFeeSatsFlagDesc)
	cmd.Flags().Uint64Var(&p.minFeeForBridging, btcMinFeeForBridgingFlag, defaultBtcMinFeeForBridgingSats,
		btcMinFeeForBridgingFlagDesc)
	cmd.Flags().Uint64Var(&p.feeAddrBridgingAmount, btcFeeAddrBridgingAmountFlag, defaultBtcFeeAddrBridgingAmountSat,
		btcFeeAddrBridgingAmountFlagDesc)
	cmd.Flags().Uint64Var(&p.maxAmountSats, btcMaxAmountSatsFlag, defaultBtcMaxAmountSats, btcMaxAmountSatsFlagDesc)
	cmd.Flags().Uint64Var(&p.minAmountSats, btcMinAmountSatsFlag, defaultBtcMinAmountSats, btcMinAmountSatsFlagDesc)
	cmd.Flags().Int64Var(&p.batchMultiplierPct, btcBatchMultiplierFlag, bitcointx.DefaultBatchMultiplierPct,
		btcBatchMultiplierFlagDesc)
	cmd.Flags().Int64Var(&p.cancelMultiplierPct, btcCancelMultiplierFlag, bitcointx.DefaultCancelMultiplierPct,
		btcCancelMultiplierFlagDesc)
	cmd.Flags().UintVar(&p.boostAfterBlocks, btcBoostAfterBlocksFlag, uint(bitcointx.DefaultBoostAfterBlocks),
		btcBoostAfterBlocksFlagDesc)
	cmd.Flags().UintVar(&p.cancelAfterBlocks, btcCancelAfterBlocksFlag, uint(bitcointx.DefaultCancelAfterBlocks),
		btcCancelAfterBlocksFlagDesc)
	cmd.Flags().UintVar(&p.feeWindow, btcFeeWindowFlag, bitcointx.DefaultWindow, btcFeeWindowFlagDesc)
	cmd.Flags().IntVar(&p.maxInputsPerBatch, btcMaxInputsPerBatchFlag, 0, btcMaxInputsPerBatchFlagDesc)
	cmd.Flags().IntVar(&p.minBridgingInputs, btcMinBridgingInputsFlag, 0, btcMinBridgingInputsFlagDesc)
	cmd.Flags().IntVar(&p.maxFeeUtxoCount, btcMaxFeeUtxoCountFlag, bitcointx.DefaultMaxFeeUtxoCount,
		fmt.Sprintf(btcMaxFeeUtxoCountFlagDesc, bitcointx.MaxFeeUtxoCount))
	cmd.Flags().Uint64Var(&p.anchorHeight, btcAnchorHeightFlag, 0, btcAnchorHeightFlagDesc)
	cmd.Flags().StringVar(&p.anchorHash, btcAnchorHashFlag, "", btcAnchorHashFlagDesc)

	cmd.Flags().UintVar(&p.emptyBlocksThreshold, emptyBlocksThresholdFlag, defaultEmptyBlocksThreshold,
		emptyBlocksThresholdFlagDesc)
	cmd.Flags().StringVar(&p.treasuryAddress, treasuryAddressFlag, "", treasuryAddressFlagDesc)

	cmd.Flags().StringVar(&p.outputDir, outputDirFlag, defaultOutputDir, outputDirFlagDesc)
	cmd.Flags().StringVar(&p.outputValidatorComponentsFileName, outputValidatorComponentsFileNameFlag,
		defaultOutputValidatorComponentsFileName, outputValidatorComponentsFileNameFlagDesc)
	cmd.Flags().StringVar(&p.outputRelayerFileName, outputRelayerFileNameFlag, defaultOutputRelayerFileName,
		outputRelayerFileNameFlagDesc)
	cmd.Flags().StringVar(&p.chainIDsConfig, chainIDsConfigFlag, "", chainIDsConfigFlagDesc)
	cmd.Flags().StringVar(&p.dbsPath, dbsPathFlag, defaultDBsPath, dbsPathFlagDesc)
	cmd.Flags().StringVar(&p.relayerDataDir, relayerDataDirFlag, "", relayerDataDirFlagDesc)
	cmd.Flags().StringVar(&p.relayerConfigPath, relayerConfigPathFlag, "", relayerConfigPathFlagDesc)

	_ = cmd.MarkFlagRequired(btcMaxFeeRateFlag)
	_ = cmd.MarkFlagRequired(btcMaxBoostFeeSatsFlag)

	cmd.MarkFlagsMutuallyExclusive(relayerDataDirFlag, relayerConfigPathFlag)
	cmd.MarkFlagsMutuallyExclusive(btcNodeAuthFlag, btcNodeAuthFileFlag)
}

// configFileMode is the mode of new configs and of configs that hold the node credentials.
const configFileMode = os.FileMode(0o600)

// configMode keeps the mode of an existing file unless the config holds node credentials
// (user/password): then it is owner-only. A new file is owner-only as well.
func (p *bitcoinChainGenerateConfigsParams) configMode(path string) os.FileMode {
	if p.chainConfig.NodeRPC.User != "" || p.chainConfig.NodeRPC.Password != "" {
		return configFileMode
	}

	if info, err := os.Stat(path); err == nil {
		return info.Mode().Perm()
	}

	return configFileMode
}

func (p *bitcoinChainGenerateConfigsParams) Execute(_ common.OutputFormatter) (common.ICommandResult, error) {
	if p.chainConfig == nil {
		return nil, errors.New("flags are not validated")
	}

	outputDirPath := filepath.Clean(p.outputDir)
	if err := common.CreateDirectoryIfNotExists(outputDirPath, 0770); err != nil {
		return nil, fmt.Errorf("failed to create output directory: %w", err)
	}

	vcConfigPath := filepath.Join(outputDirPath, p.outputValidatorComponentsFileName)
	rConfigPath := filepath.Join(outputDirPath, p.outputRelayerFileName)

	// load everything first, so that a missing or broken file leaves every file untouched
	vcConfig, err := common.LoadJSON[vcCore.AppConfig](vcConfigPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load validator components config json: %w", err)
	}

	rConfig, err := common.LoadJSON[rCore.RelayerManagerConfiguration](rConfigPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load relayer config json: %w", err)
	}

	if vcConfig.BitcoinChains == nil {
		vcConfig.BitcoinChains = make(map[string]*oCore.BitcoinChainConfig)
	}

	vcConfig.BitcoinChains[p.chainIDString] = &oCore.BitcoinChainConfig{
		BitcoinChainConfig:           *p.chainConfig,
		ChainID:                      p.chainIDString,
		FeeAddrBridgingAmount:        p.feeAddrBridgingAmount,
		TreasuryAddress:              p.treasuryAddress,
		MinColCoinsAllowedToBridge:   p.minAmountSats,
		MaxAmountAllowedToBridgeSats: p.maxAmountSats,
	}

	if vcConfig.Bridge.SubmitConfig.EmptyBlocksThreshold == nil {
		vcConfig.Bridge.SubmitConfig.EmptyBlocksThreshold = make(map[string]uint)
	}

	vcConfig.Bridge.SubmitConfig.EmptyBlocksThreshold[p.chainIDString] = p.emptyBlocksThreshold

	chainSpecificJSONRaw, err := p.chainConfig.Serialize()
	if err != nil {
		return nil, fmt.Errorf("failed to marshal chain specific config to json: %w", err)
	}

	if rConfig.Chains == nil {
		rConfig.Chains = make(map[string]rCore.ChainConfig)
	}

	rConfig.Chains[p.chainIDString] = rCore.ChainConfig{
		ChainID:           p.chainIDString,
		ChainType:         common.ChainTypeBitcoinStr,
		DbsPath:           filepath.Join(p.dbsPath, "relayer"),
		ChainSpecific:     chainSpecificJSONRaw,
		RelayerDataDir:    cleanPath(p.relayerDataDir),
		RelayerConfigPath: cleanPath(p.relayerConfigPath),
	}

	// each file is replaced atomically, but the two configs and the chain ids file are not written
	// as one transaction: a failure in between leaves the earlier files updated
	if err := common.SaveJSONAtomic(vcConfigPath, vcConfig, true, p.configMode(vcConfigPath)); err != nil {
		return nil, fmt.Errorf("failed to update validator components config json: %w", err)
	}

	if err := common.SaveJSONAtomic(rConfigPath, rConfig, true, p.configMode(rConfigPath)); err != nil {
		return nil, fmt.Errorf("failed to update relayer config json: %w", err)
	}

	if p.chainIDsFile != nil {
		if err := p.saveChainIDs(); err != nil {
			return nil, err
		}
	}

	return &CmdResult{
		validatorComponentsConfigPath: vcConfigPath,
		relayerConfigPath:             rConfigPath,
	}, nil
}

// prepareChainIDs loads the chain ids config (an absent file starts an empty one) and puts the
// bitcoin entry in it, without writing. It refuses what would silently break other components:
// another chain with the same number, a changed number, an entry of another chain type, and a
// changed network (unless --btc-allow-network-change).
func (p *bitcoinChainGenerateConfigsParams) prepareChainIDs(network btccommon.Network) error {
	path := filepath.Clean(p.chainIDsConfig)
	file := &common.ChainIDsConfigFile{}

	if _, err := os.Stat(path); err == nil {
		if file, err = common.LoadJSON[common.ChainIDsConfigFile](path); err != nil {
			return fmt.Errorf("failed to load chain ids config: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("failed to check chain ids config: %w", err)
	}

	entry := common.ChainIDConfig{
		ChainID:        p.chainIDString,
		ChainIDNum:     p.chainIDNum,
		ChainType:      common.ChainTypeBitcoinStr,
		BitcoinNetwork: network.String(),
	}
	found := false

	for i, existing := range file.ChainIDConfig {
		switch {
		case existing.ChainID == entry.ChainID:
			if existing.ChainType != common.ChainTypeBitcoinStr {
				return fmt.Errorf("chain %s is a %q chain in the chain ids config, not a bitcoin chain",
					entry.ChainID, existing.ChainType)
			}

			if existing.ChainIDNum != entry.ChainIDNum {
				return fmt.Errorf("chain %s already has chain id num %d in the chain ids config",
					entry.ChainID, existing.ChainIDNum)
			}

			if existing.BitcoinNetwork != entry.BitcoinNetwork && !p.allowNetworkChange {
				return fmt.Errorf("chain %s already has bitcoinNetwork %q in the chain ids config; "+
					"changing it to %q needs --%s", entry.ChainID, existing.BitcoinNetwork,
					entry.BitcoinNetwork, btcAllowNetworkChangeFlag)
			}

			file.ChainIDConfig[i] = entry
			found = true
		case existing.ChainIDNum == entry.ChainIDNum:
			return fmt.Errorf("chain id num %d is already used by chain %s", entry.ChainIDNum, existing.ChainID)
		}
	}

	if !found {
		file.ChainIDConfig = append(file.ChainIDConfig, entry)
	}

	p.chainIDsFile = file

	return nil
}

// saveChainIDs writes the prepared chain ids config atomically, keeping the mode of an existing file.
func (p *bitcoinChainGenerateConfigsParams) saveChainIDs() error {
	path := filepath.Clean(p.chainIDsConfig)
	mode := os.FileMode(0o600)

	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}

	if err := common.SaveJSONAtomic(path, p.chainIDsFile, true, mode); err != nil {
		return fmt.Errorf("failed to update chain ids config: %w", err)
	}

	return nil
}
