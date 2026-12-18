package core

import (
	"context"

	"github.com/Ethernal-Tech/apex-bridge/common"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"go.etcd.io/bbolt"
)

type BitcoinChainObserver interface {
	Start() error
	Dispose() error
	GetConfig() *oCore.BitcoinChainConfig
}

// ConfirmedBlocksSubmitter is the confirmed blocks submitter of a Bitcoin chain. Run submits until
// ctx is done and returns after its last call, so the oracle can wait for it before the caller
// closes the databases; Start runs it on its own goroutine.
type ConfirmedBlocksSubmitter interface {
	oCore.ConfirmedBlocksSubmitter
	Run(ctx context.Context)
}

type Oracle interface {
	Start() error
	Dispose() error
}

type BitcoinTxsDB interface {
	GetUnprocessedTxs(chainID string, priority uint8, threshold int) ([]*BitcoinTx, error)
	GetAllUnprocessedTxs(chainID string, threshold int) ([]*BitcoinTx, error)
	GetPendingTx(entityID oCore.DBTxID) (oCore.BaseTx, error)
	GetGenericProcessedTx(entityID oCore.DBTxID) (oCore.BaseTx, error)
	GetProcessedTx(entityID oCore.DBTxID) (*ProcessedBitcoinTx, error)
	GetProcessedTxByInnerActionTxHash(chainID string, innerActionTxHash []byte) (*ProcessedBitcoinTx, error)
	ClearAllTxs(chainID string) error
	GetUnprocessedBatchEvents(chainID string) ([]*oCore.DBBatchInfoEvent, error)
	AddTxs(processedTxs []*ProcessedBitcoinTx, unprocessedTxs []*BitcoinTx) error
	// AddNewTxs is AddTxs that skips every tx already unprocessed, pending or processed: the
	// indexer offers all past txs again after a reindex.
	AddNewTxs(processedTxs []*ProcessedBitcoinTx, unprocessedTxs []*BitcoinTx) (
		[]*ProcessedBitcoinTx, []*BitcoinTx, error)
	UpdateTxs(data *BitcoinUpdateTxsData, chainIDConverter *common.ChainIDConverter) error
}

// SettledBatch is a batch the oracle settled: its expected tx (with the record) and the processed tx
// of the confirmed tx that settled it.
type SettledBatch struct {
	Expected  *BridgeExpectedBitcoinTx
	Processed *ProcessedBitcoinTx
}

type BitcoinTxsProcessorDB interface {
	BitcoinTxsDB
	// GetSettledBatch is the settlement the oracle claimed for the batch, nil when there is none.
	GetSettledBatch(chainID string, batchID uint64) (*SettledBatch, error)
	BridgeExpectedBitcoinTxsDB
	oCore.BlockSubmitterDB
}

type Database interface {
	BitcoinTxsProcessorDB
	Init(db *bbolt.DB, appConfig *oCore.AppConfig, typeRegister common.TypeRegister)
}

// BitcoinTxsReceiver classifies the confirmed transactions of the indexer's outbox.
type BitcoinTxsReceiver interface {
	// NewUnprocessedTxs returns the transactions that are fully handled (stored as relevant or
	// processed, or deliberately ignored) and may be marked processed in the indexer outbox. A
	// transaction that cannot be classified yet is left out and offered again.
	// latestConfirmedHeight is the height of the latest confirmed block: it bounds how long a tx
	// that waits for the bridge is kept in the outbox.
	NewUnprocessedTxs(originChainID string, txs []*indexer.Tx, latestConfirmedHeight int64) (
		handled []*indexer.Tx, err error)
}

// Batch statuses of the bridge contract (ConstantsLib).
const (
	BatchStatusInProgress uint8 = 1
	BatchStatusExecuted   uint8 = 2
	BatchStatusFailed     uint8 = 3
)

// BatchLookup is what the bridge says about a batch id.
type BatchLookup struct {
	// Reached is false while the bridge has no batch with this id (or no batch at all).
	Reached bool
	// Status is the status of the batch on the bridge (BatchStatusInProgress, Executed or Failed).
	Status uint8
	// Expected is the expected tx of the batch, with its record, when the batch is the last batch of
	// the bridge. It is nil for an older batch: the oracle API of the bridge gives the record of the
	// last batch only.
	Expected *BridgeExpectedBitcoinTx
}

// BitcoinBatchLookup asks the bridge about a batch by id, or about its last batch.
type BitcoinBatchLookup interface {
	LookupBatch(chainID string, batchID uint64) (*BatchLookup, error)
	// LookupLastBatch is LookupBatch of the last batch of the bridge; Reached is false when the
	// bridge has no batch for the chain yet.
	LookupLastBatch(chainID string) (*BatchLookup, error)
}

// TxLookup reads a stored tx of the indexer by txid (indexer.StorageHandler implements it).
type TxLookup interface {
	GetTx(txid indexer.Hash) (*indexer.Tx, error)
}

type BitcoinBridgeDataFetcher interface {
	oCore.BridgeDataFetcher
	BitcoinBatchLookup
	FetchExpectedTx(chainID string) (*BridgeExpectedBitcoinTx, error)
}

type BridgeExpectedBitcoinTxsDB interface {
	GetExpectedTxs(chainID string, priority uint8, threshold int) ([]*BridgeExpectedBitcoinTx, error)
	GetAllExpectedTxs(chainID string, threshold int) ([]*BridgeExpectedBitcoinTx, error)
	// AddExpectedTxs stores the expected txs whose chain and hash are not stored yet, expected or
	// processed: the DB key holds the TTL too, which an older row may lack.
	AddExpectedTxs(expectedTxs []*BridgeExpectedBitcoinTx) error
	// ReplaceExpectedTx replaces a stored expected tx with one of the same chain and hash (a row
	// stored without its record is upgraded with the record of the bridge). It does nothing when
	// old is no longer expected.
	ReplaceExpectedTx(old, replacement *BridgeExpectedBitcoinTx) error
}

type BitcoinTxSuccessProcessor interface {
	GetType() common.BridgingTxType
	PreValidate(tx *BitcoinTx, appConfig *oCore.AppConfig) error
	ValidateAndAddClaim(claims *oCore.BridgeClaims, tx *BitcoinTx, appConfig *oCore.AppConfig) error
}

type BitcoinTxSuccessRefundProcessor interface {
	BitcoinTxSuccessProcessor

	HandleBridgingProcessorError(
		claims *oCore.BridgeClaims, tx *BitcoinTx, appConfig *oCore.AppConfig,
		err error, errContext string) error

	HandleBridgingProcessorPreValidate(
		tx *BitcoinTx, appConfig *oCore.AppConfig) error
}
