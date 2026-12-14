package oracle

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	cDatabaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_common/database_access"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	indexerdb "github.com/Ethernal-Tech/bitcoin-infrastructure/indexer/db/bbolt"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

const (
	waitFor = 5 * time.Second
	tick    = time.Millisecond
)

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

func (f *fakeSubmitter) Start(ctx context.Context) {
	go func() {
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
	}()
}

// fakeObserver keeps the fatal error hook the oracle sets, so the test can fire it.
type fakeObserver struct {
	config   *oCore.BitcoinChainConfig
	mu       sync.Mutex
	hook     func(chainID string, err error)
	disposed atomic.Int32
}

func (f *fakeObserver) Start() error { return nil }

func (f *fakeObserver) Dispose() error {
	f.disposed.Add(1)

	return nil
}

func (f *fakeObserver) GetConfig() *oCore.BitcoinChainConfig { return f.config }

func (f *fakeObserver) SetFatalErrorHook(hook func(chainID string, err error)) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.hook = hook
}

func (f *fakeObserver) fire(err error) {
	f.mu.Lock()
	hook := f.hook
	f.mu.Unlock()

	hook(f.config.ChainID, err)
}

func requireClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()

	select {
	case <-ch:
	case <-time.After(waitFor):
		require.FailNow(t, what+" did not stop")
	}
}

// AD-1307: a fatal indexer error stops the whole Bitcoin oracle through its own context: the tx
// processor, the expected txs fetcher and every confirmed blocks submitter stop, the error is
// delivered on ErrorCh, and Dispose still works afterwards.
func TestFatalIndexerErrorStopsTheOracle(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	processor, fetcher := newFakeLoop(ctx), newFakeLoop(ctx)
	submitters := []*fakeSubmitter{{done: make(chan struct{})}, {done: make(chan struct{})}}
	observers := []*fakeObserver{
		{config: &oCore.BitcoinChainConfig{ChainID: common.ChainIDStrBitcoin}},
		{config: &oCore.BitcoinChainConfig{ChainID: "btc2"}},
	}

	o := &OracleImpl{
		ctx:                 ctx,
		cancel:              cancel,
		errorCh:             make(chan error, 1),
		bitcoinTxsProcessor: processor,
		expectedTxsFetcher:  fetcher,
		logger:              hclog.NewNullLogger(),
	}

	for _, s := range submitters {
		o.confirmedBlockSubmitters = append(o.confirmedBlockSubmitters, s)
	}

	for _, obs := range observers {
		o.bitcoinChainObservers = append(o.bitcoinChainObservers, obs)
	}

	require.NoError(t, o.Start())

	// everything runs before the fatal error
	require.Eventually(t, func() bool {
		return processor.calls.Load() > 0 && fetcher.calls.Load() > 0 &&
			submitters[0].calls.Load() > 0 && submitters[1].calls.Load() > 0
	}, waitFor, tick)

	observers[0].fire(fmt.Errorf("%w: deep reorg", indexer.ErrBlockIndexerFatal))

	// the error reaches the owner of the oracle
	select {
	case err := <-o.ErrorCh():
		require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)
		require.ErrorContains(t, err, common.ChainIDStrBitcoin)
	case <-time.After(waitFor):
		require.FailNow(t, "the fatal error did not reach the oracle's ErrorCh")
	}

	// every component returned, so none of them makes another call
	requireClosed(t, processor.done, "the tx processor")
	requireClosed(t, fetcher.done, "the expected txs fetcher")
	requireClosed(t, submitters[0].done, "the first confirmed blocks submitter")
	requireClosed(t, submitters[1].done, "the second confirmed blocks submitter")
	require.ErrorIs(t, o.ctx.Err(), context.Canceled)
	require.NoError(t, t.Context().Err(), "only the oracle's own context is cancelled")

	// a second fatal error (another chain) neither blocks nor replaces the first one
	observers[1].fire(fmt.Errorf("%w: store mismatch", indexer.ErrBlockIndexerFatal))
	require.Empty(t, o.ErrorCh())

	// Dispose works after the fatal stop, also twice
	require.NoError(t, o.Dispose())
	require.NoError(t, o.Dispose())

	for _, obs := range observers {
		require.Equal(t, int32(2), obs.disposed.Load())
	}
}

// AD-1307: NewBitcoinOracle builds the tx processor and the expected txs fetcher on the oracle's
// own context, derived from the one passed in: a fatal indexer error stops them while the parent
// context goes on, and Dispose still works.
func TestNewBitcoinOracleStopsItsComponentsOnAFatalError(t *testing.T) {
	t.Parallel()

	cfg := testutil.NewTestAppConfig(t, testutil.NewTestAddresses(t))
	dir := t.TempDir()

	boltDB, err := cDatabaseaccess.NewDatabase(filepath.Join(dir, "oracle.db"), cfg)
	require.NoError(t, err)

	t.Cleanup(func() { _ = boltDB.Close() })

	indexerDB, err := indexerdb.NewDatabase(filepath.Join(dir, "indexer.db"))
	require.NoError(t, err)

	t.Cleanup(func() { _ = indexerDB.Close() })

	parent := t.Context()

	o, err := NewBitcoinOracle(
		parent, boltDB, common.NewTypeRegister(), cfg, nil, nil, nil, hclog.NewNullLogger(),
		map[string]indexer.Database{common.ChainIDStrBitcoin: indexerDB}, nil)
	require.NoError(t, err)

	var _ core.Oracle = o

	o.stopOnFatalError(common.ChainIDStrBitcoin, fmt.Errorf("%w: deep reorg", indexer.ErrBlockIndexerFatal))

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

	select {
	case err := <-o.ErrorCh():
		require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)
	default:
		require.FailNow(t, "no fatal error on ErrorCh")
	}

	require.NoError(t, o.Dispose())
	require.NoError(t, o.Dispose())
}
