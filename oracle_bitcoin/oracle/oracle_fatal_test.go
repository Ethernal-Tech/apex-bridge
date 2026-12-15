package oracle

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	cDatabaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_common/database_access"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	indexerdb "github.com/Ethernal-Tech/bitcoin-infrastructure/indexer/db/bbolt"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"
)

const (
	waitFor = 5 * time.Second
	tick    = time.Millisecond
	// quiet is how long a test watches that something does not happen
	quiet = 100 * time.Millisecond
)

var errDeepReorg = fmt.Errorf("%w: deep reorg", indexer.ErrBlockIndexerFatal)

// fakeLoop is a tx processor or an expected txs fetcher: like the real ones it runs on the context
// it was built with and counts a call per tick until the context is done.
type fakeLoop struct {
	ctx   context.Context
	calls atomic.Int64
	done  chan struct{}
}

func newFakeLoop(ctx context.Context) *fakeLoop {
	return &fakeLoop{ctx: ctx, done: make(chan struct{})}
}

func (f *fakeLoop) Start() {
	defer close(f.done)

	ticker := time.NewTicker(tick)
	defer ticker.Stop()

	for {
		select {
		case <-f.ctx.Done():
			return
		case <-ticker.C:
			f.calls.Add(1)
		}
	}
}

// fakeSubmitter is a confirmed blocks submitter: like the real one it runs on the context Start gets.
type fakeSubmitter struct {
	calls atomic.Int64
	done  chan struct{}
}

func newFakeSubmitter() *fakeSubmitter { return &fakeSubmitter{done: make(chan struct{})} }

func (f *fakeSubmitter) Start(ctx context.Context) { go f.Run(ctx) }

func (f *fakeSubmitter) Run(ctx context.Context) {
	defer close(f.done)

	ticker := time.NewTicker(tick)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			f.calls.Add(1)
		}
	}
}

// fakeObserver keeps the fatal error hook and the hand-over gate the oracle sets; the test fires
// the hook and says when the first sync is done.
type fakeObserver struct {
	config   *oCore.BitcoinChainConfig
	synced   chan struct{}
	mu       sync.Mutex
	hook     func(chainID string, err error)
	gate     <-chan struct{}
	disposed atomic.Int32
}

func newFakeObserver(chainID string) *fakeObserver {
	return &fakeObserver{config: &oCore.BitcoinChainConfig{ChainID: chainID}, synced: make(chan struct{})}
}

func (f *fakeObserver) Start() error { return nil }

func (f *fakeObserver) Dispose() error {
	f.disposed.Add(1)

	return nil
}

func (f *fakeObserver) GetConfig() *oCore.BitcoinChainConfig { return f.config }
func (f *fakeObserver) Synced() <-chan struct{}              { return f.synced }

func (f *fakeObserver) SetFatalErrorHook(hook func(chainID string, err error)) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.hook = hook
}

func (f *fakeObserver) SetHandOverGate(gate <-chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.gate = gate
}

func (f *fakeObserver) fire(err error) {
	f.mu.Lock()
	hook := f.hook
	f.mu.Unlock()

	hook(f.config.ChainID, err)
}

func (f *fakeObserver) gateOpen() bool {
	f.mu.Lock()
	gate := f.gate
	f.mu.Unlock()

	select {
	case <-gate:
		return true
	default:
		return false
	}
}

// fakeOracle is an oracle over fake components and two chains.
type fakeOracle struct {
	*OracleImpl
	processor, fetcher *fakeLoop
	submitters         []*fakeSubmitter
	observers          []*fakeObserver
}

func newFakeOracle(t *testing.T) *fakeOracle {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	f := &fakeOracle{
		processor:  newFakeLoop(ctx),
		fetcher:    newFakeLoop(ctx),
		submitters: []*fakeSubmitter{newFakeSubmitter(), newFakeSubmitter()},
		observers:  []*fakeObserver{newFakeObserver(common.ChainIDStrBitcoin), newFakeObserver("bitcoin2")},
	}

	observers := make([]core.BitcoinChainObserver, 0, len(f.observers))
	for _, obs := range f.observers {
		observers = append(observers, obs)
	}

	submitters := make([]core.ConfirmedBlocksSubmitter, 0, len(f.submitters))
	for _, s := range f.submitters {
		submitters = append(submitters, s)
	}

	f.OracleImpl = newOracle(ctx, cancel, nil, f.processor, f.fetcher, observers, submitters, hclog.NewNullLogger())

	return f
}

// anyStarted tells whether a processor, fetcher or submitter has made a call.
func (f *fakeOracle) anyStarted() bool {
	return f.processor.calls.Load() > 0 || f.fetcher.calls.Load() > 0 ||
		f.submitters[0].calls.Load() > 0 || f.submitters[1].calls.Load() > 0
}

func (f *fakeOracle) allStarted() bool {
	return f.processor.calls.Load() > 0 && f.fetcher.calls.Load() > 0 &&
		f.submitters[0].calls.Load() > 0 && f.submitters[1].calls.Load() > 0
}

func (f *fakeOracle) syncAll() {
	for _, obs := range f.observers {
		close(obs.synced)
	}
}

func requireClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()

	select {
	case <-ch:
	case <-time.After(waitFor):
		require.FailNow(t, what+" did not stop")
	}
}

// fireWithTimeout fires the fatal hook of an observer and fails, instead of hanging, when it blocks.
func fireWithTimeout(t *testing.T, obs *fakeObserver, err error) {
	t.Helper()

	fired := make(chan struct{})

	go func() {
		defer close(fired)

		obs.fire(err)
	}()

	select {
	case <-fired:
	case <-time.After(waitFor):
		require.FailNow(t, "the fatal error hook blocked")
	}
}

// AD-1307: after a (re)start nothing is processed, submitted or handed over until the indexer of
// every chain has synced cleanly with its node: the stored state may come from a chain a deep reorg
// replaced. Start itself does not wait for the node.
func TestProcessingWaitsForTheFirstCleanSyncOfEveryChain(t *testing.T) {
	t.Parallel()

	f := newFakeOracle(t)

	require.NoError(t, f.Start())
	require.Never(t, f.anyStarted, quiet, tick, "nothing starts before the first sync")
	require.False(t, f.observers[0].gateOpen())

	close(f.observers[0].synced)
	require.Never(t, f.anyStarted, quiet, tick, "nothing starts while a chain has not synced")
	require.False(t, f.observers[0].gateOpen())
	require.False(t, f.observers[1].gateOpen())

	close(f.observers[1].synced)
	require.Eventually(t, f.allStarted, waitFor, tick)
	require.True(t, f.observers[0].gateOpen())
	require.True(t, f.observers[1].gateOpen())

	require.NoError(t, f.Dispose())
	requireClosed(t, f.processor.done, "the tx processor")
}

// AD-1307: a fatal indexer error during the first sync (the deep reorg is still there after a
// restart) means nothing ever starts and nothing is handed over.
func TestFatalErrorDuringTheFirstSyncStartsNothing(t *testing.T) {
	t.Parallel()

	f := newFakeOracle(t)

	require.NoError(t, f.Start())
	fireWithTimeout(t, f.observers[0], errDeepReorg)

	select {
	case err := <-f.ErrorCh():
		require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)
	case <-time.After(waitFor):
		require.FailNow(t, "the fatal error did not reach the oracle's ErrorCh")
	}

	// even if the chains report a sync afterwards
	f.syncAll()
	require.Never(t, f.anyStarted, quiet, tick, "nothing starts after a fatal error")
	require.False(t, f.observers[0].gateOpen())
	require.False(t, f.observers[1].gateOpen())
	require.NoError(t, f.Dispose())
}

// AD-1307: a fatal indexer error stops the whole Bitcoin oracle through its own context: the tx
// processor, the expected txs fetcher and every confirmed blocks submitter stop, every observer is
// disposed (its syncer closed), the error is delivered on ErrorCh, and Dispose still works.
func TestFatalIndexerErrorStopsTheOracle(t *testing.T) {
	t.Parallel()

	f := newFakeOracle(t)

	require.NoError(t, f.Start())
	f.syncAll()
	require.Eventually(t, f.allStarted, waitFor, tick)

	fireWithTimeout(t, f.observers[0], errDeepReorg)

	select {
	case err := <-f.ErrorCh():
		require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)
		require.ErrorContains(t, err, common.ChainIDStrBitcoin)
	case <-time.After(waitFor):
		require.FailNow(t, "the fatal error did not reach the oracle's ErrorCh")
	}

	// every component returned, so none of them makes another call
	requireClosed(t, f.processor.done, "the tx processor")
	requireClosed(t, f.fetcher.done, "the expected txs fetcher")
	requireClosed(t, f.submitters[0].done, "the first confirmed blocks submitter")
	requireClosed(t, f.submitters[1].done, "the second confirmed blocks submitter")
	require.ErrorIs(t, f.ctx.Err(), context.Canceled)
	require.NoError(t, t.Context().Err(), "only the oracle's own context is cancelled")

	// the other chain's observer is disposed too, so its syncer does not run blind
	require.Eventually(t, func() bool {
		return f.observers[0].disposed.Load() > 0 && f.observers[1].disposed.Load() > 0
	}, waitFor, tick)

	// a second fatal error (another chain) neither blocks nor is delivered
	fireWithTimeout(t, f.observers[1], fmt.Errorf("%w: store mismatch", indexer.ErrBlockIndexerFatal))
	require.Empty(t, f.ErrorCh())

	// Dispose works after the fatal stop, also twice
	require.NoError(t, f.Dispose())
	require.NoError(t, f.Dispose())
}

// AD-1307: a fatal error that comes during a shutdown (Dispose or the parent context) is not
// reported on ErrorCh: the oracle was stopping anyway.
func TestFatalErrorAfterAShutdownIsNotReported(t *testing.T) {
	t.Parallel()

	f := newFakeOracle(t)

	require.NoError(t, f.Start())
	require.NoError(t, f.Dispose())

	fireWithTimeout(t, f.observers[0], errDeepReorg)
	require.Empty(t, f.ErrorCh())
}

// noopBridgeSC is a bridge contract with nothing on it.
type noopBridgeSC struct{}

func (noopBridgeSC) GetLastObservedBlock(context.Context, string) (eth.CardanoBlock, error) {
	return eth.CardanoBlock{}, nil
}

func (noopBridgeSC) GetRawTransactionFromLastBatch(context.Context, string) ([]byte, error) {
	return nil, nil
}

func (noopBridgeSC) SubmitClaims(context.Context, eth.Claims, *eth.SubmitOpts) (*types.Receipt, error) {
	return &types.Receipt{}, nil
}

func (noopBridgeSC) SubmitLastObservedBlocks(context.Context, string, []eth.CardanoBlock) error {
	return nil
}

func (noopBridgeSC) GetBatchStatusAndTransactions(context.Context, string, uint64) (uint8, []eth.TxDataInfo, error) {
	return 0, nil, nil
}

// countingBridgeSubmitter counts the claims and blocks submitted to the bridge.
type countingBridgeSubmitter struct {
	claims, blocks atomic.Int32
}

func (s *countingBridgeSubmitter) SubmitClaims(*oCore.BridgeClaims, *eth.SubmitOpts) (*types.Receipt, error) {
	s.claims.Add(1)

	return &types.Receipt{}, nil
}

func (s *countingBridgeSubmitter) SubmitBlocks(string, []eth.CardanoBlock) error {
	s.blocks.Add(1)

	return nil
}

// newTestDBs opens the oracle database and an indexer database per chain of cfg.
func newTestDBs(t *testing.T, cfg *oCore.AppConfig) (*bbolt.DB, map[string]indexer.Database) {
	t.Helper()

	dir := t.TempDir()

	boltDB, err := cDatabaseaccess.NewDatabase(filepath.Join(dir, "oracle.db"), cfg)
	require.NoError(t, err)

	t.Cleanup(func() { _ = boltDB.Close() })

	indexerDbs := make(map[string]indexer.Database, len(cfg.BitcoinChains))

	for chainID := range cfg.BitcoinChains {
		indexerDB, err := indexerdb.NewDatabase(filepath.Join(dir, chainID+"-indexer.db"))
		require.NoError(t, err)

		t.Cleanup(func() { _ = indexerDB.Close() })

		indexerDbs[chainID] = indexerDB
	}

	return boltDB, indexerDbs
}

// AD-1307: NewBitcoinOracle builds the tx processor and the expected txs fetcher on the oracle's
// own context, derived from the one passed in: a fatal indexer error stops them while the parent
// context goes on, and Dispose still works.
func TestNewBitcoinOracleStopsItsComponentsOnAFatalError(t *testing.T) {
	t.Parallel()

	cfg := testutil.NewTestAppConfig(t, testutil.NewTestAddresses(t))
	boltDB, indexerDbs := newTestDBs(t, cfg)
	parent := t.Context()
	submitter := &countingBridgeSubmitter{}

	o, err := NewBitcoinOracle(
		parent, boltDB, common.NewTypeRegister(), cfg, nil, noopBridgeSC{}, submitter, hclog.NewNullLogger(),
		indexerDbs, &common.BridgingRequestStateUpdaterMock{ReturnNil: true})
	require.NoError(t, err)

	var _ core.Oracle = o

	o.stopOnFatalError(common.ChainIDStrBitcoin, errDeepReorg)

	// the real components return at once: their context is already done, so they never tick
	processorDone, fetcherDone := make(chan struct{}), make(chan struct{})

	go func() {
		defer close(processorDone)

		o.bitcoinTxsProcessor.Start()
	}()

	go func() {
		defer close(fetcherDone)

		o.expectedTxsFetcher.Start()
	}()

	requireClosed(t, processorDone, "the tx processor")
	requireClosed(t, fetcherDone, "the expected txs fetcher")
	require.NoError(t, parent.Err())
	require.Zero(t, submitter.claims.Load())

	select {
	case err := <-o.ErrorCh():
		require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)
	default:
		require.FailNow(t, "no fatal error on ErrorCh")
	}

	require.NoError(t, o.Dispose())
	require.NoError(t, o.Dispose())
}

// syncBuffer is a log output safe to read while the oracle's goroutines write to it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// AD-1307: while it waits for the first clean sync (a node that is down), the oracle keeps logging
// the chains that have not synced yet.
func TestWaitingForTheFirstSyncLogsTheChainsNotSynced(t *testing.T) {
	t.Parallel()

	f := newFakeOracle(t)

	var logs syncBuffer

	f.logger = hclog.New(&hclog.LoggerOptions{Output: &logs, Level: hclog.Debug})
	f.syncWaitLogInterval = 5 * time.Millisecond

	require.NoError(t, f.Start())

	close(f.observers[0].synced)

	// a warning that names only the chain still waiting
	require.Eventually(t, func() bool {
		for _, line := range strings.Split(logs.String(), "\n") {
			if strings.Contains(line, "[WARN]") && strings.Contains(line, "Waiting for the first clean sync") &&
				strings.Contains(line, `chains=["bitcoin2"]`) {
				return true
			}
		}

		return false
	}, waitFor, tick)
	require.False(t, f.anyStarted())

	close(f.observers[1].synced)
	require.Eventually(t, f.allStarted, waitFor, tick)
	require.NoError(t, f.Dispose())
}
