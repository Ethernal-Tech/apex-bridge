package txsprocessor

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/contractbinding"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_common/utils"
	"github.com/Ethernal-Tech/ethgo"
	ethereum_common "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/hashicorp/go-hclog"
)

type TxsProcessorImpl struct {
	ctx                         context.Context
	appConfig                   *core.AppConfig
	stateProcessor              core.SpecificChainTxsProcessorState
	settings                    *txsProcessorSettings
	bridgeDataFetcher           core.BridgeDataFetcher
	bridgeSubmitter             core.BridgeClaimsSubmitter
	bridgingRequestStateUpdater common.BridgingRequestStateUpdater
	logger                      hclog.Logger
	TickTime                    time.Duration
}

var _ core.TxsProcessor = (*TxsProcessorImpl)(nil)

func NewTxsProcessorImpl(
	ctx context.Context,
	appConfig *core.AppConfig,
	stateProcessor core.SpecificChainTxsProcessorState,
	bridgeDataFetcher core.BridgeDataFetcher,
	bridgeSubmitter core.BridgeClaimsSubmitter,
	bridgingRequestStateUpdater common.BridgingRequestStateUpdater,
	logger hclog.Logger,
) *TxsProcessorImpl {
	return &TxsProcessorImpl{
		ctx:                         ctx,
		stateProcessor:              stateProcessor,
		appConfig:                   appConfig,
		settings:                    NewTxsProcessorSettings(appConfig, stateProcessor.GetChainType()),
		bridgeDataFetcher:           bridgeDataFetcher,
		bridgeSubmitter:             bridgeSubmitter,
		bridgingRequestStateUpdater: bridgingRequestStateUpdater,
		logger:                      logger,
		TickTime:                    TickTimeMs,
	}
}

func (p *TxsProcessorImpl) Start() {
	p.logger.Debug("Starting TxsProcessor", "chainType", p.stateProcessor.GetChainType())

	// ensure always same order of iterating through bp.appConfig.CardanoChains or .EthChains
	keys := p.getSortedChainIDs()

	for {
		for _, key := range keys {
			select {
			case <-p.ctx.Done():
				return
			case <-time.After(p.TickTime * time.Millisecond):
			}

			// both cases may be ready at once: a cancelled context means stop
			if p.ctx.Err() != nil {
				return
			}

			p.processAllStartingWithChain(key)
		}
	}
}

func (p *TxsProcessorImpl) getSortedChainIDs() []string {
	keys := make([]string, 0)

	switch p.stateProcessor.GetChainType() {
	case common.ChainTypeCardanoStr:
		for k := range p.appConfig.CardanoChains {
			keys = append(keys, k)
		}
	case common.ChainTypeEVMStr:
		for k := range p.appConfig.EthChains {
			keys = append(keys, k)
		}
	case common.ChainTypeSolanaStr:
		for k := range p.appConfig.SolanaChains {
			keys = append(keys, k)
		}
	case common.ChainTypeBitcoinStr:
		for k := range p.appConfig.BitcoinChains {
			keys = append(keys, k)
		}
	default:
		p.logger.Error("Invalid chainType", "chainType", p.stateProcessor.GetChainType())
	}

	sort.Strings(keys)

	return keys
}

// first process for a specific chainID, to give every chainID the chance
// and then, if max claims not reached, rest of the chains can be processed too
func (p *TxsProcessorImpl) processAllStartingWithChain(
	startChainID string,
) {
	p.stateProcessor.Reset()
	p.stateProcessor.ProcessSavedEvents()
	p.stateProcessor.PersistNew()

	var (
		bridgeClaims     = &core.BridgeClaims{ChainIDConverter: p.appConfig.ChainIDConverter}
		maxClaimsToGroup = p.settings.maxBridgingClaimsToGroup[startChainID]
	)

	p.stateProcessor.Reset()

	p.processAllForChain(bridgeClaims, startChainID, maxClaimsToGroup)

	keys := p.getSortedChainIDs()

	for _, key := range keys {
		if key != startChainID {
			p.processAllForChain(bridgeClaims, key, maxClaimsToGroup)
		}
	}

	if bridgeClaims.Count() > 0 {
		batchTxs, err := p.retrieveTxsForEachBatchFromClaims(bridgeClaims)
		if err != nil {
			p.logger.Error("retrieving txs for submitted batches", "err", err)

			return
		}

		// the context may have been cancelled while the claims were built: submit nothing then, and
		// persist nothing, so the txs are processed again on the next start. A submission already
		// sent when it is cancelled may still complete.
		if p.ctx.Err() != nil {
			p.logger.Info("Not submitting bridge claims: the txs processor is stopping",
				"chainType", p.stateProcessor.GetChainType())

			return
		}

		receipt, ok := p.submitClaims(startChainID, bridgeClaims)
		if !ok {
			return
		}

		events, err := p.extractEventsFromReceipt(receipt)
		if err != nil {
			p.logger.Error("extracting events from submit claims receipt", "err", err)
		} else {
			events.BatchExecutionInfo = batchTxs
			p.stateProcessor.ProcessSubmitClaimsEvents(events, bridgeClaims)
		}

		p.updateBridgingStateForBatch(batchTxs, p.bridgingRequestStateUpdater)
	}

	// With no claims sent, a pass that the stop overtook persists nothing: its checks ran on a view
	// that may no longer be trusted (e.g. after a fatal indexer error), and the txs are checked
	// again on the next start. Once claims were sent, the pass is persisted as before.
	if bridgeClaims.Count() == 0 && p.ctx.Err() != nil {
		p.logger.Info("Not persisting the txs processor pass: the txs processor is stopping",
			"chainType", p.stateProcessor.GetChainType())

		return
	}

	p.stateProcessor.UpdateBridgingRequestStates(bridgeClaims, p.bridgingRequestStateUpdater)
	p.stateProcessor.PersistNew()
}

func (p *TxsProcessorImpl) retrieveTxsForEachBatchFromClaims(
	claims *core.BridgeClaims,
) (result []*core.DBBatchInfoEvent, err error) {
	addInfo := func(batchID uint64, chainIDInt uint8, txHash []byte, isFailedClaim bool) error {
		chainID := p.appConfig.ChainIDConverter.ToChainIDStr(chainIDInt)

		txs, err := p.bridgeDataFetcher.GetBatchTransactions(chainID, batchID)
		if err != nil {
			return fmt.Errorf("failed to retrieve txs for batch: chainID = %s, batchID = %d, failed = %v, err = %w",
				chainID, batchID, isFailedClaim, err)
		}

		filteredTxs := make([]eth.TxDataInfo, 0, len(txs))

		for _, tx := range txs {
			if common.IsDirectlyConfirmedTransaction(tx.TransactionType) {
				p.logger.Info("Skipping defund and stake delegation tx",
					"chainID", p.appConfig.ChainIDConverter.ToChainIDStr(chainIDInt),
					"batchID", batchID, "isFailedClaim", isFailedClaim,
				)

				continue
			}

			filteredTxs = append(filteredTxs, tx)
		}

		result = append(result, core.NewDBBatchInfoEvent(
			batchID, chainIDInt, txHash, isFailedClaim, filteredTxs))

		return nil
	}

	for _, x := range claims.BatchExecutedClaims {
		if err := addInfo(x.BatchNonceId, x.ChainId,
			x.ObservedTransactionHash, false); err != nil {
			return nil, err
		}
	}

	for _, x := range claims.BatchExecutionFailedClaims {
		if err := addInfo(x.BatchNonceId, x.ChainId,
			x.ObservedTransactionHash, true); err != nil {
			return nil, err
		}
	}

	return result, nil
}

func (p *TxsProcessorImpl) processAllForChain(
	bridgeClaims *core.BridgeClaims,
	chainID string,
	maxClaimsToGroup int,
) {
	for priority := uint8(0); priority <= core.LastProcessingPriority; priority++ {
		if !bridgeClaims.CanAddMore(maxClaimsToGroup) {
			break
		}

		p.stateProcessor.RunChecks(
			bridgeClaims, chainID, maxClaimsToGroup, priority)
	}
}

func (p *TxsProcessorImpl) submitClaims(
	startChainID string, bridgeClaims *core.BridgeClaims) (*types.Receipt, bool) {
	p.logger.Info("Submitting bridge claims", "claims", bridgeClaims)

	receipt, err := p.bridgeSubmitter.SubmitClaims(
		bridgeClaims, &eth.SubmitOpts{GasLimitMultiplier: p.settings.gasLimitMultiplier[startChainID]})
	if err != nil {
		p.logger.Error("Failed to submit claims", "err", err)

		p.settings.OnSubmitClaimsFailed(startChainID, bridgeClaims.Count())
		utils.UpdateClaimsSubmitTelemetry(startChainID, bridgeClaims, true)

		p.logger.Warn("Adjusted submit claims settings",
			"startChainID", startChainID,
			"maxBridgingClaimsToGroup", p.settings.maxBridgingClaimsToGroup[startChainID],
			"gasLimitMultiplier", p.settings.gasLimitMultiplier[startChainID],
		)

		return nil, false
	}

	p.settings.ResetSubmitClaimsSettings(startChainID)

	utils.UpdateClaimsSubmitTelemetry(startChainID, bridgeClaims, false)

	return receipt, true
}

func (p *TxsProcessorImpl) extractEventsFromReceipt(receipt *types.Receipt) (*core.SubmitClaimsEvents, error) {
	eventSigs, err := eth.GetSubmitClaimsEventSignatures()
	if err != nil {
		p.logger.Error("failed to get submit claims event signatures", "err", err)

		return nil, err
	}

	notEnoughFundsEventSig := eventSigs[0]

	contract, err := contractbinding.NewBridgeContract(ethereum_common.Address{}, nil)
	if err != nil {
		p.logger.Error("failed to get contractbinding bridge contract", "err", err)

		return nil, err
	}

	events := &core.SubmitClaimsEvents{}

	for _, log := range receipt.Logs {
		if len(log.Topics) == 0 {
			continue
		}

		switch eventSig := ethgo.Hash(log.Topics[0]); eventSig {
		case notEnoughFundsEventSig:
			notEnoughFunds, err := contract.BridgeContractFilterer.ParseNotEnoughFunds(*log)
			if err != nil {
				return nil, fmt.Errorf("failed parsing notEnoughFunds log. err: %w", err)
			}

			events.NotEnoughFunds = append(events.NotEnoughFunds, notEnoughFunds)

			p.logger.Warn("NotEnoughFunds event found in submit claims receipt", "event", notEnoughFunds)
		default:
			p.logger.Debug("unsupported event signature", "eventSig", eventSig)
		}
	}

	return events, nil
}

func (p *TxsProcessorImpl) updateBridgingStateForBatch(
	batchInfoEvents []*core.DBBatchInfoEvent,
	bridgingRequestStateUpdater common.BridgingRequestStateUpdater,
) {
	var err error

	for _, event := range batchInfoEvents {
		stateKeys := make([]common.BridgingRequestStateKey, len(event.TxHashes))
		for i, x := range event.TxHashes {
			stateKeys[i] = common.NewBridgingRequestStateKey(
				p.appConfig.ChainIDConverter.ToChainIDStr(x.SourceChainID), x.ObservedTransactionHash,
				x.TransactionType == uint8(common.RefundConfirmedTxType))
		}

		dstChainID := p.appConfig.ChainIDConverter.ToChainIDStr(event.DstChainID)

		if event.IsFailedClaim {
			err = bridgingRequestStateUpdater.FailedToExecuteOnDestination(stateKeys, dstChainID)
		} else {
			err = bridgingRequestStateUpdater.ExecutedOnDestination(stateKeys, event.DstTxHash, dstChainID)
		}

		if err != nil {
			p.logger.Error(
				"error while updating bridging request states",
				"dstChainId", dstChainID, "batchId", event.BatchID,
				"isFailedClaim", event.IsFailedClaim, "dstTxHash", event.DstTxHash, "err", err)
		}
	}
}
