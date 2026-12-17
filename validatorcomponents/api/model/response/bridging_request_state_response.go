package response

import (
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/api/utils"
)

type BridgingRequestStateResponse struct {
	// Source chain ID
	SourceChainID string `json:"sourceChainId"`
	// Source transaction hash
	SourceTxHash string `json:"sourceTxHash"`
	// Destination chain ID
	DestinationChainID string `json:"destinationChainId"`
	// Status of bridging request
	Status common.BridgingRequestStatus `json:"status"`
	// Destination transaction hash
	DestinationTxHash string `json:"destinationTxHash"`
	// Is in refund phase
	IsRefund bool `json:"isRefund"`
} // @name BridgingRequestStateResponse

func NewBridgingRequestStateResponse(state *common.BridgingRequestState) *BridgingRequestStateResponse {
	return NewBridgingRequestStateResponseForChains(state, nil)
}

// NewBridgingRequestStateResponseForChains is NewBridgingRequestStateResponse with the tx hashes
// rendered the way their chain shows them: a Bitcoin txid (source or destination) in display order.
func NewBridgingRequestStateResponseForChains(
	state *common.BridgingRequestState, converter *common.ChainIDConverter,
) *BridgingRequestStateResponse {
	return &BridgingRequestStateResponse{
		SourceChainID:      state.SourceChainID,
		SourceTxHash:       utils.TxHashBytesToString(converter, state.SourceChainID, state.SourceTxHash),
		DestinationChainID: state.DestinationChainID,
		DestinationTxHash:  utils.TxHashBytesToString(converter, state.DestinationChainID, state.DestinationTxHash),
		Status:             state.Status,
		IsRefund:           state.IsRefund,
	}
}
