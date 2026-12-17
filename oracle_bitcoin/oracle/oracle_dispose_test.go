package oracle

import (
	"context"
	"path/filepath"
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
	// quiet is how long a test gives a Dispose that does not wait the chance to return early
	quiet = 100 * time.Millisecond
)

// idleLoop is a tx processor or an expected txs fetcher that returns once its context is done.
type idleLoop struct{ ctx context.Context }

func (l idleLoop) Start() { <-l.ctx.Done() }

// idleSubmitter is a confirmed blocks submitter that returns once its context is done.
type idleSubmitter struct{}

func (idleSubmitter) Start(ctx context.Context) { go idleSubmitter{}.Run(ctx) }
func (idleSubmitter) Run(ctx context.Context)   { <-ctx.Done() }

// slowWorker is a component that is in a call (a database or bridge call) when the oracle is
// disposed: the call ignores the context and ends only when release is closed.
type slowWorker struct {
	entered chan struct{}
	release chan struct{}
	ended   atomic.Bool
}

func newSlowWorker() *slowWorker {
	return &slowWorker{entered: make(chan struct{}, 1), release: make(chan struct{})}
}

func (w *slowWorker) Start() {
	w.entered <- struct{}{}

	<-w.release

	w.ended.Store(true)
}

// slowSubmitter is a slowWorker as a confirmed blocks submitter.
type slowSubmitter struct{ *slowWorker }

func (s slowSubmitter) Start(ctx context.Context) { go s.Run(ctx) }
func (s slowSubmitter) Run(context.Context)       { s.slowWorker.Start() }

// fakeObserver counts its Dispose calls.
type fakeObserver struct {
	config   *oCore.BitcoinChainConfig
	disposed atomic.Int32
}

func (f *fakeObserver) Start() error                         { return nil }
func (f *fakeObserver) GetConfig() *oCore.BitcoinChainConfig { return f.config }

func (f *fakeObserver) Dispose() error {
	f.disposed.Add(1)

	return nil
}

// AD-1307: Dispose returns only after the tx processor, the expected txs fetcher and the confirmed
// blocks submitters have returned, because the caller closes the databases they use after Dispose.
func TestDisposeWaitsForTheComponents(t *testing.T) {
	t.Parallel()

	for _, slow := range []string{"tx processor", "expected txs fetcher", "confirmed blocks submitter"} {
		t.Run(slow, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(t.Context())
			worker := newSlowWorker()

			var (
				processor  oCore.TxsProcessor       = idleLoop{ctx}
				fetcher    oCore.ExpectedTxsFetcher = idleLoop{ctx}
				submitters                          = []core.ConfirmedBlocksSubmitter{idleSubmitter{}}
				observer                            = &fakeObserver{config: &oCore.BitcoinChainConfig{ChainID: common.ChainIDStrBitcoin}}
			)

			switch slow {
			case "tx processor":
				processor = worker
			case "expected txs fetcher":
				fetcher = worker
			default:
				submitters = append(submitters, slowSubmitter{worker})
			}

			o := &OracleImpl{
				ctx: ctx, cancel: cancel, bitcoinTxsProcessor: processor, expectedTxsFetcher: fetcher,
				bitcoinChainObservers: []core.BitcoinChainObserver{observer}, confirmedBlockSubmitters: submitters,
				logger: hclog.NewNullLogger(),
			}
			require.NoError(t, o.Start())

			select {
			case <-worker.entered:
			case <-time.After(waitFor):
				require.FailNow(t, "the "+slow+" did not start")
			}

			// tells, when Dispose returns, whether the slow call had ended
			ended := make(chan bool, 1)

			go func() {
				_ = o.Dispose()

				ended <- worker.ended.Load()
			}()

			select {
			case <-ended:
				require.FailNow(t, "Dispose returned while the "+slow+" is in a call")
			case <-time.After(quiet):
			}

			close(worker.release)

			select {
			case got := <-ended:
				require.True(t, got, "Dispose returned before the "+slow+" returned")
			case <-time.After(waitFor):
				require.FailNow(t, "Dispose did not return after the "+slow+" returned")
			}

			require.Error(t, ctx.Err(), "Dispose cancelled the oracle's context")
			require.Equal(t, int32(1), observer.disposed.Load())
		})
	}
}

// AD-1307: NewBitcoinOracle runs the components on its own context, derived from the one passed in:
// Dispose cancels it, not the parent's, and works twice.
func TestNewBitcoinOracleRunsOnItsOwnContext(t *testing.T) {
	t.Parallel()

	cfg := testutil.NewTestAppConfig(t, testutil.NewTestAddresses(t))
	cfg.Bridge.AllowUnverifiedOlderBatches = true // dev and regtest: no claim votes reader here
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

	parent := t.Context()

	o, err := NewBitcoinOracle(parent, boltDB, common.NewTypeRegister(), cfg, nil, nil, nil,
		hclog.NewNullLogger(), indexerDbs, &common.BridgingRequestStateUpdaterMock{ReturnNil: true})
	require.NoError(t, err)
	require.NoError(t, o.ctx.Err())

	require.NoError(t, o.Dispose())
	require.NoError(t, o.Dispose())
	require.ErrorIs(t, o.ctx.Err(), context.Canceled)
	require.NoError(t, parent.Err())
}
