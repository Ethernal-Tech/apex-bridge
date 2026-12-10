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
	NewUnprocessedTxs(originChainID string, txs []*indexer.Tx) (handled []*indexer.Tx, err error)
}

type BitcoinBridgeDataFetcher interface {
	oCore.BridgeDataFetcher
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
