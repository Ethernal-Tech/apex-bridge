package oracle

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/bridge"
	btc_chain "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/chain"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	databaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/database_access"
	failedtxprocessors "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/processor/tx_processors/failed"
	successtxprocessors "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/processor/tx_processors/success"
	btctxprocessor "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/processor/txs_processor"
	oChain "github.com/Ethernal-Tech/apex-bridge/oracle_common/chain"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	txsprocessor "github.com/Ethernal-Tech/apex-bridge/oracle_common/processor/txs_processor"
	oUtils "github.com/Ethernal-Tech/apex-bridge/oracle_common/utils"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/hashicorp/go-hclog"
	"go.etcd.io/bbolt"
)

type OracleImpl struct {
	// ctx is derived from the context passed to NewBitcoinOracle; every component of the oracle runs
	// on it, and Dispose cancels it. workers tracks the tx processor, the expected txs fetcher and
	// the confirmed blocks submitters; Dispose waits for them, since the caller closes the databases
	// after Dispose.
	ctx                      context.Context
	cancel                   context.CancelFunc
	workers                  sync.WaitGroup
	appConfig                *oCore.AppConfig
	bitcoinTxsProcessor      oCore.TxsProcessor
	expectedTxsFetcher       oCore.ExpectedTxsFetcher
	bitcoinChainObservers    []core.BitcoinChainObserver
	confirmedBlockSubmitters []core.ConfirmedBlocksSubmitter
	logger                   hclog.Logger
}

var _ core.Oracle = (*OracleImpl)(nil)

// NewBitcoinOracle builds the oracle of the Bitcoin chains of the app config. indexerDbs holds the
// open indexer database of every chain; the caller owns them (the batcher reads the same ones) and
// closes them after Dispose.
func NewBitcoinOracle(
	ctx context.Context,
	boltDB *bbolt.DB,
	typeRegister common.TypeRegister,
	appConfig *oCore.AppConfig,
	cardanoChainInfos map[string]*oChain.CardanoChainInfo,
	oracleBridgeSC eth.IOracleBridgeSmartContract,
	claimVotes eth.IClaimVotesReader,
	bridgeSubmitter oCore.BridgeSubmitter,
	logger hclog.Logger,
	indexerDbs map[string]indexer.Database,
	bridgingRequestStateUpdater common.BridgingRequestStateUpdater,
) (*OracleImpl, error) {
	// the oracle refuses to start with a chain whose per transfer cap is not set
	for _, chainConfig := range appConfig.BitcoinChains {
		if err := chainConfig.ValidateOracleSettings(); err != nil {
			return nil, err
		}
	}

	// the components run on the oracle's own context: Dispose cancels it, then waits for them
	ctx, cancel := context.WithCancel(ctx)
	built := false

	defer func() {
		if !built {
			cancel()
		}
	}()

	db := &databaseaccess.BBoltDatabase{}
	db.Init(boltDB, appConfig, typeRegister)

	// the txid of a spend for an older settled batch is verified through the claim votes of the bridge;
	// without the reader (the contract addresses are not configured) it is not verified
	var settledTxVerifier core.SettledTxVerifier

	if claimVotes != nil {
		settledTxVerifier = bridge.NewClaimVotesVerifier(ctx, claimVotes, appConfig.ChainIDConverter)
	} else {
		logger.Warn("No claim votes reader: the txid of a spend for an older settled batch is not verified")
	}

	bridgeDataFetcher := bridge.NewBitcoinBridgeDataFetcher(
		ctx, oracleBridgeSC, logger.Named("bitcoin_bridge_data_fetcher"))

	expectedTxsFetcher := bridge.NewExpectedTxsFetcher(
		ctx, bridgeDataFetcher, appConfig, db, logger.Named("bitcoin_expected_txs_fetcher"))

	var (
		refundRequestProcessor core.BitcoinTxSuccessRefundProcessor = successtxprocessors.NewRefundDisabledProcessor()

		successProcessors = []core.BitcoinTxSuccessProcessor{}
	)

	if appConfig.RefundEnabled {
		refundRequestProcessor = successtxprocessors.NewRefundRequestProcessor(logger)
		successProcessors = append(successProcessors, refundRequestProcessor)
	}

	successProcessors = append(successProcessors,
		successtxprocessors.NewBitcoinBatchExecutedProcessor(logger),
		failedtxprocessors.NewBitcoinBatchExecutionFailedProcessor(logger),
		successtxprocessors.NewBitcoinHotWalletIncrementProcessor(logger),
		successtxprocessors.NewBitcoinBridgingRequestedProcessor(refundRequestProcessor, logger, cardanoChainInfos),
	)

	txProcessors := btctxprocessor.NewTxProcessorsCollection(successProcessors)

	bitcoinStateProcessor := btctxprocessor.NewBtcStateProcessor(
		ctx,
		appConfig,
		db,
		txProcessors,
		logger.Named("bitcoin_state_processor"),
	)

	bitcoinTxsProcessor := txsprocessor.NewTxsProcessorImpl(
		ctx,
		appConfig,
		bitcoinStateProcessor,
		bridgeDataFetcher,
		bridgeSubmitter,
		bridgingRequestStateUpdater,
		logger.Named("bitcoin_txs_processor"),
	)

	bitcoinChainObservers := make([]core.BitcoinChainObserver, 0, len(appConfig.BitcoinChains))
	confirmedBlockSubmitters := make([]core.ConfirmedBlocksSubmitter, 0, len(appConfig.BitcoinChains))

	for _, bitcoinChainConfig := range appConfig.BitcoinChains {
		chainID := bitcoinChainConfig.ChainID

		indexerDB := indexerDbs[chainID]
		if indexerDB == nil {
			return nil, fmt.Errorf("no indexer database for bitcoin chain `%s`", chainID)
		}

		cbs, err := bridge.NewConfirmedBlocksSubmitter(
			bridgeSubmitter, appConfig, db, indexerDB, chainID, logger)
		if err != nil {
			return nil, fmt.Errorf("failed to create bitcoin block submitter for `%s`: %w", chainID, err)
		}

		confirmedBlockSubmitters = append(confirmedBlockSubmitters, cbs)

		indexerLogger, err := oUtils.NewIndexerLogger(appConfig.Settings.Logger, chainID, logger)
		if err != nil {
			return nil, err
		}

		// the bridging addresses and the fee address of the chain
		addressesOfInterest := append(
			append([]string(nil), appConfig.GetBridgingMultisigAddresses(chainID)...),
			appConfig.GetFeeMultisigAddress(chainID),
		)

		// one receiver per chain: it reads the tx store of the chain's indexer to recognise a spend of
		// bridge funds by its outpoint
		bitcoinTxsReceiver := btctxprocessor.NewBtcTxsReceiver(
			appConfig,
			db,
			txProcessors,
			bridgingRequestStateUpdater,
			bridgeDataFetcher,
			indexerDB,
			logger.Named("bitcoin_txs_receiver_"+chainID),
		).WithSettledTxVerifier(settledTxVerifier)

		bitcoinChainObserver, err := btc_chain.NewBitcoinChainObserver(
			ctx,
			bitcoinChainConfig,
			compact(addressesOfInterest),
			bitcoinTxsReceiver,
			indexerDB,
			indexerLogger.Named("bitcoin_indexer_"+chainID),
			logger.Named("bitcoin_chain_observer_"+chainID),
		)
		if err != nil {
			return nil, err
		}

		staleMonitor := btctxprocessor.NewStaleExpectedTxsMonitor(
			db, bitcoinChainConfig, logger.Named("bitcoin_oracle_"+chainID))
		bitcoinChainObserver.SetBlockHook(func(chainID string, height int64) {
			staleMonitor.OnConfirmedBlock(chainID, height)
		})

		bitcoinChainObservers = append(bitcoinChainObservers, bitcoinChainObserver)
	}

	built = true

	return &OracleImpl{
		ctx:                      ctx,
		cancel:                   cancel,
		appConfig:                appConfig,
		bitcoinChainObservers:    bitcoinChainObservers,
		confirmedBlockSubmitters: confirmedBlockSubmitters,
		logger:                   logger,
		bitcoinTxsProcessor:      bitcoinTxsProcessor,
		expectedTxsFetcher:       expectedTxsFetcher,
	}, nil
}

func compact(addrs []string) []string {
	result := make([]string, 0, len(addrs))

	for _, addr := range addrs {
		if addr != "" {
			result = append(result, addr)
		}
	}

	return result
}

func (o *OracleImpl) Start() error {
	o.logger.Debug("Starting BitcoinOracle")

	o.goWorker(o.bitcoinTxsProcessor.Start)
	o.goWorker(o.expectedTxsFetcher.Start)

	for _, cbs := range o.confirmedBlockSubmitters {
		o.goWorker(func() { cbs.Run(o.ctx) })
	}

	for _, bitcoinChainObserver := range o.bitcoinChainObservers {
		if err := bitcoinChainObserver.Start(); err != nil {
			return fmt.Errorf("failed to start bitcoin chain observer for %s: %w",
				bitcoinChainObserver.GetConfig().ChainID, err)
		}
	}

	o.logger.Debug("Started BitcoinOracle")

	return nil
}

// goWorker runs a component on its own goroutine, tracked by workers (added before the goroutine
// starts, so a Dispose after Start waits for it).
func (o *OracleImpl) goWorker(run func()) {
	o.workers.Add(1)

	go func() {
		defer o.workers.Done()

		run()
	}()
}

// Dispose stops the oracle and returns once nothing of it uses the databases any more: the
// components stop on the cancelled context, the observers are disposed (each waits for its
// watchdog), and the tx processor, the expected txs fetcher and the confirmed blocks submitters have
// returned (a call one of them was making completes first). Call it once Start has returned.
func (o *OracleImpl) Dispose() error {
	o.cancel()

	err := o.disposeObservers()

	// no worker calls Dispose or waits for its caller, so this cannot deadlock
	o.workers.Wait()

	return err
}

// disposeObservers disposes every chain observer.
func (o *OracleImpl) disposeObservers() error {
	errs := make([]error, 0)

	for _, bitcoinChainObserver := range o.bitcoinChainObservers {
		if err := bitcoinChainObserver.Dispose(); err != nil {
			chainID := bitcoinChainObserver.GetConfig().ChainID

			o.logger.Error("error while disposing bitcoin chain observer", "chainId", chainID, "err", err)
			errs = append(errs,
				fmt.Errorf("error while disposing bitcoin chain observer. chainId: %v, err: %w", chainID, err))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("errors while disposing oracle_bitcoin. errors: %w", errors.Join(errs...))
	}

	return nil
}
