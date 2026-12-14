//go:build testenv

package oracle

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	brAddrManager "github.com/Ethernal-Tech/apex-bridge/bridging_addresses_manager"
	"github.com/Ethernal-Tech/apex-bridge/common"
	btc_chain "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/chain"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

// countingIndexerDB counts the reads of the indexer's outbox. The observer reads it only when it
// may hand txs over, so a read is a hand-over attempt.
type countingIndexerDB struct {
	indexer.Database
	outboxReads atomic.Int32
}

func (d *countingIndexerDB) GetUnprocessedConfirmedTxs(maxCnt int) ([]*indexer.Tx, error) {
	d.outboxReads.Add(1)

	return d.Database.GetUnprocessedConfirmedTxs(maxCnt)
}

// AD-1307: on the real NewBitcoinOracle with two chains, a fatal error of one chain's syncer goes
// through the real observer (watch, the fatal hook) to the oracle, which stops: the error is on
// ErrorCh, the oracle's context is cancelled, both chains' syncers are closed, and no observer
// hands txs over any more. Before the first clean sync of both chains nothing is handed over.
func TestFatalErrorThroughTheRealObserverStopsEveryChain(t *testing.T) {
	t.Parallel()

	const (
		chain2    = "bitcoin2"
		chain2Num = common.ChainIDNum(200)
	)

	addrs := testutil.NewTestAddresses(t)
	cfg := testutil.NewTestAppConfig(t, addrs)

	cfg.ChainIDConverter.StrToInt[chain2] = chain2Num
	cfg.ChainIDConverter.IntToStr[chain2Num] = chain2
	cfg.ChainIDConverter.BitcoinChains = append(cfg.ChainIDConverter.BitcoinChains, chain2)
	cfg.ChainIDConverter.BitcoinNetworks[chain2] = btccommon.NetworkRegtest

	addrManager, ok := cfg.BridgingAddressesManager.(*brAddrManager.BridgingAddressesManagerMock)
	require.True(t, ok)
	addrManager.On("GetAllPaymentAddresses", chain2Num).Return([]string{addrs.Bridge}, nil)
	addrManager.On("GetFeeMultisigAddress", chain2Num).Return(addrs.Fee)

	second := *cfg.BitcoinChains[common.ChainIDStrBitcoin]
	second.ChainID = chain2
	cfg.BitcoinChains[chain2] = &second

	for _, chainCfg := range cfg.BitcoinChains {
		chainCfg.RestartSyncerPullCheck = time.Hour // the watchdog asks the node; there is none
	}

	cfg.Bridge.SubmitConfig.ConfirmedBlocksSubmitTime = 10

	boltDB, realDbs := newTestDBs(t, cfg)
	counting := make(map[string]*countingIndexerDB, len(realDbs))
	indexerDbs := make(map[string]indexer.Database, len(realDbs))

	for chainID, db := range realDbs {
		counting[chainID] = &countingIndexerDB{Database: db}
		indexerDbs[chainID] = counting[chainID]
	}

	parent := t.Context()

	o, err := NewBitcoinOracle(
		parent, boltDB, common.NewTypeRegister(), cfg, nil, noopBridgeSC{}, &countingBridgeSubmitter{},
		hclog.NewNullLogger(), indexerDbs, &common.BridgingRequestStateUpdaterMock{ReturnNil: true})
	require.NoError(t, err)

	syncers := make(map[string]*btc_chain.FakeSyncer, len(o.bitcoinChainObservers))
	observers := make(map[string]*btc_chain.BitcoinChainObserverImpl, len(o.bitcoinChainObservers))

	for _, obs := range o.bitcoinChainObservers {
		impl, ok := obs.(*btc_chain.BitcoinChainObserverImpl)
		require.True(t, ok)

		chainID := impl.GetConfig().ChainID
		syncers[chainID] = impl.UseFakeSyncer()
		observers[chainID] = impl
	}

	require.Len(t, observers, 2)
	require.NoError(t, o.Start())

	// before the first clean sync of both chains nothing is handed over
	syncers[common.ChainIDStrBitcoin].ReachTip()

	for chainID, obs := range observers {
		require.NoError(t, obs.ProcessOutboxForTest())
		require.Zero(t, counting[chainID].outboxReads.Load(), chainID)
	}

	syncers[chain2].ReachTip()

	// the observers hand their outbox over as soon as both chains synced
	require.Eventually(t, func() bool {
		return counting[common.ChainIDStrBitcoin].outboxReads.Load() > 0 && counting[chain2].outboxReads.Load() > 0
	}, waitFor, tick)

	syncers[common.ChainIDStrBitcoin].Fail(errDeepReorg)

	select {
	case err := <-o.ErrorCh():
		require.ErrorIs(t, err, indexer.ErrBlockIndexerFatal)
		require.ErrorContains(t, err, common.ChainIDStrBitcoin)
	case <-time.After(waitFor):
		require.FailNow(t, "the fatal syncer error did not reach the oracle's ErrorCh")
	}

	require.ErrorIs(t, o.ctx.Err(), context.Canceled)
	require.NoError(t, parent.Err(), "only the oracle's own context is cancelled")

	// both chains' syncers are closed: the healthy chain does not go on blind
	require.Eventually(t, func() bool {
		return syncers[common.ChainIDStrBitcoin].Closed() && syncers[chain2].Closed()
	}, waitFor, tick)

	// no observer hands txs over any more
	for chainID, obs := range observers {
		before := counting[chainID].outboxReads.Load()

		require.NoError(t, obs.ProcessOutboxForTest())
		require.Equal(t, before, counting[chainID].outboxReads.Load(), chainID)
	}

	require.NoError(t, o.Dispose())
	require.NoError(t, o.Dispose())
}
