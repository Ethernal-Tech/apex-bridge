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

// validate checks that the transaction settles a batch the bridge expects. The receiver admits a
// batch execution only when the tx is b or another version of b that pays the same receivers
// (batch_settlement.go), and sets InnerActionHash to the txid of b as the bridge confirmed it. TxID
// is the tx that confirmed: b itself, or another version of it. The claim carries TxID, the same for
// every validator, since all of them see the same confirmed tx.
func (*BatchExecutedProcessorImpl) validate(tx *core.BitcoinTx, appConfig *oCore.AppConfig) error {
	if _, exists := appConfig.BitcoinChains[tx.OriginChainID]; !exists {
		return fmt.Errorf("origin chain not registered: %v", tx.OriginChainID)
	}

	if tx.InnerActionHash == (core.Hash{}) {
		return fmt.Errorf("batch execution without the txid of its batch: %x", tx.TxID)
	}

	return nil
}
