package processor

import (
	"bytes"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/bridge"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	databaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/database_access"
	failedtxprocessors "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/processor/tx_processors/failed"
	successtxprocessors "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/processor/tx_processors/success"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	cDatabaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_common/database_access"
	"github.com/Ethernal-Tech/apex-bridge/telemetry"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	goEthCommon "github.com/ethereum/go-ethereum/common"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

type fakeBatchLookup struct {
	lookups map[uint64]*core.BatchLookup
	// last is the id of the bridge's last batch, 0 for none
	last uint64
	err  error
	// batchErr fails LookupBatch only (LookupLastBatch still answers)
	batchErr  error
	calls     int
	lastCalls int
}

func (f *fakeBatchLookup) LookupBatch(_ string, batchID uint64) (*core.BatchLookup, error) {
	f.calls++

	if f.err != nil {
		return nil, f.err
	}

	if f.batchErr != nil {
		return nil, f.batchErr
	}

	if lookup, ok := f.lookups[batchID]; ok {
		return lookup, nil
	}

	return &core.BatchLookup{}, nil // not reached yet
}

func (f *fakeBatchLookup) LookupLastBatch(string) (*core.BatchLookup, error) {
	f.lastCalls++

	if f.err != nil {
		return nil, f.err
	}

	if lookup, ok := f.lookups[f.last]; ok && f.last != 0 {
		return lookup, nil
	}

	return &core.BatchLookup{}, nil
}

type fakeLookup map[indexer.Hash]*indexer.Tx

// brokenTxID is a txid whose lookup fails with an error other than not found.
var brokenTxID = indexer.Hash{0xfe, 0xfe}

func (f fakeLookup) GetTx(txid indexer.Hash) (*indexer.Tx, error) {
	if txid == brokenTxID {
		return nil, errors.New("indexer store failure")
	}

	if tx, ok := f[txid]; ok {
		return tx, nil
	}

	return nil, indexer.ErrNotFound
}

type receiverFixture struct {
	t        *testing.T
	addrs    testutil.TestAddresses
	cfg      *oCore.AppConfig
	db       *databaseaccess.BBoltDatabase
	receiver *BtcTxsReceiverImpl
	resolver *fakeBatchLookup
	lookup   fakeLookup
	logs     *bytes.Buffer
	alerts   map[string]int
	state    *BtcStateProcessor
	procs    *txProcessorsCollection
	updater  common.BridgingRequestStateUpdater
	logger   hclog.Logger
	user     string
	userPk   []byte
	latest   int64
	// view is the indexer's confirmed view the state processor checks a tx against (AD-1307); feed
	// confirms every tx it hands over, as the indexer stores every tx it hands over
	view *fakeTxView
}

func newReceiverFixture(t *testing.T) *receiverFixture {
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

	logs := &bytes.Buffer{}
	logger := hclog.New(&hclog.LoggerOptions{Output: logs, Level: hclog.Debug})

	updater := &common.BridgingRequestStateUpdaterMock{ReturnNil: true}
	processors := NewTxProcessorsCollection([]core.BitcoinTxSuccessProcessor{
		successtxprocessors.NewRefundRequestProcessor(hclog.NewNullLogger()),
		successtxprocessors.NewBitcoinBatchExecutedProcessor(hclog.NewNullLogger()),
		failedtxprocessors.NewBitcoinBatchExecutionFailedProcessor(hclog.NewNullLogger()),
		successtxprocessors.NewBitcoinHotWalletIncrementProcessor(hclog.NewNullLogger()),
		successtxprocessors.NewBitcoinBridgingRequestedProcessor(
			successtxprocessors.NewRefundDisabledProcessor(), hclog.NewNullLogger(), nil),
	})

	user, userPk := testutil.P2WPKH(t, 7)
	resolver := &fakeBatchLookup{lookups: map[uint64]*core.BatchLookup{}}
	lookup := fakeLookup{}

	f := &receiverFixture{
		t: t, addrs: addrs, cfg: cfg, db: db, resolver: resolver, lookup: lookup, logs: logs,
		user: user, userPk: userPk, latest: 1_000, alerts: map[string]int{},
		receiver: NewBtcTxsReceiver(cfg, db, processors, updater, resolver, lookup, logger),
		procs:    processors, updater: updater, logger: logger,
		view: &fakeTxView{txs: map[indexer.Hash]int64{}, blocks: map[int64]indexer.Hash{}},
	}
	f.receiver.alertHook = f.onAlert
	f.state = f.newState()

	return f
}

// newState builds the state processor over the fixture's database and indexer view.
func (f *receiverFixture) newState() *BtcStateProcessor {
	f.t.Helper()

	state, err := NewBtcStateProcessor(f.t.Context(), f.cfg, f.db, f.procs,
		map[string]ConfirmedTxView{common.ChainIDStrBitcoin: f.view}, f.logger)
	require.NoError(f.t, err)

	return state
}

// indexed makes the view hold txs confirmed in their block, with latest as the latest confirmed
// height, as the indexer does for every tx it hands over.
func (f *receiverFixture) indexed(txs ...*indexer.Tx) {
	f.view.mu.Lock()
	defer f.view.mu.Unlock()

	if f.view.latest == nil || f.view.latest.Height < f.latest {
		f.view.latest = &indexer.BlockPoint{Height: f.latest}
	}

	for _, tx := range txs {
		if tx.Height > f.latest {
			continue // not confirmed: the receiver defers it
		}

		f.view.txs[tx.TxID] = tx.Height
		f.view.blocks[tx.Height] = tx.BlockHash
	}
}

func (f *receiverFixture) onAlert(kind string) { f.alerts[kind]++ }

func (f *receiverFixture) feed(txs ...*indexer.Tx) []*indexer.Tx {
	f.t.Helper()

	f.indexed(txs...)

	handled, err := f.receiver.NewUnprocessedTxs(common.ChainIDStrBitcoin, txs, f.latest)
	require.NoError(f.t, err)

	return handled
}

func (f *receiverFixture) unprocessed() []*core.BitcoinTx {
	f.t.Helper()

	txs, err := f.db.GetAllUnprocessedTxs(common.ChainIDStrBitcoin, 0)
	require.NoError(f.t, err)

	return txs
}

func (f *receiverFixture) processed(tx *indexer.Tx) *core.ProcessedBitcoinTx {
	f.t.Helper()

	processed, err := f.db.GetProcessedTx(oCore.DBTxID{ChainID: common.ChainIDStrBitcoin, DBKey: tx.TxID[:]})
	require.NoError(f.t, err)

	return processed
}

func (f *receiverFixture) bridgeOut(value int64) indexer.TxOutput {
	return indexer.TxOutput{Value: value, PkScript: f.addrs.BridgeScript}
}

func evmNote(typ sendtx.NoteType, bridgingFee, operationFee uint64) *sendtx.Note {
	return &sendtx.Note{
		Type:         typ,
		DestChainID:  common.ChainIDIntNexus,
		Receiver:     sendtx.Receiver{Encoding: sendtx.EncodingEVM, Bytes: goEthCommon.HexToAddress(testutil.TestEthAddr).Bytes()},
		BridgingFee:  bridgingFee,
		OperationFee: operationFee,
	}
}

func (f *receiverFixture) deposit(seed byte, paid int64, note *sendtx.Note) *indexer.Tx {
	outs := []indexer.TxOutput{f.bridgeOut(paid)}
	if note != nil {
		outs = append(outs, testutil.NoteOutput(f.t, note))
	}

	return testutil.NewTestTx(seed, 100, []indexer.TxInput{testutil.UserInput(seed, f.user, f.userPk, paid+5000)}, outs)
}

func (f *receiverFixture) expectBatch(hash indexer.Hash, batchID uint64) {
	f.t.Helper()

	md, err := core.MarshalBtcMetadata(core.BatchExecutedBtcMetadata{
		BridgingTxType: common.BridgingTxTypeBatchExecution, BatchNonceID: batchID,
	})
	require.NoError(f.t, err)

	require.NoError(f.t, f.db.AddExpectedTxs([]*core.BridgeExpectedBitcoinTx{{
		ChainID: common.ChainIDStrBitcoin, Hash: core.Hash(hash), Metadata: md,
	}}))
}

// expectRecord stores the expected tx of a batch as the expected txs fetcher does: with its record.
func (f *receiverFixture) expectRecord(batch *wallet.Batch) *core.BridgeExpectedBitcoinTx {
	f.t.Helper()

	expected, err := bridge.ExpectedTxFromBatchRecord(common.ChainIDStrBitcoin, testutil.EncodeBatch(f.t, batch))
	require.NoError(f.t, err)
	require.NoError(f.t, f.db.AddExpectedTxs([]*core.BridgeExpectedBitcoinTx{expected}))

	return expected
}

// bridgeHasLast makes batch the last batch of the bridge, with the given status.
func (f *receiverFixture) bridgeHasLast(batch *wallet.Batch, status uint8) {
	f.t.Helper()

	expected, err := bridge.ExpectedTxFromBatchRecord(common.ChainIDStrBitcoin, testutil.EncodeBatch(f.t, batch))
	require.NoError(f.t, err)

	md, err := core.UnmarshalBtcMetadata[core.BatchExecutedBtcMetadata](expected.Metadata)
	require.NoError(f.t, err)

	f.resolver.lookups[md.BatchNonceID] = &core.BatchLookup{Reached: true, Status: status, Expected: expected}
	f.resolver.last = md.BatchNonceID
}

// olderBatch is what the bridge says about a batch older than its last one.
func olderBatch(status uint8) *core.BatchLookup {
	return &core.BatchLookup{Reached: true, Status: status}
}

func (f *receiverFixture) bridgeInput(seed byte) indexer.TxInput {
	return indexer.TxInput{
		TxID:    indexer.Hash{0xbb, seed},
		Prevout: &indexer.TxOutput{Value: 1_000_000, PkScript: f.addrs.BridgeScript, Address: f.addrs.Bridge},
	}
}

func (f *receiverFixture) bridgeSpend(seed byte, height int64, outs ...indexer.TxOutput) *indexer.Tx {
	return testutil.NewTestTx(seed, height, []indexer.TxInput{f.bridgeInput(seed)}, outs)
}

func (f *receiverFixture) taggedSpend(seed byte, height int64, batchID uint64) *indexer.Tx {
	return f.bridgeSpend(seed, height, indexer.TxOutput{PkScript: txbuilder.BatchTagScript(batchID)}, f.bridgeOut(900_000))
}

func mustType(t *testing.T, md []byte) common.BridgingTxType {
	t.Helper()

	base, err := core.UnmarshalBtcMetadata[core.BaseBtcMetadata](md)
	require.NoError(t, err)

	return base.BridgingTxType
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
	require.Equal(t, testutil.SatsWei(102_100), got[0].Value)

	md, err := core.UnmarshalBtcMetadata[core.BridgingRequestBtcMetadata](got[0].Metadata)
	require.NoError(t, err)
	require.Equal(t, common.BridgingTxTypeBridgingRequest, md.BridgingTxType)
	require.Equal(t, common.ChainIDStrNexus, md.DestinationChainID)
	require.Equal(t, f.user, md.SenderAddr)
	require.Len(t, md.Transactions, 1)
	require.Equal(t, testutil.TestEthAddr, md.Transactions[0].Address)
	require.Equal(t, testutil.SatsWei(100_000), md.Transactions[0].Amount)
	require.Equal(t, testutil.SatsWei(1500), md.BridgingFee)
	require.Equal(t, testutil.SatsWei(600), md.OperationFee)

	// the same tx offered again after a reindex is not stored twice
	require.Len(t, f.feed(tx), 1)
	require.Len(t, f.unprocessed(), 1)
}

func TestReceiverFund(t *testing.T) {
	t.Parallel()

	t.Run("fund", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		tx := f.deposit(2, 50_000, evmNote(sendtx.TypeFund, 0, 0))

		require.Len(t, f.feed(tx), 1)

		got := f.unprocessed()
		require.Len(t, got, 1)
		require.Empty(t, got[0].Metadata)
		require.Equal(t, testutil.SatsWei(50_000), got[0].Value)
	})

	// AD-1271: a fund below the minimum is dust; it is ignored with a warning, not an error alert
	t.Run("below the default minimum (the minimum bridging fee) is ignored", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		tx := f.deposit(3, testutil.TestMinFeeSats-1, evmNote(sendtx.TypeFund, 0, 0))

		require.Len(t, f.feed(tx), 1)
		require.Empty(t, f.unprocessed())
		require.NotNil(t, f.processed(tx))
		require.Contains(t, f.logs.String(), "[WARN]")
		require.NotContains(t, f.logs.String(), "[ERROR]")
	})

	t.Run("exactly the minimum is a fund", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		tx := f.deposit(4, testutil.TestMinFeeSats, evmNote(sendtx.TypeFund, 0, 0))

		require.Len(t, f.feed(tx), 1)
		require.Len(t, f.unprocessed(), 1)
	})

	t.Run("below a configured minimum is refunded when it can be", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		f.cfg.BitcoinChains[common.ChainIDStrBitcoin].MinHotWalletIncrementSats = 20_000
		tx := f.deposit(5, 19_999, evmNote(sendtx.TypeFund, 0, 0))

		require.Len(t, f.feed(tx), 1)

		got := f.unprocessed()
		require.Len(t, got, 1)
		require.Equal(t, common.TxTypeRefundRequest, mustType(t, got[0].Metadata))
	})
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
		tx := f.deposit(5, testutil.TestMinFeeSats-1, nil)

		require.Len(t, f.feed(tx), 1) // handled, so it leaves the outbox
		require.Empty(t, f.unprocessed())
		require.NotNil(t, f.processed(tx))
		// a dust payment is a warning with a counter, not an error per tx (AD-1271)
		require.Contains(t, f.logs.String(), "[WARN]")
		require.NotContains(t, f.logs.String(), "[ERROR]")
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

// AD-1271: a valid note with a first input that cannot take a refund is still bridged, and the
// receiver raises the non-refundable deposit alert.
func TestReceiverNonRefundableDeposit(t *testing.T) {
	t.Parallel()

	f := newReceiverFixture(t)
	tx := f.deposit(7, 102_100, evmNote(sendtx.TypeBridge, 1500, 600))
	tx.Inputs[0].Prevout.PkScript = []byte{0x51}
	tx.Inputs[0].Prevout.Address = ""

	require.Len(t, f.feed(tx), 1)

	got := f.unprocessed()
	require.Len(t, got, 1)
	require.Equal(t, common.BridgingTxTypeBridgingRequest, mustType(t, got[0].Metadata))
	require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertNonRefundableDeposit])
}

// AD-1271: txs that pay the bridge in unusual shapes never credit more than one bridge output.
func TestReceiverDepositShapes(t *testing.T) {
	t.Parallel()

	note := evmNote(sendtx.TypeBridge, 1500, 600)

	t.Run("two bridge outputs are refunded as their sum, no bridging claim", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		tx := f.deposit(10, 60_000, note)
		tx.Outputs = append(tx.Outputs, f.bridgeOut(42_100))

		require.Len(t, f.feed(tx), 1)

		got := f.unprocessed()
		require.Len(t, got, 1)
		require.Equal(t, common.TxTypeRefundRequest, mustType(t, got[0].Metadata))
		require.Equal(t, testutil.SatsWei(102_100), got[0].Value)
	})

	t.Run("a deposit that also pays the fee address credits the bridge output only", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		tx := f.deposit(11, 102_100, note)
		tx.Outputs = append(tx.Outputs, indexer.TxOutput{Value: 7_000, PkScript: f.addrs.FeeScript})

		require.Len(t, f.feed(tx), 1)

		got := f.unprocessed()
		require.Len(t, got, 1)
		require.Equal(t, common.BridgingTxTypeBridgingRequest, mustType(t, got[0].Metadata))
		require.Equal(t, testutil.SatsWei(102_100), got[0].Value)
	})

	t.Run("two notes are refunded", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		tx := f.deposit(12, 102_100, note)
		tx.Outputs = append(tx.Outputs, testutil.NoteOutput(t, note))

		require.Len(t, f.feed(tx), 1)

		got := f.unprocessed()
		require.Len(t, got, 1)
		require.Equal(t, common.TxTypeRefundRequest, mustType(t, got[0].Metadata))
	})

	t.Run("a batch tag in a deposit is refunded", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		tx := f.deposit(13, 102_100, note)
		tx.Outputs = append(tx.Outputs, indexer.TxOutput{PkScript: txbuilder.BatchTagScript(3)})

		require.Len(t, f.feed(tx), 1)

		got := f.unprocessed()
		require.Len(t, got, 1)
		require.Equal(t, common.TxTypeRefundRequest, mustType(t, got[0].Metadata))
		require.Zero(t, f.resolver.calls) // a deposit is not a batch: the bridge is not asked
	})

	// AD-1271: 20 bytes under the Cardano encoding are not a Cardano address. They must not become a
	// hex EVM address and be bridged to it: the deposit is refunded.
	t.Run("a Cardano receiver that is not a Cardano address is refunded", func(t *testing.T) {
		t.Parallel()

		bad := evmNote(sendtx.TypeBridge, 1500, 600)
		bad.Receiver = sendtx.Receiver{
			Encoding: sendtx.EncodingCardano,
			Bytes:    goEthCommon.HexToAddress(testutil.TestEthAddr).Bytes(),
		}

		f := newReceiverFixture(t)
		tx := f.deposit(15, 102_100, bad)

		require.Len(t, f.feed(tx), 1)

		got := f.unprocessed()
		require.Len(t, got, 1)
		require.Equal(t, common.TxTypeRefundRequest, mustType(t, got[0].Metadata))
		require.Equal(t, testutil.SatsWei(102_100), got[0].Value)
	})

	t.Run("a valid note that also spends a bridge UTXO is a critical alert, no credit", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		tx := f.deposit(14, 102_100, note)
		tx.Inputs = append(tx.Inputs, f.bridgeInput(14))

		require.Len(t, f.feed(tx), 1)
		require.Empty(t, f.unprocessed())
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertUnknownBridgeSpend])
	})
}

// AD-1271: the fee address is controlled by the validators too; its coins never make a deposit.
func TestReceiverFeeAddressInput(t *testing.T) {
	t.Parallel()

	for _, withNote := range []bool{true, false} {
		name := "without a note"
		if withNote {
			name = "with a note"
		}

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newReceiverFixture(t)

			var note *sendtx.Note
			if withNote {
				note = evmNote(sendtx.TypeBridge, 1500, 600)
			}

			outs := []indexer.TxOutput{f.bridgeOut(102_100)}
			if note != nil {
				outs = append(outs, testutil.NoteOutput(t, note))
			}

			tx := testutil.NewTestTx(20, 100, []indexer.TxInput{{
				TxID: indexer.Hash{0xcc},
				Prevout: &indexer.TxOutput{
					Value: 200_000, PkScript: f.addrs.FeeScript, Address: f.addrs.Fee,
				},
			}}, outs)

			require.Len(t, f.feed(tx), 1)
			require.Empty(t, f.unprocessed())
			require.NotNil(t, f.processed(tx))
			require.Contains(t, f.logs.String(), "fee_address_payment")
		})
	}

	t.Run("a spend of the fee address that pays the bridge nothing is irrelevant", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		tx := testutil.NewTestTx(21, 100, []indexer.TxInput{{
			TxID:    indexer.Hash{0xcd},
			Prevout: &indexer.TxOutput{Value: 200_000, PkScript: f.addrs.FeeScript, Address: f.addrs.Fee},
		}}, []indexer.TxOutput{{Value: 190_000, PkScript: f.userPk}})

		require.Len(t, f.feed(tx), 1)
		require.Empty(t, f.unprocessed())
		require.NotContains(t, f.logs.String(), "fee_address_payment")
	})
}

// AD-1271: a spend of a bridge output is found by its outpoint in the indexer store even when the
// prevout script the node reported says otherwise.
func TestReceiverBridgeSpendByOutpoint(t *testing.T) {
	t.Parallel()

	f := newReceiverFixture(t)
	prevID := indexer.Hash{0xdd}
	f.lookup[prevID] = &indexer.Tx{
		TxID:    prevID,
		Outputs: []indexer.TxOutput{{Value: 500_000, PkScript: f.addrs.BridgeScript}},
	}

	note := evmNote(sendtx.TypeBridge, 1500, 600)
	tx := f.deposit(30, 102_100, note)
	// the node reports the prevout as the user's, the store says it is a bridge output
	tx.Inputs[0].TxID, tx.Inputs[0].Vout = prevID, 0

	require.Len(t, f.feed(tx), 1)
	require.Empty(t, f.unprocessed())
	require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertUnknownBridgeSpend])
}

func TestReceiverBatchExecuted(t *testing.T) {
	t.Parallel()

	t.Run("txid and tag match", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		tx := f.taggedSpend(10, 101, 5)
		f.expectBatch(tx.TxID, 5)

		require.Len(t, f.feed(tx), 1)

		got := f.unprocessed()
		require.Len(t, got, 1)
		require.Equal(t, core.Hash(tx.TxID), got[0].InnerActionHash)
		require.Equal(t, common.BridgingTxTypeBatchExecution, mustType(t, got[0].Metadata))
		// the row has no record: the bridge is asked once for it (it has none), the txid still matches
		require.Equal(t, 1, f.resolver.calls)
	})

	// AD-1271: the batch id exists with another txid. Hard stop that needs an operator.
	t.Run("tag of an expected batch on another txid needs an operator", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		tx := f.taggedSpend(11, 101, 6)
		f.expectBatch(tx.TxID, 5) // same txid, other id

		require.Len(t, f.feed(tx), 1)
		require.Empty(t, f.unprocessed())
		require.NotNil(t, f.processed(tx))
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertBatchTxMismatch])
	})

	// AD-1276: the bridge's last batch has this id, and the tx spends none of its inputs
	t.Run("the bridge has the batch with another tx: tag mismatch, no claim", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		f.bridgeHasLast(testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, 5)), core.BatchStatusInProgress)
		tx := f.taggedSpend(12, 101, 5)

		require.Len(t, f.feed(tx), 1)
		require.Empty(t, f.unprocessed())
		require.NotNil(t, f.processed(tx))
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertBatchTagMismatch])
	})
}

// AD-1271: the oracle knows only the last batch; older executed batches must not stall the chain.
func TestReceiverHistoricalBatches(t *testing.T) {
	t.Parallel()

	t.Run("two historical batches with only the last one expected", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		old1, old2, last := f.taggedSpend(40, 90, 7), f.taggedSpend(41, 91, 8), f.taggedSpend(42, 99, 9)
		f.expectBatch(last.TxID, 9)
		f.resolver.lookups[7] = olderBatch(core.BatchStatusExecuted)
		f.resolver.lookups[8] = olderBatch(core.BatchStatusExecuted)

		require.Len(t, f.feed(old1, old2, last), 3)

		// the old ones are processed with no claim, the last one is the batch execution
		require.NotNil(t, f.processed(old1))
		require.NotNil(t, f.processed(old2))

		got := f.unprocessed()
		require.Len(t, got, 1)
		require.Equal(t, core.Hash(last.TxID), got[0].TxID)
	})

	t.Run("the last batch not fetched yet is claimed and its expected tx stored", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		batch := testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, 9))
		f.bridgeHasLast(batch, core.BatchStatusInProgress)
		tx := testutil.IndexerTx(batch.Tx, batch, 99)

		require.Len(t, f.feed(tx), 1)

		got := f.unprocessed()
		require.Len(t, got, 1)
		require.Equal(t, core.Hash(tx.TxID), got[0].InnerActionHash)

		expected, err := f.db.GetAllExpectedTxs(common.ChainIDStrBitcoin, 0)
		require.NoError(t, err)
		require.Len(t, expected, 1)
		require.Equal(t, core.Hash(tx.TxID), expected[0].Hash)
		require.Equal(t, uint64(batch.Cancel.LockTime), expected[0].TTL)
		require.NotEmpty(t, expected[0].Record)
	})

	// AD-1271: the last batch's own tx after the batch executed is counted apart from the unverified case
	t.Run("the executed last batch is counted as already executed, not as unverified", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		batch := testutil.NewBatchWithCancel(t, testutil.DefaultBatchSpec(t, 9))
		f.bridgeHasLast(batch, core.BatchStatusExecuted)
		tx := testutil.IndexerTx(batch.Tx, batch, 99)

		require.Len(t, f.feed(tx), 1)
		require.Empty(t, f.unprocessed())
		require.NotNil(t, f.processed(tx))
		require.Zero(t, f.alerts[telemetry.BitcoinAlertHistoricalBatch])
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertBatchAlreadyExecuted])
	})

	t.Run("a finalised older batch is the unverified case", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		f.resolver.lookups[3] = olderBatch(core.BatchStatusExecuted)
		tx := f.taggedSpend(48, 90, 3)

		require.Len(t, f.feed(tx), 1)
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertHistoricalBatch])
	})

	t.Run("a finalised batch is processed without a claim", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		f.resolver.lookups[3] = olderBatch(core.BatchStatusExecuted)
		tx := f.taggedSpend(44, 90, 3)

		require.Len(t, f.feed(tx), 1)
		require.Empty(t, f.unprocessed())
		require.NotNil(t, f.processed(tx))
	})

	t.Run("a batch id the bridge has not reached waits, but only for a bounded number of blocks", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		tx := f.taggedSpend(45, 100, 50) // the resolver says future for every id

		f.latest = 105 // 5 blocks after the tx: still waiting
		require.Empty(t, f.feed(tx))
		require.Nil(t, f.processed(tx))

		f.latest = 106 // the bound (6, the default): critical alert and processed
		require.Len(t, f.feed(tx), 1)
		require.Empty(t, f.unprocessed())
		require.NotNil(t, f.processed(tx))
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertDeferralExpired])
	})

	t.Run("a bridge that cannot be reached defers", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		f.resolver.err = errors.New("rpc down")
		tx := f.taggedSpend(46, 100, 5)

		require.Empty(t, f.feed(tx))
		require.Nil(t, f.processed(tx))
	})
}

func TestReceiverUnknownSpend(t *testing.T) {
	t.Parallel()

	f := newReceiverFixture(t)
	// spends bridge UTXOs and carries no tag: nothing is claimed
	tx := f.bridgeSpend(20, 101, indexer.TxOutput{Value: 900_000, PkScript: f.userPk})

	require.Len(t, f.feed(tx), 1)
	require.Empty(t, f.unprocessed())
	require.NotNil(t, f.processed(tx))
	require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertUnknownBridgeSpend])
}

// AD-1271: a tx that cannot be read completely is a critical alert and stored invalid, not deferred.
func TestReceiverUnclassifiable(t *testing.T) {
	t.Parallel()

	t.Run("nil prevout", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		tx := f.deposit(50, 102_100, evmNote(sendtx.TypeBridge, 1500, 600))
		tx.Inputs[0].Prevout = nil

		require.Len(t, f.feed(tx), 1)
		require.Empty(t, f.unprocessed())

		processed := f.processed(tx)
		require.NotNil(t, processed)
		require.True(t, processed.IsInvalid)
		require.Equal(t, 1, f.alerts[telemetry.BitcoinAlertUnclassifiableTx])
	})

	t.Run("no inputs does not panic", func(t *testing.T) {
		t.Parallel()

		f := newReceiverFixture(t)
		tx := testutil.NewTestTx(51, 100, nil, []indexer.TxOutput{f.bridgeOut(50_000)})

		require.Len(t, f.feed(tx), 1)
		require.True(t, f.processed(tx).IsInvalid)
	})
}

func TestReceiverIrrelevant(t *testing.T) {
	t.Parallel()

	f := newReceiverFixture(t)
	// pays the fee address only
	tx := testutil.NewTestTx(30, 100, []indexer.TxInput{testutil.UserInput(30, f.user, f.userPk, 10_000)},
		[]indexer.TxOutput{{Value: 9_000, PkScript: f.addrs.FeeScript}})

	require.Len(t, f.feed(tx), 1)
	require.Empty(t, f.unprocessed())

	t.Run("chain not registered", func(t *testing.T) {
		t.Parallel()

		_, err := f.receiver.NewUnprocessedTxs("unknown", []*indexer.Tx{tx}, 100)
		require.Error(t, err)
	})
}

// AD-1271: a lookup error of the indexer store defers the tx it concerns, not the whole pass.
func TestReceiverLookupErrorDefersOnlyThatTx(t *testing.T) {
	t.Parallel()

	f := newReceiverFixture(t)
	note := evmNote(sendtx.TypeBridge, 1500, 600)

	broken := f.deposit(60, 102_100, note)
	broken.Inputs[0].TxID = brokenTxID

	fine := f.deposit(61, 102_100, note)

	handled := f.feed(broken, fine)
	require.Len(t, handled, 1)
	require.Equal(t, fine.TxID, handled[0].TxID)

	got := f.unprocessed()
	require.Len(t, got, 1)
	require.Equal(t, core.Hash(fine.TxID), got[0].TxID)
	require.Nil(t, f.processed(broken))
}
