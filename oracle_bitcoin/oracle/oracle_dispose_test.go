package oracle

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

// slowWorker is a tx processor, an expected txs fetcher or a confirmed blocks submitter that is in
// a call (a database or bridge call) when the oracle is disposed: the call ignores the context and
// ends only when release is closed.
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

// AD-1307 (Codex review): Dispose returns only after the tx processor, the expected txs fetcher
// and the confirmed blocks submitters have returned, because the caller closes the databases they
// use after Dispose.
func TestDisposeWaitsForTheComponents(t *testing.T) {
	t.Parallel()

	for _, slow := range []string{"tx processor", "expected txs fetcher", "confirmed blocks submitter"} {
		t.Run(slow, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(t.Context())
			worker := newSlowWorker()
			processor, fetcher := newFakeLoop(ctx), newFakeLoop(ctx)
			submitters := []core.ConfirmedBlocksSubmitter{newFakeSubmitter()}

			var (
				txsProcessor       interface{ Start() } = processor
				expectedTxsFetcher interface{ Start() } = fetcher
			)

			switch slow {
			case "tx processor":
				txsProcessor = worker
			case "expected txs fetcher":
				expectedTxsFetcher = worker
			default:
				submitters = append(submitters, slowSubmitter{worker})
			}

			observer := newFakeObserver(common.ChainIDStrBitcoin)
			close(observer.synced)

			o := newOracle(ctx, cancel, nil, txsProcessor, expectedTxsFetcher,
				[]core.BitcoinChainObserver{observer}, submitters, hclog.NewNullLogger())
			require.NoError(t, o.Start())

			select {
			case <-worker.entered:
			case <-time.After(waitFor):
				require.FailNow(t, "the "+slow+" did not start")
			}

			// tells, when Dispose returns, whether the slow call had ended
			ended := make(chan bool, 1)

			go func() {
				require.NoError(t, o.Dispose())

				ended <- worker.ended.Load()
			}()

			// a Dispose that does not wait returns now; the assertion below does not rely on it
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

			require.Equal(t, int32(1), observer.disposed.Load())
		})
	}
}

// AD-1307: Dispose before the first sync waits for nothing that was never started, and a second
// Dispose returns too.
func TestDisposeBeforeTheFirstSyncReturns(t *testing.T) {
	t.Parallel()

	f := newFakeOracle(t)
	require.NoError(t, f.Start())

	done := make(chan struct{})

	go func() {
		defer close(done)

		require.NoError(t, f.Dispose())
		require.NoError(t, f.Dispose())
	}()

	requireClosed(t, done, "Dispose")
	require.False(t, f.anyStarted())
}
