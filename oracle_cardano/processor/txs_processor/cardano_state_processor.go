package processor

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/Ethernal-Tech/apex-bridge/oracle_cardano/core"
	successtxprocessors "github.com/Ethernal-Tech/apex-bridge/oracle_cardano/processor/tx_processors/success"
	cCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/apex-bridge/telemetry"
	"github.com/Ethernal-Tech/cardano-infrastructure/indexer"
	"github.com/hashicorp/go-hclog"
)

type evtErr struct {
	evt *cCore.DBBatchInfoEvent
	err error
}

const (
	TTLInsuranceOffset             = 2
	logLastNBatchInfoSkippedEvents = 10
)

var _ cCore.SpecificChainTxsProcessorState = (*CardanoStateProcessor)(nil)

type CardanoStateProcessor struct {
	ctx            context.Context
	appConfig      *cCore.AppConfig
	db             core.CardanoTxsProcessorDB
	txProcessors   *txProcessorsCollection
	indexerDbs     map[string]indexer.Database
	logger         hclog.Logger
	oracleBridgeSC eth.IOracleBridgeSmartContract

	state *perTickState
}

func NewCardanoStateProcessor(
	ctx context.Context,
	appConfig *cCore.AppConfig,
	db core.CardanoTxsProcessorDB,
	txProcessors *txProcessorsCollection,
	indexerDbs map[string]indexer.Database,
	logger hclog.Logger,
	oracleBridgeSC eth.IOracleBridgeSmartContract,
) *CardanoStateProcessor {
	return &CardanoStateProcessor{
		ctx:            ctx,
		appConfig:      appConfig,
		db:             db,
		txProcessors:   txProcessors,
		indexerDbs:     indexerDbs,
		logger:         logger,
		oracleBridgeSC: oracleBridgeSC,
	}
}

func (sp *CardanoStateProcessor) GetChainType() string {
	return common.ChainTypeCardanoStr
}

func (sp *CardanoStateProcessor) Reset() {
	sp.state = &perTickState{updateData: &core.CardanoUpdateTxsData{}}

	sp.state.lastObservedPerChain = make(map[string]uint64)
}

func (sp *CardanoStateProcessor) ProcessSavedEvents() {
	var batchEvents []*cCore.DBBatchInfoEvent

	for _, chain := range sp.appConfig.CardanoChains {
		chainBatchEvents, err := sp.db.GetUnprocessedBatchEvents(chain.ChainID)
		if err != nil {
			sp.logger.Error("Failed to get unprocessed batch events", "err", err)

			continue
		}

		batchEvents = append(batchEvents, chainBatchEvents...)
	}

	if len(batchEvents) > 0 {
		sp.logger.Debug("Processing stored BatchExecutionInfoEvent events", "cnt", len(batchEvents))

		processedBatchEvents, _ := sp.processBatchExecutionInfoEvents(batchEvents)

		if len(processedBatchEvents) > 0 {
			sp.logger.Debug("Removing BatchExecutionInfoEvent events from db", "events", processedBatchEvents)
			sp.state.updateData.RemoveBatchInfoEvents = processedBatchEvents
		}
	}
}

func (sp *CardanoStateProcessor) RunChecks(
	bridgeClaims *cCore.BridgeClaims,
	chainID string,
	maxClaimsToGroup int,
	priority uint8,
	isValidatorSetPending bool,
) {
	expectedTxs, err := sp.db.GetExpectedTxs(chainID, priority, 0)
	if err != nil {
		sp.logger.Error("Failed to get expected txs", "err", err)

		return
	}

	sp.state.unprocessedTxs, err = sp.db.GetUnprocessedTxs(chainID, priority, 0)
	if err != nil {
		sp.logger.Error("Failed to get unprocessed txs", "err", err)

		return
	}

	// needed for the guarantee that both unprocessedTxs and expectedTxs are processed in order of slot
	// and prevent the situation when there are always enough unprocessedTxs to fill out claims,
	// that all claims are filled only from unprocessedTxs and never from expectedTxs
	sp.state.blockInfo = sp.constructBridgeClaimsBlockInfo(
		chainID, sp.state.unprocessedTxs, expectedTxs, nil)
	if sp.state.blockInfo == nil {
		return
	}

	sp.state.expectedTxsMap = make(map[string]*core.BridgeExpectedCardanoTx, len(expectedTxs))
	for _, expectedTx := range expectedTxs {
		sp.state.expectedTxsMap[string(expectedTx.ToCardanoTxKey())] = expectedTx
	}

	for {
		sp.logger.Debug("Processing",
			"for chainID", sp.state.blockInfo.ChainID,
			"blockInfo", sp.state.blockInfo)

		sp.checkUnprocessedTxs(bridgeClaims, maxClaimsToGroup, isValidatorSetPending)
		sp.checkExpectedTxs(bridgeClaims, maxClaimsToGroup, isValidatorSetPending)

		if !bridgeClaims.CanAddMore(maxClaimsToGroup) {
			break
		}

		sp.state.blockInfo = sp.constructBridgeClaimsBlockInfo(
			chainID, sp.state.unprocessedTxs, expectedTxs, sp.state.blockInfo)
		if sp.state.blockInfo == nil {
			break
		}
	}
}

func (sp *CardanoStateProcessor) ProcessSubmitClaimsEvents(
	events *cCore.SubmitClaimsEvents, claims *cCore.BridgeClaims) {
	if len(events.NotEnoughFunds) > 0 {
		sp.processNotEnoughFundsEvents(events.NotEnoughFunds, claims)
	}

	if len(events.BatchExecutionInfo) > 0 {
		_, skippedEvents := sp.processBatchExecutionInfoEvents(events.BatchExecutionInfo)
		if len(skippedEvents) > 0 {
			sp.logger.Debug("Storing BatchExecutionInfoEvent events", "cnt", len(skippedEvents))
			sp.state.updateData.AddBatchInfoEvents = skippedEvents
		}
	}
}

func (sp *CardanoStateProcessor) processBatchExecutionInfoEvents(
	events []*cCore.DBBatchInfoEvent,
) ([]*cCore.DBBatchInfoEvent, []*cCore.DBBatchInfoEvent) {
	var (
		processedEvents      = make([]*cCore.DBBatchInfoEvent, 0, len(events))
		newProcessedTxs      []cCore.BaseProcessedTx
		newUnprocessedTxs    []cCore.BaseTx
		skippedEventsWithErr []evtErr
	)

	for _, event := range events {
		txs, err := sp.getTxsFromBatchEvent(event)
		if err != nil {
			skippedEventsWithErr = append(skippedEventsWithErr, evtErr{evt: event, err: err})

			continue
		}

		processedEvents = append(processedEvents, event)

		if event.IsFailedClaim {
			for _, tx := range txs {
				tx.IncrementBatchTryCount()
				tx.ResetSubmitTryCount()
				tx.SetLastTimeTried(time.Time{})

				for _, batchTx := range event.TxHashes {
					if common.ToStrChainID(batchTx.SourceChainID) == tx.GetChainID() &&
						batchTx.ObservedTransactionHash == common.Hash(tx.GetTxHash()) &&
						batchTx.TransactionType == uint8(common.RefundConfirmedTxType) {
						tx.IncrementRefundTryCount()

						break
					}
				}

				newUnprocessedTxs = append(newUnprocessedTxs, tx)
			}
		} else {
			for _, tx := range txs {
				processedTx := tx.ToProcessed(false)
				newProcessedTxs = append(newProcessedTxs, processedTx)
			}
		}
	}

	if len(skippedEventsWithErr) > 0 {
		lastNSkippedEventsWithErr := common.LastN(skippedEventsWithErr, logLastNBatchInfoSkippedEvents)

		sp.logger.Info(
			fmt.Sprintf("couldn't find txs for some BatchExecutionInfoEvent events. listing last %d",
				logLastNBatchInfoSkippedEvents))

		for _, item := range lastNSkippedEventsWithErr {
			sp.logger.Info(
				"couldn't find txs for BatchExecutionInfoEvent event",
				"event", item.evt, "err", item.err)
		}
	}

	skippedEvents := make([]*cCore.DBBatchInfoEvent, len(skippedEventsWithErr))
	for idx, item := range skippedEventsWithErr {
		skippedEvents[idx] = item.evt
	}

	sp.state.updateData.MovePendingToProcessed = newProcessedTxs
	sp.state.updateData.MovePendingToUnprocessed = newUnprocessedTxs

	return processedEvents, skippedEvents
}

func (sp *CardanoStateProcessor) getTxsFromBatchEvent(
	event *cCore.DBBatchInfoEvent,
) ([]cCore.BaseTx, error) {
	resultPending := make([]cCore.BaseTx, 0)

	for _, hash := range event.TxHashes {
		if hash.TransactionType == uint8(common.DefundConfirmedTxType) {
			continue
		}

		// try pending first
		pendingTx, errPending := sp.db.GetPendingTx(
			cCore.DBTxID{
				ChainID: common.ToStrChainID(hash.SourceChainID),
				DBKey:   hash.ObservedTransactionHash[:],
			},
		)
		if errPending == nil {
			// pending exists — append and continue
			resultPending = append(resultPending, pendingTx)

			continue
		}

		// pending returned error — check if it's present in processed
		_, errProcessed := sp.db.GetGenericProcessedTx(
			cCore.DBTxID{
				ChainID: common.ToStrChainID(hash.SourceChainID),
				DBKey:   hash.ObservedTransactionHash[:],
			},
		)
		if errProcessed != nil {
			sp.logger.Error("Failed to get proccessed tx", "err", errProcessed)
			// not in processed either — return original pending error
			return nil, errPending
		}

		// it exists in processed — silently skip (do not add to resultPending)
		// and continue with next tx hash
	}

	return resultPending, nil
}

func (sp *CardanoStateProcessor) processNotEnoughFundsEvents(
	events []*cCore.NotEnoughFundsEvent, claims *cCore.BridgeClaims,
) {
	allPendingMap := make(map[string]*core.CardanoTx, len(sp.state.updateData.MoveUnprocessedToPending))
	for _, tx := range sp.state.updateData.MoveUnprocessedToPending {
		allPendingMap[string(tx.ToCardanoTxKey())] = tx
	}

	now := time.Now().UTC()
	unprocessedToUpdate := make([]*core.CardanoTx, 0, len(events))

	for _, event := range events {
		txToUpdate, err := sp.findRejectedTxInPending(event, claims, allPendingMap)
		if err != nil {
			sp.logger.Error("couldn't find tx for NotEnoughFunds event", "event", event, "err", err)

			continue
		}

		delete(allPendingMap, string(txToUpdate.ToCardanoTxKey()))

		txToUpdate.SubmitTryCount++
		txToUpdate.LastTimeTried = now
		unprocessedToUpdate = append(unprocessedToUpdate, txToUpdate)

		sp.logger.Debug("updated unprocessedTx TryCount and LastTimeTried", "tx", txToUpdate)
	}

	filteredAllPending := make([]*core.CardanoTx, 0, len(allPendingMap))
	for _, tx := range allPendingMap {
		filteredAllPending = append(filteredAllPending, tx)
	}

	sp.state.updateData.MoveUnprocessedToPending = filteredAllPending
	sp.state.updateData.UpdateUnprocessed = append(sp.state.updateData.UpdateUnprocessed, unprocessedToUpdate...)
}

func (sp *CardanoStateProcessor) findRejectedTxInPending(
	event *cCore.NotEnoughFundsEvent, claims *cCore.BridgeClaims,
	allPendingMap map[string]*core.CardanoTx,
) (*core.CardanoTx, error) {
	switch event.ClaimeType {
	case cCore.BRCClaimType:
		brcIndex := event.Index.Uint64()
		if brcIndex >= uint64(len(claims.BridgingRequestClaims)) {
			return nil, fmt.Errorf(
				"invalid NotEnoughFundsEvent.Index: %d. BRCs len: %d", brcIndex, len(claims.BridgingRequestClaims))
		}

		brc := claims.BridgingRequestClaims[brcIndex]

		tx, exists := allPendingMap[string(
			core.ToCardanoTxKey(common.ToStrChainID(brc.SourceChainId), brc.ObservedTransactionHash))]
		if !exists {
			return nil, fmt.Errorf(
				"BRC not found in MoveUnprocessedToPending for index: %d", brcIndex)
		}

		return tx, nil
	case cCore.RRCClaimType:
		rrcIndex := event.Index.Uint64()
		if rrcIndex >= uint64(len(claims.RefundRequestClaims)) {
			return nil, fmt.Errorf(
				"invalid NotEnoughFundsEvent.Index: %d. RRCs len: %d", rrcIndex, len(claims.RefundRequestClaims))
		}

		rrc := claims.RefundRequestClaims[rrcIndex]

		tx, exists := allPendingMap[string(
			core.ToCardanoTxKey(common.ToStrChainID(rrc.OriginChainId), rrc.OriginTransactionHash))]
		if !exists {
			return nil, fmt.Errorf(
				"RRC not found in MoveUnprocessedToPending for index: %d", rrcIndex)
		}

		return tx, nil
	default:
		return nil, fmt.Errorf(
			"unsupported NotEnoughFundsEvent.claimType: %s", event.ClaimeType)
	}
}

func (sp *CardanoStateProcessor) PersistNew() {
	if sp.state.updateData.Count() > 0 {
		sp.logger.Info("Updating txs", "data", sp.state.updateData)

		if err := sp.db.UpdateTxs(sp.state.updateData); err != nil {
			sp.logger.Error("Failed to update txs", "err", err)
		}
	}
}

func (sp *CardanoStateProcessor) constructBridgeClaimsBlockInfo(
	chainID string,
	unprocessedTxs []*core.CardanoTx,
	expectedTxs []*core.BridgeExpectedCardanoTx,
	prevBlockInfo *core.BridgeClaimsBlockInfo,
) *core.BridgeClaimsBlockInfo {
	found := false
	minSlot := uint64(math.MaxUint64)

	var blockHash indexer.Hash

	if len(unprocessedTxs) > 0 {
		// unprocessed are ordered by slot, so first in collection is min
		for _, tx := range unprocessedTxs {
			if prevBlockInfo == nil || prevBlockInfo.Slot < tx.BlockSlot {
				minSlot = tx.BlockSlot
				blockHash = tx.BlockHash
				found = true

				break
			}
		}
	}

	if len(expectedTxs) > 0 {
		ccoDB := sp.indexerDbs[chainID]
		if ccoDB == nil {
			sp.logger.Error("Failed to get cardano chain observer db", "chainId", chainID)
		} else {
			// expected are ordered by ttl, so first in collection is min
			for _, tx := range expectedTxs {
				fromSlot := tx.TTL + TTLInsuranceOffset

				blocks, err := ccoDB.GetConfirmedBlocksFrom(fromSlot, 1)
				if err != nil {
					sp.logger.Error("Failed to get confirmed blocks", "fromSlot", fromSlot, "chainId", chainID, "err", err)
				} else if len(blocks) > 0 && blocks[0].Slot < minSlot &&
					(prevBlockInfo == nil || prevBlockInfo.Slot < blocks[0].Slot) {
					minSlot = blocks[0].Slot
					blockHash = blocks[0].Hash
					found = true

					break
				}
			}
		}
	}

	if found {
		return &core.BridgeClaimsBlockInfo{
			ChainID: chainID,
			Slot:    minSlot,
			Hash:    blockHash,
		}
	}

	return nil
}

func (sp *CardanoStateProcessor) checkUnprocessedTxs(
	bridgeClaims *cCore.BridgeClaims,
	maxClaimsToGroup int,
	isValidatorSetPending bool,
) {
	var relevantUnprocessedTxs []*core.CardanoTx

	for _, unprocessedTx := range sp.state.unprocessedTxs {
		if sp.state.blockInfo.EqualWithUnprocessed(unprocessedTx) && cCore.IsTxReady(
			unprocessedTx.SubmitTryCount, unprocessedTx.LastTimeTried, sp.appConfig.RetryUnprocessedSettings) {
			relevantUnprocessedTxs = append(relevantUnprocessedTxs, unprocessedTx)
		}
	}

	if len(relevantUnprocessedTxs) == 0 {
		return
	}

	//nolint:prealloc
	var (
		processedInvalidTxs  []*core.CardanoTx
		processedValidTxs    []*core.CardanoTx
		pendingTxs           []*core.CardanoTx
		processedExpectedTxs []*core.BridgeExpectedCardanoTx
		invalidTxsCounter    int
	)

	onInvalidTx := func(tx *core.CardanoTx) {
		processedInvalidTxs = append(processedInvalidTxs, tx)
		invalidTxsCounter++
	}

	directlyProcessTx := func(tx *core.CardanoTx) {
		key := string(tx.ToCardanoTxKey())

		if expectedTx, exists := sp.state.expectedTxsMap[key]; exists {
			processedExpectedTxs = append(processedExpectedTxs, expectedTx)

			delete(sp.state.expectedTxsMap, key)
		}
	}

	// check unprocessed txs from indexers
	for _, unprocessedTx := range relevantUnprocessedTxs {
		sp.logger.Debug("Checking if tx is relevant", "tx", unprocessedTx)

		txProcessor, err := sp.txProcessors.getSuccess(unprocessedTx, sp.appConfig)
		if err != nil {
			sp.logger.Error("Failed to get tx processor for unprocessed tx", "tx", unprocessedTx, "err", err)

			onInvalidTx(unprocessedTx)

			continue
		}

		if isValidatorSetPending && txProcessor.GetType() != common.BridgingTxTypeBatchExecution {
			continue
		}

		lastObservedSlot, err := sp.getLastObservedBlock(unprocessedTx.OriginChainID)
		if err != nil {
			sp.logger.Error(
				"Failed to get LastObservedBlock",
				"chainID", unprocessedTx.OriginChainID,
				"err", err,
			)

			continue
		}

		// new validators cannot sync from genesis since historical bridge data
		// would fail validation with the updated multisig, so finalized txs are skipped
		// and automatically added to processedValidTxs
		if unprocessedTx.BlockSlot > lastObservedSlot {
			err = txProcessor.ValidateAndAddClaim(bridgeClaims, unprocessedTx, sp.appConfig)
			if err != nil && txProcessor.GetType() == common.BridgingTxTypeBatchExecution {
				err = sp.addExpectedBatchExecutedClaim(bridgeClaims, unprocessedTx, err)
			}

			if err != nil {
				sp.logger.Error("Failed to ValidateAndAddClaim", "tx", unprocessedTx, "err", err)

				onInvalidTx(unprocessedTx)

				continue
			}

			if txProcessor.GetType() == common.BridgingTxTypeBridgingRequest ||
				txProcessor.GetType() == common.TxTypeRefundRequest {
				pendingTxs = append(pendingTxs, unprocessedTx)
			} else {
				if txProcessor.GetType() == common.BridgingTxTypeBatchExecution {
					directlyProcessTx(unprocessedTx)
				}

				processedValidTxs = append(processedValidTxs, unprocessedTx)
			}
		} else {
			sp.logger.Debug("Skipping validation of tx",
				"BlockSlot", unprocessedTx.BlockSlot,
				"LastObservedBlock", lastObservedSlot)

			if txProcessor.GetType() == common.BridgingTxTypeBatchExecution {
				directlyProcessTx(unprocessedTx)
			}

			processedValidTxs = append(processedValidTxs, unprocessedTx)
		}

		if !bridgeClaims.CanAddMore(maxClaimsToGroup) {
			break
		}
	}

	if invalidTxsCounter > 0 {
		telemetry.UpdateOracleClaimsInvalidCounter(sp.state.blockInfo.ChainID, invalidTxsCounter) // update telemetry
	}

	for _, tx := range processedValidTxs {
		sp.state.updateData.MoveUnprocessedToProcessed = append(
			sp.state.updateData.MoveUnprocessedToProcessed, tx.ToProcessedCardanoTx(false))
	}

	for _, tx := range processedInvalidTxs {
		sp.state.updateData.MoveUnprocessedToProcessed = append(
			sp.state.updateData.MoveUnprocessedToProcessed, tx.ToProcessedCardanoTx(true))

		sp.state.allProcessedInvalid = append(sp.state.allProcessedInvalid, tx)
	}

	sp.state.updateData.MoveUnprocessedToPending = append(sp.state.updateData.MoveUnprocessedToPending, pendingTxs...)
	sp.state.updateData.ExpectedProcessed = append(sp.state.updateData.ExpectedProcessed, processedExpectedTxs...)

	sp.logger.Debug("Checked all unprocessed",
		"for chainID", sp.state.blockInfo.ChainID,
		"processedValidTxs", processedValidTxs,
		"processedInvalidTxs", processedInvalidTxs,
		"pendingTxs", pendingTxs,
		"processedExpectedTxs", processedExpectedTxs)
}

// addExpectedBatchExecutedClaim handles a batch executed tx that failed validation. When its hash is the
// hash of the expected batch, the batch executed and the claim is added anyway, otherwise the error stays.
func (sp *CardanoStateProcessor) addExpectedBatchExecutedClaim(
	bridgeClaims *cCore.BridgeClaims, tx *core.CardanoTx, validationErr error,
) error {
	expectedTx, exists := sp.state.expectedTxsMap[string(tx.ToCardanoTxKey())]
	if !exists {
		return validationErr
	}

	metadata, err := successtxprocessors.AddExpectedBatchExecutedClaim(bridgeClaims, expectedTx)
	if err != nil {
		return errors.Join(validationErr, err)
	}

	sp.logger.Warn("Expected batch tx failed validation, added BatchExecutedClaim by its hash",
		"txHash", tx.Hash, "chain", tx.OriginChainID, "BatchNonceId", metadata.BatchNonceID,
		"validationErr", validationErr)

	return nil
}

func (sp *CardanoStateProcessor) checkExpectedTxs(
	bridgeClaims *cCore.BridgeClaims,
	maxClaimsToGroup int,
	isValidatorSetPending bool,
) {
	var relevantExpiredTxs []*core.BridgeExpectedCardanoTx

	ccoDB := sp.indexerDbs[sp.state.blockInfo.ChainID]
	if ccoDB == nil {
		sp.logger.Error("Failed to get cardano chain observer db", "chainId", sp.state.blockInfo.ChainID)
	} else {
		// ensure always same order of iterating through expectedTxsMap
		keys := make([]string, 0, len(sp.state.expectedTxsMap))
		for k := range sp.state.expectedTxsMap {
			keys = append(keys, k)
		}

		sort.Strings(keys)

		for _, key := range keys {
			expectedTx := sp.state.expectedTxsMap[key]

			fromSlot := expectedTx.TTL + TTLInsuranceOffset

			blocks, err := ccoDB.GetConfirmedBlocksFrom(fromSlot, 1)
			if err != nil {
				sp.logger.Error("Failed to get confirmed blocks", "fromSlot", fromSlot, "chainId", expectedTx.ChainID, "err", err)

				break
			}

			if len(blocks) == 1 && sp.state.blockInfo.EqualWithExpected(expectedTx, blocks[0]) {
				relevantExpiredTxs = append(relevantExpiredTxs, expectedTx)
			}
		}
	}

	if !bridgeClaims.CanAddMore(maxClaimsToGroup) || len(relevantExpiredTxs) == 0 {
		return
	}

	var (
		invalidRelevantExpiredTxs   []*core.BridgeExpectedCardanoTx
		processedRelevantExpiredTxs = make([]*core.BridgeExpectedCardanoTx, 0)
	)

	onInvalidTx := func(tx *core.BridgeExpectedCardanoTx) {
		// expired, but can not process, so we mark it as invalid
		invalidRelevantExpiredTxs = append(invalidRelevantExpiredTxs, tx)
	}

	for _, expiredTx := range relevantExpiredTxs {
		processedTx, err := sp.db.GetProcessedTx(
			cCore.DBTxID{
				ChainID: expiredTx.ChainID,
				DBKey:   expiredTx.Hash[:],
			},
		)
		if err != nil {
			// without knowing whether the batch tx was seen, a failed claim could pay its transactions out
			// again, so the expired tx stays expected and is checked again on the next tick
			sp.logger.Error("Failed to get processed tx for expired tx", "expiredTx", expiredTx, "err", err)

			continue
		}

		if processedTx != nil && !processedTx.IsInvalid {
			// already sent the success claim
			processedRelevantExpiredTxs = append(processedRelevantExpiredTxs, expiredTx)

			continue
		}

		if processedTx != nil {
			// a tx with the batch hash is on chain, so the batch executed even though it was rejected,
			// and a failed claim would pay its transactions out again
			metadata, err := successtxprocessors.AddExpectedBatchExecutedClaim(bridgeClaims, expiredTx)
			if err != nil {
				sp.logger.Error("Expired batch tx was observed on chain but rejected and its claim can not be built, "+
					"the batch stays in progress until it is resolved manually", "expiredTx", expiredTx, "err", err)

				onInvalidTx(expiredTx)

				continue
			}

			sp.logger.Warn("Expired batch tx was observed on chain but rejected, added BatchExecutedClaim by its hash",
				"txHash", expiredTx.Hash, "chain", expiredTx.ChainID, "BatchNonceId", metadata.BatchNonceID)

			processedRelevantExpiredTxs = append(processedRelevantExpiredTxs, expiredTx)

			if !bridgeClaims.CanAddMore(maxClaimsToGroup) {
				break
			}

			continue
		}

		sp.logger.Debug("Checking if expired tx is relevant", "expiredTx", expiredTx)

		txProcessor, err := sp.txProcessors.getFailed(expiredTx, sp.appConfig)
		if err != nil {
			sp.logger.Error("Failed to get tx processor for expired tx", "tx", expiredTx, "err", err)

			onInvalidTx(expiredTx)

			continue
		}

		if isValidatorSetPending && txProcessor.GetType() != common.BridgingTxTypeBatchExecution {
			continue
		}

		err = txProcessor.ValidateAndAddClaim(bridgeClaims, expiredTx, sp.appConfig)
		if err != nil {
			sp.logger.Error("Failed to ValidateAndAddClaim", "expiredTx", expiredTx, "err", err)

			onInvalidTx(expiredTx)

			continue
		}

		processedRelevantExpiredTxs = append(processedRelevantExpiredTxs, expiredTx)

		if !bridgeClaims.CanAddMore(maxClaimsToGroup) {
			break
		}
	}

	if len(invalidRelevantExpiredTxs) > 0 {
		telemetry.UpdateOracleClaimsInvalidCounter(
			sp.state.blockInfo.ChainID, len(invalidRelevantExpiredTxs)) // update telemetry
	}

	sp.state.updateData.ExpectedProcessed = append(sp.state.updateData.ExpectedProcessed, processedRelevantExpiredTxs...)
	sp.state.updateData.ExpectedInvalid = append(sp.state.updateData.ExpectedInvalid, invalidRelevantExpiredTxs...)

	sp.logger.Debug("Checked all expected",
		"for chainID", sp.state.blockInfo.ChainID,
		"processedExpectedTxs", processedRelevantExpiredTxs,
		"invalidRelevantExpiredTxs", invalidRelevantExpiredTxs)
}

func (sp *CardanoStateProcessor) UpdateBridgingRequestStates(
	bridgeClaims *cCore.BridgeClaims,
	bridgingRequestStateUpdater common.BridgingRequestStateUpdater,
) {
	if len(bridgeClaims.BridgingRequestClaims) > 0 || len(bridgeClaims.RefundRequestClaims) > 0 {
		notRejectedMap := make(map[string]bool, len(sp.state.updateData.MoveUnprocessedToPending))
		for _, tx := range sp.state.updateData.MoveUnprocessedToPending {
			notRejectedMap[string(tx.ToCardanoTxKey())] = true
		}

		updateToSubmittedToBridge := func(
			sourceChainId uint8, observedTransactionHash [32]byte, destinationChainId uint8, isRefund bool,
		) {
			srcChainID := common.ToStrChainID(sourceChainId)
			key := core.ToCardanoTxKey(srcChainID, observedTransactionHash)

			if !notRejectedMap[string(key)] {
				return
			}

			err := bridgingRequestStateUpdater.SubmittedToBridge(
				common.NewBridgingRequestStateKey(srcChainID, observedTransactionHash, isRefund),
				common.ToStrChainID(destinationChainId))

			if err != nil {
				sp.logger.Error(
					"error while updating a bridging request state to",
					"state", common.BridgingRequestStateStatusStr(common.BridgingRequestStatusSubmittedToBridge, isRefund),
					"srcChainId", srcChainID, "srcTxHash", observedTransactionHash, "err", err)
			}
		}

		for _, brClaim := range bridgeClaims.BridgingRequestClaims {
			updateToSubmittedToBridge(
				brClaim.SourceChainId, brClaim.ObservedTransactionHash, brClaim.DestinationChainId, false)
		}

		for _, rrClaim := range bridgeClaims.RefundRequestClaims {
			updateToSubmittedToBridge(
				rrClaim.OriginChainId, rrClaim.OriginTransactionHash, rrClaim.OriginChainId, true)
		}
	}

	for _, tx := range sp.state.allProcessedInvalid {
		txProcessor, err := sp.txProcessors.getSuccess(tx, sp.appConfig)
		if err != nil {
			sp.logger.Error("Failed to get tx processor for processed tx", "tx", tx, "err", err)
		} else if txProcessor.GetType() == common.BridgingTxTypeBridgingRequest ||
			txProcessor.GetType() == common.TxTypeRefundRequest {
			err := bridgingRequestStateUpdater.Invalid(common.NewBridgingRequestStateKey(
				tx.OriginChainID, common.Hash(tx.Hash), false))

			if err != nil {
				sp.logger.Error(
					"error while updating a bridging request state to Invalid",
					"srcChainId", tx.OriginChainID,
					"srcTxHash", tx.Hash, "err", err)
			}
		}
	}
}

func (sp *CardanoStateProcessor) getLastObservedBlock(chainID string) (uint64, error) {
	lastObservedBlock, ok := sp.state.lastObservedPerChain[chainID]
	if !ok {
		cardanoBlock, err := sp.oracleBridgeSC.GetLastObservedBlock(sp.ctx, chainID)
		if err != nil {
			return 0, err
		}

		lastObservedBlock = cardanoBlock.BlockSlot.Uint64()
		sp.state.lastObservedPerChain[chainID] = lastObservedBlock
	}

	return lastObservedBlock, nil
}
