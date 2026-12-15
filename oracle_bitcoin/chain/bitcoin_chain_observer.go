package chain

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/hashicorp/go-hclog"
)

const (
	syncerStartRetryDelay = 5 * time.Second
	// outboxHandOverChunk is the number of txs handed to the receiver at a time: the hand-over
	// stops between two chunks when the owner stops.
	outboxHandOverChunk = 100
)

// nodeSource is the node the indexer follows. *provider.BitcoindClient implements it.
type nodeSource = indexer.ChainSource

// blockSyncer is the part of *indexer.BlockSyncer the observer drives; tests replace it.
type blockSyncer interface {
	Sync() error
	Close() error
	ErrorCh() <-chan error
	AlertCh() <-chan error
}

var _ blockSyncer = (*indexer.BlockSyncer)(nil)

// indexerHandler is what the syncer uses of *indexer.BlockIndexer, its optional interfaces
// included: the syncer finds those by type assertion, so firstSyncHandler must keep them all.
type indexerHandler interface {
	indexer.BlockSyncerHandler
	indexer.AnchorHeighter
	indexer.AlertReceiver
	indexer.IdleRetrier
}

var _ indexerHandler = (*indexer.BlockIndexer)(nil)

// firstSyncHandler tells when a sync pass reaches the node's best block with no error. A pass
// first finds where the node's chain leaves the stored one and rolls back to it (a deep reorg is
// fatal there), and only then rolls forward. So reaching the tip means the stored state has been
// checked against the node. The syncer reaches the tip either with the RollForward of the node's
// best block or, when that block is already delivered, with RetryMissing; both are the last step
// of a pass that succeeds.
type firstSyncHandler struct {
	indexerHandler
	onSynced func()
}

// the syncer finds these by type assertion; the wrapper must keep them
var (
	_ indexer.BlockSyncerHandler = (*firstSyncHandler)(nil)
	_ indexer.AnchorHeighter     = (*firstSyncHandler)(nil)
	_ indexer.AlertReceiver      = (*firstSyncHandler)(nil)
	_ indexer.IdleRetrier        = (*firstSyncHandler)(nil)
)

func (h *firstSyncHandler) RollForward(header indexer.BlockHeader, retriever indexer.BlockRetriever) error {
	if err := h.indexerHandler.RollForward(header, retriever); err != nil {
		return err
	}

	// the tip is unknown (negative) before the syncer has asked the node for it
	if hinter, ok := retriever.(indexer.TipHinter); ok {
		if tip := hinter.NodeTipHeight(); tip >= 0 && header.Height >= tip {
			h.onSynced()
		}
	}

	return nil
}

func (h *firstSyncHandler) RetryMissing(retriever indexer.BlockRetriever) {
	h.indexerHandler.RetryMissing(retriever)
	h.onSynced()
}

// BitcoinChainObserverImpl runs the bitcoin-infrastructure indexer on the bridging and fee
// addresses of a chain and hands every confirmed tx to the txs receiver. A watchdog restarts the
// indexer when it stops making progress. The indexer database is owned by the caller (the batcher
// reads it too), so the observer never closes it.
type BitcoinChainObserverImpl struct {
	ctx                 context.Context
	config              *oCore.BitcoinChainConfig
	addressesOfInterest []string
	indexerDB           indexer.Database
	txsReceiver         core.BitcoinTxsReceiver
	indexerLogger       hclog.Logger
	logger              hclog.Logger

	blockHook func(chainID string, confirmedHeight int64)
	fatalHook func(chainID string, err error)
	// handOverGate, when set, holds back the hand-over of confirmed txs until it is closed.
	handOverGate <-chan struct{}

	// newSource and newSyncer build the node client and the syncer; tests replace them.
	newSource func() (nodeSource, error)
	newSyncer func() (blockSyncer, error)
	// syncerRetryDelay and handOverChunk are syncerStartRetryDelay and outboxHandOverChunk; tests
	// shorten them.
	syncerRetryDelay time.Duration
	handOverChunk    int

	syncedCh   chan struct{}
	syncedOnce sync.Once

	outboxMu sync.Mutex
	// background tracks watch and the hand-over started when the gate opens; Dispose waits for
	// them, since the caller closes the databases after Dispose.
	background sync.WaitGroup
	// cancel cancels ctx, which is derived from the owner's context: Dispose stops a node call in
	// progress with it.
	cancel context.CancelFunc

	mu     sync.Mutex
	source nodeSource
	syncer blockSyncer
	// stopStart retires the current syncer: a retry of its Sync stops (see startSyncer).
	stopStart context.CancelFunc
	disposed  bool
	closedCh  chan struct{}
	// lastHeight is the latest confirmed height the watchdog saw.
	lastHeight int64
}

var _ core.BitcoinChainObserver = (*BitcoinChainObserverImpl)(nil)

func NewBitcoinChainObserver(
	ctx context.Context,
	config *oCore.BitcoinChainConfig,
	addressesOfInterest []string,
	txsReceiver core.BitcoinTxsReceiver,
	indexerDB indexer.Database,
	indexerLogger hclog.Logger,
	logger hclog.Logger,
) (*BitcoinChainObserverImpl, error) {
	if _, err := btccommon.ParseNetwork(config.Network); err != nil {
		return nil, fmt.Errorf("chain %s: %w", config.ChainID, err)
	}

	if len(addressesOfInterest) == 0 {
		return nil, fmt.Errorf("chain %s: no addresses of interest", config.ChainID)
	}

	ctx, cancel := context.WithCancel(ctx)

	bo := &BitcoinChainObserverImpl{
		ctx:                 ctx,
		cancel:              cancel,
		config:              config,
		addressesOfInterest: addressesOfInterest,
		indexerDB:           indexerDB,
		txsReceiver:         txsReceiver,
		indexerLogger:       indexerLogger,
		logger:              logger,
		closedCh:            make(chan struct{}),
		syncedCh:            make(chan struct{}),
		lastHeight:          int64(indexer.BeforeGenesisHeight),
		syncerRetryDelay:    syncerStartRetryDelay,
		handOverChunk:       outboxHandOverChunk,
	}
	bo.newSource = bo.bitcoindSource
	bo.newSyncer = bo.newBlockSyncer

	return bo, nil
}

func (bo *BitcoinChainObserverImpl) bitcoindSource() (nodeSource, error) {
	network, _ := btccommon.ParseNetwork(bo.config.Network) // checked by the constructor

	return newBitcoindSource(bo.config, network, bo.indexerLogger)
}

func newBitcoindSource(
	config *oCore.BitcoinChainConfig, network btccommon.Network, logger hclog.Logger,
) (nodeSource, error) {
	return provider.NewBitcoindClient(provider.BitcoindConfig{
		URL:        config.NodeRPC.URL,
		User:       config.NodeRPC.User,
		Password:   config.NodeRPC.Password,
		CookieFile: config.NodeRPC.CookieFile,
		// the operator's opt-in for credentials over plain http on a trusted private network
		AllowInsecureHTTP: config.NodeRPC.AllowInsecureHTTP,
		Network:           network,
		Logger:            logger,
	})
}

func (bo *BitcoinChainObserverImpl) Start() error {
	// the node endpoint is logged through String(), never as the struct: it holds credentials
	bo.logger.Debug("Starting bitcoin chain observer", "chainID", bo.config.ChainID, "node", bo.config.NodeRPC.String())

	source, err := bo.newSource()
	if err != nil {
		return fmt.Errorf("failed to create the node client of chain %s: %w", bo.config.ChainID, err)
	}

	bo.mu.Lock()
	bo.source = source
	bo.mu.Unlock()

	// txs confirmed before a restart that were not processed (with a hand-over gate, they wait for it)
	if err := bo.processOutbox(); err != nil {
		bo.logger.Error("Failed to process the unprocessed confirmed txs", "chainID", bo.config.ChainID, "err", err)
	}

	syncer, err := bo.newSyncer()
	if err != nil {
		return err
	}

	startCtx := bo.setSyncer(syncer)

	go bo.startSyncer(startCtx, syncer)

	bo.goBackground(bo.watch)

	return nil
}

func (bo *BitcoinChainObserverImpl) Dispose() error {
	bo.mu.Lock()

	if bo.disposed {
		bo.mu.Unlock()

		// Dispose may be called twice at once (the fatal stop and a shutdown): every call returns
		// only after watch and the hand-over. Nothing is added to background once disposed, so this
		// Wait cannot miss one.
		bo.background.Wait()

		return nil
	}

	bo.disposed = true

	close(bo.closedCh)
	bo.cancel() // a node call of the stall check stops
	bo.retireSyncerLocked()

	if bo.syncer != nil {
		if err := bo.syncer.Close(); err != nil {
			bo.logger.Error("Failed to close syncer", "chainID", bo.config.ChainID, "err", err)
		}
	}

	bo.mu.Unlock()

	// watch returns at its next check (it may be in the stall check or a restart, which use the
	// databases), and the gate's hand-over at the end of the chunk in progress: the caller closes
	// the databases after Dispose. bo.mu is not held here, watch takes it.
	bo.background.Wait()

	return nil
}

func (bo *BitcoinChainObserverImpl) GetConfig() *oCore.BitcoinChainConfig {
	return bo.config
}

func (bo *BitcoinChainObserverImpl) indexerConfig() indexer.BlockIndexerConfig {
	network, _ := btccommon.ParseNetwork(bo.config.Network) // checked by the constructor

	return indexer.BlockIndexerConfig{
		Network:                network,
		StartHeight:            int64(bo.config.AnchorConfig.Height), //nolint:gosec
		StartHash:              bo.config.AnchorConfig.BlockHash,
		ConfirmationBlockCount: bo.config.ConfirmationBlockCount,
		AddressesOfInterest:    bo.addressesOfInterest,
		// a deep reorg stops the indexer: a deposit may already have been claimed and an
		// operator has to decide.
		//
		// SAFETY INVARIANT of batch settlement: a tx reaches the receiver only once its block is
		// ConfirmationBlockCount deep, and a reorg deeper than that is fatal here. Neither this policy
		// nor the depth may be weakened for Bitcoin. The fatal error stops the whole oracle (the
		// fatal error hook), and the state processor claims a stored tx, a settlement too, only while
		// the indexer confirms it at its height (processor/txs_processor/batch_settlement.go; the
		// receiver refuses a tx above the latest confirmed height).
		DeepReorgPolicy: indexer.DeepReorgFatal,
	}
}

func (bo *BitcoinChainObserverImpl) newBlockSyncer() (blockSyncer, error) {
	blockIndexer, err := indexer.NewBlockIndexer(
		bo.indexerConfig(), bo.indexerDB, bo.confirmedBlockHandler, bo.indexerLogger.Named("block_indexer"))
	if err != nil {
		return nil, fmt.Errorf("failed to create the block indexer of chain %s: %w", bo.config.ChainID, err)
	}

	bo.mu.Lock()
	source := bo.source
	bo.mu.Unlock()

	handler := &firstSyncHandler{indexerHandler: blockIndexer, onSynced: bo.markSynced}

	return indexer.NewBlockSyncer(
		source, handler, indexer.BlockSyncerConfig{}, nil, bo.indexerLogger.Named("block_syncer")), nil
}

// markSynced records that a sync pass reached the node's best block with no error.
func (bo *BitcoinChainObserverImpl) markSynced() {
	bo.syncedOnce.Do(func() {
		bo.logger.Info("The bitcoin indexer completed its first sync with the node", "chainID", bo.config.ChainID)
		close(bo.syncedCh)
	})
}

// Synced is closed once a sync pass of the indexer has reached the node's best block with no
// error since Start: the stored state has then been checked against the node's chain.
func (bo *BitcoinChainObserverImpl) Synced() <-chan struct{} {
	return bo.syncedCh
}

// SetHandOverGate holds back the hand-over of confirmed txs to the txs receiver until gate is
// closed; the outbox is handed over as soon as it is. Without a gate the txs are handed over at
// once. Call it before Start.
func (bo *BitcoinChainObserverImpl) SetHandOverGate(gate <-chan struct{}) {
	bo.handOverGate = gate
}

// setSyncer makes syncer the current one and retires the previous one. The returned context is
// cancelled when syncer is retired in turn; startSyncer takes it.
func (bo *BitcoinChainObserverImpl) setSyncer(syncer blockSyncer) context.Context {
	bo.mu.Lock()
	defer bo.mu.Unlock()

	return bo.setSyncerLocked(syncer)
}

func (bo *BitcoinChainObserverImpl) setSyncerLocked(syncer blockSyncer) context.Context {
	bo.retireSyncerLocked()

	startCtx, stopStart := context.WithCancel(bo.ctx)

	bo.syncer = syncer
	bo.stopStart = stopStart

	return startCtx
}

// stoppingLocked tells whether the observer is disposed or its owner stopped. Call it with bo.mu
// held.
func (bo *BitcoinChainObserverImpl) stoppingLocked() bool {
	return bo.disposed || bo.ctx.Err() != nil
}

// retireSyncerLocked stops the retries of the current syncer's Sync. Call it with bo.mu held,
// before the syncer is closed.
func (bo *BitcoinChainObserverImpl) retireSyncerLocked() {
	if bo.stopStart != nil {
		bo.stopStart()
		bo.stopStart = nil
	}
}

func (bo *BitcoinChainObserverImpl) currentSyncer() blockSyncer {
	bo.mu.Lock()
	defer bo.mu.Unlock()

	return bo.syncer
}

// startSyncer calls Sync until it succeeds or the syncer is retired (startCtx is cancelled).
func (bo *BitcoinChainObserverImpl) startSyncer(startCtx context.Context, syncer blockSyncer) {
	_ = common.RetryForever(startCtx, bo.syncerRetryDelay, func(context.Context) error {
		err := bo.syncIfCurrent(startCtx, syncer)
		if err != nil && startCtx.Err() == nil {
			bo.logger.Error("Failed to start the syncer of the bitcoin chain observer. Retrying...",
				"chainID", bo.config.ChainID, "err", err)
		}

		return err
	})
}

// syncIfCurrent starts syncer unless it was retired or the observer is disposed. restart and
// Dispose retire a syncer under bo.mu before they close it, and the check and Sync run under bo.mu
// too: a replaced syncer is never started (its Sync resets the shared indexer database and starts a
// goroutine no one closes), nor is a syncer set after Dispose.
//
// Sync holds bo.mu while it runs. It only reads the latest confirmed point and drops the stale head
// statistics in the indexer database (BlockIndexer.Reset), then starts the run goroutine; it does
// not call the node. Dispose, restart and the stall check wait at most for these database writes.
func (bo *BitcoinChainObserverImpl) syncIfCurrent(startCtx context.Context, syncer blockSyncer) error {
	bo.mu.Lock()
	defer bo.mu.Unlock()

	if err := startCtx.Err(); err != nil {
		return err
	}

	if bo.disposed {
		return context.Canceled
	}

	return syncer.Sync()
}

// confirmedBlockHandler is called for every confirmed block. It does not rely on the txs of the
// block: it takes every unprocessed tx of the outbox, so a failure on an earlier block is made up.
func (bo *BitcoinChainObserverImpl) confirmedBlockHandler(block *indexer.Block, blockTxs []*indexer.Tx) error {
	bo.logger.Info("Confirmed Block Handler invoked",
		"chainID", bo.config.ChainID, "block", block.Hash, "height", block.Height, "block txs", len(blockTxs))

	err := bo.processOutbox()

	if bo.blockHook != nil {
		bo.blockHook(bo.config.ChainID, block.Height)
	}

	return err
}

// SetBlockHook sets a function called after every confirmed block is handled. Call it before Start.
func (bo *BitcoinChainObserverImpl) SetBlockHook(hook func(chainID string, confirmedHeight int64)) {
	bo.blockHook = hook
}

// SetFatalErrorHook sets the function called once when the indexer stops with a fatal error. The
// owner of the observer uses it to stop everything that relies on the indexer. Call it before Start.
// The hook runs on the watch goroutine, which Dispose waits for: it must not call Dispose itself,
// only from another goroutine.
func (bo *BitcoinChainObserverImpl) SetFatalErrorHook(hook func(chainID string, err error)) {
	bo.fatalHook = hook
}

func (bo *BitcoinChainObserverImpl) processOutbox() error {
	bo.outboxMu.Lock()
	defer bo.outboxMu.Unlock()

	// Nothing is handed over before the gate opens (the owner waits for a clean sync of the node)
	// nor after the owner stopped (shutdown or a fatal indexer error). The txs stay in the outbox
	// and are handed over once a later run has synced cleanly.
	if !bo.mayHandOver() {
		return nil
	}

	txs, err := bo.indexerDB.GetUnprocessedConfirmedTxs(0)
	if err != nil {
		return err
	}

	if len(txs) == 0 {
		return nil
	}

	latest := int64(indexer.BeforeGenesisHeight)

	if point, err := bo.indexerDB.GetLatestConfirmedPoint(); err != nil {
		return err
	} else if point != nil {
		latest = point.Height
	}

	chunk := max(bo.handOverChunk, 1)

	for start := 0; start < len(txs); start += chunk {
		// the owner may have stopped while the outbox was read or a chunk was handed over; a
		// chunk already in the receiver when it stops completes
		if !bo.mayHandOver() {
			return nil
		}

		if err := bo.handOver(txs[start:min(start+chunk, len(txs))], latest); err != nil {
			return err
		}
	}

	return nil
}

// handOver gives txs to the receiver and marks the ones it handled as processed.
func (bo *BitcoinChainObserverImpl) handOver(txs []*indexer.Tx, latest int64) error {
	handled, err := bo.txsReceiver.NewUnprocessedTxs(bo.config.ChainID, txs, latest)
	if err != nil {
		return err
	}

	if len(handled) == 0 {
		return nil
	}

	if err := bo.indexerDB.MarkConfirmedTxsProcessed(handled); err != nil {
		var unknown *indexer.UnknownTxsError
		if errors.As(err, &unknown) {
			// a deep reorg removed them in the meantime
			bo.logger.Warn("Txs to mark processed are unknown to the indexer", "txs", unknown.TxIDs)

			return nil
		}

		return err
	}

	bo.logger.Info("Txs have been processed",
		"chainID", bo.config.ChainID, "txs", len(handled), "left", len(txs)-len(handled))

	return nil
}

// mayHandOver tells whether confirmed txs may go to the receiver: the owner has not stopped and
// the hand-over gate, if any, is open.
func (bo *BitcoinChainObserverImpl) mayHandOver() bool {
	if bo.ctx.Err() != nil {
		return false
	}

	select {
	case <-bo.closedCh: // disposed
		return false
	default:
	}

	if bo.handOverGate == nil {
		return true
	}

	select {
	case <-bo.handOverGate:
		return true
	default:
		return false
	}
}

// handOverInBackground hands the outbox over on its own goroutine, serialized with the per-block
// hand-over by outboxMu. Dispose waits for it. Nothing is started when nothing may be handed over
// (the owner stopped).
func (bo *BitcoinChainObserverImpl) handOverInBackground() {
	if !bo.mayHandOver() {
		return
	}

	bo.goBackground(func() {
		if err := bo.processOutbox(); err != nil {
			bo.logger.Error("Failed to process the unprocessed confirmed txs", "chainID", bo.config.ChainID, "err", err)
		}
	})
}

// goBackground runs run on its own goroutine, tracked by background, unless the observer is
// disposed. It is added under bo.mu, as Dispose marks the observer disposed, so Dispose's Wait
// never misses it.
func (bo *BitcoinChainObserverImpl) goBackground(run func()) {
	bo.mu.Lock()
	defer bo.mu.Unlock()

	if bo.disposed {
		return
	}

	bo.background.Add(1)

	go func() {
		defer bo.background.Done()

		run()
	}()
}

// watch forwards the alerts of the syncer, stops on its fatal error (and reports it to the fatal
// error hook), hands the outbox over once the hand-over gate opens and restarts the syncer when it
// stalls.
func (bo *BitcoinChainObserverImpl) watch() {
	interval := bo.config.RestartSyncerPullCheck
	if interval <= 0 {
		interval = oCore.DefaultRestartSyncerPullCheck
	}

	gate := bo.handOverGate

	for {
		syncer := bo.currentSyncer()

		select {
		case <-bo.ctx.Done():
			return
		case <-bo.closedCh:
			return
		case <-gate:
			gate = nil // a closed channel is always ready: hand over once

			// Not inline: a slow receiver or a large outbox would hold back the fatal error case,
			// and the owner would go on with a failed indexer.
			bo.handOverInBackground()
		case err := <-syncer.ErrorCh():
			bo.reportFatal(err)

			return
		case err := <-syncer.AlertCh():
			bo.logger.Error("ALERT: bitcoin indexer", "alert", "indexer", "chainID", bo.config.ChainID, "err", err)
		case <-time.After(interval):
			if bo.isStalled() {
				bo.logger.Warn("The bitcoin indexer is not making progress, restarting it", "chainID", bo.config.ChainID)

				fatal, err := bo.restart()
				if err != nil {
					bo.logger.Error("Failed to restart the bitcoin indexer", "chainID", bo.config.ChainID, "err", err)
				}

				if fatal {
					return
				}
			}
		}
	}
}

func (bo *BitcoinChainObserverImpl) isStalled() bool {
	point, err := bo.indexerDB.GetLatestConfirmedPoint()
	if err != nil {
		bo.logger.Warn("failed to retrieve the latest confirmed block of the bitcoin indexer", "err", err)

		return false
	}

	bo.mu.Lock()
	source := bo.source
	bo.mu.Unlock()

	ctx, cancel := context.WithTimeout(bo.ctx, time.Minute)
	defer cancel()

	tipHash, err := source.GetBestBlockHash(ctx)
	if err != nil {
		bo.logger.Warn("failed to retrieve the best block of the bitcoin node", "err", err)

		return false
	}

	tip, err := source.GetBlockHeader(ctx, tipHash)
	if err != nil {
		bo.logger.Warn("failed to retrieve the header of the best block of the bitcoin node", "err", err)

		return false
	}

	stalled := IsStalled(bo.lastHeight, point, tip.Height, bo.config.ConfirmationBlockCount,
		int64(bo.config.AnchorConfig.Height)) //nolint:gosec

	if point != nil {
		bo.lastHeight = point.Height
	}

	return stalled
}

// IsStalled tells whether the indexer should have confirmed more blocks than the last time it was
// looked at and has not: the node's tip is deep enough for a block above the latest confirmed one
// (the tip block has one confirmation), and the latest confirmed height did not grow since the
// previous check. A quiet chain, where the indexer is up to date, is not a stall.
func IsStalled(prevHeight int64, point *indexer.BlockPoint, nodeTip int64, confirmations uint, startHeight int64) bool {
	next := startHeight
	latest := int64(indexer.BeforeGenesisHeight)

	if point != nil {
		latest = point.Height
		next = latest + 1
	}

	// the newest height that has `confirmations` confirmations under the node's tip
	confirmable := nodeTip - int64(confirmations) + 1 //nolint:gosec
	if confirmable < next {
		return false // up to date
	}

	return latest <= prevHeight
}

// reportFatal handles the fatal error that stopped the syncer: a deep reorg or an inconsistency
// between the node and the stored state. Restarting it would only fail again, an operator has to
// step in.
func (bo *BitcoinChainObserverImpl) reportFatal(err error) {
	bo.logger.Error("CRITICAL ALERT: the bitcoin indexer stopped with a fatal error",
		"alert", "critical", "chainID", bo.config.ChainID, "err", err)

	if bo.fatalHook != nil {
		bo.fatalHook(bo.config.ChainID, err)
	}
}

// restart replaces a stalled syncer. It tells whether the old syncer had stopped with a fatal error
// in the meantime: then it is reported and no new syncer is started.
func (bo *BitcoinChainObserverImpl) restart() (fatal bool, err error) {
	bo.mu.Lock()

	// the owner may have stopped while the stall was checked: Dispose has closed the syncer, and
	// nothing more may touch the databases
	if bo.stoppingLocked() {
		bo.mu.Unlock()

		return false, nil
	}

	old := bo.syncer
	// a retry of the old syncer's Sync must not start it once it is closed
	bo.retireSyncerLocked()
	bo.mu.Unlock()

	if old != nil {
		// Close waits for the syncer's goroutine. That goroutine may be in confirmedBlockHandler,
		// waiting for outboxMu behind the gate's hand-over, so a restart can wait for a large outbox
		// to be handed over. The hand-over is bounded by the outbox and stops at the next chunk once
		// the owner stops.
		_ = old.Close()

		// A fatal error may have come while the stall was checked. Close waits for the syncer's
		// goroutine, which puts a fatal error in the buffered ErrorCh before it exits, so after Close
		// it is there or was never sent: it must not be lost with the old syncer.
		select {
		case fatalErr := <-old.ErrorCh():
			bo.reportFatal(fatalErr)

			return true, nil
		default:
		}
	}

	// building a syncer reads the indexer database (its meta): not once the owner stopped
	bo.mu.Lock()
	stopping := bo.stoppingLocked()
	bo.mu.Unlock()

	if stopping {
		return false, nil
	}

	syncer, err := bo.newSyncer()
	if err != nil {
		return false, err
	}

	bo.mu.Lock()
	if bo.disposed {
		bo.mu.Unlock()

		// Dispose ran while the new syncer was built: it was never started, close it anyway
		_ = syncer.Close()

		return false, nil
	}

	startCtx := bo.setSyncerLocked(syncer)
	bo.mu.Unlock()

	go bo.startSyncer(startCtx, syncer)

	return false, nil
}
