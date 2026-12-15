package chain

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/bridge"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	databaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/database_access"
	failedtxprocessors "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/processor/tx_processors/failed"
	successtxprocessors "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/processor/tx_processors/success"
	btctxprocessor "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/processor/txs_processor"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	cDatabaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_common/database_access"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	indexerdb "github.com/Ethernal-Tech/bitcoin-infrastructure/indexer/db/bbolt"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

// AD-1276: the depth that confirms a settlement is the indexer's. These tests run the real block
// indexer (ConfirmationBlockCount = depthN) on hand-made blocks, the observer's confirmed block
// handler, the receiver and the state processor over one oracle database.

const depthN = 6

// blockSource hands the indexer the blocks of the test chain. Its tip hint is far away, so the
// indexer keeps no fee statistics for them.
type blockSource map[indexer.Hash]*provider.Block

func (s blockSource) GetBlock(header indexer.BlockHeader) (*provider.Block, error) {
	return s[header.Hash], nil
}

func (blockSource) NodeTipHeight() int64 { return 1 << 40 }

type settlementChain struct {
	t       *testing.T
	cfg     *oCore.AppConfig
	db      *databaseaccess.BBoltDatabase
	state   *btctxprocessor.BtcStateProcessor
	blocks  blockSource
	indexer *indexer.BlockIndexer
	tip     indexer.BlockHeader
	// headers by height of the current branch
	branch map[int64]indexer.BlockHeader
	// claims made so far, over every tick
	bec, befc []oCore.BridgeClaims
	stale     int
	// batch and its funding
	batch *wallet.Batch
	spec  testutil.BatchSpec
}

func newSettlementChain(t *testing.T) *settlementChain {
	t.Helper()

	addrs := testutil.NewTestAddresses(t)
	cfg := testutil.NewTestAppConfig(t, addrs)
	cfg.BitcoinChains[common.ChainIDStrBitcoin].ConfirmationBlockCount = depthN
	cfg.BitcoinChains[common.ChainIDStrBitcoin].AnchorConfig.Height = 1

	boltDB, err := cDatabaseaccess.NewDatabase(filepath.Join(t.TempDir(), "oracle.db"), cfg)
	require.NoError(t, err)

	t.Cleanup(func() { _ = boltDB.Close() })

	register := common.NewTypeRegister()
	register.SetType(common.ChainIDStrBitcoin, reflect.TypeOf(core.BitcoinTx{}))

	db := &databaseaccess.BBoltDatabase{}
	db.Init(boltDB, cfg, register)

	c := &settlementChain{t: t, cfg: cfg, db: db, blocks: blockSource{}}

	// block 1: a coinbase that funds the bridging and the fee address (the receiver ignores it)
	coinbase := wire.NewMsgTx(1)
	coinbase.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: wire.MaxPrevOutIndex}, []byte{1, 1}, nil))
	coinbase.AddTxOut(wire.NewTxOut(testutil.BatchBridgingInputValue, addrs.BridgeScript))
	coinbase.AddTxOut(wire.NewTxOut(testutil.BatchFeeInputValue, addrs.FeeScript))

	funding := coinbase.TxHash()
	c.spec = testutil.DefaultBatchSpec(t, 4)
	c.spec.BridgingInputs = []wire.OutPoint{{Hash: funding, Index: 0}}
	c.spec.FeeInput = wire.OutPoint{Hash: funding, Index: 1}
	c.spec.SigningHeight = 2
	c.batch = testutil.NewBatchWithCancel(t, c.spec)

	c.reindex()
	c.extend(0, provider.BlockTx{Tx: coinbase, Txid: funding, Coinbase: true})

	// the bridge confirmed the batch: the expected txs fetcher stored it
	expected, err := bridge.ExpectedTxFromBatchRecord(common.ChainIDStrBitcoin, testutil.EncodeBatch(t, c.batch))
	require.NoError(t, err)
	require.NoError(t, db.AddExpectedTxs([]*core.BridgeExpectedBitcoinTx{expected}))

	return c
}

// reindex starts the oracle again on an empty indexer database (a restart with a reindex): the
// indexer delivers every block again from the anchor.
func (c *settlementChain) reindex() {
	c.t.Helper()

	logger := hclog.NewNullLogger()
	processors := btctxprocessor.NewTxProcessorsCollection([]core.BitcoinTxSuccessProcessor{
		successtxprocessors.NewBitcoinBatchExecutedProcessor(logger),
		failedtxprocessors.NewBitcoinBatchExecutionFailedProcessor(logger),
		successtxprocessors.NewBitcoinHotWalletIncrementProcessor(logger),
	})

	indexerDB, err := indexerdb.NewDatabase(filepath.Join(c.t.TempDir(), "indexer.db"))
	require.NoError(c.t, err)

	c.t.Cleanup(func() { _ = indexerDB.Close() })

	receiver := btctxprocessor.NewBtcTxsReceiver(c.cfg, c.db, processors,
		&common.BridgingRequestStateUpdaterMock{ReturnNil: true}, nil, indexerDB, logger)
	chainCfg := c.cfg.BitcoinChains[common.ChainIDStrBitcoin]
	addrs := testutil.NewTestAddresses(c.t)

	observer, err := NewBitcoinChainObserver(
		c.t.Context(), chainCfg, []string{addrs.Bridge, addrs.Fee}, receiver, indexerDB, logger, logger)
	require.NoError(c.t, err)

	monitor := btctxprocessor.NewStaleExpectedTxsMonitor(c.db, chainCfg, logger)

	observer.SetBlockHook(func(chainID string, height int64) {
		c.stale += len(monitor.OnConfirmedBlock(chainID, height))
	})

	c.indexer, err = indexer.NewBlockIndexer(observer.indexerConfig(), indexerDB, observer.confirmedBlockHandler, logger)
	require.NoError(c.t, err)

	_, err = c.indexer.Reset()
	require.NoError(c.t, err)

	// AD-1307: the state processor claims a tx only while this indexer confirms it at its height
	c.state, err = btctxprocessor.NewBtcStateProcessor(c.t.Context(), c.cfg, c.db, processors,
		map[string]btctxprocessor.ConfirmedTxView{common.ChainIDStrBitcoin: indexerDB}, logger)
	require.NoError(c.t, err)

	if c.branch != nil {
		// deliver the current branch again
		for h := int64(1); h <= c.tip.Height; h++ {
			c.roll(c.branch[h])
		}
	} else {
		c.branch = map[int64]indexer.BlockHeader{}
	}
}

func (c *settlementChain) roll(header indexer.BlockHeader) {
	c.t.Helper()

	require.NoError(c.t, c.indexer.RollForward(header, c.blocks))
	c.tick()
}

// extend mines the next block of the current branch with txs; fork tells branches apart.
func (c *settlementChain) extend(fork byte, txs ...provider.BlockTx) {
	c.t.Helper()

	height := c.tip.Height + 1
	header := indexer.BlockHeader{
		Height: height, Hash: indexer.Hash{byte(height), byte(height >> 8), fork, 0xbb}, PrevHash: c.tip.Hash,
	}

	prev := header.PrevHash
	c.blocks[header.Hash] = &provider.Block{
		BlockHeader: provider.BlockHeader{Height: height, Hash: header.Hash, PrevHash: &prev},
		Txs:         txs,
	}
	c.branch[height] = header
	c.tip = header

	c.roll(header)
}

// rollBack makes height the tip again: the blocks above it are gone (a reorg).
func (c *settlementChain) rollBack(height int64) {
	c.t.Helper()

	require.NoError(c.t, c.indexer.RollBackward(c.branch[height].Point()))

	for h := height + 1; h <= c.tip.Height; h++ {
		delete(c.branch, h)
	}

	c.tip = c.branch[height]
}

// tick runs the state processor once, as the txs processor does, and records the claims.
func (c *settlementChain) tick() {
	claims := oCore.BridgeClaims{}

	c.state.Reset()

	for _, priority := range []uint8{0, 1} {
		c.state.RunChecks(&claims, common.ChainIDStrBitcoin, 100, priority)
	}

	c.state.PersistNew()

	if len(claims.BatchExecutedClaims) > 0 {
		c.bec = append(c.bec, claims)
	}

	if len(claims.BatchExecutionFailedClaims) > 0 {
		c.befc = append(c.befc, claims)
	}
}

func (c *settlementChain) blockTx(tx *wire.MsgTx) provider.BlockTx {
	c.t.Helper()

	prevouts := make([]*wire.TxOut, 0, len(tx.TxIn))

	for _, in := range tx.TxIn {
		switch in.PreviousOutPoint {
		case c.spec.FeeInput:
			prevouts = append(prevouts, wire.NewTxOut(testutil.BatchFeeInputValue, c.batch.Fee.PkScript()))
		default:
			prevouts = append(prevouts, wire.NewTxOut(testutil.BatchBridgingInputValue, c.batch.Bridge.PkScript()))
		}
	}

	return provider.BlockTx{Tx: tx, Txid: tx.TxHash(), Prevouts: prevouts}
}

func (c *settlementChain) emptyBlocks(n int) {
	for range n {
		c.extend(0)
	}
}

func (c *settlementChain) befcCount() int {
	n := 0
	for _, claims := range c.befc {
		n += len(claims.BatchExecutionFailedClaims)
	}

	return n
}

func TestDepthCancelConfirmedAtDepthN(t *testing.T) {
	t.Parallel()

	c := newSettlementChain(t)
	c.emptyBlocks(int(c.batch.Cancel.LockTime) - 1) // up to the cancel's lock time

	c.extend(0, c.blockTx(c.batch.Cancel))
	cancelHeight := c.tip.Height

	// depth N-1: the block of the cancel is not confirmed yet, nothing happens
	c.emptyBlocks(depthN - 2)
	require.Equal(t, int64(depthN-1), c.tip.Height-cancelHeight+1)
	require.Zero(t, c.befcCount())
	require.Empty(t, c.bec)

	// depth N: exactly one BEFC for batch 4, naming b
	c.emptyBlocks(1)
	require.Equal(t, 1, c.befcCount())
	require.Equal(t, uint64(4), c.befc[0].BatchExecutionFailedClaims[0].BatchNonceId)

	bHash := c.batch.TxHash()
	require.Equal(t, bHash[:], c.befc[0].BatchExecutionFailedClaims[0].ObservedTransactionHash)

	// later blocks, then a reindex that delivers every block again: still exactly one
	c.emptyBlocks(depthN)
	c.reindex()
	c.emptyBlocks(depthN)
	require.Equal(t, 1, c.befcCount())
	require.Empty(t, c.bec)
}

// The indexer trims cancel_b, held in its unconfirmed queue at depth N-1, when the reorg replaces
// it; the oracle never sees the cancel. The case where the oracle sees both is in the receiver tests
// (TestReceiverBatchExecutedVersions, "b and its cancel both seen").
func TestDepthReorgTrimsUnconfirmedCancelBatchExecutes(t *testing.T) {
	t.Parallel()

	c := newSettlementChain(t)
	c.emptyBlocks(int(c.batch.Cancel.LockTime) - 1)
	fork := c.tip.Height

	// cancel_b is mined and reaches depth N-1 ...
	c.extend(1, c.blockTx(c.batch.Cancel))
	c.emptyBlocks(depthN - 2)

	// ... then a reorg replaces it: b is mined in its place and reaches depth N
	c.rollBack(fork)
	c.extend(2, c.blockTx(c.batch.Tx))
	c.emptyBlocks(depthN - 1)

	require.Len(t, c.bec, 1)
	require.Equal(t, uint64(4), c.bec[0].BatchExecutedClaims[0].BatchNonceId)

	c.emptyBlocks(3 * depthN)
	require.Len(t, c.bec, 1)
	require.Zero(t, c.befcCount())
}

func TestDepthNoConflictForAVeryLongTime(t *testing.T) {
	t.Parallel()

	c := newSettlementChain(t)

	// a payout of the batch waits in pending
	deposit := &core.BitcoinTx{
		OriginChainID: common.ChainIDStrBitcoin, TxID: core.Hash{0xde}, Height: 1, Priority: 1,
		Metadata: []byte(`{"t":"bridge"}`),
	}
	require.NoError(t, c.db.AddTxs(nil, []*core.BitcoinTx{deposit}))
	require.NoError(t, c.db.UpdateTxs(&core.BitcoinUpdateTxsData{
		MoveUnprocessedToPending: []*core.BitcoinTx{deposit},
	}, c.cfg.ChainIDConverter))

	batchTryCount := func() uint32 {
		tx, err := c.db.GetPendingTx(oCore.DBTxID{ChainID: common.ChainIDStrBitcoin, DBKey: deposit.TxID[:]})
		require.NoError(t, err)

		return tx.(*core.BitcoinTx).BatchTryCount
	}

	// 1,000 blocks past the earliest cancel height and nothing conflicts with b
	c.emptyBlocks(int(c.batch.Cancel.LockTime) + 1_000)

	require.Empty(t, c.bec)
	require.Zero(t, c.befcCount())
	require.Zero(t, batchTryCount())
	require.Positive(t, c.stale) // the long wait is visible, nothing more

	expected, err := c.db.GetAllExpectedTxs(common.ChainIDStrBitcoin, 0)
	require.NoError(t, err)
	require.Len(t, expected, 1)

	// the cancel confirms only now: one BEFC; the try count moves when the bridge reports the failure
	c.extend(0, c.blockTx(c.batch.Cancel))
	c.emptyBlocks(depthN - 1)
	require.Equal(t, 1, c.befcCount())
	require.Zero(t, batchTryCount())

	claims := &oCore.BridgeClaims{}

	c.state.Reset()
	c.state.ProcessSubmitClaimsEvents(&oCore.SubmitClaimsEvents{
		BatchExecutionInfo: []*oCore.DBBatchInfoEvent{{
			BatchID: 4, DstChainID: common.ChainIDIntBitcoin, IsFailedClaim: true,
			TxHashes: []oCore.DBBatchTx{{
				SourceChainID: common.ChainIDIntBitcoin, ObservedTransactionHash: deposit.TxID[:],
			}},
		}},
	}, claims)
	c.state.PersistNew()

	unprocessed, err := c.db.GetAllUnprocessedTxs(common.ChainIDStrBitcoin, 0)
	require.NoError(t, err)
	require.Len(t, unprocessed, 1)
	require.Equal(t, uint32(1), unprocessed[0].BatchTryCount)
}
