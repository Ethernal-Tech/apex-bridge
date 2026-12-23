package processor

import (
	"fmt"
	"math/big"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/contractbinding"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_common/utils"
	"github.com/Ethernal-Tech/apex-bridge/oracle_eth/core"
	"github.com/Ethernal-Tech/ethgo"
	ethereum_common "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/hashicorp/go-hclog"
)

type EthTxsReceiverImpl struct {
	appConfig                   *oCore.AppConfig
	db                          core.EthTxsProcessorDB
	txProcessors                *txProcessorsCollection
	bridgingRequestStateUpdater common.BridgingRequestStateUpdater
	logger                      hclog.Logger
}

var _ core.EthTxsReceiver = (*EthTxsReceiverImpl)(nil)

func NewEthTxsReceiverImpl(
	appConfig *oCore.AppConfig,
	db core.EthTxsProcessorDB,
	txProcessors *txProcessorsCollection,
	bridgingRequestStateUpdater common.BridgingRequestStateUpdater,
	logger hclog.Logger,
) *EthTxsReceiverImpl {
	return &EthTxsReceiverImpl{
		appConfig:                   appConfig,
		db:                          db,
		txProcessors:                txProcessors,
		bridgingRequestStateUpdater: bridgingRequestStateUpdater,
		logger:                      logger,
	}
}

func (r *EthTxsReceiverImpl) NewUnprocessedLog(originChainID string, log *ethgo.Log) error {
	r.logger.Info("NewUnprocessedLog", "log", log)

	if _, exists := r.appConfig.EthChains[originChainID]; !exists {
		r.logger.Error("originChainID not registered", "originChainID", originChainID)

		return fmt.Errorf("originChainID not registered. originChainID: %s", originChainID)
	}

	var (
		bridgingRequests []*common.NewBridgingRequestStateModel
		relevantTxs      []*core.EthTx
		processedTxs     []*core.ProcessedEthTx
	)

	if log == nil || log.Data == nil || log.Topics == nil {
		r.logger.Error("empty log received")

		return nil
	}

	tx, err := r.logToTx(originChainID, log)
	if err != nil {
		r.logger.Error("failed to convert log into tx", "err", err)

		return err
	}

	r.logger.Debug("Checking if tx is relevant", "tx", tx)

	txProcessor, err := r.txProcessors.getSuccess(tx, r.appConfig)
	if err != nil {
		r.logger.Error("Failed to get tx processor for new tx", "tx", tx, "err", err)

		processedTxs = append(processedTxs, tx.ToProcessedEthTx(false))
	} else {
		txProcessorType := txProcessor.GetType()
		// priority is part of the unprocessed db key, so it must be set before the tx is added
		tx.Priority = utils.GetTxPriority(txProcessorType)

		relevantTxs = append(relevantTxs, tx)

		if txProcessorType == common.BridgingTxTypeBridgingRequest ||
			txProcessorType == common.TxTypeRefundRequest {
			bridgingRequests = append(
				bridgingRequests,
				&common.NewBridgingRequestStateModel{
					SourceTxHash: tx.Hash[:],
					IsRefund:     txProcessorType == common.TxTypeRefundRequest,
				},
			)
		}
	}

	// the bridging request state must be added before the tx. If the process stops in between, the
	// replayed log still adds the tx, while a tx without a state would never get one from a replay,
	// and the oracle state api would report it as failed once its ttl passes.
	// A state that already exists is not overwritten, so a replay only returns an error here
	if len(bridgingRequests) > 0 {
		r.logger.Debug("Adding multiple new bridging request states to db",
			"chainID", originChainID, "states", bridgingRequests)

		err := r.bridgingRequestStateUpdater.NewMultiple(originChainID, bridgingRequests)
		if err != nil {
			r.logger.Error("error while adding new bridging request states", "err", err)
		}
	}

	// the tracker can deliver the same log again (e.g. after a restart), so AddNewTxs skips txs
	// the oracle already knows about. Re-adding them would resubmit claims or reset retry counters
	r.logger.Debug("Adding txs to db", "processed", processedTxs, "unprocessed", relevantTxs)

	processedTxs, relevantTxs, err = r.db.AddNewTxs(processedTxs, relevantTxs)
	if err != nil {
		r.logger.Error("Failed to add processed and unprocessed txs", "err", err)

		return err
	}

	if len(processedTxs)+len(relevantTxs) == 0 {
		r.logger.Info("Skipping already observed tx", "chainID", originChainID, "txHash", tx.Hash)

		return nil
	}

	utils.UpdateTxReceivedTelemetry(originChainID, processedTxs, len(relevantTxs))

	return nil
}

func (r *EthTxsReceiverImpl) logToTx(originChainID string, log *ethgo.Log) (*core.EthTx, error) {
	topics := make([]ethereum_common.Hash, len(log.Topics))
	for idx, topic := range log.Topics {
		topics[idx] = ethereum_common.Hash(topic)
	}

	parsedLog := types.Log{
		Address:     ethereum_common.Address(log.Address),
		Data:        log.Data,
		BlockNumber: log.BlockNumber,
		TxHash:      ethereum_common.Hash(log.TransactionHash),
		TxIndex:     uint(log.TransactionIndex),
		BlockHash:   ethereum_common.Hash(log.BlockHash),
		Index:       uint(log.LogIndex),
		Removed:     log.Removed,
		Topics:      topics,
	}

	logEventType := log.Topics[0]

	metadata, innerActionTxHash, txValue, err := r.processLog(
		r.appConfig.EthChains[originChainID], log, parsedLog, logEventType)
	if err != nil {
		return nil, fmt.Errorf("failed to process log. err: %w", err)
	}

	return &core.EthTx{
		OriginChainID: originChainID,
		Priority:      1,

		BlockNumber:     log.BlockNumber,
		BlockHash:       log.BlockHash,
		Hash:            log.TransactionHash,
		TxIndex:         log.TransactionIndex,
		Removed:         log.Removed,
		LogIndex:        log.LogIndex,
		Address:         log.Address,
		Metadata:        metadata,
		Value:           txValue,
		InnerActionHash: innerActionTxHash,
	}, nil
}

// processLog decodes a Gateway event. Amounts in the event are in the chain's own units and are
// converted to internal 18-decimal units here.
func (r *EthTxsReceiverImpl) processLog(
	chainConfig *oCore.EthChainConfig, log *ethgo.Log, parsedLog types.Log, logEventType ethgo.Hash,
) (
	[]byte, ethgo.Hash, *big.Int, error,
) {
	var (
		metadata          []byte
		innerActionTxHash ethgo.Hash
		txValue           *big.Int
	)

	events, err := eth.GetGatewayEventSignatures()
	if err != nil {
		return nil, ethgo.Hash{}, nil, fmt.Errorf("failed to get gateway event signatures. err: %w", err)
	}

	depositEventSig := events[0]
	withdrawEventSig := events[1]
	fundedEventSig := events[2]

	gatewayContract, err := contractbinding.NewGateway(ethereum_common.Address{}, nil)
	if err != nil {
		r.logger.Error("failed to get contractbinding gateway", "err", err)

		return nil, ethgo.Hash{}, nil, fmt.Errorf("failed to get contractbinding gateway. err: %w", err)
	}

	switch logEventType {
	case depositEventSig:
		deposit, err := gatewayContract.GatewayFilterer.ParseDeposit(parsedLog)
		if err != nil {
			r.logger.Error("failed to parse deposit event", "err", err)

			return nil, ethgo.Hash{}, nil, err
		}

		evmTx, err := eth.NewEVMSmartContractTransaction(deposit.Data)
		if err != nil {
			r.logger.Error("failed to create new evm smart contract tx", "err", err)

			return nil, ethgo.Hash{}, nil, err
		}

		batchExecutedMetadata := core.BatchExecutedEthMetadata{
			BridgingTxType: common.BridgingTxTypeBatchExecution,
			BatchNonceID:   evmTx.BatchNonceID,
		}

		metadata, err = core.MarshalEthMetadata(batchExecutedMetadata)
		if err != nil {
			r.logger.Error("failed to marshal metadata", "err", err)

			return nil, ethgo.Hash{}, nil, err
		}

		evmTxHash, err := common.Keccak256(deposit.Data)
		if err != nil {
			return nil, ethgo.Hash{}, nil, fmt.Errorf("failed to create txHash. err: %w", err)
		}

		innerActionTxHash = ethgo.BytesToHash(evmTxHash)
	case withdrawEventSig:
		withdraw, err := gatewayContract.GatewayFilterer.ParseWithdraw(parsedLog)
		if err != nil {
			r.logger.Error("failed to parse withdraw event", "err", err)

			return nil, ethgo.Hash{}, nil, err
		}

		txs := make([]core.BridgingRequestEthMetadataTransaction, len(withdraw.Receivers))
		for idx, tx := range withdraw.Receivers {
			txs[idx] = core.BridgingRequestEthMetadataTransaction{
				Amount:  chainConfig.ToInternal(tx.Amount),
				Address: tx.Receiver,
				TokenID: tx.TokenId,
			}
		}

		bridgingRequestMetadata := core.BridgingRequestEthMetadata{
			BridgingTxType:     common.BridgingTxTypeBridgingRequest,
			DestinationChainID: r.appConfig.ChainIDConverter.ToChainIDStr(withdraw.DestinationChainId),
			SenderAddr:         withdraw.Sender.String(),
			Transactions:       txs,
			BridgingFee:        chainConfig.ToInternal(withdraw.Fee),
			OperationFee:       chainConfig.ToInternal(withdraw.OperationFee),
		}

		metadata, err = core.MarshalEthMetadata(bridgingRequestMetadata)
		if err != nil {
			r.logger.Error("failed to marshal metadata", "err", err)

			return nil, ethgo.Hash{}, nil, err
		}

		txValue = chainConfig.ToInternal(withdraw.Value)
	case fundedEventSig:
		funded, err := gatewayContract.GatewayFilterer.ParseFundsDeposited(parsedLog)
		if err != nil {
			r.logger.Error("failed to parse funds deposited event", "err", err)

			return nil, ethgo.Hash{}, nil, err
		}

		txValue = chainConfig.ToInternal(funded.Value)

	default:
		r.logger.Error("unknown event type in log", "log", log)

		return nil, ethgo.Hash{}, nil, fmt.Errorf("unknown event type in unprocessed log")
	}

	return metadata, innerActionTxHash, txValue, nil
}
