package bridge

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type memExpectedDB struct {
	core.BridgeExpectedBitcoinTxsDB
	txs []*core.BridgeExpectedBitcoinTx
}

func (m *memExpectedDB) GetAllExpectedTxs(string, int) ([]*core.BridgeExpectedBitcoinTx, error) {
	return m.txs, nil
}

func (m *memExpectedDB) AddExpectedTxs(txs []*core.BridgeExpectedBitcoinTx) error {
	m.txs = append(m.txs, txs...)

	return nil
}

func TestExpectedTxsFetcher(t *testing.T) {
	t.Parallel()

	cfg := testutil.NewTestAppConfig(t, testutil.NewTestAddresses(t))
	expected := &core.BridgeExpectedBitcoinTx{ChainID: common.ChainIDStrBitcoin, Hash: core.Hash{1}}

	t.Run("stores the fetched expected tx", func(t *testing.T) {
		t.Parallel()

		df := &core.BitcoinBridgeDataFetcherMock{}
		df.On("FetchExpectedTx", common.ChainIDStrBitcoin).Return(expected, nil)

		db := &memExpectedDB{}
		f := NewExpectedTxsFetcher(t.Context(), df, cfg, db, hclog.NewNullLogger())

		require.NoError(t, f.fetchData())
		require.Equal(t, []*core.BridgeExpectedBitcoinTx{expected}, db.txs)
	})

	t.Run("does not fetch while an expected tx is waiting", func(t *testing.T) {
		t.Parallel()

		df := &core.BitcoinBridgeDataFetcherMock{}
		db := &memExpectedDB{txs: []*core.BridgeExpectedBitcoinTx{expected}}
		f := NewExpectedTxsFetcher(t.Context(), df, cfg, db, hclog.NewNullLogger())

		require.NoError(t, f.fetchData())
		df.AssertNotCalled(t, "FetchExpectedTx", mock.Anything)
	})

	t.Run("a fetch error or no batch stores nothing", func(t *testing.T) {
		t.Parallel()

		df := &core.BitcoinBridgeDataFetcherMock{}
		df.On("FetchExpectedTx", common.ChainIDStrBitcoin).Return(nil, errors.New("down")).Once()
		df.On("FetchExpectedTx", common.ChainIDStrBitcoin).Return(nil, nil).Once()

		db := &memExpectedDB{}
		f := NewExpectedTxsFetcher(t.Context(), df, cfg, db, hclog.NewNullLogger())

		require.NoError(t, f.fetchData())
		require.NoError(t, f.fetchData())
		require.Empty(t, db.txs)
	})
}

// countingExpectedDB counts the reads of a fetch pass.
type countingExpectedDB struct {
	memExpectedDB
	reads atomic.Int32
}

func (m *countingExpectedDB) GetAllExpectedTxs(chainID string, limit int) ([]*core.BridgeExpectedBitcoinTx, error) {
	m.reads.Add(1)

	return m.memExpectedDB.GetAllExpectedTxs(chainID, limit)
}

// AD-1307 (Codex review): a stopped oracle fetches nothing more, also when its tick is ready at
// the same time as the cancellation (select picks a ready case at random, so 100 runs make a
// missing check fail with a probability of 1 - 2^-100).
func TestExpectedTxsFetcherFetchesNothingAfterTheStop(t *testing.T) {
	t.Parallel()

	cfg := testutil.NewTestAppConfig(t, testutil.NewTestAddresses(t))
	df := &core.BitcoinBridgeDataFetcherMock{}
	db := &countingExpectedDB{}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	ready := make(chan time.Time, 1)
	ticksTaken := 0

	for range 100 {
		ready <- time.Time{}

		f := NewExpectedTxsFetcher(ctx, df, cfg, db, hclog.NewNullLogger())
		f.after = func(time.Duration) <-chan time.Time { return ready }

		f.Start()

		select {
		case <-ready: // the stop was picked: drain the tick for the next run
		default:
			ticksTaken++
		}
	}

	require.Positive(t, ticksTaken, "the tick was picked in some runs")
	require.Zero(t, db.reads.Load(), "nothing is fetched after the stop")
	df.AssertNotCalled(t, "FetchExpectedTx", mock.Anything)
}
