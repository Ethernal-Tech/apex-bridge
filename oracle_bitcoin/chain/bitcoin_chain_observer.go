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

// BitcoinChainObserverImpl runs the bitcoin-infrastructure indexer on the bridging and fee
// addresses of a chain and hands every confirmed tx to the txs receiver. A watchdog restarts the
// indexer when it stops making progress. The indexer database is owned by the caller (the batcher
// reads it too), so the observer never closes it.
type BitcoinChainObserverImpl struct {
	ctx                 context.Context
	config              *oCore.BitcoinChainConfig
	addressesOfInterest []string
	rune                *indexer.RuneTrackerConfig
	indexerDB           indexer.Database
	txsReceiver         core.BitcoinTxsReceiver
	indexerLogger       hclog.Logger
	logger              hclog.Logger

	blockHook func(chainID string, confirmedHeight int64)

	// newSource and newSyncer build the node client and the syncer; tests replace them.
	newSource func() (nodeSource, error)
	newSyncer func() (blockSyncer, error)

	outboxMu sync.Mutex
	// background tracks watch; Dispose waits for it, since the caller closes the indexer database
	// after Dispose.
	background sync.WaitGroup

	mu       sync.Mutex
	source   nodeSource
	syncer   blockSyncer
	disposed bool
	closedCh chan struct{}
	// lastHeight is the latest confirmed height the watchdog saw.
	lastHeight int64
}

var _ core.BitcoinChainObserver = (*BitcoinChainObserverImpl)(nil)

// NewBitcoinChainObserver creates the observer of a chain. bridgingAddresses are the addresses of interest
// that hold the bridged rune, when the chain has one.
func NewBitcoinChainObserver(
	ctx context.Context,
	config *oCore.BitcoinChainConfig,
	addressesOfInterest []string,
	bridgingAddresses []string,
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

	runeToken, err := config.GetRuneToken()
	if err != nil {
		return nil, fmt.Errorf("chain %s: %w", config.ChainID, err)
	}

	var runeConfig *indexer.RuneTrackerConfig
	if runeToken != nil {
		runeConfig = &indexer.RuneTrackerConfig{ID: runeToken.ID, BridgingAddresses: bridgingAddresses}
	}

	bo := &BitcoinChainObserverImpl{
		ctx:                 ctx,
		rune:                runeConfig,
		config:              config,
		addressesOfInterest: addressesOfInterest,
		indexerDB:           indexerDB,
		txsReceiver:         txsReceiver,
		indexerLogger:       indexerLogger,
		logger:              logger,
		closedCh:            make(chan struct{}),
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

	// txs confirmed before a restart that were not processed
	if err := bo.processOutbox(); err != nil {
		bo.logger.Error("Failed to process the unprocessed confirmed txs", "chainID", bo.config.ChainID, "err", err)
	}

	syncer, err := bo.newSyncer()
	if err != nil {
		return err
	}

	bo.setSyncer(syncer)

	go bo.startSyncer(syncer)

	bo.goBackground(bo.watch)

	return nil
}

// Dispose stops the observer and returns once watch has returned, so the caller can close the
// indexer database: watch may be in the stall check or a restart, which read it. A node call of the
// stall check stops when the owner's context is cancelled, which the oracle does before Dispose.
func (bo *BitcoinChainObserverImpl) Dispose() error {
	bo.mu.Lock()

	if bo.disposed {
		bo.mu.Unlock()

		// Dispose may be called twice at once: every call returns only after watch. Nothing is
		// added to background once disposed, so this Wait cannot miss it.
		bo.background.Wait()

		return nil
	}

	bo.disposed = true

	close(bo.closedCh)

	if bo.syncer != nil {
		if err := bo.syncer.Close(); err != nil {
			bo.logger.Error("Failed to close syncer", "chainID", bo.config.ChainID, "err", err)
		}
	}

	bo.mu.Unlock()

	// not under bo.mu: watch takes it
	bo.background.Wait()

	return nil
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

// stopping tells whether the observer is disposed or its owner stopped.
func (bo *BitcoinChainObserverImpl) stopping() bool {
	bo.mu.Lock()
	defer bo.mu.Unlock()

	return bo.disposed || bo.ctx.Err() != nil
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
		// the balances of the rune are followed from its etching, so it cannot be added to or changed for
		// an existing indexer database: a new one has to be synced from the anchor
		Rune: bo.rune,
		// a deep reorg stops the indexer: a deposit may already have been claimed and an
		// operator has to decide.
		//
		// SAFETY INVARIANT of batch settlement: a tx reaches the receiver only once its block is
		// ConfirmationBlockCount deep, and a reorg deeper than that is fatal here. Neither this policy
		// nor the depth may be weakened for Bitcoin. This stops only the indexer: a stored settlement
		// is safe after a deep reorg only with AD-1307 (#500), which stops the oracle and re-checks
		// unprocessed txs against the confirmed view before a claim
		// (processor/txs_processor/batch_settlement.go; the receiver refuses a tx above the latest
		// confirmed height).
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

	return indexer.NewBlockSyncer(
		source, blockIndexer, indexer.BlockSyncerConfig{}, nil, bo.indexerLogger.Named("block_syncer")), nil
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

func (bo *BitcoinChainObserverImpl) processOutbox() error {
	bo.outboxMu.Lock()
	defer bo.outboxMu.Unlock()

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

// watch forwards the alerts of the syncer, stops on its fatal error and restarts it when it
// stalls.
func (bo *BitcoinChainObserverImpl) watch() {
	interval := bo.config.RestartSyncerPullCheck
	if interval <= 0 {
		interval = oCore.DefaultRestartSyncerPullCheck
	}

	for {
		syncer := bo.currentSyncer()

		select {
		case <-bo.ctx.Done():
			return
		case <-bo.closedCh:
			return
		case err := <-syncer.ErrorCh():
			// the syncer has stopped itself: a deep reorg or an inconsistency between the node and the
			// stored state. Restarting it would only fail again, an operator has to step in.
			bo.logger.Error("CRITICAL ALERT: the bitcoin indexer stopped with a fatal error",
				"alert", "critical", "chainID", bo.config.ChainID, "err", err)

			return
		case err := <-syncer.AlertCh():
			bo.logger.Error("ALERT: bitcoin indexer", "alert", "indexer", "chainID", bo.config.ChainID, "err", err)
		case <-time.After(interval):
			if bo.isStalled() {
				bo.logger.Warn("The bitcoin indexer is not making progress, restarting it", "chainID", bo.config.ChainID)

				if err := bo.restart(); err != nil {
					bo.logger.Error("Failed to restart the bitcoin indexer", "chainID", bo.config.ChainID, "err", err)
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

func (bo *BitcoinChainObserverImpl) restart() error {
	// the owner may have stopped while the stall was checked: Dispose closes the syncer, and
	// nothing more may touch the indexer database
	if bo.stopping() {
		return nil
	}

	bo.mu.Lock()
	old := bo.syncer
	bo.mu.Unlock()

	if old != nil {
		_ = old.Close()
	}

	// building a syncer reads the indexer database (its meta): not once the owner stopped
	if bo.stopping() {
		return nil
	}

	syncer, err := bo.newSyncer()
	if err != nil {
		return err
	}

	bo.mu.Lock()
	if bo.disposed {
		bo.mu.Unlock()

		return nil
	}

	bo.syncer = syncer
	bo.mu.Unlock()

	go bo.startSyncer(syncer)

	return nil
}
