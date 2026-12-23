package validatorcomponents

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sync"
	"time"

	api "github.com/Ethernal-Tech/apex-bridge/api"
	apiCore "github.com/Ethernal-Tech/apex-bridge/api/core"
	"github.com/Ethernal-Tech/apex-bridge/api/utils"
	batchermanager "github.com/Ethernal-Tech/apex-bridge/batcher/batcher_manager"
	batcherCore "github.com/Ethernal-Tech/apex-bridge/batcher/core"
	bac "github.com/Ethernal-Tech/apex-bridge/bridging_addresses_coordinator"
	bam "github.com/Ethernal-Tech/apex-bridge/bridging_addresses_manager"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	ethtxhelper "github.com/Ethernal-Tech/apex-bridge/eth/txhelper"
	bitcoinOracle "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/oracle"
	cardanoOracleCore "github.com/Ethernal-Tech/apex-bridge/oracle_cardano/core"
	cardanoOracle "github.com/Ethernal-Tech/apex-bridge/oracle_cardano/oracle"
	oracleCommonBridge "github.com/Ethernal-Tech/apex-bridge/oracle_common/bridge"
	oracleCommonChain "github.com/Ethernal-Tech/apex-bridge/oracle_common/chain"
	oracleCommonCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	oracleCommonDA "github.com/Ethernal-Tech/apex-bridge/oracle_common/database_access"
	ethOracleCore "github.com/Ethernal-Tech/apex-bridge/oracle_eth/core"
	ethOracle "github.com/Ethernal-Tech/apex-bridge/oracle_eth/oracle"
	solanaOracleCore "github.com/Ethernal-Tech/apex-bridge/oracle_solana/core"
	solanaOracle "github.com/Ethernal-Tech/apex-bridge/oracle_solana/oracle"
	"github.com/Ethernal-Tech/apex-bridge/telemetry"
	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/api/controllers"
	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/core"
	databaseaccess "github.com/Ethernal-Tech/apex-bridge/validatorcomponents/database_access"
	relayerDbAccess "github.com/Ethernal-Tech/apex-bridge/validatorcomponents/database_access/relayer_imitator"
	btcIndexer "github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	eventTrackerStore "github.com/Ethernal-Tech/blockchain-event-tracker/store"
	"github.com/Ethernal-Tech/cardano-infrastructure/indexer"
	indexerDb "github.com/Ethernal-Tech/cardano-infrastructure/indexer/db"
	solanaStore "github.com/Ethernal-Tech/solana-infrastructure/tracker/store"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/hashicorp/go-hclog"
	"go.etcd.io/bbolt"
)

const (
	MainComponentName            = "validatorcomponents"
	RelayerImitatorComponentName = "relayerimitator"

	telemetryCloseTimeout = 10 * time.Second
)

type ValidatorComponentsImpl struct {
	ctx context.Context
	// cancel stops what runs on ctx, a context the components own (derived from the caller's)
	cancel context.CancelFunc
	// workers tracks the goroutines Start launched that read the databases
	workers                      sync.WaitGroup
	shouldRunAPI                 bool
	oracleDB                     *bbolt.DB
	db                           core.Database
	cardanoIndexerDbs            map[string]indexer.Database
	solanaIndexerDbs             map[string]solanaStore.StorageHandler
	bitcoinIndexerDbs            bitcoinIndexerDbs
	bitcoinDeposits              bitcoinDepositTrackers
	oracle                       *cardanoOracle.OracleImpl
	ethOracle                    *ethOracle.OracleImpl
	solanaOracle                 *solanaOracle.OracleImpl
	bitcoinOracle                *bitcoinOracle.OracleImpl
	batcherManager               batcherCore.BatcherManager
	relayerImitator              core.RelayerImitator
	api                          apiCore.API
	telemetry                    *telemetry.Telemetry
	telemetryWorker              *TelemetryWorker
	bridgingAddressesManager     common.BridgingAddressesManager
	bridgingAddressesCoordinator common.BridgingAddressesCoordinator
	logger                       hclog.Logger
}

var _ core.ValidatorComponents = (*ValidatorComponentsImpl)(nil)

func NewValidatorComponents(
	ctx context.Context,
	appConfig *core.AppConfig,
	shouldRunAPI bool,
	logger hclog.Logger,
) (*ValidatorComponentsImpl, error) {
	// the components run on a context of their own: Dispose cancels it, so nothing keeps reading the
	// databases it closes, whether or not the caller ever cancels theirs
	ctx, cancel := context.WithCancel(ctx)
	created := false

	defer func() {
		if !created {
			cancel()
		}
	}()

	db, err := databaseaccess.NewDatabase(filepath.Join(appConfig.Settings.DbsPath, MainComponentName+".db"))
	if err != nil {
		return nil, fmt.Errorf("failed to open validator components database: %w", err)
	}

	relayerImitatorDB, err := relayerDbAccess.NewDatabase(
		filepath.Join(appConfig.Settings.DbsPath, RelayerImitatorComponentName+".db"))
	if err != nil {
		return nil, fmt.Errorf("failed to open relayer imitator database: %w", err)
	}

	secretsManager, err := common.GetSecretsManager(
		appConfig.ValidatorDataDir, appConfig.ValidatorConfigPath, true)
	if err != nil {
		return nil, fmt.Errorf("failed to create secrets manager: %w", err)
	}

	wallet, err := ethtxhelper.NewEthTxWalletFromSecretManager(secretsManager)
	if err != nil {
		return nil, fmt.Errorf("failed to create blade wallet: %w", err)
	}

	bridgingRequestStateManager := NewBridgingRequestStateManager(db, logger.Named("bridging_request_state_manager"))

	ethHelper := eth.NewEthHelperWrapperWithWallet(
		wallet, logger.Named("tx_helper_wrapper"),
		ethtxhelper.WithNodeURL(appConfig.Bridge.NodeURL),
		ethtxhelper.WithInitClientAndChainIDFn(ctx),
		ethtxhelper.WithTxPoolCheck(true),
		ethtxhelper.WithDynamicTx(appConfig.Bridge.DynamicTx),
		ethtxhelper.WithLogger(logger.Named("tx_helper")),
	)

	oracleBridgeSmartContract := eth.NewOracleBridgeSmartContract(
		appConfig.Bridge.SmartContractAddress, ethHelper, appConfig.ChainIDConverter)

	bridgeSmartContract := eth.NewBridgeSmartContract(
		appConfig.Bridge.SmartContractAddress, ethHelper, appConfig.ChainIDConverter)

	err = fixChainsInConfig(ctx, appConfig, bridgeSmartContract, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to populate utxos and addresses. err: %w", err)
	}

	if err := appConfig.ValidateDirectionConfig(); err != nil {
		return nil, fmt.Errorf("directionConfig validation failed. err: %w", err)
	}

	oracleConfig, batcherConfig := appConfig.SeparateConfigs()

	cardanoIndexerDbs := make(map[string]indexer.Database, len(oracleConfig.CardanoChains))

	for _, cardanoChainConfig := range oracleConfig.CardanoChains {
		indexerDB, err := indexerDb.NewDatabaseInit("",
			filepath.Join(appConfig.Settings.DbsPath, cardanoChainConfig.ChainID+".db"))
		if err != nil {
			return nil, fmt.Errorf("failed to open oracle indexer db for `%s`: %w", cardanoChainConfig.ChainID, err)
		}

		cardanoIndexerDbs[cardanoChainConfig.ChainID] = indexerDB
	}

	solanaIndexerDbs := make(map[string]solanaStore.StorageHandler, len(oracleConfig.SolanaChains))

	for _, solanaChainConfig := range oracleConfig.SolanaChains {
		indexerDB, err := solanaStore.NewBoltStorageHandler(
			filepath.Join(appConfig.Settings.DbsPath, solanaChainConfig.ChainID+".db"),
		)
		if err != nil {
			return nil, fmt.Errorf("failed to open oracle indexer db for `%s`: %w", solanaChainConfig.ChainID, err)
		}

		solanaIndexerDbs[solanaChainConfig.ChainID] = indexerDB
	}

	ethIndexerDbs := make(map[string]eventTrackerStore.EventTrackerStore, len(appConfig.EthChains))

	for _, ethChainConfig := range oracleConfig.EthChains {
		indexerDB, err := eventTrackerStore.NewBoltDBEventTrackerStore(filepath.Join(
			appConfig.Settings.DbsPath, ethChainConfig.ChainID+".db"))
		if err != nil {
			return nil, fmt.Errorf("failed to open oracle indexer db for `%s`: %w", ethChainConfig.ChainID, err)
		}

		ethIndexerDbs[ethChainConfig.ChainID] = indexerDB
	}

	oracleDB, err := oracleCommonDA.NewDatabase(
		filepath.Join(appConfig.Settings.DbsPath, "oracle.db"), oracleConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to open oracle database: %w", err)
	}

	cardanoBridgeSubmitter := oracleCommonBridge.NewBridgeSubmitter(
		ctx, oracleBridgeSmartContract, logger.Named("bridge_submitter_cardano"))

	typeRegister := oracleCommonCore.NewTypeRegisterWithChains(
		oracleConfig, reflect.TypeOf(cardanoOracleCore.CardanoTx{}),
		reflect.TypeOf(ethOracleCore.EthTx{}), reflect.TypeOf(solanaOracleCore.SolanaTx{}))

	bridgingAddressesManager, err := bam.NewBridgingAdressesManager(
		ctx,
		appConfig.CardanoChains,
		appConfig.BitcoinChains,
		appConfig.ChainIDConverter,
		bridgeSmartContract,
		logger,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create bridging addresses manager: %w", err)
	}

	bridgingAddressesCoordinator := bac.NewBridgingAddressesCoordinator(
		bridgingAddressesManager, cardanoIndexerDbs, appConfig.CardanoChains, appConfig.ChainIDConverter, logger)

	oracleConfig.BridgingAddressesManager = bridgingAddressesManager

	cardanoChainInfos := make(map[string]*oracleCommonChain.CardanoChainInfo, len(appConfig.CardanoChains))

	for _, cc := range appConfig.CardanoChains {
		info, err := oracleCommonChain.NewCardanoChainInfo(ctx, cc, db, logger.Named("cardano_chain_info_"+cc.ChainID))
		if err != nil {
			return nil, fmt.Errorf("failed to create cardano chain info for chainID: %s, err: %w", cc.ChainID, err)
		}

		cardanoChainInfos[cc.ChainID] = info
	}

	cardanoOracleObj, err := cardanoOracle.NewCardanoOracle(
		ctx, oracleDB, typeRegister, oracleConfig, cardanoChainInfos,
		oracleBridgeSmartContract, cardanoBridgeSubmitter, cardanoIndexerDbs,
		bridgingRequestStateManager, logger.Named("oracle_cardano"))
	if err != nil {
		return nil, fmt.Errorf("failed to create oracle_cardano. err %w", err)
	}

	var ethOracleObj *ethOracle.OracleImpl

	if len(appConfig.EthChains) > 0 {
		ethBridgeSubmitter := oracleCommonBridge.NewBridgeSubmitter(
			ctx, oracleBridgeSmartContract, logger.Named("bridge_submitter_eth"))

		ethOracleObj, err = ethOracle.NewEthOracle(
			ctx, oracleDB, typeRegister, oracleConfig, cardanoChainInfos,
			oracleBridgeSmartContract, ethBridgeSubmitter, ethIndexerDbs,
			bridgingRequestStateManager, logger.Named("oracle_eth"))
		if err != nil {
			return nil, fmt.Errorf("failed to create oracle_eth. err %w", err)
		}
	}

	var solanaOracleObj *solanaOracle.OracleImpl

	if len(appConfig.SolanaChains) > 0 {
		solanaBridgeSubmitter := oracleCommonBridge.NewBridgeSubmitter(
			ctx, oracleBridgeSmartContract, logger.Named("bridge_submitter_solana"))

		solanaOracleObj, err = solanaOracle.NewSolanaOracle(
			ctx, oracleDB, typeRegister, oracleConfig, cardanoChainInfos, oracleBridgeSmartContract,
			solanaBridgeSubmitter, logger.Named("oracle_solana"), solanaIndexerDbs, bridgingRequestStateManager)
		if err != nil {
			return nil, fmt.Errorf("failed to create oracle_solana. err %w", err)
		}
	}

	btc, err := buildBitcoinComponents(
		appConfig.Settings.DbsPath, appConfig, oracleConfig, batcherConfig, typeRegister,
		func(dbs map[string]btcIndexer.Database) (*bitcoinOracle.OracleImpl, error) {
			bitcoinBridgeSubmitter := oracleCommonBridge.NewBridgeSubmitter(
				ctx, oracleBridgeSmartContract, logger.Named("bridge_submitter_bitcoin"))

			return bitcoinOracle.NewBitcoinOracle(
				ctx, oracleDB, typeRegister, oracleConfig, cardanoChainInfos, oracleBridgeSmartContract,
				bitcoinBridgeSubmitter, logger.Named("oracle_bitcoin"), dbs, bridgingRequestStateManager)
		}, logger)
	if err != nil {
		return nil, err
	}

	btcIndexerDbs, bitcoinOracleObj := btc.dbs, btc.oracle

	logger.Info("Batcher configuration info", "address", wallet.GetAddress(), "bridge", appConfig.Bridge.NodeURL,
		"contract", appConfig.Bridge.SmartContractAddress, "dynamicTx", appConfig.Bridge.DynamicTx)

	batcherManager, err := batchermanager.NewBatcherManager(
		ctx, batcherConfig, secretsManager, bridgeSmartContract,
		cardanoIndexerDbs, ethIndexerDbs, solanaIndexerDbs,
		btc.batcherDbs,
		bridgingRequestStateManager, bridgingAddressesManager,
		bridgingAddressesCoordinator, logger.Named("batcher"))
	if err != nil {
		return nil, fmt.Errorf("failed to create batcher manager: %w", err)
	}

	relayerImitator, err := NewRelayerImitator(
		appConfig, bridgingRequestStateManager, bridgeSmartContract, relayerImitatorDB, logger.Named("relayer_imitator"))
	if err != nil {
		return nil, fmt.Errorf("failed to create RelayerImitator. err: %w", err)
	}

	var (
		apiObj      *api.APIImpl
		btcDeposits bitcoinDepositTrackers
	)

	btcBaseRates, failedBaseRates := bitcoinBaseRates(oracleConfig.BitcoinChains, btcIndexerDbs)
	for chainID, err := range failedBaseRates {
		logger.Warn("No base rate metric for the bitcoin chain", "chain", chainID, "err", err)
	}

	if shouldRunAPI {
		apiLogger, err := utils.NewAPILogger(appConfig)
		if err != nil {
			return nil, err
		}

		bitcoinChainsAPI, trackers, err := bitcoinChainsForAPI(
			ctx, appConfig.Settings.DbsPath, oracleConfig, btcIndexerDbs, apiLogger.Named("bitcoin"))
		if err != nil {
			return nil, fmt.Errorf("failed to prepare the bitcoin chains for the api: %w", err)
		}

		btcDeposits = trackers

		apiControllers := []apiCore.APIController{
			controllers.NewBridgingRequestStateController(
				bridgingRequestStateManager, appConfig.ChainIDConverter, apiLogger.Named("bridging_request_state_controller")),
			controllers.NewOracleStateController(
				appConfig, bridgingRequestStateManager, cardanoIndexerDbs, ethIndexerDbs, solanaIndexerDbs,
				bitcoinChainsAPI, getAddressesMap(oracleConfig), apiLogger.Named("oracle_state")),
			controllers.NewSettingsController(appConfig, apiLogger.Named("settings_controller")),
			controllers.NewBridgingAddressController(
				bridgingAddressesCoordinator, bridgingAddressesManager,
				*appConfig.ChainIDConverter, oracleConfig, apiLogger.Named("bridging_address_controller")),
		}

		apiObj, err = api.NewAPI(ctx, appConfig.APIConfig, apiControllers, apiLogger.Named("api"))
		if err != nil {
			return nil, fmt.Errorf("failed to create api: %w", err)
		}
	}

	created = true

	return &ValidatorComponentsImpl{
		ctx:               ctx,
		cancel:            cancel,
		shouldRunAPI:      shouldRunAPI,
		oracleDB:          oracleDB,
		db:                db,
		cardanoIndexerDbs: cardanoIndexerDbs,
		solanaIndexerDbs:  solanaIndexerDbs,
		bitcoinIndexerDbs: btcIndexerDbs,
		bitcoinDeposits:   btcDeposits,
		oracle:            cardanoOracleObj,
		ethOracle:         ethOracleObj,
		solanaOracle:      solanaOracleObj,
		bitcoinOracle:     bitcoinOracleObj,
		batcherManager:    batcherManager,
		relayerImitator:   relayerImitator,
		api:               apiObj,
		telemetry:         telemetry.NewTelemetry(appConfig.Telemetry, logger.Named("telemetry")),
		telemetryWorker: NewTelemetryWorker(
			ethHelper, cardanoIndexerDbs, ethIndexerDbs, solanaIndexerDbs,
			btcIndexerDbs.forTelemetry(), btcBaseRates, oracleConfig,
			appConfig.Telemetry.PullTime, logger.Named("telemetry_worker")),
		logger:                       logger,
		bridgingAddressesManager:     bridgingAddressesManager,
		bridgingAddressesCoordinator: bridgingAddressesCoordinator,
	}, nil
}

func (v *ValidatorComponentsImpl) Start() error {
	v.logger.Debug("Starting ValidatorComponents")

	err := v.oracle.Start()
	if err != nil {
		return fmt.Errorf("failed to start oracle_cardano. error: %w", err)
	}

	if v.ethOracle != nil {
		err = v.ethOracle.Start()
		if err != nil {
			return fmt.Errorf("failed to start oracle_eth. error: %w", err)
		}
	}

	if v.solanaOracle != nil {
		err = v.solanaOracle.Start()
		if err != nil {
			return fmt.Errorf("failed to start oracle_solana. error: %w", err)
		}
	}

	if v.bitcoinOracle != nil {
		err = v.bitcoinOracle.Start()
		if err != nil {
			return fmt.Errorf("failed to start oracle_bitcoin. error: %w", err)
		}
	}

	v.batcherManager.Start()

	if v.shouldRunAPI {
		v.goWorker(v.api.Start)

		for _, tracker := range v.bitcoinDeposits {
			v.goWorker(func() { tracker.Run(v.ctx) })
		}
	}

	v.goWorker(func() { v.relayerImitator.Start(v.ctx) })

	if v.telemetry.IsEnabled() {
		if err := v.telemetry.Start(); err != nil {
			return fmt.Errorf("failed to start telemetry. error: %w", err)
		}

		v.goWorker(func() { v.telemetryWorker.Start(v.ctx) })
	}

	v.logger.Debug("Started ValidatorComponents")

	return nil
}

// goWorker runs a component that reads the databases on its own goroutine, tracked by workers.
func (v *ValidatorComponentsImpl) goWorker(run func()) {
	v.workers.Add(1)

	go func() {
		defer v.workers.Done()

		run()
	}()
}

// stopConsumers cancels the context of the components and returns once the consumers of the databases
// that are not oracles (the API, the batchers, the relayer imitator and the telemetry worker) have
// stopped, so the databases can be closed. The oracles are disposed by Dispose itself.
func (v *ValidatorComponentsImpl) stopConsumers() []error {
	errs := make([]error, 0)

	if v.cancel != nil {
		v.cancel()
	}

	if v.shouldRunAPI {
		if err := v.api.Dispose(); err != nil {
			v.logger.Error("error while disposing api", "err", err)
			errs = append(errs, fmt.Errorf("error while disposing api. err: %w", err))
		}
	}

	v.workers.Wait()
	v.batcherManager.Wait()

	return errs
}

func (v *ValidatorComponentsImpl) Dispose() error {
	v.logger.Info("Disposing ValidatorComponents")

	errs := v.stopConsumers()

	for _, indexerDB := range v.cardanoIndexerDbs {
		err := indexerDB.Close()
		if err != nil {
			v.logger.Error("Failed to close cardano indexer db", "err", err)
			errs = append(errs, fmt.Errorf("failed to close cardano indexer db. err %w", err))
		}
	}

	for _, indexerDB := range v.solanaIndexerDbs {
		err := indexerDB.Close()
		if err != nil {
			v.logger.Error("Failed to close solana indexer db", "err", err)
			errs = append(errs, fmt.Errorf("failed to close solana indexer db. err %w", err))
		}
	}

	if err := v.oracle.Dispose(); err != nil {
		v.logger.Error("error while disposing oracle", "err", err)
		errs = append(errs, fmt.Errorf("error while disposing oracle. err: %w", err))
	}

	if v.ethOracle != nil {
		if err := v.ethOracle.Dispose(); err != nil {
			v.logger.Error("error while disposing oracle_eth", "err", err)
			errs = append(errs, fmt.Errorf("error while disposing oracle_eth. err: %w", err))
		}
	}

	if v.solanaOracle != nil {
		if err := v.solanaOracle.Dispose(); err != nil {
			v.logger.Error("error while disposing oracle_solana", "err", err)
			errs = append(errs, fmt.Errorf("error while disposing oracle_solana. err: %w", err))
		}
	}

	// the Bitcoin oracle's Dispose returns once nothing of it uses its databases any more; the
	// Bitcoin indexer databases are closed only after the API (which reads them) is disposed below
	if v.bitcoinOracle != nil {
		if err := v.bitcoinOracle.Dispose(); err != nil {
			v.logger.Error("error while disposing oracle_bitcoin", "err", err)
			errs = append(errs, fmt.Errorf("error while disposing oracle_bitcoin. err: %w", err))
		}
	}

	err := v.oracleDB.Close()
	if err != nil {
		v.logger.Error("Failed to close oracle db", "err", err)
		errs = append(errs, fmt.Errorf("failed to close oracle db. err %w", err))
	}

	if err := v.bitcoinDeposits.close(); err != nil {
		v.logger.Error("Failed to close bitcoin deposits dbs", "err", err)
		errs = append(errs, err)
	}

	if err := v.bitcoinIndexerDbs.close(); err != nil {
		v.logger.Error("Failed to close bitcoin indexer dbs", "err", err)
		errs = append(errs, err)
	}

	if err := v.db.Close(); err != nil {
		v.logger.Error("Failed to close validatorcomponents db", "err", err)
		errs = append(errs, fmt.Errorf("failed to close validatorcomponents db. err: %w", err))
	}

	// v.ctx is cancelled by now, which would make the server shutdown give up at once
	closeCtx, closeCancel := context.WithTimeout(context.WithoutCancel(v.ctx), telemetryCloseTimeout)
	defer closeCancel()

	if err := v.telemetry.Close(closeCtx); err != nil {
		v.logger.Error("Failed to close telemetry", "err", err)
		errs = append(errs, fmt.Errorf("failed to close telemetry. err: %w", err))
	}

	if len(errs) > 0 {
		return fmt.Errorf("errors while disposing validatorcomponents. errors: %w", errors.Join(errs...))
	}

	v.logger.Info("ValidatorComponents disposed")

	return nil
}

// prepareBitcoinChain fills in, defaults and validates the config of a registered Bitcoin chain.
// The network of the chain config must equal the one of the chain ids config (the one the address
// validation uses); a chain without a network in the chain ids config is refused as well, so the
// two sources can never disagree silently.
func prepareBitcoinChain(
	converter *common.ChainIDConverter, chainID string, cfg *oracleCommonCore.BitcoinChainConfig,
) error {
	cfg.ChainID = chainID
	cfg.ApplyDefaults()

	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid bitcoin config for chain %s: %w", chainID, err)
	}

	idsNetwork, ok := converter.BitcoinNetworks[chainID]
	if !ok {
		return fmt.Errorf("bitcoin chain %s has no valid bitcoinNetwork in the chain ids config", chainID)
	}

	cfgNetwork, err := cfg.ParsedNetwork()
	if err != nil {
		return fmt.Errorf("bitcoin chain %s: %w", chainID, err)
	}

	if cfgNetwork != idsNetwork {
		return fmt.Errorf("bitcoin chain %s: network %s in the chain config differs from %s in the chain ids config",
			chainID, cfgNetwork, idsNetwork)
	}

	return nil
}

func fixChainsInConfig(
	ctx context.Context,
	config *core.AppConfig,
	smartContract eth.IBridgeSmartContract,
	logger hclog.Logger,
) error {
	var allRegisteredChains []eth.Chain

	logger.Debug("Retrieving all registered chains...")

	err := common.RetryForever(ctx, 2*time.Second, func(ctxInner context.Context) (err error) {
		allRegisteredChains, err = smartContract.GetAllRegisteredChains(ctxInner)
		if err != nil {
			logger.Error("Failed to GetAllRegisteredChains while creating ValidatorComponents. Retrying...", "err", err)
		}

		return err
	})
	if err != nil {
		return fmt.Errorf("error while RetryForever of GetAllRegisteredChains. err: %w", err)
	}

	logger.Debug("done GetAllRegisteredChains", "allRegisteredChains", allRegisteredChains)

	cardanoChains := make(map[string]*oracleCommonCore.CardanoChainConfig)
	ethChains := make(map[string]*oracleCommonCore.EthChainConfig)
	solanaChains := make(map[string]*oracleCommonCore.SolanaChainConfig)
	bitcoinChains := make(map[string]*oracleCommonCore.BitcoinChainConfig)

	// handle config for oracles
	for _, regChain := range allRegisteredChains {
		chainID := config.ChainIDConverter.ToChainIDStr(regChain.Id)

		logger.Debug("Registered chain received", "chainID", chainID, "type", regChain.ChainType,
			"addr", regChain.AddressMultisig, "fee", regChain.AddressFeePayer)

		switch regChain.ChainType {
		case common.ChainTypeCardano:
			chainConfig, exists := config.CardanoChains[chainID]
			if !exists {
				logger.Warn("No configuration for registered chain", "chainID", chainID, "chainType", regChain.ChainType)

				continue
			}

			chainConfig.ChainID = chainID
			cardanoChains[chainID] = chainConfig
		case common.ChainTypeEVM:
			ethChainConfig, exists := config.EthChains[chainID]
			if !exists {
				logger.Warn("No configuration for registered chain", "chainID", chainID, "chainType", regChain.ChainType)

				continue
			}

			if !ethcommon.IsHexAddress(regChain.AddressMultisig) {
				return fmt.Errorf("invalid gateway address for chain %s: %s", chainID, regChain.AddressMultisig)
			}

			ethChainConfig.ChainID = chainID
			ethChainConfig.BridgingAddresses = oracleCommonCore.EthBridgingAddresses{
				BridgingAddress: regChain.AddressMultisig,
			}

			ethChains[chainID] = ethChainConfig
		case common.ChainTypeSolana:
			solanaChainConfig, exists := config.SolanaChains[chainID]
			if !exists {
				logger.Warn("No configuration for registered chain", "chainID", chainID, "chainType", regChain.ChainType)

				continue
			}

			solanaChainConfig.ChainID = chainID
			solanaChains[chainID] = solanaChainConfig
		case common.ChainTypeBitcoin:
			bitcoinChainConfig, exists := config.BitcoinChains[chainID]
			if !exists {
				logger.Warn("No configuration for registered chain", "chainID", chainID, "chainType", regChain.ChainType)

				continue
			}

			if err := prepareBitcoinChain(config.ChainIDConverter, chainID, bitcoinChainConfig); err != nil {
				return err
			}

			bitcoinChains[chainID] = bitcoinChainConfig
		default:
			logger.Debug("Do not know how to handle chain type", "chainID", chainID, "type", regChain.ChainType)
		}
	}

	config.CardanoChains = cardanoChains
	config.EthChains = ethChains
	config.SolanaChains = solanaChains
	config.BitcoinChains = bitcoinChains

	return nil
}

func getAddressesMap(appConfig *oracleCommonCore.AppConfig) map[string][]string {
	result := make(map[string][]string, len(appConfig.CardanoChains))

	for chainID := range appConfig.CardanoChains {
		result[chainID] = append(appConfig.GetBridgingMultisigAddresses(chainID), appConfig.GetFeeMultisigAddress(chainID))
	}

	return result
}
