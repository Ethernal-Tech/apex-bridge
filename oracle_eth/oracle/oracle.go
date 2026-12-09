package oracle

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	oChain "github.com/Ethernal-Tech/apex-bridge/oracle_common/chain"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	txsprocessor "github.com/Ethernal-Tech/apex-bridge/oracle_common/processor/txs_processor"
	oUtils "github.com/Ethernal-Tech/apex-bridge/oracle_common/utils"
	"github.com/Ethernal-Tech/apex-bridge/oracle_eth/bridge"
	eth_chain "github.com/Ethernal-Tech/apex-bridge/oracle_eth/chain"
	"github.com/Ethernal-Tech/apex-bridge/oracle_eth/core"
	databaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_eth/database_access"
	failedtxprocessors "github.com/Ethernal-Tech/apex-bridge/oracle_eth/processor/tx_processors/failed"
	successtxprocessors "github.com/Ethernal-Tech/apex-bridge/oracle_eth/processor/tx_processors/success"
	ethtxsprocessor "github.com/Ethernal-Tech/apex-bridge/oracle_eth/processor/txs_processor"
	eventTrackerStore "github.com/Ethernal-Tech/blockchain-event-tracker/store"
	"github.com/hashicorp/go-hclog"
	"go.etcd.io/bbolt"
)

const (
	MainComponentName = "oracle_eth"
)

type OracleImpl struct {
	ctx                      context.Context
	appConfig                *oCore.AppConfig
	ethTxsProcessor          oCore.TxsProcessor
	expectedTxsFetcher       oCore.ExpectedTxsFetcher
	ethChainObservers        []core.EthChainObserver
	confirmedBlockSubmitters []oCore.ConfirmedBlocksSubmitter
	db                       core.Database
	logger                   hclog.Logger
}

var _ core.Oracle = (*OracleImpl)(nil)

func NewEthOracle(
	ctx context.Context,
	boltDB *bbolt.DB,
	typeRegister common.TypeRegister,
	appConfig *oCore.AppConfig,
	cardanoChainInfos map[string]*oChain.CardanoChainInfo,
	receiverCheckers oUtils.ReceiverCheckers,
	oracleBridgeSC eth.IOracleBridgeSmartContract,
	bridgeSubmitter oCore.BridgeSubmitter,
	indexerDbs map[string]eventTrackerStore.EventTrackerStore,
	bridgingRequestStateUpdater common.BridgingRequestStateUpdater,
	logger hclog.Logger,
) (*OracleImpl, error) {
	db := &databaseaccess.BBoltDatabase{}
	db.Init(boltDB, appConfig, typeRegister)

	bridgeDataFetcher := bridge.NewEthBridgeDataFetcher(
		ctx, oracleBridgeSC, logger.Named("eth_bridge_data_fetcher"))

	expectedTxsFetcher := bridge.NewExpectedTxsFetcher(
		ctx, bridgeDataFetcher, appConfig, db, logger.Named("eth_expected_txs_fetcher"))

	var (
		refundRequestProcessor core.EthTxSuccessRefundProcessor = successtxprocessors.NewRefundDisabledProcessor()
		successProcessors                                       = []core.EthTxSuccessProcessor{}
	)

	if appConfig.RefundEnabled {
		if appConfig.RunMode == common.ReactorMode {
			refundRequestProcessor = successtxprocessors.NewRefundRequestProcessor(logger)
		} else {
			refundRequestProcessor = successtxprocessors.NewRefundRequestProcessorSkyline(logger)
		}

		successProcessors = append(successProcessors, refundRequestProcessor)
	}

	successProcessors = append(successProcessors,
		successtxprocessors.NewEthBatchExecutedProcessor(logger),
		successtxprocessors.NewHotWalletIncrementProcessor(logger),
	)

	if appConfig.RunMode == common.ReactorMode {
		successProcessors = append(successProcessors,
			successtxprocessors.NewEthBridgingRequestedProcessor(refundRequestProcessor, logger))
	} else {
		successProcessors = append(successProcessors,
			successtxprocessors.NewEthBridgingRequestedProcessorSkyline(
				refundRequestProcessor, logger, cardanoChainInfos, receiverCheckers))
	}

	txProcessors := ethtxsprocessor.NewTxProcessorsCollection(
		successProcessors,
		[]core.EthTxFailedProcessor{
			failedtxprocessors.NewEthBatchExecutionFailedProcessor(logger),
		},
	)

	txsProcessorLogger := logger.Named("eth_txs_processor")

	ethTxsReceiver := ethtxsprocessor.NewEthTxsReceiverImpl(
		appConfig, db, txProcessors, bridgingRequestStateUpdater, txsProcessorLogger)

	ethStateProcessor := ethtxsprocessor.NewEthStateProcessor(
		ctx, appConfig, db, txProcessors,
		indexerDbs, txsProcessorLogger,
	)

	ethTxsProcessor := txsprocessor.NewTxsProcessorImpl(
		ctx, appConfig, ethStateProcessor, bridgeDataFetcher, bridgeSubmitter,
		bridgingRequestStateUpdater, txsProcessorLogger)

	ethChainObservers := make([]core.EthChainObserver, 0, len(appConfig.EthChains))
	confirmedBlockSubmitters := make([]oCore.ConfirmedBlocksSubmitter, 0, len(appConfig.EthChains))

	for _, ethChainConfig := range appConfig.EthChains {
		indexerDB := indexerDbs[ethChainConfig.ChainID]

		cbs, err := bridge.NewConfirmedBlocksSubmitter(
			bridgeSubmitter, appConfig, db, indexerDB, ethChainConfig.ChainID, logger)
		if err != nil {
			return nil, fmt.Errorf("failed to create evm block submitter for `%s`: %w", ethChainConfig.ChainID, err)
		}

		confirmedBlockSubmitters = append(confirmedBlockSubmitters, cbs)

		indexerLogger, err := oUtils.NewIndexerLogger(
			appConfig.Settings.Logger, ethChainConfig.ChainID, logger)
		if err != nil {
			return nil, err
		}

		eco, err := eth_chain.NewEthChainObserver(
			ethChainConfig, ethTxsReceiver, db, indexerDB,
			indexerLogger.Named("eth_indexer_"+ethChainConfig.ChainID),
			logger.Named("eth_chain_observer_"+ethChainConfig.ChainID))
		if err != nil {
			return nil, fmt.Errorf("failed to create eth chain observer for `%s`: %w", ethChainConfig.ChainID, err)
		}

		ethChainObservers = append(ethChainObservers, eco)
	}

	return &OracleImpl{
		ctx:                      ctx,
		appConfig:                appConfig,
		ethTxsProcessor:          ethTxsProcessor,
		expectedTxsFetcher:       expectedTxsFetcher,
		ethChainObservers:        ethChainObservers,
		confirmedBlockSubmitters: confirmedBlockSubmitters,
		db:                       db,
		logger:                   logger,
	}, nil
}

func (o *OracleImpl) Start() error {
	o.logger.Debug("Starting EthOracle")

	go o.ethTxsProcessor.Start()
	go o.expectedTxsFetcher.Start()

	for _, cbs := range o.confirmedBlockSubmitters {
		cbs.Start(o.ctx)
	}

	for _, eco := range o.ethChainObservers {
		err := eco.Start()
		if err != nil {
			return fmt.Errorf("failed to start eth observer for %s: %w", eco.GetConfig().ChainID, err)
		}
	}

	o.logger.Debug("Started EthOracle")

	return nil
}

func (o *OracleImpl) Dispose() error {
	var (
		wg   sync.WaitGroup
		lock sync.Mutex
		errs = make([]error, 0)
	)

	// observers are disposed in parallel, since each one waits for its tracker to stop
	for _, eco := range o.ethChainObservers {
		wg.Add(1)

		go func(eco core.EthChainObserver) {
			defer wg.Done()

			err := eco.Dispose()
			if err != nil {
				chainID := eco.GetConfig().ChainID

				o.logger.Error("error while disposing eth chain observer", "chainId", chainID, "err", err)

				lock.Lock()
				errs = append(errs, fmt.Errorf("error while disposing eth chain observer. chainId: %v, err: %w",
					chainID, err))
				lock.Unlock()
			}
		}(eco)
	}

	wg.Wait()

	if len(errs) > 0 {
		return fmt.Errorf("errors while disposing oracle_eth. errors: %w", errors.Join(errs...))
	}

	return nil
}
