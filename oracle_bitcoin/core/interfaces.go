package core

import (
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

type BitcoinTxsProcessorDB interface {
	BitcoinTxsDB
	BridgeExpectedBitcoinTxsDB
	BatchSettlementHaltDB
	oCore.BlockSubmitterDB
}

// BatchSettlementHalt records that a confirmed tx spent an input of an in-flight batch and is
// neither the batch, another version of it nor its cancel. Such a spend needs a quorum of the
// validators' keys. While a chain has a halt, the oracle submits no BatchExecutedClaim and no
// BatchExecutionFailedClaim for any batch of the chain: the batch stays IN_PROGRESS on the bridge,
// so the bridge creates no new batch for the chain and its batcher has nothing to build or sign.
// Only an operator lifts it.
type BatchSettlementHalt struct {
	ChainID   string `json:"chain_id"`
	BatchID   uint64 `json:"batch_id"`
	BatchHash Hash   `json:"batch_hash"`
	// SpenderTxID is the conflicting tx and Height the height of its block.
	SpenderTxID Hash  `json:"spender_tx_id"`
	Height      int64 `json:"height"`
}

// BatchSettlementHaltDB keeps the halt of each chain. SetBatchSettlementHalt keeps the first halt
// of a chain and reports whether it stored this one.
type BatchSettlementHaltDB interface {
	SetBatchSettlementHalt(halt *BatchSettlementHalt) (bool, error)
	GetBatchSettlementHalt(chainID string) (*BatchSettlementHalt, error)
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

// BitcoinBatchLookup asks the bridge about a batch by id.
type BitcoinBatchLookup interface {
	LookupBatch(chainID string, batchID uint64) (*BatchLookup, error)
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
	AddExpectedTxs(expectedTxs []*BridgeExpectedBitcoinTx) error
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
