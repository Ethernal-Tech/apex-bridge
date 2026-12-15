package processor

import (
	"bytes"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

type staticExpectedDB struct {
	core.BridgeExpectedBitcoinTxsDB
	txs []*core.BridgeExpectedBitcoinTx
}

func (s *staticExpectedDB) GetAllExpectedTxs(string, int) ([]*core.BridgeExpectedBitcoinTx, error) {
	return s.txs, nil
}

// AD-1271: an expected batch tx that never shows up is made visible; failing it is the batch
// failure task.
func TestStaleExpectedTxsMonitor(t *testing.T) {
	t.Parallel()

	cfg := testutil.NewTestAppConfig(t, testutil.NewTestAddresses(t)).BitcoinChains[common.ChainIDStrBitcoin]
	cfg.StaleExpectedTxBlocks = 10

	db := &staticExpectedDB{txs: []*core.BridgeExpectedBitcoinTx{{Hash: core.Hash{1}}}}
	logs := &bytes.Buffer{}
	m := NewStaleExpectedTxsMonitor(db, cfg, hclog.New(&hclog.LoggerOptions{Output: logs, Level: hclog.Debug}))

	require.Empty(t, m.OnConfirmedBlock(common.ChainIDStrBitcoin, 100)) // first seen at 100
	require.Empty(t, m.OnConfirmedBlock(common.ChainIDStrBitcoin, 109))
	require.Empty(t, logs.String())

	stale := m.OnConfirmedBlock(common.ChainIDStrBitcoin, 110)
	require.Equal(t, []core.Hash{{1}}, stale)
	require.Contains(t, logs.String(), "was not settled on chain")

	// the batch executed: the expected tx is gone, nothing is stale and the age is forgotten
	db.txs = nil

	require.Empty(t, m.OnConfirmedBlock(common.ChainIDStrBitcoin, 111))

	db.txs = []*core.BridgeExpectedBitcoinTx{{Hash: core.Hash{1}}}

	require.Empty(t, m.OnConfirmedBlock(common.ChainIDStrBitcoin, 112))
}
