package chain

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

// fakeSyncer stands in for the indexer's block syncer.
type fakeSyncer struct {
	errCh   chan error
	alertCh chan error
	closes  atomic.Int32
}

func newFakeSyncer() *fakeSyncer {
	return &fakeSyncer{errCh: make(chan error, 1), alertCh: make(chan error, 1)}
}

func (s *fakeSyncer) Sync() error           { return nil }
func (s *fakeSyncer) ErrorCh() <-chan error { return s.errCh }
func (s *fakeSyncer) AlertCh() <-chan error { return s.alertCh }

func (s *fakeSyncer) Close() error {
	s.closes.Add(1)

	return nil
}

// deepNode is a node whose tip is far above anything the indexer confirmed, so the stall check
// finds a stall.
type deepNode struct{ nodeSource }

func (deepNode) GetBestBlockHash(context.Context) (chainhash.Hash, error) {
	return chainhash.Hash{1}, nil
}

func (deepNode) GetBlockHeader(context.Context, chainhash.Hash) (provider.BlockHeader, error) {
	return provider.BlockHeader{Height: 1000}, nil
}

// pointDB is an indexer database with an empty outbox; latest, when set, replaces the read of the
// latest confirmed point (the stall check reads it).
type pointDB struct {
	indexer.Database
	latest func() (*indexer.BlockPoint, error)
}

func (d pointDB) GetLatestConfirmedPoint() (*indexer.BlockPoint, error) {
	if d.latest != nil {
		return d.latest()
	}

	return nil, nil
}

func (pointDB) GetUnprocessedConfirmedTxs(int) ([]*indexer.Tx, error) { return nil, nil }

// slowCall is a call in progress that ignores the context, as a database read does.
type slowCall struct {
	entered chan struct{}
	release chan struct{}
	ended   atomic.Bool
}

func newSlowCall() *slowCall {
	return &slowCall{entered: make(chan struct{}, 1), release: make(chan struct{})}
}

func (c *slowCall) run() {
	select {
	case c.entered <- struct{}{}:
	default:
	}

	<-c.release

	c.ended.Store(true)
}

func (c *slowCall) waitEntered(t *testing.T) {
	t.Helper()

	select {
	case <-c.entered:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "watch did not reach the slow call")
	}
}

// newTestObserver is an observer of the test chain, with fakes for the node and the syncer.
func newTestObserver(t *testing.T, ctx context.Context, db indexer.Database) *BitcoinChainObserverImpl {
	t.Helper()

	addrs := testutil.NewTestAddresses(t)
	cfg := *testutil.NewTestAppConfig(t, addrs).BitcoinChains[common.ChainIDStrBitcoin]

	observer, err := NewBitcoinChainObserver(
		ctx, &cfg, []string{addrs.Bridge}, []string{addrs.Bridge}, &core.BitcoinTxsReceiverMock{}, db, hclog.NewNullLogger(), hclog.NewNullLogger())
	require.NoError(t, err)

	observer.newSource = func() (nodeSource, error) { return deepNode{}, nil }
	observer.newSyncer = func() (blockSyncer, error) { return newFakeSyncer(), nil }

	return observer
}

// startWatching starts observer with the stall check every millisecond.
func startWatching(t *testing.T, observer *BitcoinChainObserverImpl) {
	t.Helper()

	observer.config.RestartSyncerPullCheck = time.Millisecond

	require.NoError(t, observer.Start())
}

// requireDisposeWaitsFor runs Dispose while watch is in call and requires that Dispose returned
// only after the call ended. The short wait before the release gives a Dispose that does not wait
// the chance to return early; the assertion does not rely on it.
func requireDisposeWaitsFor(t *testing.T, observer *BitcoinChainObserverImpl, call *slowCall) {
	t.Helper()

	ended := make(chan bool, 1)

	go func() {
		_ = observer.Dispose()

		ended <- call.ended.Load()
	}()

	select {
	case <-ended:
		require.FailNow(t, "Dispose returned while watch is in a call")
	case <-time.After(50 * time.Millisecond):
	}

	close(call.release)

	select {
	case got := <-ended:
		require.True(t, got, "Dispose returned before watch's call ended")
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Dispose did not return after watch's call ended")
	}
}

// AD-1307: Dispose returns only after the watchdog (watch) has returned, so the caller can close the
// indexer database: watch may be in the stall check or in a restart, both of which read it.
func TestDisposeWaitsForWatch(t *testing.T) {
	t.Parallel()

	slowStallCheck := func(call *slowCall) pointDB {
		return pointDB{latest: func() (*indexer.BlockPoint, error) {
			call.run()

			return nil, nil
		}}
	}

	t.Run("in the stall check", func(t *testing.T) {
		t.Parallel()

		call := newSlowCall()
		observer := newTestObserver(t, t.Context(), slowStallCheck(call))
		startWatching(t, observer)

		call.waitEntered(t)
		requireDisposeWaitsFor(t, observer, call)
	})

	t.Run("in a restart building the new syncer", func(t *testing.T) {
		t.Parallel()

		call := newSlowCall()
		observer := newTestObserver(t, t.Context(), pointDB{})

		builds := 0
		observer.newSyncer = func() (blockSyncer, error) {
			if builds++; builds > 1 {
				call.run() // the restart's: as indexer.NewBlockIndexer reads the meta of the database
			}

			return newFakeSyncer(), nil
		}

		startWatching(t, observer)

		call.waitEntered(t)
		requireDisposeWaitsFor(t, observer, call)
	})

	t.Run("twice at once", func(t *testing.T) {
		t.Parallel()

		call := newSlowCall()
		observer := newTestObserver(t, t.Context(), slowStallCheck(call))
		startWatching(t, observer)

		call.waitEntered(t)

		go func() { _ = observer.Dispose() }()

		<-observer.closedCh // the first Dispose has marked the observer disposed

		requireDisposeWaitsFor(t, observer, call)
	})
}

// AD-1307: a restart once the owner stopped touches nothing: it neither closes the syncer nor
// builds one (that reads the indexer database).
func TestRestartDoesNothingOnceStopped(t *testing.T) {
	t.Parallel()

	t.Run("after Dispose", func(t *testing.T) {
		t.Parallel()

		observer := newTestObserver(t, t.Context(), pointDB{})
		old := newFakeSyncer()
		observer.setSyncer(old)
		require.NoError(t, observer.Dispose())

		built := 0
		observer.newSyncer = func() (blockSyncer, error) {
			built++

			return newFakeSyncer(), nil
		}

		require.Equal(t, int32(1), old.closes.Load(), "Dispose closed the syncer")

		require.NoError(t, observer.restart())
		require.Zero(t, built, "no syncer is built after Dispose")
		require.Equal(t, int32(1), old.closes.Load(), "the restart touches nothing after Dispose")
		require.Same(t, blockSyncer(old), observer.currentSyncer())
	})

	t.Run("the owner stops while the old syncer is closed", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		observer := newTestObserver(t, ctx, pointDB{})
		observer.setSyncer(&stoppingOnCloseSyncer{fakeSyncer: newFakeSyncer(), stop: cancel})

		built := 0
		observer.newSyncer = func() (blockSyncer, error) {
			built++

			return newFakeSyncer(), nil
		}

		require.NoError(t, observer.restart())
		require.Zero(t, built, "no syncer is built once the owner stopped")
	})

	t.Run("a live observer restarts", func(t *testing.T) {
		t.Parallel()

		observer := newTestObserver(t, t.Context(), pointDB{})
		old := newFakeSyncer()
		observer.setSyncer(old)

		replacement := newFakeSyncer()
		observer.newSyncer = func() (blockSyncer, error) { return replacement, nil }

		require.NoError(t, observer.restart())
		require.Equal(t, int32(1), old.closes.Load())
		require.Same(t, blockSyncer(replacement), observer.currentSyncer())
		require.NoError(t, observer.Dispose())
	})
}

// stoppingOnCloseSyncer is a syncer whose Close comes with the owner's stop.
type stoppingOnCloseSyncer struct {
	*fakeSyncer
	stop context.CancelFunc
}

func (s *stoppingOnCloseSyncer) Close() error {
	s.stop()

	return s.fakeSyncer.Close()
}
