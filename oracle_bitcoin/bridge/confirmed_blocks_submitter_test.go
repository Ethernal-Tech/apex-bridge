package bridge

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

type fakeIndexer struct {
	indexer.StorageHandler
	blocks map[int64]*indexer.Block
	latest int64
}

func (f *fakeIndexer) GetLatestConfirmedPoint() (*indexer.BlockPoint, error) {
	if len(f.blocks) == 0 {
		return nil, nil
	}

	return &indexer.BlockPoint{Height: f.latest}, nil
}

func (f *fakeIndexer) GetConfirmedBlockByHeight(h int64) (*indexer.Block, error) {
	if b, ok := f.blocks[h]; ok {
		return b, nil
	}

	return nil, indexer.ErrNotFound
}

type fakeOracleDB struct {
	core.BitcoinTxsProcessorDB
	info      oCore.BlocksSubmitterInfo
	processed map[indexer.Hash]bool
}

func (f *fakeOracleDB) GetBlocksSubmitterInfo(string) (oCore.BlocksSubmitterInfo, error) {
	return f.info, nil
}

func (f *fakeOracleDB) SetBlocksSubmitterInfo(_ string, info oCore.BlocksSubmitterInfo) error {
	f.info = info

	return nil
}

func (f *fakeOracleDB) GetProcessedTx(id oCore.DBTxID) (*core.ProcessedBitcoinTx, error) {
	var h indexer.Hash

	copy(h[:], id.DBKey)

	if f.processed[h] {
		return &core.ProcessedBitcoinTx{}, nil
	}

	return nil, nil
}

type fakeSubmitter struct {
	submitted [][]uint64
	err       error
}

func (f *fakeSubmitter) SubmitBlocks(_ string, blocks []eth.CardanoBlock) error {
	if f.err != nil {
		return f.err
	}

	heights := []uint64{}
	for _, b := range blocks {
		heights = append(heights, b.BlockSlot.Uint64())
	}

	f.submitted = append(f.submitted, heights)

	return nil
}

type submitterFixture struct {
	t         *testing.T
	idx       *fakeIndexer
	db        *fakeOracleDB
	submitter *fakeSubmitter
	sub       *ConfirmedBlocksSubmitterImpl
	cfg       *oCore.AppConfig
	logs      *bytes.Buffer
}

func newSubmitterFixture(t *testing.T) *submitterFixture {
	t.Helper()

	cfg := testutil.NewTestAppConfig(t, testutil.NewTestAddresses(t))
	cfg.Bridge.SubmitConfig = oCore.SubmitConfig{
		ConfirmedBlocksThreshold: 10,
		EmptyBlocksThreshold:     map[string]uint{common.ChainIDStrBitcoin: 3},
	}

	f := &submitterFixture{
		t: t, cfg: cfg,
		idx:       &fakeIndexer{blocks: map[int64]*indexer.Block{}},
		db:        &fakeOracleDB{processed: map[indexer.Hash]bool{}},
		submitter: &fakeSubmitter{},
		logs:      &bytes.Buffer{},
	}

	f.rebuild()

	return f
}

func (f *submitterFixture) rebuild() {
	f.t.Helper()

	logger := hclog.New(&hclog.LoggerOptions{Output: f.logs, Level: hclog.Debug})

	sub, err := NewConfirmedBlocksSubmitter(f.submitter, f.cfg, f.db, f.idx, common.ChainIDStrBitcoin, logger)
	require.NoError(f.t, err)

	f.sub = sub
}

// anchor sets the first height of the chain, as the anchor config does for a real chain.
func (f *submitterFixture) anchor(height uint64) {
	f.cfg.BitcoinChains[common.ChainIDStrBitcoin].AnchorConfig.Height = height
}

func (f *submitterFixture) block(height int64, txs ...indexer.Hash) {
	f.idx.blocks[height] = &indexer.Block{Height: height, Hash: indexer.Hash{byte(height), 0xaa}, TxIDs: txs}
	f.idx.latest = max(f.idx.latest, height)
}

func TestConfirmedBlocksSubmitterFirstBlock(t *testing.T) {
	t.Parallel()

	f := newSubmitterFixture(t)
	tx := indexer.Hash{1}
	f.db.processed[tx] = true
	f.block(0, tx)
	f.block(1, tx)

	require.NoError(t, f.sub.execute(t.Context()))
	// the first block is submitted, from height 0, and the next tick goes on from 1: height 0 is
	// not submitted again (AD-1271)
	require.Equal(t, [][]uint64{{0, 1}}, f.submitter.submitted)
	require.True(t, f.db.info.Submitted)
	require.Equal(t, uint64(1), f.db.info.BlockNumOrSlot)

	f.block(2, tx)
	require.NoError(t, f.sub.execute(t.Context()))
	require.Equal(t, [][]uint64{{0, 1}, {2}}, f.submitter.submitted)
}

func TestConfirmedBlocksSubmitterHeightZeroIsNotResubmitted(t *testing.T) {
	t.Parallel()

	f := newSubmitterFixture(t)
	tx := indexer.Hash{1}
	f.db.processed[tx] = true
	f.block(0, tx)

	require.NoError(t, f.sub.execute(t.Context()))
	require.Equal(t, [][]uint64{{0}}, f.submitter.submitted)

	// only height 0 was ever submitted: the stored info says so, with BlockNumOrSlot 0
	require.Equal(t, uint64(0), f.db.info.BlockNumOrSlot)
	require.True(t, f.db.info.Submitted)

	// also after a restart
	f.rebuild()
	f.block(1, tx)
	require.NoError(t, f.sub.execute(t.Context()))
	require.Equal(t, [][]uint64{{0}, {1}}, f.submitter.submitted)
}

func TestConfirmedBlocksSubmitterEmptyBlocksThreshold(t *testing.T) {
	t.Parallel()

	f := newSubmitterFixture(t)
	f.anchor(1)
	f.block(1)
	f.block(2) // two empty blocks, threshold 3

	require.NoError(t, f.sub.execute(t.Context()))
	require.Empty(t, f.submitter.submitted[0])
	require.Equal(t, 2, f.db.info.CounterEmpty)

	// a tick without news does not count the same blocks again
	require.NoError(t, f.sub.execute(t.Context()))
	require.Equal(t, 2, f.db.info.CounterEmpty)

	f.block(3) // the third empty block reaches the threshold: it is submitted
	require.NoError(t, f.sub.execute(t.Context()))
	require.Equal(t, []uint64{3}, f.submitter.submitted[len(f.submitter.submitted)-1])
	require.Equal(t, 0, f.db.info.CounterEmpty)
}

// AD-1271: a failed submit is retried from the same state, the empty blocks are counted once.
func TestConfirmedBlocksSubmitterRetryDoesNotDoubleCount(t *testing.T) {
	t.Parallel()

	f := newSubmitterFixture(t)
	f.anchor(1)
	f.block(1)
	f.block(2)

	f.submitter.err = errors.New("bridge down")
	require.Error(t, f.sub.execute(t.Context()))
	require.Error(t, f.sub.execute(t.Context()))

	f.submitter.err = nil
	require.NoError(t, f.sub.execute(t.Context()))
	require.Equal(t, 2, f.db.info.CounterEmpty)
	require.Equal(t, uint64(2), f.db.info.BlockNumOrSlot)
}

func TestConfirmedBlocksSubmitterAnchorHeight(t *testing.T) {
	t.Parallel()

	f := newSubmitterFixture(t)
	f.cfg.BitcoinChains[common.ChainIDStrBitcoin].AnchorConfig.Height = 5

	tx := indexer.Hash{1}
	f.db.processed[tx] = true

	for h := int64(3); h <= 7; h++ {
		f.block(h, tx)
	}

	require.NoError(t, f.sub.execute(t.Context()))
	require.Equal(t, [][]uint64{{5, 6, 7}}, f.submitter.submitted)
}

// AD-1271: a block with an unprocessed tx (for example a tagged spend the bridge has not reached)
// holds the blocks after it, and says so.
func TestConfirmedBlocksSubmitterWaitsForUnprocessedTx(t *testing.T) {
	t.Parallel()

	f := newSubmitterFixture(t)
	f.anchor(1)

	done, pending := indexer.Hash{1}, indexer.Hash{2}
	f.db.processed[done] = true

	f.block(1)
	f.block(2, done)
	f.block(3, done, pending)
	f.block(4, done)

	require.NoError(t, f.sub.execute(t.Context()))
	require.Equal(t, []uint64{2}, f.submitter.submitted[0])
	require.Equal(t, uint64(2), f.db.info.BlockNumOrSlot)
	require.Contains(t, f.logs.String(), "waits for an unprocessed tx")
	// the empty block before keeps its count
	require.Equal(t, 0, f.db.info.CounterEmpty)

	// once the tx is processed the blocks go on
	f.db.processed[pending] = true
	require.NoError(t, f.sub.execute(t.Context()))
	require.Equal(t, []uint64{3, 4}, f.submitter.submitted[len(f.submitter.submitted)-1])
}

func TestConfirmedBlocksSubmitterBlockHashAndUpdateFromIndexer(t *testing.T) {
	t.Parallel()

	f := newSubmitterFixture(t)
	f.anchor(1)

	tx := indexer.Hash{1}
	f.db.processed[tx] = true
	f.block(1, tx)

	var got []eth.CardanoBlock

	recorder := &blockRecorder{out: &got}
	f.sub.bridgeSubmitter = recorder

	require.NoError(t, f.sub.execute(t.Context()))
	require.Len(t, got, 1)
	require.Equal(t, new(big.Int).SetUint64(1), got[0].BlockSlot)
	require.Equal(t, f.idx.blocks[1].Hash, indexer.Hash(got[0].BlockHash))

	// UpdateFromIndexerDB starts from the latest confirmed block of the indexer
	f2 := newSubmitterFixture(t)
	f2.anchor(1)
	f2.cfg.Bridge.SubmitConfig.UpdateFromIndexerDB = true
	f2.db.processed[tx] = true
	f2.block(5, tx)
	f2.block(6, tx)
	f2.rebuild()

	require.NoError(t, f2.sub.execute(t.Context()))
	require.True(t, f2.db.info.Submitted)
	require.Equal(t, uint64(6), f2.db.info.BlockNumOrSlot)
}

type blockRecorder struct{ out *[]eth.CardanoBlock }

func (b *blockRecorder) SubmitBlocks(_ string, blocks []eth.CardanoBlock) error {
	*b.out = append(*b.out, blocks...)

	return nil
}

// AD-1271: empty blocks passed before a block that waits for a tx stay counted.
func TestConfirmedBlocksSubmitterKeepsEmptyCountWhileWaiting(t *testing.T) {
	t.Parallel()

	f := newSubmitterFixture(t)
	f.anchor(1)
	f.block(1)
	f.block(2)
	f.block(3, indexer.Hash{9}) // never processed

	require.NoError(t, f.sub.execute(t.Context()))
	require.Equal(t, 2, f.db.info.CounterEmpty)
	require.Equal(t, uint64(2), f.db.info.BlockNumOrSlot)
	require.Empty(t, f.submitter.submitted[0])
}

// AD-1307: a stopped oracle (its context is cancelled) submits no blocks and records nothing, also
// when it stopped while the blocks were read.
func TestConfirmedBlocksSubmitterSubmitsNothingAfterTheStop(t *testing.T) {
	t.Parallel()

	f := newSubmitterFixture(t)
	tx := indexer.Hash{1}
	f.db.processed[tx] = true
	f.block(0, tx)
	f.block(1, tx)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	require.NoError(t, f.sub.execute(ctx))
	require.Empty(t, f.submitter.submitted)
	require.False(t, f.db.info.Submitted)

	// the same submitter goes on with a live context
	require.NoError(t, f.sub.execute(t.Context()))
	require.Equal(t, [][]uint64{{0, 1}}, f.submitter.submitted)
}
