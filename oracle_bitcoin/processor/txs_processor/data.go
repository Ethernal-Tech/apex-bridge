package processor

import (
	"fmt"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
)

type perTickState struct {
	updateData *core.BitcoinUpdateTxsData

	// duplicated data, used for easier marking of invalid state for bridging request history
	allProcessedInvalid []*core.BitcoinTx

	expectedTxsMap map[string]*core.BridgeExpectedBitcoinTx
	unprocessedTxs []*core.BitcoinTx
	blockInfo      *core.BridgeClaimsBlockInfo
}

type txProcessorsCollection struct {
	successTxProcessors map[string]core.BitcoinTxSuccessProcessor
}

func NewTxProcessorsCollection(
	successTxProcessors []core.BitcoinTxSuccessProcessor,
) *txProcessorsCollection {
	successTxProcessorsMap := make(map[string]core.BitcoinTxSuccessProcessor, len(successTxProcessors))
	for _, txProcessor := range successTxProcessors {
		successTxProcessorsMap[string(txProcessor.GetType())] = txProcessor
	}

	return &txProcessorsCollection{
		successTxProcessors: successTxProcessorsMap,
	}
}

func (c *txProcessorsCollection) getSuccess(tx *core.BitcoinTx, appConfig *oCore.AppConfig) (
	core.BitcoinTxSuccessProcessor, error,
) {
	var (
		txProcessor core.BitcoinTxSuccessProcessor
		relevant    bool
	)

	if len(tx.Metadata) != 0 {
		metadata, err := core.UnmarshalBtcMetadata[core.BaseBtcMetadata](tx.Metadata)
		if err != nil {
			return nil, err
		}

		txProcessor, relevant = c.successTxProcessors[string(metadata.BridgingTxType)]

		isSettlement := metadata.BridgingTxType == common.BridgingTxTypeBatchExecution ||
			metadata.BridgingTxType == core.BtcTxTypeBatchExecutionFailed
		if !relevant && isSettlement {
			// a batch settlement is never a refund request
			return nil, fmt.Errorf("no processor for a batch settlement of type %s", metadata.BridgingTxType)
		}

		if !relevant {
			txProcessor, relevant = c.successTxProcessors[string(common.TxTypeRefundRequest)]
			if !relevant {
				return nil, fmt.Errorf("irrelevant tx. Tx type: %s", metadata.BridgingTxType)
			}
		}
	} else {
		txProcessor, relevant = c.successTxProcessors[string(common.TxTypeHotWalletFund)]
		if !relevant {
			return nil, fmt.Errorf("no processor for a tx without metadata")
		}
	}

	if err := txProcessor.PreValidate(tx, appConfig); err != nil {
		return nil, err
	}

	return txProcessor, nil
}
