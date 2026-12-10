package bridge

import (
	"errors"
	"testing"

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
