package failedtxprocessors

import (
	"fmt"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/hashicorp/go-hclog"
)

var _ core.BitcoinTxSuccessProcessor = (*BatchExecutionFailedProcessorImpl)(nil)

// BatchExecutionFailedProcessorImpl submits the BatchExecutionFailedClaim of a Bitcoin batch. Unlike
// the failed processors of Cardano and Solana, which act on an expected tx whose TTL passed, it acts
// on a confirmed tx: the cancel of the batch (cancel_b, or a cancel of another version of b), which
// the receiver admits only when it spends an input of b (batch_settlement.go). A Bitcoin batch never
// expires, so this is the only way a Bitcoin batch fails.
type BatchExecutionFailedProcessorImpl struct {
	logger hclog.Logger
}

func NewBitcoinBatchExecutionFailedProcessor(logger hclog.Logger) *BatchExecutionFailedProcessorImpl {
	return &BatchExecutionFailedProcessorImpl{
		logger: logger.Named("bitcoin_batch_execution_failed_processor"),
	}
}

func (*BatchExecutionFailedProcessorImpl) GetType() common.BridgingTxType {
	return core.BtcTxTypeBatchExecutionFailed
}

func (*BatchExecutionFailedProcessorImpl) PreValidate(*core.BitcoinTx, *oCore.AppConfig) error {
	return nil
}

func (p *BatchExecutionFailedProcessorImpl) ValidateAndAddClaim(
	claims *oCore.BridgeClaims, tx *core.BitcoinTx, appConfig *oCore.AppConfig,
) error {
	metadata, err := core.UnmarshalBtcMetadata[core.BatchExecutedBtcMetadata](tx.Metadata)
	if err != nil {
		return fmt.Errorf("failed to unmarshal metadata: tx: %v, err: %w", tx, err)
	}

	if metadata.BridgingTxType != p.GetType() {
		return fmt.Errorf("ValidateAndAddClaim called for irrelevant tx: %v", tx)
	}

	if _, exists := appConfig.BitcoinChains[tx.OriginChainID]; !exists {
		return fmt.Errorf("origin chain not registered: %v", tx.OriginChainID)
	}

	if tx.InnerActionHash == (core.Hash{}) {
		return fmt.Errorf("batch cancel without the txid of its batch: %x", tx.TxID)
	}

	// The claim names the batch as the bridge confirmed it (the txid of b), as the other chains do.
	// Every validator has the same record, so all of them submit the same claim.
	claim := oCore.BatchExecutionFailedClaim{
		ObservedTransactionHash: tx.InnerActionHash[:],
		ChainId:                 appConfig.ChainIDConverter.ToChainIDNum(tx.OriginChainID),
		BatchNonceId:            metadata.BatchNonceID,
	}

	claims.BatchExecutionFailedClaims = append(claims.BatchExecutionFailedClaims, claim)

	p.logger.Info("Added BatchExecutionFailedClaim: the cancel of the batch is confirmed",
		"cancelTxHash", common.BitcoinTxHashBytesToString(tx.TxID[:]),
		"claim", oCore.BatchExecutionFailedClaimString(claim, appConfig.ChainIDConverter))

	return nil
}
