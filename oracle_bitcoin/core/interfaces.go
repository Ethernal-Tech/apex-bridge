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
	// SetFatalErrorHook sets the function called once when the chain's indexer stops with a fatal
	// error (a deep reorg or an inconsistency between the node and the stored state). Call it
	// before Start.
	SetFatalErrorHook(hook func(chainID string, err error))
	// Synced is closed once a sync pass of the chain's indexer has reached the node's best block
	// with no error since Start: the stored state has then been checked against the node's chain.
	Synced() <-chan struct{}
	// SetHandOverGate holds back the hand-over of confirmed txs to the txs receiver until gate is
	// closed. Call it before Start.
	SetHandOverGate(gate <-chan struct{})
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
	// ErrorCh delivers the fatal error that stopped the oracle: an indexer of one of its chains
	// stopped with a fatal error, and the oracle stopped processing txs and submitting blocks. The
	// wiring of the validator components must consume it and fail the validator process: the oracle
	// does not recover by itself, an operator has to step in. The channel is buffered and never
	// closed; only the first fatal error is delivered.
	ErrorCh() <-chan error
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

// BatchResolution is what the bridge says about the batch a spend of bridge UTXOs claims to be.
type BatchResolution int

const (
	// BatchFuture: the bridge has not reached the batch id yet (or has no batch at all).
	BatchFuture BatchResolution = iota
	// BatchMatches: the batch exists, its transaction id is the one of the tx and it is not
	// finalised on the bridge yet.
	BatchMatches
	// BatchAlreadyExecuted: the batch is the last one, its transaction id is the one of the tx and
	// it is already executed on the bridge; nothing is left to claim.
	BatchAlreadyExecuted
	// BatchFinalised: an older batch that is executed on the bridge; nothing is left to claim. The
	// transaction id of the tx could not be verified (see BitcoinBridgeDataFetcherImpl.ResolveBatch).
	BatchFinalised
	// BatchMismatch: the batch exists and the tx is not its transaction, or the batch cannot be
	// verified (an older batch that is not executed).
	BatchMismatch
)

// BitcoinBatchResolver asks the bridge about a batch by id; txID is the id of the tx that carries
// the batch tag.
type BitcoinBatchResolver interface {
	ResolveBatch(chainID string, batchID uint64, txID Hash) (BatchResolution, error)
}

// TxLookup reads a stored tx of the indexer by txid (indexer.StorageHandler implements it).
type TxLookup interface {
	GetTx(txid indexer.Hash) (*indexer.Tx, error)
}

type BitcoinBridgeDataFetcher interface {
	oCore.BridgeDataFetcher
	BitcoinBatchResolver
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
