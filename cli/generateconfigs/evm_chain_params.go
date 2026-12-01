package cligenerateconfigs

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"time"

	cardanotx "github.com/Ethernal-Tech/apex-bridge/cardano"
	"github.com/Ethernal-Tech/apex-bridge/common"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	rCore "github.com/Ethernal-Tech/apex-bridge/relayer/core"
	vcCore "github.com/Ethernal-Tech/apex-bridge/validatorcomponents/core"
	eventTracker "github.com/Ethernal-Tech/blockchain-event-tracker/tracker"
	"github.com/spf13/cobra"
)

const (
	evmChainNodeURLFlag                = "evm-node-url"
	evmChainIDFlag                     = "evm-chain-id"
	evmChainTTLBlockNumberIncFlag      = "evm-ttl-block-inc"
	evmChainBlockRoundingThresholdFlag = "evm-block-rounding-threshold"
	evmChainStartingBlockFlag          = "evm-starting-block"
	evmChainMinFeeForBridgingFlag      = "evm-min-fee-for-bridging"
	evmRelayerGasFeeMultiplierFlag     = "evm-relayer-gas-fee-multiplier"
	evmNumBlockConfirmationsFlag       = "evm-num-block-confirmations"
	evmConfirmationStrategyFlag        = "evm-confirmation-strategy"
	evmRestartTrackerPullCheckFlag     = "evm-restart-tracker-pull-check"

	relayerDataDirFlag    = "relayer-data-dir"
	relayerConfigPathFlag = "relayer-config"

	evmChainNodeURLFlagDesc                = "evm chain node URL"
	evmChainIDFlagDesc                     = "numeric EVM chain id (eth_chainId); every batch is bound to it"
	evmChainTTLBlockNumberIncFlagDesc      = "TTL block increment for evm chain"
	evmChainBlockRoundingThresholdFlagDesc = "defines the upper limit used for rounding block values for evm chain. Any block value between 0 and `blockRoundingThreshold` will be rounded to `blockRoundingThreshold` etc" //nolint:lll
	evmChainStartingBlockFlagDesc          = "block from where to start evm chain oracle / evm chain block submitter"
	evmChainMinFeeForBridgingFlagDesc      = "minimal bridging fee for evm chain"
	evmRelayerGasFeeMultiplierFlagDesc     = "gas fee multiplier for evm relayer"
	evmNumBlockConfirmationsFlagDesc       = "number of confirmation blocks for indexer, counted back from the latest block, or from the finalized block with the finalized strategy"                                     //nolint:lll
	evmConfirmationStrategyFlagDesc        = "how the evm indexer decides a block is confirmed: finalized (default) or latest"                                                                                            //nolint:lll
	evmRestartTrackerPullCheckFlagDesc     = "seconds without a new confirmed block after which the evm indexer is restarted. With the finalized strategy it has to be longer than the time between two finalized blocks" //nolint:lll

	relayerDataDirFlagDesc    = "path to relayer secret directory when using local secrets manager"
	relayerConfigPathFlagDesc = "path to relayer secrets manager config file"

	defaultEvmBlockConfirmationCount    = 1
	defaultEvmSyncBatchSize             = 20
	defaultEvmPoolIntervalMiliseconds   = 1500
	defaultEvmNoBatchPeriodPercent      = 0.2
	defaultEvmTTLBlockRoundingThreshold = 10
	defaultEvmTTLBlockNumberInc         = 20
	defaultEvmRelayerGasFeeMultiplier   = 140
	defaultEvmRestartTrackerPullCheck   = 150

	defaultEvmFeeAddrBridgingAmount = 1_000_000
)

type evmChainGenerateConfigsParams struct {
	chainIDString string

	evmChainNodeURL                string
	evmChainID                     uint64
	evmChainTTLBlockNumberInc      uint64
	evmChainBlockRoundingThreshold uint64
	evmChainStartingBlock          uint64
	evmChainMinFeeForBridging      uint64
	evmNumBlockConfirmations       uint64
	evmConfirmationStrategy        string
	evmRestartTrackerPullCheck     uint64

	evmRelayerGasFeeMultiplier uint64
	emptyBlocksThreshold       uint

	allowedDirections []string

	outputDir                         string
	outputValidatorComponentsFileName string
	outputRelayerFileName             string

	dbsPath           string
	relayerDataDir    string
	relayerConfigPath string
}

func (p *evmChainGenerateConfigsParams) validateFlags() error {
	if p.chainIDString == "" {
		return fmt.Errorf("missing %s", chainIDStringFlag)
	}

	if !common.IsValidHTTPURL(p.evmChainNodeURL) {
		return fmt.Errorf("invalid %s: %s", evmChainNodeURLFlag, p.evmChainNodeURL)
	}

	if p.evmChainID == 0 {
		return fmt.Errorf("missing or zero %s", evmChainIDFlag)
	}

	if p.relayerDataDir == "" && p.relayerConfigPath == "" {
		return fmt.Errorf("specify at least one of: %s, %s", relayerDataDirFlag, relayerConfigPathFlag)
	}

	if p.evmConfirmationStrategy != string(eventTracker.ConfirmationStrategyLatest) &&
		p.evmConfirmationStrategy != string(eventTracker.ConfirmationStrategyFinalized) {
		return fmt.Errorf("invalid %s: %s", evmConfirmationStrategyFlag, p.evmConfirmationStrategy)
	}

	if p.evmRestartTrackerPullCheck == 0 {
		return fmt.Errorf("%s must be greater than zero", evmRestartTrackerPullCheckFlag)
	}

	return nil
}

func (p *evmChainGenerateConfigsParams) setFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(
		&p.chainIDString,
		chainIDStringFlag,
		"",
		chainIDStringFlagDesc,
	)
	cmd.Flags().StringVar(
		&p.evmChainNodeURL,
		evmChainNodeURLFlag,
		"",
		evmChainNodeURLFlagDesc,
	)
	cmd.Flags().Uint64Var(
		&p.evmChainID,
		evmChainIDFlag,
		0,
		evmChainIDFlagDesc,
	)
	cmd.Flags().Uint64Var(
		&p.evmChainTTLBlockNumberInc,
		evmChainTTLBlockNumberIncFlag,
		defaultEvmTTLBlockNumberInc,
		evmChainTTLBlockNumberIncFlagDesc,
	)
	cmd.Flags().Uint64Var(
		&p.evmChainBlockRoundingThreshold,
		evmChainBlockRoundingThresholdFlag,
		defaultEvmTTLBlockRoundingThreshold,
		evmChainBlockRoundingThresholdFlagDesc,
	)
	cmd.Flags().Uint64Var(
		&p.evmChainStartingBlock,
		evmChainStartingBlockFlag,
		0,
		evmChainStartingBlockFlagDesc,
	)
	cmd.Flags().Uint64Var(
		&p.evmChainMinFeeForBridging,
		evmChainMinFeeForBridgingFlag,
		common.MinFeeForBridgingDefault,
		evmChainMinFeeForBridgingFlagDesc,
	)
	cmd.Flags().Uint64Var(
		&p.evmNumBlockConfirmations,
		evmNumBlockConfirmationsFlag,
		defaultEvmBlockConfirmationCount,
		evmNumBlockConfirmationsFlagDesc,
	)
	cmd.Flags().StringVar(
		&p.evmConfirmationStrategy,
		evmConfirmationStrategyFlag,
		string(eventTracker.ConfirmationStrategyFinalized),
		evmConfirmationStrategyFlagDesc,
	)
	cmd.Flags().Uint64Var(
		&p.evmRestartTrackerPullCheck,
		evmRestartTrackerPullCheckFlag,
		defaultEvmRestartTrackerPullCheck,
		evmRestartTrackerPullCheckFlagDesc,
	)

	cmd.Flags().Uint64Var(
		&p.evmRelayerGasFeeMultiplier,
		evmRelayerGasFeeMultiplierFlag,
		defaultEvmRelayerGasFeeMultiplier,
		evmRelayerGasFeeMultiplierFlagDesc,
	)

	cmd.Flags().UintVar(
		&p.emptyBlocksThreshold,
		emptyBlocksThresholdFlag,
		defaultEmptyBlocksThreshold,
		emptyBlocksThresholdFlagDesc,
	)

	cmd.Flags().StringSliceVar(
		&p.allowedDirections,
		allowedDirectionsFlag,
		nil,
		allowedDirectionsFlagDesc,
	)

	// Output params
	cmd.Flags().StringVar(
		&p.outputDir,
		outputDirFlag,
		defaultOutputDir,
		outputDirFlagDesc,
	)
	cmd.Flags().StringVar(
		&p.outputValidatorComponentsFileName,
		outputValidatorComponentsFileNameFlag,
		defaultOutputValidatorComponentsFileName,
		outputValidatorComponentsFileNameFlagDesc,
	)
	cmd.Flags().StringVar(
		&p.outputRelayerFileName,
		outputRelayerFileNameFlag,
		defaultOutputRelayerFileName,
		outputRelayerFileNameFlagDesc,
	)

	cmd.Flags().StringVar(
		&p.relayerDataDir,
		relayerDataDirFlag,
		"",
		relayerDataDirFlagDesc,
	)
	cmd.Flags().StringVar(
		&p.relayerConfigPath,
		relayerConfigPathFlag,
		"",
		relayerConfigPathFlagDesc,
	)

	cmd.Flags().StringVar(
		&p.dbsPath,
		dbsPathFlag,
		defaultDBsPath,
		dbsPathFlagDesc,
	)

	cmd.MarkFlagsMutuallyExclusive(relayerDataDirFlag, relayerConfigPathFlag)
}

func (p *evmChainGenerateConfigsParams) Execute(outputter common.OutputFormatter) (common.ICommandResult, error) {
	outputDirPath := filepath.Clean(p.outputDir)
	if err := common.CreateDirectoryIfNotExists(outputDirPath, 0770); err != nil {
		return nil, fmt.Errorf("failed to create output directory: %w", err)
	}

	vcConfigPath := filepath.Join(outputDirPath, p.outputValidatorComponentsFileName)

	vcConfig, err := common.LoadJSON[vcCore.AppConfig](vcConfigPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load validator components config json: %w", err)
	}

	if vcConfig.EthChains == nil {
		vcConfig.EthChains = make(map[string]*oCore.EthChainConfig)
	}

	vcConfig.EthChains[p.chainIDString] = &oCore.EthChainConfig{
		NodeURL:                 p.evmChainNodeURL,
		EVMChainID:              p.evmChainID,
		SyncBatchSize:           defaultEvmSyncBatchSize,
		ConfirmationStrategy:    p.evmConfirmationStrategy,
		NumBlockConfirmations:   p.evmNumBlockConfirmations,
		StartBlockNumber:        p.evmChainStartingBlock,
		PoolIntervalMiliseconds: defaultEvmPoolIntervalMiliseconds,
		TTLBlockNumberInc:       p.evmChainTTLBlockNumberInc,
		BlockRoundingThreshold:  p.evmChainBlockRoundingThreshold,
		NoBatchPeriodPercent:    defaultEvmNoBatchPeriodPercent,
		DynamicTx:               true,
		MinFeeForBridging:       p.evmChainMinFeeForBridging,
		RestartTrackerPullCheck: time.Second * time.Duration(p.evmRestartTrackerPullCheck), //nolint:gosec
		FeeAddrBridgingAmount:   defaultEvmFeeAddrBridgingAmount,
	}

	if vcConfig.Bridge.SubmitConfig.EmptyBlocksThreshold == nil {
		vcConfig.Bridge.SubmitConfig.EmptyBlocksThreshold = make(map[string]uint)
	}

	vcConfig.Bridge.SubmitConfig.EmptyBlocksThreshold[p.chainIDString] = p.emptyBlocksThreshold

	if vcConfig.BridgingSettings.AllowedDirections == nil {
		vcConfig.BridgingSettings.AllowedDirections = make(map[string][]string)
	}

	vcConfig.BridgingSettings.AllowedDirections[p.chainIDString] = p.allowedDirections

	if err := common.SaveJSON(vcConfigPath, vcConfig, true); err != nil {
		return nil, fmt.Errorf("failed to update validator components config json: %w", err)
	}

	rConfigPath := filepath.Join(outputDirPath, p.outputRelayerFileName)

	rConfig, err := common.LoadJSON[rCore.RelayerManagerConfiguration](rConfigPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load relayer config json: %w", err)
	}

	chainSpecificJSONRaw, err := json.Marshal(cardanotx.RelayerEVMChainConfig{
		NodeURL:          p.evmChainNodeURL,
		DataDir:          cleanPath(p.relayerDataDir),
		ConfigPath:       cleanPath(p.relayerConfigPath),
		DynamicTx:        true,
		GasFeeMultiplier: p.evmRelayerGasFeeMultiplier,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal chain specific config to json: %w", err)
	}

	if rConfig.Chains == nil {
		rConfig.Chains = make(map[string]rCore.ChainConfig)
	}

	rConfig.Chains[p.chainIDString] = rCore.ChainConfig{
		ChainType:     common.ChainTypeEVMStr,
		DbsPath:       filepath.Join(p.dbsPath, "relayer"),
		ChainSpecific: chainSpecificJSONRaw,
	}

	if err := common.SaveJSON(rConfigPath, rConfig, true); err != nil {
		return nil, fmt.Errorf("failed to update relayer config json: %w", err)
	}

	return &CmdResult{
		validatorComponentsConfigPath: vcConfigPath,
		relayerConfigPath:             rConfigPath,
	}, nil
}
