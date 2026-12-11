package core

import (
	"encoding/json"
	"fmt"
	"math/big"

	"github.com/Ethernal-Tech/apex-bridge/common"
)

// The metadata of a Bitcoin transaction is the common JSON shape of the account chains
// ({t, d, s, tx:[{a, m, t}], fa, of}). The oracle builds it from the SKY note, the way the Solana
// oracle builds it from a typed event, so the processors and the refund fallback work the same.
// Amounts are in wei.

type BridgingRequestBtcMetadataTransaction struct {
	Address string   `json:"a"`
	Amount  *big.Int `json:"m"`
	TokenID uint16   `json:"t"`
}

type BaseBtcMetadata struct {
	BridgingTxType common.BridgingTxType `json:"t"`
}

type BridgingRequestBtcMetadata struct {
	BridgingTxType     common.BridgingTxType `json:"t"`
	DestinationChainID string                `json:"d"`
	// SenderAddr is the refund address: the address of the first input, empty when that script is
	// not of a class a refund can be paid to.
	SenderAddr   string                                  `json:"s"`
	Transactions []BridgingRequestBtcMetadataTransaction `json:"tx"`
	BridgingFee  *big.Int                                `json:"fa"`
	OperationFee *big.Int                                `json:"of"`
}

type RefundBridgingRequestBtcMetadata struct {
	BridgingTxType     common.BridgingTxType                   `json:"t"`
	SenderAddr         string                                  `json:"s"`
	DestinationChainID string                                  `json:"d"`
	Transactions       []BridgingRequestBtcMetadataTransaction `json:"tx"`
	// BridgingFee and OperationFee are the fees of the bridging request the refund replaces, when
	// there was one (wei). The refund tracks them at the source even when the path is untracked.
	BridgingFee  *big.Int `json:"fa,omitempty"`
	OperationFee *big.Int `json:"of,omitempty"`
}

// BtcTxTypeBatchExecutionFailed is the oracle-internal type of a confirmed tx that proves a batch
// failed: cancel_b (or a cancel of another version of the batch) confirmed, so the batch can never
// execute. It selects the processor that submits the BatchExecutionFailedClaim. It never leaves the
// oracle database.
const BtcTxTypeBatchExecutionFailed common.BridgingTxType = "batchFailed"

// BatchExecutedBtcMetadata is the metadata of a tx that settles a batch: t is
// common.BridgingTxTypeBatchExecution for a tx that executed it (b or another version of b) and
// BtcTxTypeBatchExecutionFailed for a cancel that failed it.
type BatchExecutedBtcMetadata struct {
	BridgingTxType common.BridgingTxType `json:"t"`
	BatchNonceID   uint64                `json:"n"`
}

type btcMetadata interface {
	BaseBtcMetadata | BridgingRequestBtcMetadata | RefundBridgingRequestBtcMetadata | BatchExecutedBtcMetadata
}

func MarshalBtcMetadata[T btcMetadata](metadata T) ([]byte, error) {
	result, err := json.Marshal(metadata)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal metadata: %v, err: %w", metadata, err)
	}

	return result, nil
}

func UnmarshalBtcMetadata[T btcMetadata](data []byte) (*T, error) {
	var metadata *T

	if err := json.Unmarshal(data, &metadata); err != nil {
		return nil, err
	}

	if metadata == nil {
		return nil, fmt.Errorf("empty metadata")
	}

	return metadata, nil
}
