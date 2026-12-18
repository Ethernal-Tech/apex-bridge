package core

import (
	"context"

	"github.com/Ethernal-Tech/apex-bridge/eth"
)

type GeneratedBatchTxData struct {
	BatchType           eth.BatchTypes
	IsStakeSignNeeded   bool
	IsPaymentSignNeeded bool
	TxRaw               []byte
	TxHash              string
}

func (gb GeneratedBatchTxData) IsConsolidation() bool {
	return gb.BatchType == eth.BatchTypeConsolidation
}

type ConsolidationType uint8

const (
	ConsolidationTypeSameAddress ConsolidationType = iota
	ConsolidationTypeToZeroAddress
)

func (ct ConsolidationType) String() string {
	switch ct {
	case ConsolidationTypeToZeroAddress:
		return "consolidation to zero address"
	default:
		return "consolidation to same address"
	}
}

type BatchSignatures struct {
	Multisig, MultsigStake, Fee []byte
}

type BatcherManager interface {
	Start()
	// Wait returns once every batcher has returned; they stop when the context of the manager is done
	Wait()
}

type Batcher interface {
	Start(ctx context.Context)
}

type ChainOperations interface {
	GenerateBatchTransaction(
		ctx context.Context, destinationChain string, confirmedTransactions []eth.ConfirmedTransaction, batchNonceID uint64,
	) (*GeneratedBatchTxData, error)
	SignBatchTransaction(generatedBatchData *GeneratedBatchTxData) (*BatchSignatures, error)
	IsSynchronized(
		ctx context.Context, bridgeSmartContract eth.IBridgeSmartContract, chainID string,
	) (bool, error)
	Submit(ctx context.Context, bridgeSmartContract eth.IBridgeSmartContract, batch eth.SignedBatch) error
}

// BatchKeyer is optionally implemented by ChainOperations whose re-sign skip check must compare more
// than GeneratedBatchTxData.TxHash (Bitcoin: the hash of the whole record). Other chains keep
// comparing TxHash.
type BatchKeyer interface {
	BatchKey(data *GeneratedBatchTxData) string
}

// ChainSpecificConfig defines the interface for chain-specific configurations
type ChainSpecificConfig interface {
	GetChainType() string
}
