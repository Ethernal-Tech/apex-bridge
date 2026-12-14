package successtxprocessors

import (
	"fmt"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/hashicorp/go-hclog"
)

var _ core.BitcoinTxSuccessProcessor = (*BatchExecutedProcessorImpl)(nil)

type BatchExecutedProcessorImpl struct {
	logger hclog.Logger
}

func NewBitcoinBatchExecutedProcessor(logger hclog.Logger) *BatchExecutedProcessorImpl {
	return &BatchExecutedProcessorImpl{
		logger: logger.Named("bitcoin_batch_executed_processor"),
	}
}

func (*BatchExecutedProcessorImpl) GetType() common.BridgingTxType {
	return common.BridgingTxTypeBatchExecution
}

func (*BatchExecutedProcessorImpl) PreValidate(tx *core.BitcoinTx, appConfig *oCore.AppConfig) error {
	return nil
}

func (p *BatchExecutedProcessorImpl) ValidateAndAddClaim(
	claims *oCore.BridgeClaims, tx *core.BitcoinTx, appConfig *oCore.AppConfig,
) error {
	metadata, err := core.UnmarshalBtcMetadata[core.BatchExecutedBtcMetadata](tx.Metadata)
	if err != nil {
		return fmt.Errorf("failed to unmarshal metadata: tx: %v, err: %w", tx, err)
	}

	if metadata.BridgingTxType != p.GetType() {
		return fmt.Errorf("ValidateAndAddClaim called for irrelevant tx: %v", tx)
	}

	p.logger.Debug("Validating relevant tx", "txHash", common.BitcoinTxHashBytesToString(tx.TxID[:]), "metadata", metadata)

	if err := p.validate(tx, appConfig); err != nil {
		return fmt.Errorf("validation failed for tx: %v, err: %w", tx, err)
	}

	claims.BatchExecutedClaims = append(claims.BatchExecutedClaims, oCore.BatchExecutedClaim{
		ObservedTransactionHash: tx.TxID[:],
		ChainId:                 appConfig.ChainIDConverter.ToChainIDNum(tx.OriginChainID),
		BatchNonceId:            metadata.BatchNonceID,
	})

	p.logger.Info("Added BatchExecutedClaim", "txHash", common.BitcoinTxHashBytesToString(tx.TxID[:]),
		"chain", tx.OriginChainID, "BatchNonceId", metadata.BatchNonceID)

	return nil
}

// validate checks that the transaction is the batch the bridge expects: the oracle admits a
// batch transaction only when its txid is an expected one and the tag matches (the receiver), so
// here only the identity of the transaction is left to check.
func (*BatchExecutedProcessorImpl) validate(tx *core.BitcoinTx, appConfig *oCore.AppConfig) error {
	if _, exists := appConfig.BitcoinChains[tx.OriginChainID]; !exists {
		return fmt.Errorf("origin chain not registered: %v", tx.OriginChainID)
	}

	if tx.InnerActionHash != tx.TxID {
		return fmt.Errorf("inner action hash is not the txid of the batch: %x", tx.InnerActionHash)
	}

	return nil
}
