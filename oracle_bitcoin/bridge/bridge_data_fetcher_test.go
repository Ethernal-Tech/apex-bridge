package bridge

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestExpectedTxFromBatchRecord(t *testing.T) {
	t.Parallel()

	record := testutil.NewBatchRecord(t, 12, 1)

	expected, err := ExpectedTxFromBatchRecord(common.ChainIDStrBitcoin, record)
	require.NoError(t, err)
	require.Equal(t, common.ChainIDStrBitcoin, expected.ChainID)

	batch, err := wallet.DecodeBatch(record)
	require.NoError(t, err)
	require.Equal(t, core.Hash(batch.TxHash()), expected.Hash)

	md, err := core.UnmarshalBtcMetadata[core.BatchExecutedBtcMetadata](expected.Metadata)
	require.NoError(t, err)
	require.Equal(t, uint64(12), md.BatchNonceID)
	require.Equal(t, common.BridgingTxTypeBatchExecution, md.BridgingTxType)

	_, err = ExpectedTxFromBatchRecord(common.ChainIDStrBitcoin, []byte{1, 2, 3})
	require.Error(t, err)
}

func TestBatchIDFromTx(t *testing.T) {
	t.Parallel()

	change := wire.NewTxOut(1, []byte{0x51})

	id, err := BatchIDFromTx([]*wire.TxOut{change, wire.NewTxOut(0, txbuilder.BatchTagScript(77))})
	require.NoError(t, err)
	require.Equal(t, uint64(77), id)

	_, err = BatchIDFromTx([]*wire.TxOut{change})
	require.ErrorContains(t, err, "no batch tag")

	_, err = BatchIDFromTx([]*wire.TxOut{
		wire.NewTxOut(0, txbuilder.BatchTagScript(1)), wire.NewTxOut(0, txbuilder.BatchTagScript(2)),
	})
	require.ErrorContains(t, err, "more than one")
}

// AD-1271: the hash of a batch record, the txid of the indexer and the claim hash are the same
// 32 bytes in the internal (wire) byte order; the display form is the reverse of it.
func TestBatchTxHashIsTheIndexerTxID(t *testing.T) {
	t.Parallel()

	batch := testutil.NewBatch(t, 5, 1)

	// the signed tx the chain contains: the same tx with a witness. Its txid ignores the witness.
	signed := batch.Tx.Copy()
	signed.TxIn[0].Witness = wire.TxWitness{bytes.Repeat([]byte{1}, 64), bytes.Repeat([]byte{2}, 40)}

	var raw bytes.Buffer
	require.NoError(t, signed.Serialize(&raw))

	var parsed wire.MsgTx
	require.NoError(t, parsed.Deserialize(&raw))

	record, err := wallet.EncodeBatch(batch)
	require.NoError(t, err)

	expected, err := ExpectedTxFromBatchRecord(common.ChainIDStrBitcoin, record)
	require.NoError(t, err)

	txid := parsed.TxHash() // what the indexer stores as the txid, internal order
	require.Equal(t, core.Hash(txid), expected.Hash)

	// the display form (Bitcoin Core, explorers) is the reverse of the internal bytes
	require.Equal(t, txid.String(), common.BitcoinTxHashBytesToString(expected.Hash[:]))
	require.NotEqual(t, hexOf(expected.Hash[:]), txid.String())
}

func hexOf(b []byte) string {
	const digits = "0123456789abcdef"

	out := make([]byte, 0, 2*len(b))
	for _, c := range b {
		out = append(out, digits[c>>4], digits[c&0xf])
	}

	return string(out)
}

func newFetcher(ctx context.Context, sc eth.IOracleBridgeSmartContract) *BitcoinBridgeDataFetcherImpl {
	return NewBitcoinBridgeDataFetcher(ctx, sc, hclog.NewNullLogger())
}

func TestFetchExpectedTx(t *testing.T) {
	t.Parallel()

	t.Run("no batch yet", func(t *testing.T) {
		t.Parallel()

		sc := &eth.OracleBridgeSmartContractMock{}
		sc.On("GetRawTransactionFromLastBatch").Return([]byte{}, nil)

		tx, err := newFetcher(t.Context(), sc).FetchExpectedTx(common.ChainIDStrBitcoin)
		require.NoError(t, err)
		require.Nil(t, tx)
	})

	t.Run("last batch", func(t *testing.T) {
		t.Parallel()

		sc := &eth.OracleBridgeSmartContractMock{}
		sc.On("GetRawTransactionFromLastBatch").Return(testutil.NewBatchRecord(t, 3, 1), nil)

		tx, err := newFetcher(t.Context(), sc).FetchExpectedTx(common.ChainIDStrBitcoin)
		require.NoError(t, err)
		require.NotNil(t, tx)
	})

	t.Run("malformed record", func(t *testing.T) {
		t.Parallel()

		sc := &eth.OracleBridgeSmartContractMock{}
		sc.On("GetRawTransactionFromLastBatch").Return([]byte{9, 9}, nil)

		_, err := newFetcher(t.Context(), sc).FetchExpectedTx(common.ChainIDStrBitcoin)
		require.Error(t, err)
	})

	t.Run("bridge error stops with the context", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		sc := &eth.OracleBridgeSmartContractMock{}
		sc.On("GetRawTransactionFromLastBatch").Return(nil, errors.New("down"))

		_, err := newFetcher(ctx, sc).FetchExpectedTx(common.ChainIDStrBitcoin)
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestGetBatchTransactions(t *testing.T) {
	t.Parallel()

	sc := &eth.OracleBridgeSmartContractMock{}
	sc.On("GetBatchStatusAndTransactions", mock.Anything, common.ChainIDStrBitcoin, uint64(4)).
		Return(uint8(1), []eth.TxDataInfo{{SourceChainId: 1}}, nil)
	sc.On("GetBatchStatusAndTransactions", mock.Anything, common.ChainIDStrBitcoin, uint64(5)).
		Return(uint8(0), nil, errors.New("down"))

	f := newFetcher(t.Context(), sc)

	txs, err := f.GetBatchTransactions(common.ChainIDStrBitcoin, 4)
	require.NoError(t, err)
	require.Len(t, txs, 1)

	_, err = f.GetBatchTransactions(common.ChainIDStrBitcoin, 5)
	require.Error(t, err)
}

// AD-1271: what the bridge says about a batch id decides what the oracle does with a tagged spend.
func TestResolveBatch(t *testing.T) {
	t.Parallel()

	const lastID = uint64(9)

	last := testutil.NewBatch(t, lastID, 1)
	lastRecord, err := wallet.EncodeBatch(last)
	require.NoError(t, err)

	lastTxID := core.Hash(last.TxHash())
	other := core.Hash{0x42}

	newSC := func(record []byte) *eth.OracleBridgeSmartContractMock {
		sc := &eth.OracleBridgeSmartContractMock{}
		sc.On("GetRawTransactionFromLastBatch").Return(record, nil)

		return sc
	}

	status := func(sc *eth.OracleBridgeSmartContractMock, id uint64, st uint8) {
		sc.On("GetBatchStatusAndTransactions", mock.Anything, common.ChainIDStrBitcoin, id).Return(st, nil, nil)
	}

	tests := []struct {
		name    string
		record  []byte
		setup   func(sc *eth.OracleBridgeSmartContractMock)
		batchID uint64
		txID    core.Hash
		want    core.BatchResolution
	}{
		{name: "no batch at all", record: []byte{}, batchID: 1, txID: lastTxID, want: core.BatchFuture},
		{name: "id above the last", record: lastRecord, batchID: lastID + 1, txID: other, want: core.BatchFuture},
		{
			name: "last batch, same txid, in progress", record: lastRecord, batchID: lastID, txID: lastTxID,
			setup: func(sc *eth.OracleBridgeSmartContractMock) { status(sc, lastID, 1) }, want: core.BatchMatches,
		},
		{
			name: "last batch, same txid, executed", record: lastRecord, batchID: lastID, txID: lastTxID,
			setup: func(sc *eth.OracleBridgeSmartContractMock) { status(sc, lastID, 2) }, want: core.BatchAlreadyExecuted,
		},
		{
			name: "last batch, other txid", record: lastRecord, batchID: lastID, txID: other,
			setup: func(sc *eth.OracleBridgeSmartContractMock) { status(sc, lastID, 1) }, want: core.BatchMismatch,
		},
		{
			name: "last batch, other txid, executed", record: lastRecord, batchID: lastID, txID: other,
			setup: func(sc *eth.OracleBridgeSmartContractMock) { status(sc, lastID, 2) }, want: core.BatchMismatch,
		},
		{
			name: "older executed batch", record: lastRecord, batchID: 7, txID: other,
			setup: func(sc *eth.OracleBridgeSmartContractMock) { status(sc, 7, 2) }, want: core.BatchFinalised,
		},
		// AD-1271: the contract does not confirm batch N+1 before N is executed or failed, so an
		// older batch that is still in progress cannot be a batch of the bridge
		{
			name: "older batch that is in progress", record: lastRecord, batchID: 7, txID: other,
			setup: func(sc *eth.OracleBridgeSmartContractMock) { status(sc, 7, 1) }, want: core.BatchMismatch,
		},
		{
			name: "older batch that is not executed", record: lastRecord, batchID: 7, txID: other,
			setup: func(sc *eth.OracleBridgeSmartContractMock) { status(sc, 7, 3) }, want: core.BatchMismatch,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			sc := newSC(tc.record)
			if tc.setup != nil {
				tc.setup(sc)
			}

			got, err := newFetcher(t.Context(), sc).ResolveBatch(common.ChainIDStrBitcoin, tc.batchID, tc.txID)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}

	t.Run("errors", func(t *testing.T) {
		t.Parallel()

		sc := &eth.OracleBridgeSmartContractMock{}
		sc.On("GetRawTransactionFromLastBatch").Return(nil, errors.New("down"))

		_, err := newFetcher(t.Context(), sc).ResolveBatch(common.ChainIDStrBitcoin, 1, other)
		require.Error(t, err)

		sc = newSC([]byte{1})
		_, err = newFetcher(t.Context(), sc).ResolveBatch(common.ChainIDStrBitcoin, 1, other)
		require.Error(t, err)

		sc = newSC(lastRecord)
		sc.On("GetBatchStatusAndTransactions", mock.Anything, common.ChainIDStrBitcoin, uint64(7)).
			Return(uint8(0), nil, errors.New("down"))
		_, err = newFetcher(t.Context(), sc).ResolveBatch(common.ChainIDStrBitcoin, 7, other)
		require.Error(t, err)
	})
}
