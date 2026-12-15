package chain

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/stretchr/testify/require"
)

// deepNode is a node whose tip is far above anything the indexer confirmed, so the stall check
// finds a stall. bestHash, when set, replaces its GetBestBlockHash.
type deepNode struct {
	nodeSource
	bestHash func(ctx context.Context) (chainhash.Hash, error)
}

func (n deepNode) GetBestBlockHash(ctx context.Context) (chainhash.Hash, error) {
	if n.bestHash != nil {
		return n.bestHash(ctx)
	}

	return chainhash.Hash{1}, nil
}

func (deepNode) GetBlockHeader(context.Context, chainhash.Hash) (provider.BlockHeader, error) {
	return provider.BlockHeader{Height: 1000}, nil
}

// pointDB is an indexer database whose latest confirmed point is read by the stall check;
// latest, when set, replaces the read.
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

// watchingObserver is a started observer (no node, a fake syncer) whose watch runs the stall check
// every millisecond; configure, if any, runs before Start.
func watchingObserver(
	t *testing.T, ctx context.Context, db indexer.Database, node nodeSource, configure ...func(*BitcoinChainObserverImpl),
) *BitcoinChainObserverImpl {
	t.Helper()

	observer := newTestObserver(t, ctx, &core.BitcoinTxsReceiverMock{}, db)
	observer.config.RestartSyncerPullCheck = time.Millisecond
	observer.newSource = func() (nodeSource, error) { return node, nil }
	observer.newSyncer = func() (blockSyncer, error) { return newFakeSyncer(), nil }

	for _, c := range configure {
		c(observer)
	}

	require.NoError(t, observer.Start())

	return observer
}

// waitEntered waits until watch is in call.
func waitEntered(t *testing.T, call *slowCall) {
	t.Helper()

	select {
	case <-call.entered:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "watch did not reach the slow call")
	}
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

// AD-1307 (Codex review): Dispose returns only after watch has returned, so the caller can close
// the databases: watch may be in the stall check or in a restart, both of which read them.
func TestDisposeWaitsForWatch(t *testing.T) {
	t.Parallel()

	t.Run("in the stall check", func(t *testing.T) {
		t.Parallel()

		call := newSlowCall()
		db := pointDB{latest: func() (*indexer.BlockPoint, error) {
			call.run()

			return nil, nil
		}}

		observer := watchingObserver(t, t.Context(), db, deepNode{})
		waitEntered(t, call)
		requireDisposeWaitsFor(t, observer, call)
	})

	t.Run("in a restart building the new syncer", func(t *testing.T) {
		t.Parallel()

		call := newSlowCall()
		built := &closeTrackingSyncer{fakeSyncer: *newFakeSyncer()}

		observer := watchingObserver(t, t.Context(), pointDB{}, deepNode{}, func(o *BitcoinChainObserverImpl) {
			builds := 0
			o.newSyncer = func() (blockSyncer, error) {
				if builds++; builds == 1 {
					return newFakeSyncer(), nil // Start's syncer
				}

				call.run() // the restart's: as indexer.NewBlockIndexer reads the meta of the database

				return built, nil
			}
		})

		waitEntered(t, call)
		requireDisposeWaitsFor(t, observer, call)
		require.True(t, built.closed.Load(), "the syncer built during Dispose is closed")
		require.NotSame(t, blockSyncer(built), observer.currentSyncer())
	})

	t.Run("twice at once", func(t *testing.T) {
		t.Parallel()

		call := newSlowCall()
		db := pointDB{latest: func() (*indexer.BlockPoint, error) {
			call.run()

			return nil, nil
		}}

		observer := watchingObserver(t, t.Context(), db, deepNode{})
		waitEntered(t, call)

		go func() { _ = observer.Dispose() }()

		<-observer.closedCh // the first Dispose has marked the observer disposed

		requireDisposeWaitsFor(t, observer, call)
	})
}

// AD-1307 (Codex review): Dispose stops a node call of the stall check in progress instead of
// waiting for its timeout.
func TestDisposeStopsTheNodeCallOfTheStallCheck(t *testing.T) {
	t.Parallel()

	entered := make(chan struct{}, 1)
	node := deepNode{bestHash: func(ctx context.Context) (chainhash.Hash, error) {
		select {
		case entered <- struct{}{}:
		default:
		}

		<-ctx.Done()

		return chainhash.Hash{}, ctx.Err()
	}}

	observer := watchingObserver(t, t.Context(), pointDB{}, node)

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "watch did not reach the node call")
	}

	done := make(chan struct{})

	go func() {
		defer close(done)

		_ = observer.Dispose()
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Dispose waited for the node call")
	}
}

// AD-1307 (Codex review): a restart after the owner stopped touches nothing: it builds no syncer
// (that reads the indexer database) and reports no fatal error of the closed syncer.
func TestRestartDoesNothingOnceStopped(t *testing.T) {
	t.Parallel()

	t.Run("disposed before the restart", func(t *testing.T) {
		t.Parallel()

		observer := newTestObserver(t, t.Context(), &core.BitcoinTxsReceiverMock{}, nil)

		old := newFakeSyncer()
		old.errCh <- errors.New("a fatal error of the closed syncer")

		observer.setSyncer(old)

		var reported atomic.Int32

		observer.SetFatalErrorHook(func(string, error) { reported.Add(1) })

		built := 0
		observer.newSyncer = func() (blockSyncer, error) {
			built++

			return newFakeSyncer(), nil
		}

		require.NoError(t, observer.Dispose())

		fatal, err := observer.restart()
		require.NoError(t, err)
		require.False(t, fatal)
		require.Zero(t, built, "no syncer is built")
		require.Zero(t, reported.Load(), "nothing is reported after Dispose")
	})

	t.Run("the owner stops while the old syncer is closed", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		observer := newTestObserver(t, ctx, &core.BitcoinTxsReceiverMock{}, nil)
		observer.setSyncer(&stoppingOnCloseSyncer{fakeSyncer: *newFakeSyncer(), stop: cancel})

		built := 0
		observer.newSyncer = func() (blockSyncer, error) {
			built++

			return newFakeSyncer(), nil
		}

		fatal, err := observer.restart()
		require.NoError(t, err)
		require.False(t, fatal)
		require.Zero(t, built, "no syncer is built once the owner stopped")
	})
}

// stoppingOnCloseSyncer is a syncer whose Close comes with the owner's stop.
type stoppingOnCloseSyncer struct {
	fakeSyncer
	stop context.CancelFunc
}

func (s *stoppingOnCloseSyncer) Close() error {
	s.stop()

	return nil
}
