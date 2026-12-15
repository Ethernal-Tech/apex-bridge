package processor

import (
	"bytes"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	databaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/database_access"
	successtxprocessors "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/processor/tx_processors/success"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	cDatabaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_common/database_access"
	"github.com/Ethernal-Tech/apex-bridge/oracle_common/utils"
	"github.com/Ethernal-Tech/apex-bridge/telemetry"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	indexerdb "github.com/Ethernal-Tech/bitcoin-infrastructure/indexer/db/bbolt"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

// fakeTxView is a chain's indexer view: the confirmed txs by txid (with their height), the confirmed
// block hashes by height and the latest confirmed block. Each read can be made to fail.
type fakeTxView struct {
	mu        sync.Mutex
	txs       map[indexer.Hash]int64
	blocks    map[int64]indexer.Hash
	latest    *indexer.BlockPoint
	txErr     error
	blockErr  error
	latestErr error
}

func (v *fakeTxView) GetTx(txid indexer.Hash) (*indexer.Tx, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	if v.txErr != nil {
		return nil, v.txErr
	}

	height, ok := v.txs[txid]
	if !ok {
		return nil, indexer.ErrNotFound
	}

	return &indexer.Tx{TxID: txid, Height: height, BlockHash: v.blocks[height]}, nil
}

func (v *fakeTxView) GetBlockHash(height int64) (indexer.Hash, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	if v.blockErr != nil {
		return indexer.Hash{}, v.blockErr
	}

	hash, ok := v.blocks[height]
	if !ok {
		return indexer.Hash{}, indexer.ErrNotFound
	}

	return hash, nil
}

func (v *fakeTxView) GetLatestConfirmedPoint() (*indexer.BlockPoint, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	return v.latest, v.latestErr
}

// confirm makes the view hold the tx confirmed at height in block.
func (v *fakeTxView) confirm(tx *core.BitcoinTx, height int64, block indexer.Hash) {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.txs[indexer.Hash(tx.TxID)] = height
	v.blocks[height] = block
}

// confirmingView holds every tx in its block; it has confirmed up to height 200.
func confirmingView(txs ...*core.BitcoinTx) *fakeTxView {
	view := &fakeTxView{
		txs: map[indexer.Hash]int64{}, blocks: map[int64]indexer.Hash{}, latest: &indexer.BlockPoint{Height: 200},
	}

	for _, tx := range txs {
		view.confirm(tx, int64(tx.Height), indexer.Hash(tx.BlockHash))
	}

	return view
}

// AD-1307: what the indexer's current view says about a tx row stored in the oracle database.
func TestCheckTxConfirmed(t *testing.T) {
	t.Parallel()

	tx := &core.BitcoinTx{TxID: core.Hash{1}, Height: 100, BlockHash: core.Hash{0xb1}}
	latest := &indexer.BlockPoint{Height: 200}
	otherBlock := indexer.Hash{0xb2}

	cases := []struct {
		name   string
		view   *fakeTxView
		latest *indexer.BlockPoint
		want   txConfirmation
		err    bool
	}{
		{name: "in its block", view: confirmingView(tx), latest: latest, want: txConfirmed},
		{
			name:   "mined again at the same height in another block",
			view:   &fakeTxView{txs: map[indexer.Hash]int64{indexer.Hash(tx.TxID): 100}},
			latest: latest, want: txConfirmed,
		},
		{
			name:   "confirmed again at another height: this row is a duplicate",
			view:   &fakeTxView{txs: map[indexer.Hash]int64{indexer.Hash(tx.TxID): 103}},
			latest: latest, want: txSuperseded,
		},
		{
			name:   "its block was replaced and the tx is not confirmed (yet)",
			view:   &fakeTxView{blocks: map[int64]indexer.Hash{100: otherBlock}},
			latest: latest, want: txReplaced,
		},
		{name: "nothing confirmed yet", view: &fakeTxView{}, latest: nil, want: txUndecided},
		{
			name:   "the tx is held above the latest confirmed block",
			view:   &fakeTxView{txs: map[indexer.Hash]int64{indexer.Hash(tx.TxID): 201}},
			latest: latest, want: txUndecided,
		},
		{
			name: "its height is not confirmed yet", view: &fakeTxView{},
			latest: &indexer.BlockPoint{Height: 99}, want: txUndecided,
		},
		{name: "its height is below the indexed range", view: &fakeTxView{}, latest: latest, want: txUndecided},
		{
			name:   "its block is there without the tx",
			view:   &fakeTxView{blocks: map[int64]indexer.Hash{100: indexer.Hash(tx.BlockHash)}},
			latest: latest, want: txUndecided,
		},
		{
			name: "reading the tx fails", view: &fakeTxView{txErr: errors.New("disk")},
			latest: latest, want: txUndecided, err: true,
		},
		{
			name: "reading the block hash fails", view: &fakeTxView{blockErr: errors.New("disk")},
			latest: latest, want: txUndecided, err: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, _, _, err := checkTxConfirmed(tc.view, tc.latest, tx)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.err, err != nil, "err: %v", err)
		})
	}
}

// AD-1307: the indexer's real store answers the reads the check relies on: a stored tx by txid
// with its height, ErrNotFound for an unknown txid and for a height it does not hold, and the
// block hash of a stored height.
func TestCheckTxConfirmedOnARealIndexerDB(t *testing.T) {
	t.Parallel()

	db, err := indexerdb.NewDatabase(filepath.Join(t.TempDir(), "indexer.db"))
	require.NoError(t, err)

	t.Cleanup(func() { _ = db.Close() })

	deposit := indexer.Hash{0xd1}
	blockHash := func(height int64) indexer.Hash { return indexer.Hash{0xb0, byte(height)} }

	// blocks 100..102; block 101 holds the deposit, which pays an address of interest
	for height := int64(100); height <= 102; height++ {
		block := &indexer.Block{Height: height, Hash: blockHash(height), PrevHash: blockHash(height - 1)}
		update := &indexer.ConfirmedBlockUpdate{
			Block: block,
			Txs:   []*indexer.Tx{{TxID: indexer.Hash{0xc0, byte(height)}, Height: height, BlockHash: block.Hash, Coinbase: true}},
		}

		if height == 101 {
			update.Txs = append(update.Txs, &indexer.Tx{TxID: deposit, Height: height, BlockHash: block.Hash, Index: 1})
			update.Created = []*indexer.UTXO{{
				TxID: deposit, Value: 100_000, PkScript: indexer.HexBytes{0x51}, Address: "bridge", Height: height,
			}}
		}

		_, err := db.ApplyConfirmedBlock(update)
		require.NoError(t, err)
	}

	latest, err := db.GetLatestConfirmedPoint()
	require.NoError(t, err)
	require.Equal(t, int64(102), latest.Height)

	row := func(txid indexer.Hash, height uint64, block indexer.Hash) *core.BitcoinTx {
		return &core.BitcoinTx{TxID: core.Hash(txid), Height: height, BlockHash: core.Hash(block)}
	}

	check := func(tx *core.BitcoinTx) txConfirmation {
		got, _, _, err := checkTxConfirmed(db, latest, tx)
		require.NoError(t, err)

		return got
	}

	// the deposit is found by txid at its height
	require.Equal(t, txConfirmed, check(row(deposit, 101, blockHash(101))))
	// a row of the deposit at another height is a duplicate
	require.Equal(t, txSuperseded, check(row(deposit, 102, blockHash(102))))
	// an unknown tx whose block at its height is another one (ErrNotFound from GetTx)
	require.Equal(t, txReplaced, check(row(indexer.Hash{0xee}, 101, indexer.Hash{0xff})))
	// an unknown tx in a stored block (the block is there without it)
	require.Equal(t, txUndecided, check(row(indexer.Hash{0xee}, 101, blockHash(101))))
	// a height below the stored blocks (ErrNotFound from GetBlockHash)
	require.Equal(t, txUndecided, check(row(indexer.Hash{0xee}, 50, indexer.Hash{0xff})))
	// a height above the latest confirmed block
	require.Equal(t, txUndecided, check(row(indexer.Hash{0xee}, 103, indexer.Hash{0xff})))
}

// stateFixture is a state processor over a real oracle database with a bridging request processor.
type stateFixture struct {
	alerts   map[string]int // the alert counter by kind
	t        *testing.T
	cfg      *oCore.AppConfig
	db       *databaseaccess.BBoltDatabase
	state    *BtcStateProcessor
	view     *fakeTxView
	logs     *bytes.Buffer
	metadata []byte
}

func newStateFixture(t *testing.T) *stateFixture {
	t.Helper()

	addrs := testutil.NewTestAddresses(t)
	cfg := testutil.NewTestAppConfig(t, addrs)

	boltDB, err := cDatabaseaccess.NewDatabase(filepath.Join(t.TempDir(), "oracle.db"), cfg)
	require.NoError(t, err)

	t.Cleanup(func() { _ = boltDB.Close() })

	register := common.NewTypeRegister()
	register.SetType(common.ChainIDStrBitcoin, reflect.TypeOf(core.BitcoinTx{}))

	db := &databaseaccess.BBoltDatabase{}
	db.Init(boltDB, cfg, register)

	user, _ := testutil.P2WPKH(t, 7)
	metadata, err := core.MarshalBtcMetadata(core.BridgingRequestBtcMetadata{
		BridgingTxType: common.BridgingTxTypeBridgingRequest, DestinationChainID: common.ChainIDStrNexus,
		SenderAddr: user,
		Transactions: []core.BridgingRequestBtcMetadataTransaction{{
			Address: testutil.TestEthAddr, Amount: testutil.SatsWei(100_000), TokenID: testutil.TestBitcoinCurrencyID,
		}},
		BridgingFee: testutil.SatsWei(1500), OperationFee: testutil.SatsWei(600),
	})
	require.NoError(t, err)

	f := &stateFixture{t: t, cfg: cfg, db: db, view: confirmingView(), logs: &bytes.Buffer{}, metadata: metadata}

	logger := hclog.New(&hclog.LoggerOptions{Output: f.logs, Level: hclog.Debug})
	processors := NewTxProcessorsCollection([]core.BitcoinTxSuccessProcessor{
		successtxprocessors.NewBitcoinBridgingRequestedProcessor(
			successtxprocessors.NewRefundDisabledProcessor(), hclog.NewNullLogger(), nil),
	})

	f.state, err = NewBtcStateProcessor(t.Context(), cfg, db, processors,
		map[string]ConfirmedTxView{common.ChainIDStrBitcoin: f.view}, logger)
	require.NoError(t, err)

	f.alerts = map[string]int{}
	f.state.countAlert = func(chainID, kind string) {
		require.Equal(t, common.ChainIDStrBitcoin, chainID)

		f.alerts[kind]++
	}

	return f
}

// deposit is a valid bridging request confirmed at height in block {seed, 0xb1}.
func (f *stateFixture) deposit(seed byte, height uint64) *core.BitcoinTx {
	return &core.BitcoinTx{
		OriginChainID: common.ChainIDStrBitcoin, TxID: core.Hash{seed}, Height: height, BlockHash: core.Hash{seed, 0xb1},
		Priority: utils.GetTxPriority(common.BridgingTxTypeBridgingRequest), Value: testutil.SatsWei(102_100),
		Metadata: f.metadata, InnerActionHash: core.Hash{},
	}
}

// pass runs one pass of the txs processor over the chain and returns its claims.
func (f *stateFixture) pass() *oCore.BridgeClaims {
	f.t.Helper()

	claims := &oCore.BridgeClaims{ChainIDConverter: f.cfg.ChainIDConverter}

	f.state.Reset()
	f.state.RunChecks(claims, common.ChainIDStrBitcoin, 10, utils.GetTxPriority(common.BridgingTxTypeBridgingRequest))
	f.state.UpdateBridgingRequestStates(claims, &common.BridgingRequestStateUpdaterMock{ReturnNil: true})
	f.state.PersistNew()

	return claims
}

func (f *stateFixture) unprocessed() []*core.BitcoinTx {
	f.t.Helper()

	txs, err := f.db.GetAllUnprocessedTxs(common.ChainIDStrBitcoin, 0)
	require.NoError(f.t, err)

	return txs
}

func (f *stateFixture) pending(tx *core.BitcoinTx) bool {
	return f.pendingTx(tx) != nil
}

// pendingTx is the pending row of the tx, nil when it is not pending.
func (f *stateFixture) pendingTx(tx *core.BitcoinTx) *core.BitcoinTx {
	f.t.Helper()

	pending, err := f.db.GetPendingTx(oCore.DBTxID{ChainID: common.ChainIDStrBitcoin, DBKey: tx.TxID[:]})
	require.NoError(f.t, err)

	if pending == nil {
		return nil
	}

	btcTx, ok := pending.(*core.BitcoinTx)
	require.True(f.t, ok)

	return btcTx
}

func claimedTxIDs(claims *oCore.BridgeClaims) [][]byte {
	ids := make([][]byte, 0, len(claims.BridgingRequestClaims))
	for _, claim := range claims.BridgingRequestClaims {
		ids = append(ids, claim.ObservedTransactionHash)
	}

	return ids
}

// AD-1307 (security review N1): after a deep reorg an operator re-indexes and keeps the oracle
// database. A deposit stored from a replaced block is not claimed while the new chain does not
// confirm it, and it is never invalidated: a reorg may only have moved it (back to the mempool, or
// mined above the latest confirmed block). The critical alert is raised once, and the deposit is
// claimed as soon as the indexer confirms it. A deposit the indexer still holds is claimed.
func TestBtcStateProcessorClaimsOnlyTxsTheIndexerConfirms(t *testing.T) {
	t.Parallel()

	f := newStateFixture(t)

	live := f.deposit(1, 100)
	moved := f.deposit(2, 101) // its block was replaced by the reorg

	f.view.confirm(live, 100, indexer.Hash(live.BlockHash))
	f.view.blocks[101] = indexer.Hash{0xee} // another block at the moved deposit's height

	require.NoError(t, f.db.AddTxs(nil, []*core.BitcoinTx{live, moved}))

	require.Equal(t, [][]byte{live.TxID[:]}, claimedTxIDs(f.pass()))
	require.True(t, f.pending(live))

	// two passes: the moved deposit is neither claimed nor invalidated, and the alert is raised once
	require.Empty(t, claimedTxIDs(f.pass()))

	left := f.unprocessed()
	require.Len(t, left, 1)
	require.Equal(t, moved.TxID, left[0].TxID)

	processed, err := f.db.GetProcessedTx(oCore.DBTxID{ChainID: common.ChainIDStrBitcoin, DBKey: moved.TxID[:]})
	require.NoError(t, err)
	require.Nil(t, processed, "never invalidated")
	require.Equal(t, 1, strings.Count(f.logs.String(), "CRITICAL ALERT: a stored tx is no longer confirmed"))
	require.Equal(t, map[string]int{telemetry.BitcoinAlertReplacedTx: 1}, f.alerts, "monitoring counts it once")
	require.Contains(t, f.logs.String(), common.BitcoinTxHashBytesToString(moved.TxID[:]))

	// the new chain confirms it at its height (in another block): it is claimed
	f.view.confirm(moved, 101, indexer.Hash{0xee})
	require.Equal(t, [][]byte{moved.TxID[:]}, claimedTxIDs(f.pass()))
	require.True(t, f.pending(moved))
	require.Empty(t, f.unprocessed())
}

// AD-1307 (security review F2): a tx mined again at another height after a reorg is stored a
// second time by the receiver (the row key holds the height). It is claimed exactly once: only the
// row at the height the indexer holds it at is claimed, the other one is removed.
func TestBtcStateProcessorClaimsATxDeliveredAtTwoHeightsOnce(t *testing.T) {
	t.Parallel()

	f := newStateFixture(t)

	old := f.deposit(3, 100)
	again := f.deposit(3, 104)
	again.BlockHash = core.Hash{0x33}

	// the receiver's AddNewTxs stores both rows
	_, added, err := f.db.AddNewTxs(nil, []*core.BitcoinTx{old})
	require.NoError(t, err)
	require.Len(t, added, 1)

	_, added, err = f.db.AddNewTxs(nil, []*core.BitcoinTx{again})
	require.NoError(t, err)
	require.Len(t, added, 1)
	require.Len(t, f.unprocessed(), 2)

	f.view.confirm(again, 104, indexer.Hash(again.BlockHash))
	f.view.blocks[100] = indexer.Hash{0xee}

	claims := make([][]byte, 0, 1)
	for range 3 {
		claims = append(claims, claimedTxIDs(f.pass())...)
	}

	require.Equal(t, [][]byte{again.TxID[:]}, claims)
	require.True(t, f.pending(again))
	require.Empty(t, f.unprocessed())
}

// AD-1307: a tx the indexer cannot decide on yet is logged once, not on every pass, and logged
// again only when the outcome changes.
func TestBtcStateProcessorLogsAWaitingTxOnce(t *testing.T) {
	t.Parallel()

	f := newStateFixture(t)

	waiting := f.deposit(4, 300) // above what the indexer has confirmed

	require.NoError(t, f.db.AddTxs(nil, []*core.BitcoinTx{waiting}))

	for range 3 {
		require.Empty(t, claimedTxIDs(f.pass()))
	}

	require.Equal(t, 1, strings.Count(f.logs.String(), "The indexer cannot confirm the tx yet"))
	require.Len(t, f.unprocessed(), 1)

	f.view.mu.Lock()
	f.view.latest = &indexer.BlockPoint{Height: 400}
	f.view.mu.Unlock()
	f.view.confirm(waiting, 300, indexer.Hash(waiting.BlockHash))

	require.Equal(t, [][]byte{waiting.TxID[:]}, claimedTxIDs(f.pass()))
	require.Empty(t, f.state.reportedTxs, "a decided tx is forgotten")
}

// AD-1307: when the indexer's latest confirmed block cannot be read, nothing of the chain is
// claimed and the txs stay unprocessed.
func TestBtcStateProcessorClaimsNothingWhenTheIndexerCannotBeRead(t *testing.T) {
	t.Parallel()

	f := newStateFixture(t)

	tx := f.deposit(5, 100)
	f.view.confirm(tx, 100, indexer.Hash(tx.BlockHash))
	f.view.latestErr = errors.New("disk")

	require.NoError(t, f.db.AddTxs(nil, []*core.BitcoinTx{tx}))
	require.Empty(t, claimedTxIDs(f.pass()))
	require.Len(t, f.unprocessed(), 1)
	require.Contains(t, f.logs.String(), "Failed to read the latest confirmed block of the indexer")
}

// AD-1307: the state processor refuses to be built without an indexer view of every Bitcoin chain.
func TestNewBtcStateProcessorNeedsAViewOfEveryChain(t *testing.T) {
	t.Parallel()

	cfg := testutil.NewTestAppConfig(t, testutil.NewTestAddresses(t))

	_, err := NewBtcStateProcessor(t.Context(), cfg, nil, nil, map[string]ConfirmedTxView{}, hclog.NewNullLogger())
	require.ErrorContains(t, err, "no indexer view for bitcoin chain `bitcoin`")
}

// AD-1307 (security review N1, round 4): only the old row of a tx exists, and the indexer holds the
// tx at another height. The row moves to the indexed height and block; a later delivery of the tx
// at that height is skipped as already stored. The tx is claimed once, at the indexed height.
func TestBtcStateProcessorMovesARowToTheIndexedHeight(t *testing.T) {
	t.Parallel()

	f := newStateFixture(t)

	old := f.deposit(6, 100)
	old.SubmitTryCount = 1
	again := f.deposit(6, 104)
	again.BlockHash = core.Hash{0x66}

	require.NoError(t, f.db.AddTxs(nil, []*core.BitcoinTx{old}))

	f.view.confirm(again, 104, indexer.Hash(again.BlockHash))
	f.view.blocks[100] = indexer.Hash{0xee}

	claims := claimedTxIDs(f.pass())

	left := f.unprocessed()
	require.Len(t, left, 1)
	require.Equal(t, uint64(104), left[0].Height)
	require.Equal(t, again.BlockHash, left[0].BlockHash)
	require.Equal(t, uint32(1), left[0].SubmitTryCount, "the try counts are kept")

	// the receiver delivers the tx at its new height: already stored there
	_, added, err := f.db.AddNewTxs(nil, []*core.BitcoinTx{again})
	require.NoError(t, err)
	require.Empty(t, added)

	for range 2 {
		claims = append(claims, claimedTxIDs(f.pass())...)
	}

	require.Equal(t, [][]byte{again.TxID[:]}, claims)
	require.Equal(t, uint64(104), f.pendingTx(again).Height)
	require.Empty(t, f.unprocessed())
}

// AD-1307 (security review N1, round 4): a tx claimed at its old height is pending when a deep
// reorg and a re-index move it to another height; the receiver skips its new delivery as pending.
// Its batch fails and the row goes back to unprocessed under its old height. It must not be lost:
// it moves to the indexed height and is claimed again, once.
func TestBtcStateProcessorKeepsATxPutBackFromPending(t *testing.T) {
	t.Parallel()

	f := newStateFixture(t)

	tx := f.deposit(7, 100)
	f.view.confirm(tx, 100, indexer.Hash(tx.BlockHash))

	require.NoError(t, f.db.AddTxs(nil, []*core.BitcoinTx{tx}))
	require.Equal(t, [][]byte{tx.TxID[:]}, claimedTxIDs(f.pass()))

	pending := f.pendingTx(tx)
	require.NotNil(t, pending)

	// the deep reorg and the re-index: the tx is at 104 now, block 100 is another one
	again := f.deposit(7, 104)
	again.BlockHash = core.Hash{0x77}

	f.view.mu.Lock()
	delete(f.view.txs, indexer.Hash(tx.TxID))
	f.view.blocks[100] = indexer.Hash{0xee}
	f.view.mu.Unlock()
	f.view.confirm(again, 104, indexer.Hash(again.BlockHash))

	_, added, err := f.db.AddNewTxs(nil, []*core.BitcoinTx{again})
	require.NoError(t, err)
	require.Empty(t, added, "skipped: the tx is pending")

	// the batch fails: the row goes back to unprocessed, under its old height
	require.NoError(t, f.db.UpdateTxs(&core.BitcoinUpdateTxsData{
		MovePendingToUnprocessed: []oCore.BaseTx{pending},
	}, f.cfg.ChainIDConverter))

	left := f.unprocessed()
	require.Len(t, left, 1)
	require.Equal(t, uint64(100), left[0].Height)

	claims := make([][]byte, 0, 1)
	for range 3 {
		claims = append(claims, claimedTxIDs(f.pass())...)
	}

	require.Equal(t, [][]byte{tx.TxID[:]}, claims, "claimed again, once")
	require.Equal(t, uint64(104), f.pendingTx(tx).Height)
	require.Empty(t, f.unprocessed())
}
