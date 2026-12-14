package processor

import (
	"bytes"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	databaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/database_access"
	successtxprocessors "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/processor/tx_processors/success"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	cDatabaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_common/database_access"
	"github.com/Ethernal-Tech/apex-bridge/oracle_common/utils"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

// fakeTxView is a chain's indexer view: the confirmed txs by txid (with their height), the confirmed
// block hashes by height and the latest confirmed block.
type fakeTxView struct {
	txs    map[indexer.Hash]int64
	blocks map[int64]indexer.Hash
	latest *indexer.BlockPoint
	err    error
}

func (v *fakeTxView) GetTx(txid indexer.Hash) (*indexer.Tx, error) {
	if v.err != nil {
		return nil, v.err
	}

	height, ok := v.txs[txid]
	if !ok {
		return nil, indexer.ErrNotFound
	}

	return &indexer.Tx{TxID: txid, Height: height}, nil
}

func (v *fakeTxView) GetBlockHash(height int64) (indexer.Hash, error) {
	hash, ok := v.blocks[height]
	if !ok {
		return indexer.Hash{}, indexer.ErrNotFound
	}

	return hash, nil
}

func (v *fakeTxView) GetLatestConfirmedPoint() (*indexer.BlockPoint, error) { return v.latest, nil }

// confirmingView holds every tx in its block; it has confirmed up to height 200.
func confirmingView(txs ...*core.BitcoinTx) *fakeTxView {
	view := &fakeTxView{
		txs: map[indexer.Hash]int64{}, blocks: map[int64]indexer.Hash{}, latest: &indexer.BlockPoint{Height: 200},
	}

	for _, tx := range txs {
		view.txs[indexer.Hash(tx.TxID)] = int64(tx.Height)
		view.blocks[int64(tx.Height)] = indexer.Hash(tx.BlockHash)
	}

	return view
}

// AD-1307: what the indexer's current view says about a tx stored in the oracle database.
func TestCheckTxConfirmed(t *testing.T) {
	t.Parallel()

	tx := &core.BitcoinTx{TxID: core.Hash{1}, Height: 100, BlockHash: core.Hash{0xb1}}
	otherBlock := indexer.Hash{0xb2}

	cases := []struct {
		name string
		view *fakeTxView
		want txConfirmation
		err  bool
	}{
		{name: "in its block", view: confirmingView(tx), want: txConfirmed},
		{
			name: "confirmed again in another block of the new chain",
			view: &fakeTxView{
				txs: map[indexer.Hash]int64{indexer.Hash(tx.TxID): 103}, latest: &indexer.BlockPoint{Height: 200},
			},
			want: txConfirmed,
		},
		{
			name: "its block was replaced",
			view: &fakeTxView{blocks: map[int64]indexer.Hash{100: otherBlock}, latest: &indexer.BlockPoint{Height: 200}},
			want: txReplaced,
		},
		{name: "nothing confirmed yet", view: &fakeTxView{}, want: txUndecided},
		{
			name: "its height is not confirmed yet",
			view: &fakeTxView{latest: &indexer.BlockPoint{Height: 99}},
			want: txUndecided,
		},
		{
			name: "its height is below the indexed range",
			view: &fakeTxView{latest: &indexer.BlockPoint{Height: 200}},
			want: txUndecided,
		},
		{
			name: "its block is there without the tx",
			view: &fakeTxView{
				blocks: map[int64]indexer.Hash{100: indexer.Hash(tx.BlockHash)}, latest: &indexer.BlockPoint{Height: 200},
			},
			want: txUndecided,
		},
		{
			name: "the read fails",
			view: &fakeTxView{err: errors.New("disk"), latest: &indexer.BlockPoint{Height: 200}},
			want: txUndecided, err: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, _, err := checkTxConfirmed(tc.view, tx)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.err, err != nil)
		})
	}
}

// AD-1307 (security review N1): after a deep reorg an operator re-indexes and keeps the oracle
// database. A deposit stored from a replaced block (double-spent by the reorg) must not be claimed:
// it is marked invalid with a critical alert. A deposit the indexer still holds is claimed, and one
// the indexer cannot decide on yet waits.
func TestBtcStateProcessorClaimsOnlyTxsTheIndexerStillConfirms(t *testing.T) {
	t.Parallel()

	addrs := testutil.NewTestAddresses(t)
	cfg := testutil.NewTestAppConfig(t, addrs)

	boltDB, err := cDatabaseaccess.NewDatabase(filepath.Join(t.TempDir(), "oracle.db"), cfg)
	require.NoError(t, err)

	t.Cleanup(func() { _ = boltDB.Close() })

	register := common.NewTypeRegister()
	register.SetType(common.ChainIDStrBitcoin, reflect.TypeOf(core.BitcoinTx{}))

	db := &databaseaccess.BBoltDatabase{}
	db.Init(boltDB, cfg, register)

	var logs bytes.Buffer

	logger := hclog.New(&hclog.LoggerOptions{Output: &logs, Level: hclog.Debug})
	processors := NewTxProcessorsCollection([]core.BitcoinTxSuccessProcessor{
		successtxprocessors.NewBitcoinBridgingRequestedProcessor(
			successtxprocessors.NewRefundDisabledProcessor(), hclog.NewNullLogger(), nil),
	})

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

	deposit := func(seed byte, height uint64) *core.BitcoinTx {
		return &core.BitcoinTx{
			OriginChainID: common.ChainIDStrBitcoin, TxID: core.Hash{seed}, Height: height, BlockHash: core.Hash{seed, 0xb1},
			Priority: utils.GetTxPriority(common.BridgingTxTypeBridgingRequest), Value: testutil.SatsWei(102_100),
			Metadata: metadata, InnerActionHash: core.Hash{},
		}
	}

	live := deposit(1, 100)
	stale := deposit(2, 101)     // its block was replaced by the reorg
	undecided := deposit(3, 300) // above what the new chain has confirmed

	view := confirmingView(live)
	view.blocks[101] = indexer.Hash{0xee} // another block at the stale deposit's height

	require.NoError(t, db.AddTxs(nil, []*core.BitcoinTx{live, stale, undecided}))

	state, err := NewBtcStateProcessor(t.Context(), cfg, db, processors,
		map[string]ConfirmedTxView{common.ChainIDStrBitcoin: view}, logger)
	require.NoError(t, err)

	updater := &common.BridgingRequestStateUpdaterMock{}
	updater.On("Invalid", common.NewBridgingRequestStateKey(common.ChainIDStrBitcoin, stale.TxID[:], false)).Return(nil)
	updater.On("SubmittedToBridge", common.NewBridgingRequestStateKey(common.ChainIDStrBitcoin, live.TxID[:], false),
		common.ChainIDStrNexus).Return(nil)

	claims := &oCore.BridgeClaims{ChainIDConverter: cfg.ChainIDConverter}

	state.Reset()
	state.RunChecks(claims, common.ChainIDStrBitcoin, 10,
		utils.GetTxPriority(common.BridgingTxTypeBridgingRequest))
	state.UpdateBridgingRequestStates(claims, updater)
	state.PersistNew()

	// only the live deposit is claimed
	require.Len(t, claims.BridgingRequestClaims, 1)
	require.Equal(t, live.TxID[:], claims.BridgingRequestClaims[0].ObservedTransactionHash)

	// the stale deposit is processed as invalid, with a critical alert naming it
	processed, err := db.GetProcessedTx(oCore.DBTxID{ChainID: common.ChainIDStrBitcoin, DBKey: stale.TxID[:]})
	require.NoError(t, err)
	require.NotNil(t, processed)
	require.True(t, processed.IsInvalid)
	updater.AssertCalled(t, "Invalid", common.NewBridgingRequestStateKey(common.ChainIDStrBitcoin, stale.TxID[:], false))
	require.Contains(t, logs.String(), "CRITICAL ALERT: a stored tx is no longer confirmed")
	require.Contains(t, logs.String(), common.BitcoinTxHashBytesToString(stale.TxID[:]))

	// the undecided deposit waits, unclaimed
	left, err := db.GetAllUnprocessedTxs(common.ChainIDStrBitcoin, 0)
	require.NoError(t, err)
	require.Len(t, left, 1)
	require.Equal(t, undecided.TxID, left[0].TxID)
}
