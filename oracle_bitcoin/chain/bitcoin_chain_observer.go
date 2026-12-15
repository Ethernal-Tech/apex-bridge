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

const syncerStartRetryDelay = 5 * time.Second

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

	syncedCh   chan struct{}
	syncedOnce sync.Once

	outboxMu sync.Mutex

	mu       sync.Mutex
	source   nodeSource
	syncer   blockSyncer
	disposed bool
	closedCh chan struct{}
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

	bo := &BitcoinChainObserverImpl{
		ctx:                 ctx,
		config:              config,
		addressesOfInterest: addressesOfInterest,
		indexerDB:           indexerDB,
		txsReceiver:         txsReceiver,
		indexerLogger:       indexerLogger,
		logger:              logger,
		closedCh:            make(chan struct{}),
		syncedCh:            make(chan struct{}),
		lastHeight:          int64(indexer.BeforeGenesisHeight),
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
		Network:    network,
		Logger:     logger,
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

	bo.setSyncer(syncer)

	go bo.startSyncer(syncer)
	go bo.watch()

	return nil
}

func (bo *BitcoinChainObserverImpl) Dispose() error {
	bo.mu.Lock()
	defer bo.mu.Unlock()

	if bo.disposed {
		return nil
	}

	bo.disposed = true

	close(bo.closedCh)

	if bo.syncer != nil {
		if err := bo.syncer.Close(); err != nil {
			bo.logger.Error("Failed to close syncer", "chainID", bo.config.ChainID, "err", err)
		}
	}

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
		// operator has to decide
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

func (bo *BitcoinChainObserverImpl) setSyncer(syncer blockSyncer) {
	bo.mu.Lock()
	defer bo.mu.Unlock()

	bo.syncer = syncer
}

func (bo *BitcoinChainObserverImpl) currentSyncer() blockSyncer {
	bo.mu.Lock()
	defer bo.mu.Unlock()

	return bo.syncer
}

func (bo *BitcoinChainObserverImpl) startSyncer(syncer blockSyncer) {
	_ = common.RetryForever(bo.ctx, syncerStartRetryDelay, func(context.Context) error {
		select {
		case <-bo.closedCh:
			return context.Canceled
		default:
		}

		err := syncer.Sync()
		if err != nil {
			bo.logger.Error("Failed to start the syncer of the bitcoin chain observer. Retrying...",
				"chainID", bo.config.ChainID, "err", err)
		}

		return err
	})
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

	// the owner may have stopped while the outbox was read; a hand-over already in the receiver
	// when it stops completes
	if !bo.mayHandOver() {
		return nil
	}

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

			// Deliberately inline: while this hand-over runs, a slow receiver holds back the
			// fatal error and alert cases. It runs once and is bounded by the size of the outbox,
			// and the fatal error case is checked as soon as it returns.

			if err := bo.processOutbox(); err != nil {
				bo.logger.Error("Failed to process the unprocessed confirmed txs", "chainID", bo.config.ChainID, "err", err)
			}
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
	old := bo.syncer
	bo.mu.Unlock()

	if old != nil {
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

	syncer, err := bo.newSyncer()
	if err != nil {
		return false, err
	}

	bo.mu.Lock()
	if bo.disposed {
		bo.mu.Unlock()

		return false, nil
	}

	bo.syncer = syncer
	bo.mu.Unlock()

	go bo.startSyncer(syncer)

	return false, nil
}
