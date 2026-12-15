package chain

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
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

// AD-1274: nodeRpc.allowInsecureHttp reaches the oracle's node client; without it the library
// refuses credentials over plain http to a host that is not loopback. No request is made.
func TestNewBitcoindSourceAllowInsecureHTTP(t *testing.T) {
	t.Parallel()

	addrs := testutil.NewTestAddresses(t)
	cfg := testutil.NewTestAppConfig(t, addrs).BitcoinChains[common.ChainIDStrBitcoin]
	cfg.NodeRPC = bitcointx.NodeRPC{URL: "http://10.0.0.5:8332", User: "u", Password: "p", AllowInsecureHTTP: true}

	_, err := newBitcoindSource(cfg, btccommon.NetworkRegtest, hclog.NewNullLogger())
	require.NoError(t, err)

	cfg.NodeRPC.AllowInsecureHTTP = false
	_, err = newBitcoindSource(cfg, btccommon.NetworkRegtest, hclog.NewNullLogger())
	require.ErrorIs(t, err, provider.ErrInvalidConfig)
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

// fakeIndexerHandler stands in for the BlockIndexer under firstSyncHandler.
type fakeIndexerHandler struct {
	forwardErr error
	retried    int
}

func (h *fakeIndexerHandler) RollForward(indexer.BlockHeader, indexer.BlockRetriever) error {
	return h.forwardErr
}

func (h *fakeIndexerHandler) RollBackward(indexer.BlockPoint) error { return nil }
func (h *fakeIndexerHandler) Reset() (indexer.BlockPoint, error)    { return indexer.BlockPoint{}, nil }
func (h *fakeIndexerHandler) AnchorHeight() int64                   { return 0 }
func (h *fakeIndexerHandler) SetAlertFunc(func(error))              {}
func (h *fakeIndexerHandler) RetryMissing(indexer.BlockRetriever)   { h.retried++ }

// tipRetriever is the syncer as the handler sees it: it knows the node's best height.
type tipRetriever struct {
	indexer.BlockRetriever
	tip int64
}

func (r tipRetriever) NodeTipHeight() int64 { return r.tip }

// AD-1307: the first sync is done when a pass reaches the node's best block with no error, either
// by rolling forward to it or by finding it already delivered (RetryMissing). The wrapper keeps
// every optional interface of the indexer, which the syncer finds by type assertion.
func TestFirstSyncHandler(t *testing.T) {
	t.Parallel()

	var synced atomic.Int32

	inner := &fakeIndexerHandler{}
	handler := &firstSyncHandler{indexerHandler: inner, onSynced: func() { synced.Add(1) }}

	var syncerHandler indexer.BlockSyncerHandler = handler

	_, ok := syncerHandler.(indexer.AnchorHeighter)
	require.True(t, ok)
	_, ok = syncerHandler.(indexer.AlertReceiver)
	require.True(t, ok)
	_, ok = syncerHandler.(indexer.IdleRetrier)
	require.True(t, ok)

	// below the tip: catching up
	require.NoError(t, handler.RollForward(indexer.BlockHeader{Height: 9}, tipRetriever{tip: 10}))
	require.Zero(t, synced.Load())

	// the tip is not known yet (-1 before the syncer asked the node)
	require.NoError(t, handler.RollForward(indexer.BlockHeader{Height: 0}, tipRetriever{tip: -1}))
	require.Zero(t, synced.Load())

	// the tip, but the indexer refused the block
	inner.forwardErr = errors.New("no prevouts")

	require.Error(t, handler.RollForward(indexer.BlockHeader{Height: 10}, tipRetriever{tip: 10}))
	require.Zero(t, synced.Load())

	inner.forwardErr = nil

	require.NoError(t, handler.RollForward(indexer.BlockHeader{Height: 10}, tipRetriever{tip: 10}))
	require.Equal(t, int32(1), synced.Load())

	handler.RetryMissing(tipRetriever{tip: 10})
	require.Equal(t, 1, inner.retried)
	require.Equal(t, int32(2), synced.Load())
}

// AD-1307: Synced is closed by the first clean sync, once.
func TestObserverSynced(t *testing.T) {
	t.Parallel()

	observer := newTestObserver(t, t.Context(), &core.BitcoinTxsReceiverMock{}, nil)

	select {
	case <-observer.Synced():
		require.FailNow(t, "synced before any sync pass")
	default:
	}

	observer.markSynced()
	observer.markSynced()

	select {
	case <-observer.Synced():
	default:
		require.FailNow(t, "not synced after a clean sync pass")
	}
}

// AD-1307: with a hand-over gate, the observer hands no tx to the receiver until the gate opens
// (after a restart the stored outbox may come from a replaced chain), then hands the outbox over
// at once.
func TestObserverHandsOverOnlyAfterTheGateOpens(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	receiver := &core.BitcoinTxsReceiverMock{
		NewUnprocessedTxsFn: func(_ string, txs []*indexer.Tx) ([]*indexer.Tx, error) {
			calls.Add(1)

			return txs, nil
		},
	}

	observer := newTestObserver(t, t.Context(), receiver, outboxDB{})
	gate := make(chan struct{})
	observer.SetHandOverGate(gate)
	observer.setSyncer(newFakeSyncer())

	require.NoError(t, observer.processOutbox())
	require.NoError(t, observer.confirmedBlockHandler(&indexer.Block{Height: 11}, nil))
	require.Zero(t, calls.Load(), "nothing is handed over before the gate opens")

	watchDone := make(chan struct{})

	go func() {
		defer close(watchDone)

		observer.watch()
	}()

	close(gate)

	require.Eventually(t, func() bool { return calls.Load() == 1 }, 5*time.Second, time.Millisecond,
		"the outbox is handed over when the gate opens")

	require.NoError(t, observer.processOutbox())
	require.Equal(t, int32(2), calls.Load())

	require.NoError(t, observer.Dispose())
	<-watchDone
}

// cancellingOutboxDB is an outbox whose read is in flight when the owner stops.
type cancellingOutboxDB struct {
	outboxDB
	cancel context.CancelFunc
}

func (d cancellingOutboxDB) GetUnprocessedConfirmedTxs(maxCnt int) ([]*indexer.Tx, error) {
	d.cancel()

	return d.outboxDB.GetUnprocessedConfirmedTxs(maxCnt)
}

// AD-1307: when the owner stops while the outbox is read, the txs read are not handed over.
func TestProcessOutboxDropsAReadThatTheStopOvertook(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	receiver := &core.BitcoinTxsReceiverMock{
		NewUnprocessedTxsFn: func(_ string, txs []*indexer.Tx) ([]*indexer.Tx, error) {
			calls.Add(1)

			return txs, nil
		},
	}

	ctx, cancel := context.WithCancel(t.Context())
	observer := newTestObserver(t, ctx, receiver, cancellingOutboxDB{cancel: cancel})

	require.NoError(t, observer.processOutbox())
	require.Zero(t, calls.Load())
}

// AD-1307: the syncer finds the optional interfaces of its handler by type assertion, so the
// wrapper around the BlockIndexer must implement every interface of the indexer package that the
// BlockIndexer implements. The indexer's sources are read so that an interface added there makes
// this test fail until it is listed (and, if the BlockIndexer implements it, wrapped).
func TestFirstSyncHandlerKeepsEveryInterfaceOfTheIndexer(t *testing.T) {
	t.Parallel()

	known := map[string]reflect.Type{
		"ErrorEmitter":       reflect.TypeOf((*indexer.ErrorEmitter)(nil)).Elem(),
		"Closable":           reflect.TypeOf((*indexer.Closable)(nil)).Elem(),
		"ChainSource":        reflect.TypeOf((*indexer.ChainSource)(nil)).Elem(),
		"BlockRetriever":     reflect.TypeOf((*indexer.BlockRetriever)(nil)).Elem(),
		"BlockSyncerHandler": reflect.TypeOf((*indexer.BlockSyncerHandler)(nil)).Elem(),
		"AnchorHeighter":     reflect.TypeOf((*indexer.AnchorHeighter)(nil)).Elem(),
		"HeadTrigger":        reflect.TypeOf((*indexer.HeadTrigger)(nil)).Elem(),
		"StorageHandler":     reflect.TypeOf((*indexer.StorageHandler)(nil)).Elem(),
		"Database":           reflect.TypeOf((*indexer.Database)(nil)).Elem(),
		"FeeStatsStorage":    reflect.TypeOf((*indexer.FeeStatsStorage)(nil)).Elem(),
		"FeeStatsDatabase":   reflect.TypeOf((*indexer.FeeStatsDatabase)(nil)).Elem(),
		"TipHinter":          reflect.TypeOf((*indexer.TipHinter)(nil)).Elem(),
		"IdleRetrier":        reflect.TypeOf((*indexer.IdleRetrier)(nil)).Elem(),
		"AlertReceiver":      reflect.TypeOf((*indexer.AlertReceiver)(nil)).Elem(),
		"FeeChainSource":     reflect.TypeOf((*indexer.FeeChainSource)(nil)).Elem(),
	}

	// in module mode go/build asks the go command where the package is: go must be on PATH
	pkg, err := build.Default.Import("github.com/Ethernal-Tech/bitcoin-infrastructure/indexer", ".", build.FindOnly)
	require.NoError(t, err)

	fset := token.NewFileSet()
	declared := []string{}

	for _, name := range pkgGoFiles(t, pkg.Dir) {
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		require.NoError(t, err)

		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}

			for _, spec := range gen.Specs {
				typeSpec, ok := spec.(*ast.TypeSpec)
				if !ok || !typeSpec.Name.IsExported() {
					continue
				}

				if _, isInterface := typeSpec.Type.(*ast.InterfaceType); isInterface {
					declared = append(declared, typeSpec.Name.Name)
				}
			}
		}
	}

	require.NotEmpty(t, declared)

	indexerType := reflect.TypeOf(&indexer.BlockIndexer{})
	wrapperType := reflect.TypeOf(&firstSyncHandler{})

	for _, name := range declared {
		iface, ok := known[name]
		require.True(t, ok, "the indexer declares the interface %s: list it in this test", name)

		if indexerType.Implements(iface) {
			require.True(t, wrapperType.Implements(iface),
				"*indexer.BlockIndexer implements %s, firstSyncHandler must too", name)
		}
	}
}

// pkgGoFiles lists the non-test Go files of a package directory.
func pkgGoFiles(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	files := []string{}

	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() && strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
			files = append(files, filepath.Join(dir, name))
		}
	}

	return files
}

// fatalOnCloseSyncer is a syncer whose fatal error comes while the watchdog checks the stall: it is
// in the buffered ErrorCh once Close returns, as with the indexer's syncer.
type fatalOnCloseSyncer struct {
	fakeSyncer
	err error
}

func (s *fatalOnCloseSyncer) Close() error {
	s.errCh <- s.err

	return nil
}

// AD-1307 (Codex review): a fatal error that comes while the watchdog restarts a stalled syncer is
// reported, not lost with the old syncer, and no new syncer is started.
func TestRestartReportsAFatalErrorOfTheOldSyncer(t *testing.T) {
	t.Parallel()

	observer := newTestObserver(t, t.Context(), &core.BitcoinTxsReceiverMock{}, nil)

	var reported []error

	observer.SetFatalErrorHook(func(_ string, err error) { reported = append(reported, err) })

	old := &fatalOnCloseSyncer{fakeSyncer: *newFakeSyncer(), err: fmt.Errorf("%w: deep reorg", indexer.ErrBlockIndexerFatal)}
	observer.setSyncer(old)

	started := 0
	observer.newSyncer = func() (blockSyncer, error) {
		started++

		return newFakeSyncer(), nil
	}

	fatal, err := observer.restart()
	require.NoError(t, err)
	require.True(t, fatal)
	require.Len(t, reported, 1)
	require.ErrorIs(t, reported[0], indexer.ErrBlockIndexerFatal)
	require.Zero(t, started, "no new syncer after a fatal error")
	require.Same(t, blockSyncer(old), observer.currentSyncer())

	// a stall without a fatal error restarts the syncer
	observer.setSyncer(newFakeSyncer())

	fatal, err = observer.restart()
	require.NoError(t, err)
	require.False(t, fatal)
	require.Equal(t, 1, started)
	require.Len(t, reported, 1)
	require.NoError(t, observer.Dispose())
}

// txsOutboxDB is an indexer database whose outbox holds txs.
type txsOutboxDB struct {
	outboxDB
	txs []*indexer.Tx
}

func (d txsOutboxDB) GetUnprocessedConfirmedTxs(int) ([]*indexer.Tx, error) { return d.txs, nil }

// AD-1307 (Codex review): the hand-over that starts when the gate opens does not hold back the
// fatal error of the syncer. While the receiver is still busy with the outbox, the fatal error
// reaches the hook (the owner stops) and the rest of the outbox is not handed over.
func TestWatchReportsAFatalErrorWhileTheGateHandOverIsBlocked(t *testing.T) {
	t.Parallel()

	entered := make(chan struct{}, 1)
	release := make(chan struct{})

	var calls atomic.Int32

	receiver := &core.BitcoinTxsReceiverMock{
		NewUnprocessedTxsFn: func(_ string, txs []*indexer.Tx) ([]*indexer.Tx, error) {
			calls.Add(1)

			entered <- struct{}{}

			<-release

			return txs, nil
		},
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	db := txsOutboxDB{txs: []*indexer.Tx{testutil.NewTestTx(1, 10, nil, nil), testutil.NewTestTx(2, 10, nil, nil)}}
	observer := newTestObserver(t, ctx, receiver, db)
	observer.handOverChunk = 1

	reported := make(chan error, 1)

	// as the oracle does: the hook stops the owner
	observer.SetFatalErrorHook(func(_ string, err error) {
		cancel()

		reported <- err
	})

	gate := make(chan struct{})
	observer.SetHandOverGate(gate)

	syncer := newFakeSyncer()
	observer.setSyncer(syncer)

	watchDone := make(chan struct{})

	go func() {
		defer close(watchDone)

		observer.watch()
	}()

	close(gate)

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the outbox was not handed over when the gate opened")
	}

	syncer.errCh <- fmt.Errorf("%w: deep reorg", indexer.ErrBlockIndexerFatal)

	select {
	case err := <-reported:
		require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)
	case <-time.After(5 * time.Second):
		close(release)
		require.FailNow(t, "the fatal error waited for the hand-over")
	}

	require.Error(t, ctx.Err(), "the owner stopped while the hand-over is still blocked")

	select {
	case <-watchDone:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "watch did not return after the fatal error")
	}

	close(release)
	require.NoError(t, observer.Dispose()) // waits for the hand-over
	require.Equal(t, int32(1), calls.Load(), "the chunk after the stop is not handed over")
}

// AD-1307 (Codex review): the outbox goes to the receiver in chunks, and the hand-over stops
// between two chunks when the owner stops.
func TestProcessOutboxStopsBetweenChunks(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var (
		calls  atomic.Int32
		marked atomic.Int32
	)

	receiver := &core.BitcoinTxsReceiverMock{
		NewUnprocessedTxsFn: func(_ string, txs []*indexer.Tx) ([]*indexer.Tx, error) {
			if calls.Add(1) == 2 {
				cancel()
			}

			return txs, nil
		},
	}

	db := &markCountingDB{
		txsOutboxDB: txsOutboxDB{txs: []*indexer.Tx{
			testutil.NewTestTx(1, 10, nil, nil), testutil.NewTestTx(2, 10, nil, nil),
			testutil.NewTestTx(3, 10, nil, nil), testutil.NewTestTx(4, 10, nil, nil),
			testutil.NewTestTx(5, 10, nil, nil),
		}},
		marked: &marked,
	}

	observer := newTestObserver(t, ctx, receiver, db)
	observer.handOverChunk = 2

	require.NoError(t, observer.processOutbox())
	require.Equal(t, int32(2), calls.Load(), "the third chunk is not handed over after the stop")
	require.Equal(t, int32(4), marked.Load(), "the chunks handed over are marked processed")
}

// markCountingDB counts the txs marked processed.
type markCountingDB struct {
	txsOutboxDB
	marked *atomic.Int32
}

func (d *markCountingDB) MarkConfirmedTxsProcessed(txs []*indexer.Tx) error {
	d.marked.Add(int32(len(txs)))

	return nil
}

// failingSyncer is a syncer whose Sync always fails, so the observer retries it.
type failingSyncer struct {
	fakeSyncer
	syncs atomic.Int32
}

func (s *failingSyncer) Sync() error {
	s.syncs.Add(1)

	return errors.New("node unreachable")
}

// AD-1307 (security review): once the watchdog replaced a syncer, or the observer was disposed,
// the retries of its Sync stop: a stale Sync would reset the shared indexer database and start a
// goroutine no one closes.
func TestRestartRetiresTheSyncerItReplaces(t *testing.T) {
	t.Parallel()

	observer := newTestObserver(t, t.Context(), &core.BitcoinTxsReceiverMock{}, nil)
	observer.syncerRetryDelay = time.Millisecond

	old := &failingSyncer{fakeSyncer: *newFakeSyncer()}
	oldStartCtx := observer.setSyncer(old)
	startDone := make(chan struct{})

	go func() {
		defer close(startDone)

		observer.startSyncer(oldStartCtx, old)
	}()

	require.Eventually(t, func() bool { return old.syncs.Load() >= 2 }, 5*time.Second, time.Millisecond)

	replacement := &failingSyncer{fakeSyncer: *newFakeSyncer()}
	observer.newSyncer = func() (blockSyncer, error) { return replacement, nil }

	fatal, err := observer.restart()
	require.NoError(t, err)
	require.False(t, fatal)

	select {
	case <-startDone:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the replaced syncer is still retried")
	}

	syncs := old.syncs.Load()

	require.Eventually(t, func() bool { return replacement.syncs.Load() >= 2 }, 5*time.Second, time.Millisecond)
	require.Equal(t, syncs, old.syncs.Load(), "the replaced syncer is not started again")

	// an attempt already past the retry delay when the syncer is replaced does not start it either
	require.ErrorIs(t, observer.syncIfCurrent(oldStartCtx, old), context.Canceled)
	require.Equal(t, syncs, old.syncs.Load())

	// Dispose retires the current syncer: its start context is cancelled and its retry loop ends
	current := &failingSyncer{fakeSyncer: *newFakeSyncer()}
	currentStartCtx := observer.setSyncer(current)
	currentDone := make(chan struct{})

	go func() {
		defer close(currentDone)

		observer.startSyncer(currentStartCtx, current)
	}()

	require.Eventually(t, func() bool { return current.syncs.Load() >= 1 }, 5*time.Second, time.Millisecond)
	require.NoError(t, observer.Dispose())
	require.ErrorIs(t, currentStartCtx.Err(), context.Canceled)

	select {
	case <-currentDone:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "a disposed observer still retries its syncer")
	}
}

// AD-1307 (security review): a syncer the watchdog closed is not started again when no new syncer
// can be built in its place.
func TestRestartRetiresTheOldSyncerWhenNoNewOneIsBuilt(t *testing.T) {
	t.Parallel()

	observer := newTestObserver(t, t.Context(), &core.BitcoinTxsReceiverMock{}, nil)
	observer.syncerRetryDelay = time.Millisecond

	old := &failingSyncer{fakeSyncer: *newFakeSyncer()}
	startDone := make(chan struct{})

	go func() {
		defer close(startDone)

		observer.startSyncer(observer.setSyncer(old), old)
	}()

	require.Eventually(t, func() bool { return old.syncs.Load() >= 2 }, 5*time.Second, time.Millisecond)

	observer.newSyncer = func() (blockSyncer, error) { return nil, errors.New("no node") }

	fatal, err := observer.restart()
	require.Error(t, err)
	require.False(t, fatal)

	select {
	case <-startDone:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the closed syncer is still retried")
	}

	require.NoError(t, observer.Dispose())
}

// blockedHandOver is an observer whose gate's hand-over (one tx) is in the receiver until release
// is closed.
type blockedHandOver struct {
	observer *BitcoinChainObserverImpl
	release  chan struct{}
	calls    atomic.Int32
	marked   atomic.Int32
}

func newBlockedHandOver(t *testing.T) *blockedHandOver {
	t.Helper()

	b := &blockedHandOver{release: make(chan struct{})}
	entered := make(chan struct{}, 1)

	receiver := &core.BitcoinTxsReceiverMock{
		NewUnprocessedTxsFn: func(_ string, txs []*indexer.Tx) ([]*indexer.Tx, error) {
			if b.calls.Add(1) == 1 {
				entered <- struct{}{}

				<-b.release
			}

			return txs, nil
		},
	}

	db := &markCountingDB{txsOutboxDB: txsOutboxDB{txs: []*indexer.Tx{testutil.NewTestTx(1, 10, nil, nil)}}, marked: &b.marked}
	b.observer = newTestObserver(t, t.Context(), receiver, db)

	gate := make(chan struct{})
	b.observer.SetHandOverGate(gate)
	b.observer.setSyncer(newFakeSyncer())

	go b.observer.watch()

	close(gate)

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the outbox was not handed over when the gate opened")
	}

	return b
}

// dispose calls Dispose on its own goroutine. The returned channel tells, when Dispose returns,
// whether the hand-over had ended (its tx was marked processed).
func (b *blockedHandOver) dispose() <-chan bool {
	ended := make(chan bool, 1)

	go func() {
		_ = b.observer.Dispose()

		ended <- b.marked.Load() == 1
	}()

	return ended
}

// releaseAndRequireWaited releases the receiver and requires that every Dispose returned after the
// hand-over ended. The short wait before the release gives a Dispose that does not wait the
// chance to return early; the assertion itself does not depend on it.
func (b *blockedHandOver) releaseAndRequireWaited(t *testing.T, disposes ...<-chan bool) {
	t.Helper()

	for _, ended := range disposes {
		select {
		case <-ended:
			require.FailNow(t, "Dispose returned while the hand-over is in the receiver")
		case <-time.After(50 * time.Millisecond):
		}
	}

	close(b.release)

	for _, ended := range disposes {
		select {
		case got := <-ended:
			require.True(t, got, "Dispose returned before the hand-over ended")
		case <-time.After(5 * time.Second):
			require.FailNow(t, "Dispose did not return after the hand-over")
		}
	}
}

// AD-1307: Dispose waits for the hand-over that started when the gate opened (the caller closes
// the databases next), also when it is called twice at once (the fatal stop and a shutdown), and a
// disposed observer hands nothing over, also when the gate opens after Dispose.
func TestDisposeWaitsForTheGateHandOver(t *testing.T) {
	t.Parallel()

	t.Run("once", func(t *testing.T) {
		t.Parallel()

		b := newBlockedHandOver(t)
		b.releaseAndRequireWaited(t, b.dispose())

		require.NoError(t, b.observer.processOutbox())
		require.NoError(t, b.observer.confirmedBlockHandler(&indexer.Block{Height: 11}, nil))
		require.Equal(t, int32(1), b.calls.Load(), "a disposed observer hands nothing over")
	})

	t.Run("twice at once", func(t *testing.T) {
		t.Parallel()

		b := newBlockedHandOver(t)
		first := b.dispose()

		<-b.observer.closedCh // the first Dispose has marked the observer disposed

		second := b.dispose()

		b.releaseAndRequireWaited(t, second, first)
	})

	t.Run("the gate opens after Dispose", func(t *testing.T) {
		t.Parallel()

		var calls atomic.Int32

		receiver := &core.BitcoinTxsReceiverMock{
			NewUnprocessedTxsFn: func(_ string, txs []*indexer.Tx) ([]*indexer.Tx, error) {
				calls.Add(1)

				return txs, nil
			},
		}

		observer := newTestObserver(t, t.Context(), receiver, outboxDB{})
		gate := make(chan struct{})
		observer.SetHandOverGate(gate)
		observer.setSyncer(newFakeSyncer())

		require.NoError(t, observer.Dispose())
		close(gate)

		observer.handOverInBackground() // what watch does when the gate opens
		require.NoError(t, observer.Dispose())
		require.NoError(t, observer.processOutbox())
		require.Zero(t, calls.Load(), "a disposed observer hands nothing over")
	})
}

// AD-1307 (concurrency review): a syncer set after Dispose (a Start after Dispose) is not started.
func TestASyncerSetAfterDisposeIsNotStarted(t *testing.T) {
	t.Parallel()

	observer := newTestObserver(t, t.Context(), &core.BitcoinTxsReceiverMock{}, nil)
	require.NoError(t, observer.Dispose())

	syncer := &failingSyncer{fakeSyncer: *newFakeSyncer()}
	startCtx := observer.setSyncer(syncer)

	require.ErrorIs(t, observer.syncIfCurrent(startCtx, syncer), context.Canceled)
	require.Zero(t, syncer.syncs.Load())
}

// closeTrackingSyncer records whether it was closed.
type closeTrackingSyncer struct {
	fakeSyncer
	closed atomic.Bool
}

func (s *closeTrackingSyncer) Close() error {
	s.closed.Store(true)

	return nil
}

// AD-1307 (concurrency review): when Dispose runs while the watchdog builds a new syncer, the new
// syncer is closed and not installed.
func TestRestartClosesTheNewSyncerWhenDisposedMeanwhile(t *testing.T) {
	t.Parallel()

	observer := newTestObserver(t, t.Context(), &core.BitcoinTxsReceiverMock{}, nil)
	old := newFakeSyncer()
	observer.setSyncer(old)

	built := &closeTrackingSyncer{fakeSyncer: *newFakeSyncer()}
	observer.newSyncer = func() (blockSyncer, error) {
		require.NoError(t, observer.Dispose())

		return built, nil
	}

	fatal, err := observer.restart()
	require.NoError(t, err)
	require.False(t, fatal)
	require.True(t, built.closed.Load(), "the syncer built during Dispose is closed")
	require.Same(t, blockSyncer(old), observer.currentSyncer())
}
