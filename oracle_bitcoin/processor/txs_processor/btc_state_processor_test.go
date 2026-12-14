package processor

import (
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
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

func TestBtcStateProcessor(t *testing.T) {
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

	logger := hclog.NewNullLogger()
	processors := NewTxProcessorsCollection([]core.BitcoinTxSuccessProcessor{
		successtxprocessors.NewBitcoinBatchExecutedProcessor(logger),
		successtxprocessors.NewBitcoinHotWalletIncrementProcessor(logger),
		successtxprocessors.NewBitcoinBridgingRequestedProcessor(
			successtxprocessors.NewRefundDisabledProcessor(), logger, nil),
	})

	user, _ := testutil.P2WPKH(t, 7)
	bridging := func(receiver string, amount int64) []byte {
		data, err := core.MarshalBtcMetadata(core.BridgingRequestBtcMetadata{
			BridgingTxType: common.BridgingTxTypeBridgingRequest, DestinationChainID: common.ChainIDStrNexus,
			SenderAddr: user,
			Transactions: []core.BridgingRequestBtcMetadataTransaction{{
				Address: receiver, Amount: testutil.SatsWei(amount), TokenID: testutil.TestBitcoinCurrencyID,
			}},
			BridgingFee: testutil.SatsWei(1500), OperationFee: testutil.SatsWei(600),
		})
		require.NoError(t, err)

		return data
	}
	batchMetadata, err := core.MarshalBtcMetadata(core.BatchExecutedBtcMetadata{
		BridgingTxType: common.BridgingTxTypeBatchExecution, BatchNonceID: 4,
	})
	require.NoError(t, err)

	newTx := func(seed byte, height uint64, typ common.BridgingTxType, value int64, md []byte) *core.BitcoinTx {
		return &core.BitcoinTx{
			OriginChainID: common.ChainIDStrBitcoin, TxID: core.Hash{seed}, Height: height,
			Priority: utils.GetTxPriority(typ), Value: testutil.SatsWei(value), Metadata: md, InnerActionHash: core.Hash{},
		}
	}

	deposit := newTx(1, 100, common.BridgingTxTypeBridgingRequest, 102_100, bridging(testutil.TestEthAddr, 100_000))
	invalid := newTx(2, 100, common.BridgingTxTypeBridgingRequest, 102_100, bridging("0x12", 100_000))
	fund := newTx(3, 101, common.TxTypeHotWalletFund, 50_000, nil)
	batch := newTx(4, 102, common.BridgingTxTypeBatchExecution, 0, batchMetadata)
	batch.InnerActionHash = batch.TxID

	require.NoError(t, db.AddExpectedTxs([]*core.BridgeExpectedBitcoinTx{{
		ChainID: common.ChainIDStrBitcoin, Hash: batch.TxID, Metadata: batchMetadata,
	}}))
	require.NoError(t, db.AddTxs(nil, []*core.BitcoinTx{deposit, invalid, fund, batch}))

	// the indexer still confirms every tx (AD-1307)
	state, err := NewBtcStateProcessor(t.Context(), cfg, db, processors,
		map[string]ConfirmedTxView{common.ChainIDStrBitcoin: confirmingView(deposit, invalid, fund, batch)}, logger)
	require.NoError(t, err)

	require.Equal(t, common.ChainTypeBitcoinStr, state.GetChainType())

	claims := &oCore.BridgeClaims{}

	state.Reset()

	priorities := map[uint8]struct{}{}
	for _, typ := range []common.BridgingTxType{
		common.BridgingTxTypeBatchExecution, common.TxTypeHotWalletFund, common.BridgingTxTypeBridgingRequest,
	} {
		priorities[utils.GetTxPriority(typ)] = struct{}{}
	}

	for priority := range priorities {
		state.RunChecks(claims, common.ChainIDStrBitcoin, 10, priority)
	}

	state.PersistNew()

	require.Len(t, claims.BridgingRequestClaims, 1)
	require.Len(t, claims.HotWalletIncrementClaims, 1)
	require.Len(t, claims.BatchExecutedClaims, 1)
	require.Equal(t, uint64(4), claims.BatchExecutedClaims[0].BatchNonceId)

	// nothing is left to process; the valid deposit waits for its batch, the rest is processed
	left, err := db.GetAllUnprocessedTxs(common.ChainIDStrBitcoin, 0)
	require.NoError(t, err)
	require.Empty(t, left)

	pending, err := db.GetPendingTx(oCore.DBTxID{ChainID: common.ChainIDStrBitcoin, DBKey: deposit.TxID[:]})
	require.NoError(t, err)
	require.NotNil(t, pending)

	for _, tx := range []*core.BitcoinTx{fund, batch} {
		processed, err := db.GetProcessedTx(oCore.DBTxID{ChainID: common.ChainIDStrBitcoin, DBKey: tx.TxID[:]})
		require.NoError(t, err)
		require.NotNil(t, processed)
		require.False(t, processed.IsInvalid)
	}

	processedInvalid, err := db.GetProcessedTx(oCore.DBTxID{ChainID: common.ChainIDStrBitcoin, DBKey: invalid.TxID[:]})
	require.NoError(t, err)
	require.NotNil(t, processedInvalid)
	require.True(t, processedInvalid.IsInvalid)

	// the batch execution consumed its expected tx
	expected, err := db.GetAllExpectedTxs(common.ChainIDStrBitcoin, 0)
	require.NoError(t, err)
	require.Empty(t, expected)
}
