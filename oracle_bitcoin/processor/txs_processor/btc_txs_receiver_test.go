package processor

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	databaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/database_access"
	successtxprocessors "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/processor/tx_processors/success"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	cDatabaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_common/database_access"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	goEthCommon "github.com/ethereum/go-ethereum/common"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

type receiverFixture struct {
	t        *testing.T
	addrs    core.TestAddresses
	cfg      *oCore.AppConfig
	db       *databaseaccess.BBoltDatabase
	receiver *BtcTxsReceiverImpl
	updater  *common.BridgingRequestStateUpdaterMock
	user     string
	userPk   []byte
}

func newReceiverFixture(t *testing.T) *receiverFixture {
	t.Helper()

	addrs := core.NewTestAddresses(t)
	cfg := core.NewTestAppConfig(t, addrs)

	boltDB, err := cDatabaseaccess.NewDatabase(filepath.Join(t.TempDir(), "oracle.db"), cfg)
	require.NoError(t, err)

	t.Cleanup(func() { _ = boltDB.Close() })

	register := common.NewTypeRegister()
	register.SetType(common.ChainIDStrBitcoin, reflect.TypeOf(core.BitcoinTx{}))

	db := &databaseaccess.BBoltDatabase{}
	db.Init(boltDB, cfg, register)

	updater := &common.BridgingRequestStateUpdaterMock{ReturnNil: true}
	processors := NewTxProcessorsCollection([]core.BitcoinTxSuccessProcessor{
		successtxprocessors.NewRefundRequestProcessor(hclog.NewNullLogger()),
		successtxprocessors.NewBitcoinBatchExecutedProcessor(hclog.NewNullLogger()),
		successtxprocessors.NewBitcoinHotWalletIncrementProcessor(hclog.NewNullLogger()),
		successtxprocessors.NewBitcoinBridgingRequestedProcessor(
			successtxprocessors.NewRefundDisabledProcessor(), hclog.NewNullLogger(), nil),
	})

	user, userPk := core.P2WPKH(t, 7)

	return &receiverFixture{
		t: t, addrs: addrs, cfg: cfg, db: db, updater: updater, user: user, userPk: userPk,
		receiver: NewBtcTxsReceiver(cfg, db, processors, updater, hclog.NewNullLogger()),
	}
}

func (f *receiverFixture) feed(txs ...*indexer.Tx) []*indexer.Tx {
	f.t.Helper()

	handled, err := f.receiver.NewUnprocessedTxs(common.ChainIDStrBitcoin, txs)
	require.NoError(f.t, err)

	return handled
}

func (f *receiverFixture) unprocessed() []*core.BitcoinTx {
	f.t.Helper()

	txs, err := f.db.GetAllUnprocessedTxs(common.ChainIDStrBitcoin, 0)
	require.NoError(f.t, err)

	return txs
}

func (f *receiverFixture) bridgeOut(value int64) indexer.TxOutput {
	return indexer.TxOutput{Value: value, PkScript: f.addrs.BridgeScript}
}

func evmNote(typ sendtx.NoteType, bridgingFee, operationFee uint64) *sendtx.Note {
	return &sendtx.Note{
		Type:         typ,
		DestChainID:  common.ChainIDIntNexus,
		Receiver:     sendtx.Receiver{Encoding: sendtx.EncodingEVM, Bytes: goEthCommon.HexToAddress(core.TestEthAddr).Bytes()},
		BridgingFee:  bridgingFee,
		OperationFee: operationFee,
	}
}

func (f *receiverFixture) deposit(seed byte, paid int64, note *sendtx.Note) *indexer.Tx {
	outs := []indexer.TxOutput{f.bridgeOut(paid)}
	if note != nil {
		outs = append(outs, core.NoteOutput(f.t, note))
	}

	return core.NewTestTx(seed, 100, []indexer.TxInput{core.UserInput(seed, f.user, f.userPk, paid+5000)}, outs)
}

func (f *receiverFixture) expectBatch(tx *indexer.Tx, batchID uint64) {
	f.t.Helper()

	md, err := core.MarshalBtcMetadata(core.BatchExecutedBtcMetadata{
		BridgingTxType: common.BridgingTxTypeBatchExecution, BatchNonceID: batchID,
	})
	require.NoError(f.t, err)

	require.NoError(f.t, f.db.AddExpectedTxs([]*core.BridgeExpectedBitcoinTx{{
		ChainID: common.ChainIDStrBitcoin, Hash: core.Hash(tx.TxID), Metadata: md,
	}}))
}

func (f *receiverFixture) bridgeSpend(seed byte, outs ...indexer.TxOutput) *indexer.Tx {
	in := indexer.TxInput{
		TxID:    indexer.Hash{0xbb, seed},
		Prevout: &indexer.TxOutput{Value: 1_000_000, PkScript: f.addrs.BridgeScript, Address: f.addrs.Bridge},
	}

	return core.NewTestTx(seed, 101, []indexer.TxInput{in}, outs)
}

func TestReceiverDeposit(t *testing.T) {
	t.Parallel()

	f := newReceiverFixture(t)
	// 100000 bridged + 1500 bridging fee + 600 operation fee
	tx := f.deposit(1, 102_100, evmNote(sendtx.TypeBridge, 1500, 600))

	require.Len(t, f.feed(tx), 1)

	got := f.unprocessed()
	require.Len(t, got, 1)
	require.Equal(t, core.Hash(tx.TxID), got[0].TxID)
	require.Equal(t, core.SatsWei(102_100), got[0].Value)

	md, err := core.UnmarshalBtcMetadata[core.BridgingRequestBtcMetadata](got[0].Metadata)
	require.NoError(t, err)
	require.Equal(t, common.BridgingTxTypeBridgingRequest, md.BridgingTxType)
	require.Equal(t, common.ChainIDStrNexus, md.DestinationChainID)
	require.Equal(t, f.user, md.SenderAddr)
	require.Len(t, md.Transactions, 1)
	require.Equal(t, core.TestEthAddr, md.Transactions[0].Address)
	require.Equal(t, core.SatsWei(100_000), md.Transactions[0].Amount)
	require.Equal(t, core.SatsWei(1500), md.BridgingFee)
	require.Equal(t, core.SatsWei(600), md.OperationFee)

	// the same tx offered again after a reindex is not stored twice
	require.Len(t, f.feed(tx), 1)
	require.Len(t, f.unprocessed(), 1)
}

func TestReceiverFund(t *testing.T) {
	t.Parallel()

	f := newReceiverFixture(t)
	tx := f.deposit(2, 50_000, evmNote(sendtx.TypeFund, 0, 0))

	require.Len(t, f.feed(tx), 1)

	got := f.unprocessed()
	require.Len(t, got, 1)
	require.Empty(t, got[0].Metadata)
	require.Equal(t, core.SatsWei(50_000), got[0].Value)
}

func TestReceiverNoNote(t *testing.T) {
	t.Parallel()

	t.Run("refunded when the amount covers the minimum fee", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		tx := f.deposit(3, 50_000, nil)

		require.Len(t, f.feed(tx), 1)

		got := f.unprocessed()
		require.Len(t, got, 1)

		md, err := core.UnmarshalBtcMetadata[core.RefundBridgingRequestBtcMetadata](got[0].Metadata)
		require.NoError(t, err)
		require.Equal(t, common.TxTypeRefundRequest, md.BridgingTxType)
		require.Equal(t, f.user, md.SenderAddr)
	})

	t.Run("invalid note is refunded", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		// the fees are more than the paid amount
		tx := f.deposit(4, 50_000, evmNote(sendtx.TypeBridge, 40_000, 40_000))

		require.Len(t, f.feed(tx), 1)

		got := f.unprocessed()
		require.Len(t, got, 1)
		require.Equal(t, common.TxTypeRefundRequest, mustType(t, got[0].Metadata))
	})

	t.Run("ignored when the amount is below the minimum fee", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		tx := f.deposit(5, core.TestMinFeeSats-1, nil)

		require.Len(t, f.feed(tx), 1) // handled, so it leaves the outbox
		require.Empty(t, f.unprocessed())

		processed, err := f.db.GetProcessedTx(oCore.DBTxID{ChainID: common.ChainIDStrBitcoin, DBKey: tx.TxID[:]})
		require.NoError(t, err)
		require.NotNil(t, processed)
	})

	t.Run("ignored when the sender cannot take a refund", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		tx := f.deposit(6, 50_000, nil)
		// a non standard first input script
		tx.Inputs[0].Prevout.PkScript = []byte{0x51}
		tx.Inputs[0].Prevout.Address = ""

		require.Len(t, f.feed(tx), 1)
		require.Empty(t, f.unprocessed())
	})
}

func mustType(t *testing.T, md []byte) common.BridgingTxType {
	t.Helper()

	base, err := core.UnmarshalBtcMetadata[core.BaseBtcMetadata](md)
	require.NoError(t, err)

	return base.BridgingTxType
}

func TestReceiverBatchExecuted(t *testing.T) {
	t.Parallel()

	t.Run("txid and tag match", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		tx := f.bridgeSpend(10, indexer.TxOutput{PkScript: txbuilder.BatchTagScript(5)}, f.bridgeOut(900_000))
		f.expectBatch(tx, 5)

		require.Len(t, f.feed(tx), 1)

		got := f.unprocessed()
		require.Len(t, got, 1)
		require.Equal(t, core.Hash(tx.TxID), got[0].InnerActionHash)
		require.Equal(t, common.BridgingTxTypeBatchExecution, mustType(t, got[0].Metadata))
	})

	t.Run("tag of another batch is an unknown spend", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		tx := f.bridgeSpend(11, indexer.TxOutput{PkScript: txbuilder.BatchTagScript(6)}, f.bridgeOut(900_000))
		f.expectBatch(tx, 5)

		require.Len(t, f.feed(tx), 1)
		require.Empty(t, f.unprocessed())
	})

	t.Run("tagged spend of an unknown batch waits in the outbox", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		tx := f.bridgeSpend(12, indexer.TxOutput{PkScript: txbuilder.BatchTagScript(5)}, f.bridgeOut(900_000))

		require.Empty(t, f.feed(tx))
		require.Empty(t, f.unprocessed())

		// once the batch is known the same tx is classified
		f.expectBatch(tx, 5)

		require.Len(t, f.feed(tx), 1)
		require.Len(t, f.unprocessed(), 1)
	})
}

func TestReceiverUnknownSpend(t *testing.T) {
	t.Parallel()

	f := newReceiverFixture(t)
	// spends bridge UTXOs and carries no tag: nothing is claimed
	tx := f.bridgeSpend(20, indexer.TxOutput{Value: 900_000, PkScript: f.userPk})

	require.Len(t, f.feed(tx), 1)
	require.Empty(t, f.unprocessed())

	processed, err := f.db.GetProcessedTx(oCore.DBTxID{ChainID: common.ChainIDStrBitcoin, DBKey: tx.TxID[:]})
	require.NoError(t, err)
	require.NotNil(t, processed)
}

func TestReceiverIrrelevant(t *testing.T) {
	t.Parallel()

	f := newReceiverFixture(t)
	// pays the fee address only
	tx := core.NewTestTx(30, 100, []indexer.TxInput{core.UserInput(30, f.user, f.userPk, 10_000)},
		[]indexer.TxOutput{{Value: 9_000, PkScript: f.addrs.FeeScript}})

	require.Len(t, f.feed(tx), 1)
	require.Empty(t, f.unprocessed())

	t.Run("chain not registered", func(t *testing.T) {
		t.Parallel()

		_, err := f.receiver.NewUnprocessedTxs("unknown", []*indexer.Tx{tx})
		require.Error(t, err)
	})
}
