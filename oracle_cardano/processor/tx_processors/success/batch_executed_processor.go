package successtxprocessors

import (
	"fmt"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_cardano/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_cardano/utils"
	cCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/cardano-infrastructure/indexer"
	"github.com/hashicorp/go-hclog"
)

var _ core.CardanoTxSuccessProcessor = (*BatchExecutedProcessorImpl)(nil)

type BatchExecutedProcessorImpl struct {
	logger hclog.Logger
}

func NewBatchExecutedProcessor(logger hclog.Logger) *BatchExecutedProcessorImpl {
	return &BatchExecutedProcessorImpl{
		logger: logger.Named("batch_executed_processor"),
	}
}

func (*BatchExecutedProcessorImpl) GetType() common.BridgingTxType {
	return common.BridgingTxTypeBatchExecution
}

func (*BatchExecutedProcessorImpl) PreValidate(tx *core.CardanoTx, appConfig *cCore.AppConfig) error {
	return nil
}

func (p *BatchExecutedProcessorImpl) ValidateAndAddClaim(
	claims *cCore.BridgeClaims, tx *core.CardanoTx, appConfig *cCore.AppConfig,
) error {
	metadata, err := unmarshalBatchExecutedMetadata(tx.Metadata)
	if err != nil {
		return fmt.Errorf("tx: %v, err: %w", tx, err)
	}

	p.logger.Debug("Validating relevant tx", "txHash", tx.Hash, "metadata", metadata)

	if err := p.validate(tx, metadata, appConfig); err != nil {
		return fmt.Errorf("validation failed for tx: %v, err: %w", tx, err)
	}

	addBatchExecutedClaim(claims, tx.OriginChainID, tx.Hash, metadata, appConfig)

	p.logger.Info("Added BatchExecutedClaim",
		"txHash", tx.Hash, "chain", tx.OriginChainID, "BatchNonceId", metadata.BatchNonceID)

	return nil
}

// AddExpectedBatchExecutedClaim adds the batch executed claim for the expected batch without validating
// the inputs of the tx seen on chain. Call it only after a tx with the hash of the expected batch was seen
// on chain: the hash proves that the tx is the batch the validators signed, so the batch executed, and a
// failed claim for it would pay its transactions out again.
func AddExpectedBatchExecutedClaim(
	claims *cCore.BridgeClaims, expectedTx *core.BridgeExpectedCardanoTx, appConfig *cCore.AppConfig,
) (*common.BatchExecutedMetadata, error) {
	metadata, err := unmarshalBatchExecutedMetadata(expectedTx.Metadata)
	if err != nil {
		return nil, fmt.Errorf("expected tx: %v, err: %w", expectedTx, err)
	}

	addBatchExecutedClaim(claims, expectedTx.ChainID, expectedTx.Hash, metadata, appConfig)

	return metadata, nil
}

func unmarshalBatchExecutedMetadata(rawMetadata []byte) (*common.BatchExecutedMetadata, error) {
	metadata, err := common.UnmarshalMetadata[common.BatchExecutedMetadata](common.MetadataEncodingTypeCbor, rawMetadata)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal metadata: %w", err)
	}

	if metadata.BridgingTxType != common.BridgingTxTypeBatchExecution {
		return nil, fmt.Errorf("batch executed metadata expected, got tx type: %s", metadata.BridgingTxType)
	}

	return metadata, nil
}

func addBatchExecutedClaim(
	claims *cCore.BridgeClaims, chainID string, txHash indexer.Hash,
	metadata *common.BatchExecutedMetadata, appConfig *cCore.AppConfig,
) {
	claims.BatchExecutedClaims = append(claims.BatchExecutedClaims, cCore.BatchExecutedClaim{
		ObservedTransactionHash: txHash[:],
		ChainId:                 appConfig.ChainIDConverter.ToChainIDNum(chainID),
		BatchNonceId:            metadata.BatchNonceID,
	})
}

func (*BatchExecutedProcessorImpl) validate(
	tx *core.CardanoTx, _ *common.BatchExecutedMetadata, appConfig *cCore.AppConfig,
) error {
	// after BridgingTxType and inputs are validated, no further validation needed
	return utils.ValidateTxInputs(tx, appConfig)
}
