package cligenerateconfigs

import (
	"encoding/json"
	"fmt"
	"math/big"
	"path/filepath"
	"strings"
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
	evmNoBatchPeriodPercentFlag        = "evm-no-batch-period-percent"
	evmChainStartingBlockFlag          = "evm-starting-block"
	evmChainMinFeeForBridgingFlag      = "evm-min-fee-for-bridging"
	evmRelayerGasFeeMultiplierFlag     = "evm-relayer-gas-fee-multiplier"
	evmChainFeeAddrBridgingFlag        = "evm-fee-addr-bridging"
	evmNumBlockConfirmationsFlag       = "evm-num-block-confirmations"
	evmConfirmationStrategyFlag        = "evm-confirmation-strategy"
	evmRestartTrackerPullCheckFlag     = "evm-restart-tracker-pull-check"
	evmPollIntervalFlag                = "evm-poll-interval"
	evmSyncBatchSizeFlag               = "evm-sync-batch-size"
	evmDecimalsFlag                    = "evm-decimals"
	evmCheckReceiversFlag              = "evm-check-receivers"
	evmRelayerFeeTokenGasFlag          = "evm-relayer-fee-token-gas" //nolint:gosec

	evmChainNodeURLFlagDesc                = "evm chain node URL"
	evmChainIDFlagDesc                     = "numeric EVM chain id (eth_chainId); every batch is bound to it"
	evmChainTTLBlockNumberIncFlagDesc      = "TTL block increment for evm chain"
	evmChainBlockRoundingThresholdFlagDesc = "defines the upper limit used for rounding block values for evm chain. Any block value between 0 and `blockRoundingThreshold` will be rounded to `blockRoundingThreshold` etc" //nolint:lll
	evmNoBatchPeriodPercentFlagDesc        = "part of the block rounding threshold at both ends of a rounding window in which no batch is created, from 0 (disabled) up to but excluding 0.5"                               //nolint:lll
	evmChainStartingBlockFlagDesc          = "block from where to start evm chain oracle / evm chain block submitter"
	evmChainMinFeeForBridgingFlagDesc      = "minimal bridging fee for evm chain"
	evmRelayerGasFeeMultiplierFlagDesc     = "gas fee multiplier for evm relayer"
	evmChainFeeAddrBridgingDesc            = "minimal addr fee bridging"
	evmNumBlockConfirmationsFlagDesc       = "number of confirmation blocks for indexer, counted back from the latest block, or from the finalized block with the finalized strategy"                                     //nolint:lll
	evmConfirmationStrategyFlagDesc        = "how the evm indexer decides a block is confirmed: finalized (default) or latest"                                                                                            //nolint:lll
	evmRestartTrackerPullCheckFlagDesc     = "seconds without a new confirmed block after which the evm indexer is restarted. With the finalized strategy it has to be longer than the time between two finalized blocks" //nolint:lll
	evmPollIntervalFlagDesc                = "interval to poll for new transactions in milliseconds"
	evmSyncBatchSizeFlagDesc               = "number of blocks per batch when syncing the evm chain"
	evmDecimalsFlagDesc                    = "decimals of the evm chain currency and tokens (6 for Tempo). With other than 18, the fee and minimum flags must be set in the chain's units" //nolint:lll
	evmRelayerFeeTokenGasFlagDesc          = "chain charges gas in the relayer's fee token (tempo)"
	evmCheckReceiversFlagDesc              = "refund requests whose receivers the chain's gateway cannot credit (blocked by a token policy, or the gateway is paused)" //nolint:lll

	defaultEvmBlockConfirmationCount    = 1
	defaultEvmSyncBatchSize             = 20
	defaultEvmPollIntervalMiliseconds   = 5000
	defaultEvmNoBatchPeriodPercent      = 0.2
	defaultEvmTTLBlockRoundingThreshold = 10
	defaultEvmTTLBlockNumberInc         = 20
	defaultEvmRelayerGasFeeMultiplier   = 140
	defaultEvmRestartTrackerPullCheck   = 150
)

var defaultEvmFeeAddrBridgingAmount string = common.DfmToWei(big.NewInt(1_000_000)).String()

type evmChainGenerateConfigsParams struct {
	chainIDString string

	evmChainNodeURL                string
	evmChainID                     uint64
	evmChainTTLBlockNumberInc      uint64
	evmChainBlockRoundingThreshold uint64
	evmNoBatchPeriodPercent        float64
	evmChainStartingBlock          uint64
	evmChainMinFeeForBridgingStr   string
	evmChainMinFeeForBridging      *big.Int
	minOperationFeeStr             string
	minOperationFee                *big.Int
	evmChainFeeAddrBridgingStr     string
	evmChainFeeAddrBridging        *big.Int
	evmNumBlockConfirmations       uint64
	evmConfirmationStrategy        string
	evmRestartTrackerPullCheck     uint64
	evmSyncBatchSize               uint64
	evmPollIntervalMiliseconds     uint64
	evmDecimals                    uint8
	evmCheckReceivers              bool
	evmRelayerFeeTokenGas          bool

	evmRelayerGasFeeMultiplier uint64
	emptyBlocksThreshold       uint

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

	p.evmChainMinFeeForBridgingStr = strings.TrimSpace(p.evmChainMinFeeForBridgingStr)

	evmChainMinFeeForBridging, ok := new(big.Int).SetString(p.evmChainMinFeeForBridgingStr, 0)
	if !ok {
		return fmt.Errorf("--%s invalid amount", evmChainMinFeeForBridgingFlag)
	}

	p.minOperationFeeStr = strings.TrimSpace(p.minOperationFeeStr)

	minOperationFee, ok := new(big.Int).SetString(p.minOperationFeeStr, 0)
	if !ok {
		return fmt.Errorf("--%s invalid amount", minOperationFeeFlag)
	}

	p.evmChainFeeAddrBridgingStr = strings.TrimSpace(p.evmChainFeeAddrBridgingStr)

	evmChainFeeAddrBridging, ok := new(big.Int).SetString(p.evmChainFeeAddrBridgingStr, 0)
	if !ok {
		return fmt.Errorf("--%s invalid amount", evmChainFeeAddrBridgingFlag)
	}

	p.evmChainMinFeeForBridging = evmChainMinFeeForBridging
	p.minOperationFee = minOperationFee
	p.evmChainFeeAddrBridging = evmChainFeeAddrBridging

	if p.evmDecimals == 0 || p.evmDecimals > common.WeiDecimals {
		return fmt.Errorf("--%s must be between 1 and %d", evmDecimalsFlag, common.WeiDecimals)
	}

	// the defaults are 18-decimal amounts and are wrong for a chain with other decimals
	if p.evmDecimals != common.WeiDecimals &&
		(p.evmChainMinFeeForBridgingStr == common.MinFeeForBridgingDefault.String() ||
			p.evmChainFeeAddrBridgingStr == defaultEvmFeeAddrBridgingAmount) {
		return fmt.Errorf("--%s and --%s must be set in the chain's units when --%s is %d",
			evmChainMinFeeForBridgingFlag, evmChainFeeAddrBridgingFlag, evmDecimalsFlag, p.evmDecimals)
	}

	if p.evmConfirmationStrategy != string(eventTracker.ConfirmationStrategyLatest) &&
		p.evmConfirmationStrategy != string(eventTracker.ConfirmationStrategyFinalized) {
		return fmt.Errorf("invalid %s: %s", evmConfirmationStrategyFlag, p.evmConfirmationStrategy)
	}

	if !(p.evmNoBatchPeriodPercent >= 0) {
		return fmt.Errorf("%s must be at least 0: %v",
			evmNoBatchPeriodPercentFlag, p.evmNoBatchPeriodPercent)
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
	cmd.Flags().Float64Var(
		&p.evmNoBatchPeriodPercent,
		evmNoBatchPeriodPercentFlag,
		defaultEvmNoBatchPeriodPercent,
		evmNoBatchPeriodPercentFlagDesc,
	)
	cmd.Flags().Uint64Var(
		&p.evmChainStartingBlock,
		evmChainStartingBlockFlag,
		0,
		evmChainStartingBlockFlagDesc,
	)
	cmd.Flags().StringVar(
		&p.evmChainMinFeeForBridgingStr,
		evmChainMinFeeForBridgingFlag,
		common.MinFeeForBridgingDefault.String(),
		evmChainMinFeeForBridgingFlagDesc,
	)
	cmd.Flags().StringVar(
		&p.minOperationFeeStr,
		minOperationFeeFlag,
		common.MinOperationFeeDefault.String(),
		minOperationFeeFlagDesc,
	)

	cmd.Flags().Uint64Var(
		&p.evmRelayerGasFeeMultiplier,
		evmRelayerGasFeeMultiplierFlag,
		defaultEvmRelayerGasFeeMultiplier,
		evmRelayerGasFeeMultiplierFlagDesc,
	)

	cmd.Flags().Uint64Var(
		&p.evmSyncBatchSize,
		evmSyncBatchSizeFlag,
		defaultEvmSyncBatchSize,
		evmSyncBatchSizeFlagDesc,
	)

	cmd.Flags().Uint64Var(
		&p.evmPollIntervalMiliseconds,
		evmPollIntervalFlag,
		defaultEvmPollIntervalMiliseconds,
		evmPollIntervalFlagDesc,
	)

	cmd.Flags().Uint8Var(
		&p.evmDecimals,
		evmDecimalsFlag,
		common.WeiDecimals,
		evmDecimalsFlagDesc,
	)

	cmd.Flags().BoolVar(
		&p.evmCheckReceivers,
		evmCheckReceiversFlag,
		false,
		evmCheckReceiversFlagDesc,
	)

	cmd.Flags().BoolVar(
		&p.evmRelayerFeeTokenGas,
		evmRelayerFeeTokenGasFlag,
		false,
		evmRelayerFeeTokenGasFlagDesc,
	)

	cmd.Flags().UintVar(
		&p.emptyBlocksThreshold,
		emptyBlocksThresholdFlag,
		defaultEmptyBlocksThreshold,
		emptyBlocksThresholdFlagDesc,
	)

	cmd.Flags().StringVar(
		&p.evmChainFeeAddrBridgingStr,
		evmChainFeeAddrBridgingFlag,
		defaultEvmFeeAddrBridgingAmount,
		evmChainFeeAddrBridgingDesc,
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
		NodeURL:                    p.evmChainNodeURL,
		EVMChainID:                 p.evmChainID,
		SyncBatchSize:              p.evmSyncBatchSize,
		ConfirmationStrategy:       p.evmConfirmationStrategy,
		NumBlockConfirmations:      p.evmNumBlockConfirmations,
		StartBlockNumber:           p.evmChainStartingBlock,
		PoolIntervalMiliseconds:    p.evmPollIntervalMiliseconds,
		TTLBlockNumberInc:          p.evmChainTTLBlockNumberInc,
		BlockRoundingThreshold:     p.evmChainBlockRoundingThreshold,
		NoBatchPeriodPercent:       p.evmNoBatchPeriodPercent,
		DynamicTx:                  true,
		Decimals:                   p.evmDecimals,
		CheckReceivers:             p.evmCheckReceivers,
		MinFeeForBridging:          p.evmChainMinFeeForBridging,
		MinOperationFee:            p.minOperationFee,
		MinColCoinsAllowedToBridge: common.MinAmountAllowedToBridgeEVM,
		RestartTrackerPullCheck:    time.Second * time.Duration(p.evmRestartTrackerPullCheck), //nolint:gosec
		FeeAddrBridgingAmount:      p.evmChainFeeAddrBridging,
	}

	if vcConfig.Bridge.SubmitConfig.EmptyBlocksThreshold == nil {
		vcConfig.Bridge.SubmitConfig.EmptyBlocksThreshold = make(map[string]uint)
	}

	vcConfig.Bridge.SubmitConfig.EmptyBlocksThreshold[p.chainIDString] = p.emptyBlocksThreshold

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
		FeeTokenGas:      p.evmRelayerFeeTokenGas,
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
