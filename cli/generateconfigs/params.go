package cligenerateconfigs

import (
	"errors"
	"fmt"
	"math/big"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	apiCore "github.com/Ethernal-Tech/apex-bridge/api/core"
	"github.com/Ethernal-Tech/apex-bridge/common"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	rCore "github.com/Ethernal-Tech/apex-bridge/relayer/core"
	"github.com/Ethernal-Tech/apex-bridge/telemetry"
	vcCore "github.com/Ethernal-Tech/apex-bridge/validatorcomponents/core"
	"github.com/Ethernal-Tech/cardano-infrastructure/logger"
	"github.com/Ethernal-Tech/cardano-infrastructure/wallet"
	"github.com/hashicorp/go-hclog"
	"github.com/spf13/cobra"
)

const (
	bridgeNodeURLFlag               = "bridge-node-url"
	bridgeSCAddressFlag             = "bridge-sc-address"
	claimsHelperAddressFlag         = "claims-helper-address"
	validatorsAddressFlag           = "validators-address"
	allowUnverifiedOlderBatchesFlag = "allow-unverified-older-batches"

	validatorDataDirFlag = "validator-data-dir"
	validatorConfigFlag  = "validator-config"

	logsPathFlag = "logs-path"
	dbsPathFlag  = "dbs-path"

	apiPortFlag = "api-port"
	apiKeysFlag = "api-keys"

	outputDirFlag                         = "output-dir"
	outputValidatorComponentsFileNameFlag = "output-validator-components-file-name"
	outputRelayerFileNameFlag             = "output-relayer-file-name"

	telemetryFlag = "telemetry"

	emptyBlocksThresholdFlag = "empty-blocks-threshold"

	relayerDataDirFlag    = "relayer-data-dir"
	relayerConfigPathFlag = "relayer-config"

	bridgeNodeURLFlagDesc       = "(mandatory) node URL of bridge chain"
	bridgeSCAddressFlagDesc     = "(mandatory) bridging smart contract address on bridge chain"
	claimsHelperAddressFlagDesc = "ClaimsHelper smart contract address (with " + validatorsAddressFlag +
		"; needed by the Bitcoin oracle to verify older settled batches)"
	validatorsAddressFlagDesc           = "Validators smart contract address (with " + claimsHelperAddressFlag + ")"
	allowUnverifiedOlderBatchesFlagDesc = "non-mainnet only (regtest, signet, testnet4; set the addresses on public " +
		"testnets): " +
		"start the Bitcoin oracle without verifying " +
		"the txid of a spend for an older settled batch (refused on mainnet)"

	validatorDataDirFlagDesc = "path to bridge chain data directory when using local secrets manager"
	validatorConfigFlagDesc  = "path to to bridge chain secrets manager config file"

	logsPathFlagDesc = "path to where logs will be stored"
	dbsPathFlagDesc  = "path to where databases will be stored"

	apiPortFlagDesc = "port at which API should run"
	apiKeysFlagDesc = "(mandatory) list of keys for API access"

	outputDirFlagDesc                         = "path to config jsons output directory"
	outputValidatorComponentsFileNameFlagDesc = "validator components config json output file name"
	outputRelayerFileNameFlagDesc             = "relayer config json output file name"

	telemetryFlagDesc = "prometheus_ip:port,datadog_ip:port"

	emptyBlocksThresholdFlagDesc = "specifies the maximum number of empty blocks for blocks submitter to skip"

	relayerDataDirFlagDesc    = "path to relayer secret directory when using local secrets manager"
	relayerConfigPathFlagDesc = "path to relayer secrets manager config file"

	defaultNetworkMagic                      = uint32(wallet.MainNetProtocolMagic)
	defaultLogsPath                          = "./logs"
	defaultDBsPath                           = "./db"
	defaultAPIPort                           = 10000
	defaultOutputDir                         = "./"
	defaultOutputValidatorComponentsFileName = "config.json"
	defaultOutputRelayerFileName             = "relayer_config.json"

	defaultMaxFeeUtxoCount      = 6
	defaultMaxUtxoCount         = 50
	defaultTakeAtLeastUtxoCount = 6

	defaultEmptyBlocksThreshold = 1000
)

var (
	defaultMaxAmountAllowedToBridge = common.DfmToWei(new(big.Int).SetUint64(1_000_000_000_000))
)

// claimVotesParams are the flags of the claim votes contracts, shared by both generate-configs flows.
type claimVotesParams struct {
	claimsHelperAddress         string
	validatorsAddress           string
	allowUnverifiedOlderBatches bool
}

func (c *claimVotesParams) validate() error {
	_, err := c.apply(oCore.BridgeConfig{}).ValidateClaimVotesAddresses()
	if err != nil {
		return fmt.Errorf("%w (flags %s, %s)", err, claimsHelperAddressFlag, validatorsAddressFlag)
	}

	return nil
}

func (c *claimVotesParams) apply(cfg oCore.BridgeConfig) oCore.BridgeConfig {
	cfg.ClaimsHelperAddress = c.claimsHelperAddress
	cfg.ValidatorsAddress = c.validatorsAddress
	cfg.AllowUnverifiedOlderBatches = c.allowUnverifiedOlderBatches

	return cfg
}

func (c *claimVotesParams) setFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&c.claimsHelperAddress, claimsHelperAddressFlag, "", claimsHelperAddressFlagDesc)
	cmd.Flags().StringVar(&c.validatorsAddress, validatorsAddressFlag, "", validatorsAddressFlagDesc)
	cmd.Flags().BoolVar(&c.allowUnverifiedOlderBatches, allowUnverifiedOlderBatchesFlag, false,
		allowUnverifiedOlderBatchesFlagDesc)
}

type generateConfigsParams struct {
	claimVotesParams

	bridgeNodeURL   string
	bridgeSCAddress string

	validatorDataDir string
	validatorConfig  string

	logsPath string
	dbsPath  string

	apiPort uint32
	apiKeys []string

	outputDir                         string
	outputValidatorComponentsFileName string
	outputRelayerFileName             string

	telemetry string
}

func (p *generateConfigsParams) validateFlags() error {
	if !common.IsValidHTTPURL(p.bridgeNodeURL) {
		return fmt.Errorf("invalid %s: %s", bridgeNodeURLFlag, p.bridgeNodeURL)
	}

	if p.bridgeSCAddress == "" {
		return fmt.Errorf("missing %s", bridgeSCAddressFlag)
	}

	if err := p.claimVotesParams.validate(); err != nil {
		return err
	}

	if p.validatorDataDir == "" && p.validatorConfig == "" {
		return fmt.Errorf("specify at least one of: %s, %s", validatorDataDirFlag, validatorConfigFlag)
	}

	if len(p.apiKeys) == 0 {
		return fmt.Errorf("specify at least one %s", apiKeysFlag)
	}

	if p.telemetry != "" {
		parts := strings.Split(p.telemetry, ",")
		if len(parts) < 1 || len(parts) > 2 || !common.IsValidNetworkAddress(strings.TrimSpace(parts[0])) ||
			(len(parts) == 2 && !common.IsValidNetworkAddress(strings.TrimSpace(parts[1]))) {
			return fmt.Errorf("invalid telemetry: %s", p.telemetry)
		}
	}

	return nil
}

func (p *generateConfigsParams) setFlags(cmd *cobra.Command) {
	p.claimVotesParams.setFlags(cmd)

	cmd.Flags().StringVar(
		&p.bridgeNodeURL,
		bridgeNodeURLFlag,
		"",
		bridgeNodeURLFlagDesc,
	)
	cmd.Flags().StringVar(
		&p.bridgeSCAddress,
		bridgeSCAddressFlag,
		"",
		bridgeSCAddressFlagDesc,
	)

	cmd.Flags().StringVar(
		&p.validatorDataDir,
		validatorDataDirFlag,
		"",
		validatorDataDirFlagDesc,
	)
	cmd.Flags().StringVar(
		&p.validatorConfig,
		validatorConfigFlag,
		"",
		validatorConfigFlagDesc,
	)

	cmd.Flags().StringVar(
		&p.logsPath,
		logsPathFlag,
		defaultLogsPath,
		logsPathFlagDesc,
	)
	cmd.Flags().StringVar(
		&p.dbsPath,
		dbsPathFlag,
		defaultDBsPath,
		dbsPathFlagDesc,
	)

	cmd.Flags().Uint32Var(
		&p.apiPort,
		apiPortFlag,
		defaultAPIPort,
		apiPortFlagDesc,
	)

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
	cmd.Flags().StringArrayVar(
		&p.apiKeys,
		apiKeysFlag,
		nil,
		apiKeysFlagDesc,
	)

	cmd.Flags().StringVar(
		&p.telemetry,
		telemetryFlag,
		"",
		telemetryFlagDesc,
	)

	cmd.MarkFlagsMutuallyExclusive(validatorDataDirFlag, validatorConfigFlag)
}

func (p *generateConfigsParams) Execute(
	outputter common.OutputFormatter,
) (common.ICommandResult, error) {
	telemetryConfig := telemetry.TelemetryConfig{
		PullTime: time.Second * 10,
	}

	if p.telemetry != "" {
		parts := strings.Split(p.telemetry, ",")

		telemetryConfig.PrometheusAddr = strings.TrimSpace(parts[0])
		if len(parts) == 2 {
			telemetryConfig.DataDogAddr = strings.TrimSpace(parts[1])
		}
	}

	vcConfig := &vcCore.AppConfig{
		RunMode:             common.ReactorMode,
		RefundEnabled:       true,
		ValidatorDataDir:    cleanPath(p.validatorDataDir),
		ValidatorConfigPath: cleanPath(p.validatorConfig),
		CardanoChains:       map[string]*oCore.CardanoChainConfig{},
		EthChains:           map[string]*oCore.EthChainConfig{},
		Bridge: oCore.BridgeConfig{
			NodeURL:              p.bridgeNodeURL,
			DynamicTx:            false,
			SmartContractAddress: p.bridgeSCAddress,
			SubmitConfig: oCore.SubmitConfig{
				ConfirmedBlocksThreshold:  20,
				ConfirmedBlocksSubmitTime: 3000,
				EmptyBlocksThreshold:      map[string]uint{},
			},
		},
		BridgingSettings: oCore.BridgingSettings{
			MaxAmountAllowedToBridge:       defaultMaxAmountAllowedToBridge,
			MaxReceiversPerBridgingRequest: 4, // 4 + 1 for fee
			MaxBridgingClaimsToGroup:       5,
		},
		RetryUnprocessedSettings: oCore.RetryUnprocessedSettings{
			BaseTimeout: time.Second * 60,
			MaxTimeout:  time.Second * 60 * 2048,
		},
		TryCountLimits: oCore.TryCountLimits{
			MaxBatchTryCount:  70,
			MaxSubmitTryCount: 50,
			MaxRefundTryCount: 50,
		},
		Settings: oCore.AppSettings{
			Logger: logger.LoggerConfig{
				LogFilePath:         filepath.Join(p.logsPath, "validator-components.log"),
				LogLevel:            hclog.Debug,
				JSONLogFormat:       false,
				AppendFile:          true,
				RotatingLogsEnabled: false,
				RotatingLogerConfig: logger.RotatingLoggerConfig{
					MaxSizeInMB:  100,
					MaxBackups:   30,
					MaxAgeInDays: 30,
					Compress:     false,
				},
			},
			DbsPath: filepath.Join(p.dbsPath, "validatorcomponents"),
		},
		RelayerImitatorPullTimeMilis: 1000,
		BatcherPullTimeMilis:         2500,
		APIConfig: apiCore.APIConfig{
			Port:       p.apiPort,
			PathPrefix: "api",
			AllowedHeaders: []string{
				"Content-Type",
			},
			AllowedOrigins: []string{
				"*",
			},
			AllowedMethods: []string{
				"GET",
				"HEAD",
				"POST",
				"PUT",
				"OPTIONS",
				"DELETE",
			},
			APIKeyHeader: "x-api-key",
			APIKeys:      p.apiKeys,
		},
		Telemetry: telemetryConfig,
	}

	vcConfig.Bridge = p.claimVotesParams.apply(vcConfig.Bridge)

	rConfig := &rCore.RelayerManagerConfiguration{
		RunMode: common.ReactorMode,
		Bridge: rCore.BridgeConfig{
			NodeURL:              p.bridgeNodeURL,
			DynamicTx:            false,
			SmartContractAddress: p.bridgeSCAddress,
		},
		Chains:        map[string]rCore.ChainConfig{},
		PullTimeMilis: 1000,
		Logger: logger.LoggerConfig{
			LogFilePath:         filepath.Join(p.logsPath, "relayer.log"),
			LogLevel:            hclog.Debug,
			JSONLogFormat:       false,
			AppendFile:          true,
			RotatingLogsEnabled: false,
			RotatingLogerConfig: logger.RotatingLoggerConfig{
				MaxSizeInMB:  100,
				MaxBackups:   30,
				MaxAgeInDays: 30,
				Compress:     false,
			},
		},
	}

	outputDirPath := filepath.Clean(p.outputDir)
	if err := common.CreateDirectoryIfNotExists(outputDirPath, 0770); err != nil {
		return nil, fmt.Errorf("failed to create output directory: %w", err)
	}

	vcConfigPath := filepath.Join(outputDirPath, p.outputValidatorComponentsFileName)
	if err := common.SaveJSON(vcConfigPath, vcConfig, true); err != nil {
		return nil, fmt.Errorf("failed to create validator components config json: %w", err)
	}

	rConfigPath := filepath.Join(outputDirPath, p.outputRelayerFileName)
	if err := common.SaveJSON(rConfigPath, rConfig, true); err != nil {
		return nil, fmt.Errorf("failed to create relayer config json: %w", err)
	}

	return &CmdResult{
		validatorComponentsConfigPath: vcConfigPath,
		relayerConfigPath:             rConfigPath,
	}, nil
}

func cleanPath(path string) string {
	if path != "" {
		return filepath.Clean(path)
	}

	return ""
}

func parseStartingBlock(s string) (uint64, string, error) {
	if s == "" {
		return 0, "", nil
	}

	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return 0, "", errors.New("invalid starting block")
	}

	val, err := strconv.ParseUint(parts[0], 10, 64)
	if err != nil {
		return 0, "", err
	}

	return val, parts[1], nil
}
