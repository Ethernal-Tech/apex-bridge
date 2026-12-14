//go:build testenv

package chain

import "sync/atomic"

// This file is compiled only with the testenv build tag (as the tests run): it lets the tests of
// other packages drive a real observer without a node.

// FakeSyncer stands in for the indexer's syncer of an observer.
type FakeSyncer struct {
	observer *BitcoinChainObserverImpl
	errCh    chan error
	alertCh  chan error
	closed   atomic.Bool
}

func (s *FakeSyncer) Sync() error           { return nil }
func (s *FakeSyncer) ErrorCh() <-chan error { return s.errCh }
func (s *FakeSyncer) AlertCh() <-chan error { return s.alertCh }

func (s *FakeSyncer) Close() error {
	s.closed.Store(true)

	return nil
}

// ReachTip acts as a sync pass that reached the node's best block with no error.
func (s *FakeSyncer) ReachTip() { s.observer.markSynced() }

// Fail stops the syncer with a fatal error, as the indexer does on a deep reorg.
func (s *FakeSyncer) Fail(err error) { s.errCh <- err }

// Closed tells whether the observer closed the syncer.
func (s *FakeSyncer) Closed() bool { return s.closed.Load() }

// UseFakeSyncer makes Start use no node and the returned syncer. Call it before Start, with a
// RestartSyncerPullCheck long enough that the watchdog, which asks the node, does not run.
func (bo *BitcoinChainObserverImpl) UseFakeSyncer() *FakeSyncer {
	syncer := &FakeSyncer{observer: bo, errCh: make(chan error, 1), alertCh: make(chan error, 1)}

	bo.newSource = func() (nodeSource, error) { return nil, nil }
	bo.newSyncer = func() (blockSyncer, error) { return syncer, nil }

	return syncer
}

// ProcessOutboxForTest hands the unprocessed confirmed txs of the indexer's outbox to the receiver,
// as a confirmed block does.
func (bo *BitcoinChainObserverImpl) ProcessOutboxForTest() error {
	return bo.processOutbox()
}
