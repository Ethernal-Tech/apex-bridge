package chain

import (
	"bytes"
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

func TestIsStalled(t *testing.T) {
	t.Parallel()

	before := int64(indexer.BeforeGenesisHeight)
	point := func(h int64) *indexer.BlockPoint { return &indexer.BlockPoint{Height: h} }

	// confirmations = 3: with the tip at 110 the newest confirmable height is 108
	t.Run("up to date is not a stall", func(t *testing.T) {
		t.Parallel()

		require.False(t, IsStalled(108, point(108), 110, 3, 0))
	})

	t.Run("behind and no progress is a stall", func(t *testing.T) {
		t.Parallel()

		require.True(t, IsStalled(100, point(100), 110, 3, 0))
	})

	t.Run("behind but progressing is not a stall", func(t *testing.T) {
		t.Parallel()

		require.False(t, IsStalled(95, point(100), 110, 3, 0))
	})

	t.Run("nothing confirmed yet", func(t *testing.T) {
		t.Parallel()

		require.True(t, IsStalled(before, nil, 110, 3, 5))
		// the chain is not deep enough yet
		require.False(t, IsStalled(before, nil, 6, 3, 5))
	})
}

// AD-1271: the observer logs the node endpoint without its credentials, in the JSON format too.
func TestObserverStartDoesNotLogCredentials(t *testing.T) {
	t.Parallel()

	addrs := testutil.NewTestAddresses(t)
	cfg := testutil.NewTestAppConfig(t, addrs).BitcoinChains[common.ChainIDStrBitcoin]
	// plain http to a remote host with credentials: the node client refuses it when it is built,
	// before any request, so Start fails right after the log line without a node
	cfg.NodeRPC = bitcointx.NodeRPC{URL: "http://node.example/SECRETKEY", User: "SECRETUSER", Password: "SECRETPASS"}

	for _, json := range []bool{false, true} {
		var buf bytes.Buffer

		logger := hclog.New(&hclog.LoggerOptions{Output: &buf, JSONFormat: json, Level: hclog.Debug})

		observer, err := NewBitcoinChainObserver(
			t.Context(), cfg, []string{addrs.Bridge}, &core.BitcoinTxsReceiverMock{}, nil, logger, logger)
		require.NoError(t, err)

		require.ErrorContains(t, observer.Start(), "failed to create the node client")
		require.Contains(t, buf.String(), "Starting bitcoin chain observer")
		require.NotContains(t, buf.String(), "SECRET", "json=%v", json)
	}
}

// fakeSyncer stands in for the indexer's block syncer: the test sends its fatal error.
type fakeSyncer struct {
	errCh   chan error
	alertCh chan error
}

func newFakeSyncer() *fakeSyncer {
	return &fakeSyncer{errCh: make(chan error, 1), alertCh: make(chan error, 1)}
}

func (s *fakeSyncer) Sync() error           { return nil }
func (s *fakeSyncer) Close() error          { return nil }
func (s *fakeSyncer) ErrorCh() <-chan error { return s.errCh }
func (s *fakeSyncer) AlertCh() <-chan error { return s.alertCh }

func newTestObserver(
	t *testing.T, ctx context.Context, receiver core.BitcoinTxsReceiver, indexerDB indexer.Database,
) *BitcoinChainObserverImpl {
	t.Helper()

	addrs := testutil.NewTestAddresses(t)
	cfg := testutil.NewTestAppConfig(t, addrs).BitcoinChains[common.ChainIDStrBitcoin]
	// the watchdog must not fire in a test: it would ask the node for its tip
	cfg.RestartSyncerPullCheck = time.Hour

	observer, err := NewBitcoinChainObserver(
		ctx, cfg, []string{addrs.Bridge}, receiver, indexerDB, hclog.NewNullLogger(), hclog.NewNullLogger())
	require.NoError(t, err)

	return observer
}

// AD-1307: a fatal error of the syncer (a deep reorg, an inconsistency between the node and the
// stored state) reaches the fatal error hook, so the owner of the observer can stop.
func TestWatchReportsTheFatalSyncerError(t *testing.T) {
	t.Parallel()

	observer := newTestObserver(t, t.Context(), &core.BitcoinTxsReceiverMock{}, nil)

	type fatal struct {
		chainID string
		err     error
	}

	reported := make(chan fatal, 2)

	observer.SetFatalErrorHook(func(chainID string, err error) { reported <- fatal{chainID, err} })

	syncer := newFakeSyncer()
	observer.setSyncer(syncer)

	watchDone := make(chan struct{})

	go func() {
		defer close(watchDone)

		observer.watch()
	}()

	fatalErr := fmt.Errorf("%w: deep reorg", indexer.ErrBlockIndexerFatal)
	syncer.errCh <- fatalErr

	select {
	case got := <-reported:
		require.Equal(t, common.ChainIDStrBitcoin, got.chainID)
		require.ErrorIs(t, got.err, indexer.ErrBlockIndexerFatal)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the fatal syncer error did not reach the hook")
	}

	select {
	case <-watchDone:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "watch did not return after the fatal syncer error")
	}

	require.Empty(t, reported, "the hook is called once")
	require.NoError(t, observer.Dispose())
	require.NoError(t, observer.Dispose())
}

// outboxDB is an indexer database whose outbox always holds one tx.
type outboxDB struct {
	indexer.Database
}

func (outboxDB) GetUnprocessedConfirmedTxs(int) ([]*indexer.Tx, error) {
	return []*indexer.Tx{testutil.NewTestTx(1, 10, nil, nil)}, nil
}

func (outboxDB) GetLatestConfirmedPoint() (*indexer.BlockPoint, error) {
	return &indexer.BlockPoint{Height: 10}, nil
}

func (outboxDB) MarkConfirmedTxsProcessed([]*indexer.Tx) error { return nil }

// AD-1307: once the owner's context is cancelled (the oracle stopped after a fatal indexer error),
// the observer hands no more txs to the receiver, also when another chain's syncer goes on.
func TestProcessOutboxStopsWhenTheContextIsCancelled(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	receiver := &core.BitcoinTxsReceiverMock{
		NewUnprocessedTxsFn: func(_ string, txs []*indexer.Tx) ([]*indexer.Tx, error) {
			calls.Add(1)

			return txs, nil
		},
	}

	ctx, cancel := context.WithCancel(t.Context())
	observer := newTestObserver(t, ctx, receiver, outboxDB{})

	require.NoError(t, observer.processOutbox())
	require.Equal(t, int32(1), calls.Load())

	cancel()

	require.NoError(t, observer.processOutbox())
	require.NoError(t, observer.confirmedBlockHandler(&indexer.Block{Height: 11}, nil))
	require.Equal(t, int32(1), calls.Load(), "no tx is handed over after the stop")
}
