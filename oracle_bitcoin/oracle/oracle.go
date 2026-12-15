package oracle

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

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

// syncWaitLogInterval is how often the oracle logs the chains whose indexer has not synced yet
// while it waits to start processing.
const syncWaitLogInterval = time.Minute

type OracleImpl struct {
	// ctx is derived from the context passed to NewBitcoinOracle; every component of the oracle runs
	// on it, and cancel stops them all (on a fatal indexer error or on Dispose).
	ctx       context.Context
	cancel    context.CancelFunc
	errorCh   chan error
	fatalOnce sync.Once
	// syncedCh is closed once every chain's indexer has synced cleanly with its node; it is the
	// observers' hand-over gate. workers tracks startProcessingWhenSynced and the components it
	// starts; Dispose waits for them, since the caller closes the databases after Dispose.
	syncedCh                 chan struct{}
	syncWaitLogInterval      time.Duration // syncWaitLogInterval; tests shorten it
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
// closes them after Dispose. The oracle stops itself on a fatal indexer error and reports it on
// ErrorCh.
func NewBitcoinOracle(
	ctx context.Context,
	boltDB *bbolt.DB,
	typeRegister common.TypeRegister,
	appConfig *oCore.AppConfig,
	cardanoChainInfos map[string]*oChain.CardanoChainInfo,
	oracleBridgeSC eth.IOracleBridgeSmartContract,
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

	// every component runs on the oracle's own context, so a fatal indexer error stops them all
	ctx, cancel := context.WithCancel(ctx)

	built := false

	defer func() {
		if !built {
			cancel()
		}
	}()

	db := &databaseaccess.BBoltDatabase{}
	db.Init(boltDB, appConfig, typeRegister)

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

	// the indexer view of every chain: a stored tx is claimed only while it is confirmed there
	txViews := make(map[string]btctxprocessor.ConfirmedTxView, len(indexerDbs))
	for chainID, indexerDB := range indexerDbs {
		txViews[chainID] = indexerDB
	}

	bitcoinStateProcessor, err := btctxprocessor.NewBtcStateProcessor(
		ctx,
		appConfig,
		db,
		txProcessors,
		txViews,
		logger.Named("bitcoin_state_processor"),
	)
	if err != nil {
		return nil, err
	}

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
		)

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

	return newOracle(ctx, cancel, appConfig, bitcoinTxsProcessor, expectedTxsFetcher,
		bitcoinChainObservers, confirmedBlockSubmitters, logger), nil
}

func newOracle(
	ctx context.Context,
	cancel context.CancelFunc,
	appConfig *oCore.AppConfig,
	txsProcessor oCore.TxsProcessor,
	expectedTxsFetcher oCore.ExpectedTxsFetcher,
	observers []core.BitcoinChainObserver,
	submitters []core.ConfirmedBlocksSubmitter,
	logger hclog.Logger,
) *OracleImpl {
	return &OracleImpl{
		ctx:                      ctx,
		cancel:                   cancel,
		errorCh:                  make(chan error, 1),
		syncedCh:                 make(chan struct{}),
		syncWaitLogInterval:      syncWaitLogInterval,
		appConfig:                appConfig,
		bitcoinChainObservers:    observers,
		confirmedBlockSubmitters: submitters,
		logger:                   logger,
		bitcoinTxsProcessor:      txsProcessor,
		expectedTxsFetcher:       expectedTxsFetcher,
	}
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

// Start starts the chain observers. The tx processor, the expected txs fetcher and the confirmed
// blocks submitters start, and the observers hand confirmed txs over, only once every chain's
// indexer has synced cleanly with its node (see startProcessingWhenSynced); Start does not wait
// for that.
func (o *OracleImpl) Start() error {
	o.logger.Debug("Starting BitcoinOracle")

	for _, bitcoinChainObserver := range o.bitcoinChainObservers {
		bitcoinChainObserver.SetFatalErrorHook(o.stopOnFatalError)
		bitcoinChainObserver.SetHandOverGate(o.syncedCh)

		if err := bitcoinChainObserver.Start(); err != nil {
			return fmt.Errorf("failed to start bitcoin chain observer for %s: %w",
				bitcoinChainObserver.GetConfig().ChainID, err)
		}
	}

	// added here, before the goroutine, so a Dispose after Start waits for it
	o.workers.Add(1)

	go o.startProcessingWhenSynced()

	o.logger.Debug("Started BitcoinOracle")

	return nil
}

// startProcessingWhenSynced waits until the indexer of every chain has synced cleanly with its node,
// then lets the observers hand confirmed txs over and starts the tx processor, the expected txs
// fetcher and the confirmed blocks submitters.
//
// The stored state may be stale after a restart that follows a fatal indexer error (a deep reorg):
// the unprocessed txs and the confirmed blocks may belong to a replaced chain. A clean sync checks
// the stored state against the node first, and finds the deep reorg again if it persists. In that
// case the oracle stops before anything was processed or submitted, and an operator has to step in
// (re-index). There is no persisted halt marker: a clean sync is the condition to go on. When a
// node is unreachable, processing waits, and the chains not synced yet are logged every
// syncWaitLogInterval.
//
// A re-index keeps the oracle database: the txs it stored from the blocks a deep reorg replaced
// are still unprocessed. The state processor claims a tx row only while the indexer confirms the
// tx at the row's height. A tx whose block was replaced is never invalidated (the reorg may only
// have moved it): it stays unprocessed and unclaimed, with a critical alert, until the indexer
// confirms it again. A deposit the reorg double-spent therefore stays unprocessed for good, as
// does a tx below the start of the re-index: an operator reviews and retires them.
func (o *OracleImpl) startProcessingWhenSynced() {
	defer o.workers.Done()

	ticker := time.NewTicker(o.syncWaitLogInterval)
	defer ticker.Stop()

	for {
		waiting := o.notSyncedObservers()
		if len(waiting) == 0 {
			break
		}

		select {
		case <-o.ctx.Done():
			return
		case <-waiting[0].Synced():
		case <-ticker.C:
			chainIDs := make([]string, 0, len(waiting))
			for _, observer := range waiting {
				chainIDs = append(chainIDs, observer.GetConfig().ChainID)
			}

			o.logger.Warn("Waiting for the first clean sync of the bitcoin indexers before processing",
				"chains", chainIDs)
		}
	}

	if o.ctx.Err() != nil {
		return
	}

	o.logger.Info("Every bitcoin indexer synced with its node, starting the bitcoin oracle's processing")

	close(o.syncedCh)

	o.goWorker(o.bitcoinTxsProcessor.Start)
	o.goWorker(o.expectedTxsFetcher.Start)

	for _, cbs := range o.confirmedBlockSubmitters {
		o.goWorker(func() { cbs.Run(o.ctx) })
	}
}

// goWorker runs a component on its own goroutine, tracked by workers. It is called while
// startProcessingWhenSynced still holds its own count, so the counter never drops to zero between
// two components and a concurrent Dispose waits for all of them.
func (o *OracleImpl) goWorker(run func()) {
	o.workers.Add(1)

	go func() {
		defer o.workers.Done()

		run()
	}()
}

// notSyncedObservers returns the observers whose indexer has not synced cleanly yet.
func (o *OracleImpl) notSyncedObservers() []core.BitcoinChainObserver {
	waiting := make([]core.BitcoinChainObserver, 0, len(o.bitcoinChainObservers))

	for _, bitcoinChainObserver := range o.bitcoinChainObservers {
		select {
		case <-bitcoinChainObserver.Synced():
		default:
			waiting = append(waiting, bitcoinChainObserver)
		}
	}

	return waiting
}

// ErrorCh implements core.Oracle.
func (o *OracleImpl) ErrorCh() <-chan error {
	return o.errorCh
}

// stopOnFatalError stops the whole oracle when the indexer of a chain stopped with a fatal error:
// the confirmed view the oracle works from may be wrong, so it must not process txs nor submit
// blocks any more. Cancelling the context stops the tx processor, the expected txs fetcher, the
// confirmed blocks submitters and the observers' hand-over; a call one of them is already making
// (a claims or blocks submission, a hand-over in the receiver) may still complete. Every
// observer is then disposed, which closes its syncer.
//
// The first fatal error goes to ErrorCh for the owner of the oracle; later ones are only logged. A
// fatal error that comes after a shutdown (Dispose or the parent context) is not reported: the
// oracle was stopping anyway.
func (o *OracleImpl) stopOnFatalError(chainID string, err error) {
	shutdown := o.ctx.Err() != nil // only Dispose, the parent context or this method cancel it
	first := false

	o.fatalOnce.Do(func() {
		first = true

		if shutdown {
			o.logger.Warn("A bitcoin indexer stopped with a fatal error during the oracle's shutdown",
				"chainID", chainID, "err", err)

			return
		}

		o.logger.Error("CRITICAL ALERT: stopping the bitcoin oracle after a fatal indexer error",
			"alert", "critical", "chainID", chainID, "err", err)

		o.cancel()

		// the buffer of one never blocks this single send
		o.errorCh <- fmt.Errorf("bitcoin indexer of chain %s stopped with a fatal error: %w", chainID, err)

		// close every chain's syncer; not on the caller's goroutine, which is an observer's watch
		go func() { _ = o.disposeObservers() }()
	})

	if !first {
		o.logger.Error("The bitcoin oracle is already stopped, fatal error from another indexer",
			"alert", "critical", "chainID", chainID, "err", err)
	}
}

// Dispose stops the oracle and returns once nothing of it uses the databases any more: the
// observers are disposed, and the tx processor, the expected txs fetcher and the confirmed blocks
// submitters have returned (a call one of them was making when the context was cancelled
// completes first). Call it once Start has returned. The fatal stop does not wait for the
// components: it runs on an observer's goroutine.
func (o *OracleImpl) Dispose() error {
	// stop the processor, the expected txs fetcher and the block submitters; a no-op after a fatal
	// stop
	o.cancel()

	err := o.disposeObservers()

	// none of the workers calls Dispose or waits for its caller, so this cannot deadlock
	o.workers.Wait()

	return err
}

// disposeObservers disposes every chain observer; disposing one twice is a no-op.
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
