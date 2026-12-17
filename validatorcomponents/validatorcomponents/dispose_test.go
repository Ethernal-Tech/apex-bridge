package validatorcomponents

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

type waitingBatcherManager struct {
	ctx      context.Context
	running  atomic.Bool
	startedC chan struct{}
}

func (w *waitingBatcherManager) Start() {
	w.running.Store(true)
	close(w.startedC)

	go func() {
		<-w.ctx.Done()
		time.Sleep(100 * time.Millisecond) // a batcher finishing the call it was in
		w.running.Store(false)
	}()
}

func (w *waitingBatcherManager) Wait() {
	for w.running.Load() {
		time.Sleep(5 * time.Millisecond)
	}
}

// AD-1278: Dispose cancels the context the components own and returns from stopConsumers only after
// every consumer of the databases has stopped, so no one reads a database after it is closed.
func TestStopConsumersWaitsForTheConsumers(t *testing.T) {
	t.Parallel()

	parent, cancelParent := context.WithCancel(context.Background())
	defer cancelParent() // the caller never cancels before Dispose in this test: it is not called

	ctx, cancel := context.WithCancel(parent)

	var usedAfterClose atomic.Bool

	closed := atomic.Bool{}
	bm := &waitingBatcherManager{ctx: ctx, startedC: make(chan struct{})}
	v := &ValidatorComponentsImpl{ctx: ctx, cancel: cancel, batcherManager: bm, logger: hclog.NewNullLogger()}

	bm.Start()
	<-bm.startedC

	consumerReading := make(chan struct{})

	v.goWorker(func() { // the telemetry worker or the relayer imitator
		close(consumerReading)
		<-ctx.Done()
		time.Sleep(300 * time.Millisecond) // longer than the batchers

		if closed.Load() {
			usedAfterClose.Store(true)
		}
	})
	<-consumerReading

	stopped := make(chan []error, 1)

	go func() { stopped <- v.stopConsumers() }()

	select {
	case errs := <-stopped:
		require.Empty(t, errs)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "stopConsumers did not return: the consumers were not told to stop")
	}

	require.False(t, bm.running.Load(), "the batchers have returned")
	require.Error(t, ctx.Err(), "the components' context is cancelled")
	require.NoError(t, parent.Err(), "the caller's context is not")

	closed.Store(true) // the databases are closed after stopConsumers returns

	time.Sleep(500 * time.Millisecond)
	require.False(t, usedAfterClose.Load(), "a consumer used the databases after they were closed")
}
