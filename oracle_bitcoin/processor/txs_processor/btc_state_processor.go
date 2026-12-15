package processor

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	oracleCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/apex-bridge/telemetry"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/hashicorp/go-hclog"
)

type evtErr struct {
	evt *oracleCore.DBBatchInfoEvent
	err error
}

const logLastNBatchInfoSkippedEvents = 10

var _ oracleCore.SpecificChainTxsProcessorState = (*BtcStateProcessor)(nil)

type BtcStateProcessor struct {
	ctx          context.Context
	appConfig    *oracleCore.AppConfig
	db           core.BitcoinTxsProcessorDB
	txProcessors *txProcessorsCollection
	// txViews is the indexer view of every chain: a tx is claimed only while it is confirmed there
	txViews map[string]ConfirmedTxView
	// reportedTxs is the last outcome logged for a tx that is not claimed now (replaced or
	// undecided), so a tx that waits is logged once per outcome, not on every pass. Only the txs
	// processor's goroutine uses it.
	reportedTxs map[string]txConfirmation
	// countAlert counts an alert for monitoring (telemetry.UpdateOracleBitcoinAlertCounter); tests
	// replace it
	countAlert func(chainID, kind string)
	logger     hclog.Logger

	state *perTickState
}

// NewBtcStateProcessor builds the state processor. txViews must hold the indexer view of every
// Bitcoin chain of the app config: a tx is claimed only while its chain's indexer confirms it.
func NewBtcStateProcessor(
	ctx context.Context,
	appConfig *oracleCore.AppConfig,
	db core.BitcoinTxsProcessorDB,
	txProcessors *txProcessorsCollection,
	txViews map[string]ConfirmedTxView,
	logger hclog.Logger,
) (*BtcStateProcessor, error) {
	for chainID := range appConfig.BitcoinChains {
		if txViews[chainID] == nil {
			return nil, fmt.Errorf("no indexer view for bitcoin chain `%s`", chainID)
		}
	}

	return &BtcStateProcessor{
		ctx:          ctx,
		appConfig:    appConfig,
		db:           db,
		txProcessors: txProcessors,
		txViews:      txViews,
		reportedTxs:  map[string]txConfirmation{},
		countAlert:   telemetry.UpdateOracleBitcoinAlertCounter,
		logger:       logger,
	}, nil
}

func (s *BtcStateProcessor) GetChainType() string {
	return common.ChainTypeBitcoinStr
}

func (s *BtcStateProcessor) Reset() {
	s.state = &perTickState{
		updateData: &core.BitcoinUpdateTxsData{},
	}
}

func (s *BtcStateProcessor) ProcessSavedEvents() {
	var batchEvents []*oracleCore.DBBatchInfoEvent

	for _, chain := range s.appConfig.BitcoinChains {
		chainBatchEvents, err := s.db.GetUnprocessedBatchEvents(chain.ChainID)
		if err != nil {
			s.logger.Error("Failed to get unprocessed batch events", "err", err)

			continue
		}

		batchEvents = append(batchEvents, chainBatchEvents...)
	}

	if len(batchEvents) > 0 {
		s.logger.Debug("Processing stored BatchExecutionInfoEvent events", "cnt", len(batchEvents))

		processedBatchEvents, _ := s.processBatchExecutionInfoEvents(batchEvents)

		if len(processedBatchEvents) > 0 {
			s.logger.Debug("Removing BatchExecutionInfoEvent events from db", "events", processedBatchEvents)
			s.state.updateData.RemoveBatchInfoEvents = processedBatchEvents
		}
	}
}

func (s *BtcStateProcessor) RunChecks(
	bridgeClaims *oracleCore.BridgeClaims,
	chainID string,
	maxClaimsToGroup int,
	priority uint8,
) {
	expectedTxs, err := s.db.GetExpectedTxs(chainID, priority, 0)
	if err != nil {
		s.logger.Error("Failed to get expected txs", "err", err)

		return
	}

	s.state.unprocessedTxs, err = s.db.GetUnprocessedTxs(chainID, priority, 0)
	if err != nil {
		s.logger.Error("Failed to get unprocessed txs", "err", err)

		return
	}

	// the queued txs are processed in block height order
	s.state.blockInfo = s.constructBridgeClaimsBlockInfo(chainID, s.state.unprocessedTxs, nil)
	if s.state.blockInfo == nil {
		return
	}

	s.state.expectedTxsMap = make(map[string]*core.BridgeExpectedBitcoinTx, len(expectedTxs))
	for _, expectedTx := range expectedTxs {
		s.state.expectedTxsMap[string(expectedTx.ToBitcoinTxKey())] = expectedTx
	}

	for {
		s.logger.Debug("Processing",
			"for chainID", s.state.blockInfo.ChainID,
			"blockInfo", s.state.blockInfo)

		s.checkUnprocessedTxs(bridgeClaims, maxClaimsToGroup)

		if !bridgeClaims.CanAddMore(maxClaimsToGroup) {
			break
		}

		s.state.blockInfo = s.constructBridgeClaimsBlockInfo(chainID, s.state.unprocessedTxs, s.state.blockInfo)
		if s.state.blockInfo == nil {
			break
		}
	}
}

func (s *BtcStateProcessor) ProcessSubmitClaimsEvents(
	events *oracleCore.SubmitClaimsEvents, claims *oracleCore.BridgeClaims) {
	if len(events.NotEnoughFunds) > 0 {
		s.processNotEnoughFundsEvents(events.NotEnoughFunds, claims)
	}

	if len(events.BatchExecutionInfo) > 0 {
		_, skippedEvents := s.processBatchExecutionInfoEvents(events.BatchExecutionInfo)
		if len(skippedEvents) > 0 {
			s.logger.Debug("Storing BatchExecutionInfoEvent events", "cnt", len(skippedEvents))
			s.state.updateData.AddBatchInfoEvents = skippedEvents
		}
	}
}

func (s *BtcStateProcessor) processBatchExecutionInfoEvents(
	events []*oracleCore.DBBatchInfoEvent,
) ([]*oracleCore.DBBatchInfoEvent, []*oracleCore.DBBatchInfoEvent) {
	var (
		processedEvents      = make([]*oracleCore.DBBatchInfoEvent, 0, len(events))
		newProcessedTxs      []oracleCore.BaseProcessedTx
		newUnprocessedTxs    []oracleCore.BaseTx
		skippedEventsWithErr []evtErr
	)

	for _, event := range events {
		txs, err := s.getTxsFromBatchEvent(event)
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
					if s.appConfig.ChainIDConverter.ToChainIDStr(batchTx.SourceChainID) == tx.GetChainID() &&
						bytes.Equal(batchTx.ObservedTransactionHash, tx.GetTxHash()) &&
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

		s.logger.Info(
			fmt.Sprintf("couldn't find txs for some BatchExecutionInfoEvent events. listing last %d",
				logLastNBatchInfoSkippedEvents))

		for _, item := range lastNSkippedEventsWithErr {
			s.logger.Info(
				"couldn't find txs for BatchExecutionInfoEvent event",
				"event", item.evt, "err", item.err)
		}
	}

	skippedEvents := make([]*oracleCore.DBBatchInfoEvent, len(skippedEventsWithErr))
	for idx, item := range skippedEventsWithErr {
		skippedEvents[idx] = item.evt
	}

	s.state.updateData.MovePendingToProcessed = newProcessedTxs
	s.state.updateData.MovePendingToUnprocessed = newUnprocessedTxs

	return processedEvents, skippedEvents
}

func (s *BtcStateProcessor) getTxsFromBatchEvent(
	event *oracleCore.DBBatchInfoEvent,
) ([]oracleCore.BaseTx, error) {
	resultPending := make([]oracleCore.BaseTx, 0, len(event.TxHashes))

	for _, hash := range event.TxHashes {
		// try pending first
		pendingTx, errPending := s.db.GetPendingTx(
			oracleCore.DBTxID{
				ChainID: s.appConfig.ChainIDConverter.ToChainIDStr(hash.SourceChainID),
				DBKey:   hash.ObservedTransactionHash,
			},
		)
		if errPending == nil {
			// pending exists — append and continue
			resultPending = append(resultPending, pendingTx)

			continue
		}

		// pending returned error — check if it's present in processed
		_, errProcessed := s.db.GetGenericProcessedTx(
			oracleCore.DBTxID{
				ChainID: s.appConfig.ChainIDConverter.ToChainIDStr(hash.SourceChainID),
				DBKey:   hash.ObservedTransactionHash,
			},
		)
		if errProcessed != nil {
			// not in processed either — return original pending error
			return nil, errPending
		}

		// it exists in processed — silently skip (do not add to resultPending)
		// and continue with next tx hash

		s.logger.Error("tx for a BatchExecutionInfoEvent event found in already processed",
			"srcChain", s.appConfig.ChainIDConverter.ToChainIDStr(hash.SourceChainID),
			"eventTxHash", common.TxHashBytesToString(hash.ObservedTransactionHash))
	}

	return resultPending, nil
}

func (s *BtcStateProcessor) processNotEnoughFundsEvents(
	events []*oracleCore.NotEnoughFundsEvent, claims *oracleCore.BridgeClaims,
) {
	allPendingMap := make(map[string]*core.BitcoinTx, len(s.state.updateData.MoveUnprocessedToPending))
	for _, tx := range s.state.updateData.MoveUnprocessedToPending {
		allPendingMap[string(tx.ToBitcoinTxKey())] = tx
	}

	now := time.Now().UTC()
	unprocessedToUpdate := make([]*core.BitcoinTx, 0, len(events))

	for _, event := range events {
		txToUpdate, err := s.findRejectedTxInPending(event, claims, allPendingMap)
		if err != nil {
			s.logger.Error("couldn't find tx for NotEnoughFunds event", "event", event, "err", err)

			continue
		}

		delete(allPendingMap, string(txToUpdate.ToBitcoinTxKey()))

		txToUpdate.SubmitTryCount++
		txToUpdate.LastTimeTried = now
		unprocessedToUpdate = append(unprocessedToUpdate, txToUpdate)

		s.logger.Debug("updated unprocessedTx SubmitTryCount and LastTimeTried", "tx", txToUpdate)
	}

	filteredAllPending := make([]*core.BitcoinTx, 0, len(allPendingMap))
	for _, tx := range allPendingMap {
		filteredAllPending = append(filteredAllPending, tx)
	}

	s.state.updateData.MoveUnprocessedToPending = filteredAllPending
	s.state.updateData.UpdateUnprocessed = append(s.state.updateData.UpdateUnprocessed, unprocessedToUpdate...)
}

func (s *BtcStateProcessor) findRejectedTxInPending(
	event *oracleCore.NotEnoughFundsEvent, claims *oracleCore.BridgeClaims,
	allPendingMap map[string]*core.BitcoinTx,
) (*core.BitcoinTx, error) {
	chainIDConverter := s.appConfig.ChainIDConverter

	if strings.HasPrefix(event.ClaimeType, oracleCore.BRCClaimType) {
		brcIndex := event.Index.Uint64()
		if brcIndex >= uint64(len(claims.BridgingRequestClaims)) {
			return nil, fmt.Errorf(
				"invalid NotEnoughFundsEvent.Index: %d. BRCs len: %d", brcIndex, len(claims.BridgingRequestClaims))
		}

		brc := claims.BridgingRequestClaims[brcIndex]

		tx, exists := allPendingMap[string(
			core.ToBitcoinTxKey(chainIDConverter.ToChainIDStr(brc.SourceChainId), brc.ObservedTransactionHash))]
		if !exists {
			return nil, fmt.Errorf(
				"BRC not found in MoveUnprocessedToPending for index: %d", brcIndex)
		}

		return tx, nil
	} else if strings.HasPrefix(event.ClaimeType, oracleCore.RRCClaimType) {
		rrcIndex := event.Index.Uint64()
		if rrcIndex >= uint64(len(claims.RefundRequestClaims)) {
			return nil, fmt.Errorf(
				"invalid NotEnoughFundsEvent.Index: %d. RRCs len: %d", rrcIndex, len(claims.RefundRequestClaims))
		}

		rrc := claims.RefundRequestClaims[rrcIndex]

		tx, exists := allPendingMap[string(
			core.ToBitcoinTxKey(chainIDConverter.ToChainIDStr(rrc.OriginChainId), rrc.OriginTransactionHash))]
		if !exists {
			return nil, fmt.Errorf(
				"RRC not found in MoveUnprocessedToPending for index: %d", rrcIndex)
		}

		return tx, nil
	}

	return nil, fmt.Errorf(
		"unsupported NotEnoughFundsEvent.claimType: %s", event.ClaimeType)
}

func (s *BtcStateProcessor) PersistNew() {
	if s.state.updateData.Count() > 0 {
		s.logger.Info("Updating txs", "data", s.state.updateData)

		if err := s.db.UpdateTxs(s.state.updateData, s.appConfig.ChainIDConverter); err != nil {
			s.logger.Error("Failed to update txs", "err", err)
		}
	}
}

func (s *BtcStateProcessor) constructBridgeClaimsBlockInfo(
	chainID string,
	unprocessedTxs []*core.BitcoinTx,
	prevBlockInfo *core.BridgeClaimsBlockInfo,
) *core.BridgeClaimsBlockInfo {
	// the queued txs are in height order
	for _, tx := range unprocessedTxs {
		if prevBlockInfo == nil || prevBlockInfo.Number < tx.Height {
			return &core.BridgeClaimsBlockInfo{
				ChainID: chainID,
				Number:  tx.Height,
			}
		}
	}

	return nil
}

func (s *BtcStateProcessor) checkUnprocessedTxs(
	bridgeClaims *oracleCore.BridgeClaims,
	maxClaimsToGroup int,
) {
	var relevantUnprocessedTxs []*core.BitcoinTx

	for _, unprocessedTx := range s.state.unprocessedTxs {
		if s.state.blockInfo.EqualWithUnprocessed(unprocessedTx) && oracleCore.IsTxReady(
			unprocessedTx.SubmitTryCount, unprocessedTx.LastTimeTried, s.appConfig.RetryUnprocessedSettings) {
			relevantUnprocessedTxs = append(relevantUnprocessedTxs, unprocessedTx)
		}
	}

	if len(relevantUnprocessedTxs) == 0 {
		return
	}

	// the indexer's latest confirmed block, read once for the whole pass
	latest, viewOK := s.latestConfirmed(s.state.blockInfo.ChainID)
	if !viewOK {
		return
	}

	var (
		processedInvalidTxs  []*core.BitcoinTx
		processedValidTxs    []*core.BitcoinTx
		pendingTxs           []*core.BitcoinTx
		processedExpectedTxs []*core.BridgeExpectedBitcoinTx
		invalidTxsCounter    int
	)

	onInvalidTx := func(tx *core.BitcoinTx) {
		processedInvalidTxs = append(processedInvalidTxs, tx)
		invalidTxsCounter++
	}

	// check unprocessed txs from indexers
	for _, unprocessedTx := range relevantUnprocessedTxs {
		s.logger.Debug("Checking if tx is relevant", "tx", unprocessedTx)

		result, indexed := s.checkConfirmed(unprocessedTx, latest)

		switch result {
		case txConfirmed:
		case txSuperseded:
			// mined again at another height: the row moves there (or is dropped when the tx is
			// already stored there, pending or processed) and is claimed from there
			moved := *unprocessedTx
			moved.Height = uint64(indexed.Height) //nolint:gosec // heights are not negative
			moved.BlockHash = core.Hash(indexed.BlockHash)

			s.state.updateData.MoveUnprocessed = append(s.state.updateData.MoveUnprocessed,
				oracleCore.UnprocessedTxMove[*core.BitcoinTx]{From: unprocessedTx, To: &moved})

			continue
		case txReplaced, txUndecided:
			// never invalidated: the tx stays unprocessed and is claimed once the indexer confirms it.
			// This holds for a batch settlement (a BEC or BEFC tx) too: it settles no expected tx
			// before then (batch_settlement.go, SAFETY INVARIANT)
			continue
		}

		txProcessor, err := s.txProcessors.getSuccess(unprocessedTx, s.appConfig)
		if err != nil {
			s.logger.Error("Failed to get tx processor for unprocessed tx", "tx", unprocessedTx, "err", err)

			onInvalidTx(unprocessedTx)

			continue
		}

		err = txProcessor.ValidateAndAddClaim(bridgeClaims, unprocessedTx, s.appConfig)
		if err != nil {
			s.logger.Error("Failed to ValidateAndAddClaim", "tx", unprocessedTx, "err", err)

			onInvalidTx(unprocessedTx)

			continue
		}

		if txProcessor.GetType() == common.BridgingTxTypeBridgingRequest ||
			txProcessor.GetType() == common.TxTypeRefundRequest {
			pendingTxs = append(pendingTxs, unprocessedTx)
		} else {
			// a batch execution and a batch failure (a confirmed cancel) both settle the expected batch
			if txProcessor.GetType() == common.BridgingTxTypeBatchExecution ||
				txProcessor.GetType() == core.BtcTxTypeBatchExecutionFailed {
				key := string(unprocessedTx.ToExpectedBitcoinTxKey())

				if expectedTx, exists := s.state.expectedTxsMap[key]; exists {
					processedExpectedTxs = append(processedExpectedTxs, expectedTx)

					delete(s.state.expectedTxsMap, key)
				}
			}

			processedValidTxs = append(processedValidTxs, unprocessedTx)
		}

		if !bridgeClaims.CanAddMore(maxClaimsToGroup) {
			break
		}
	}

	if invalidTxsCounter > 0 {
		telemetry.UpdateOracleClaimsInvalidCounter(s.state.blockInfo.ChainID, invalidTxsCounter) // update telemetry
	}

	for _, tx := range processedValidTxs {
		s.state.updateData.MoveUnprocessedToProcessed = append(
			s.state.updateData.MoveUnprocessedToProcessed, tx.ToProcessedBitcoinTx(false))
	}

	for _, tx := range processedInvalidTxs {
		s.state.updateData.MoveUnprocessedToProcessed = append(
			s.state.updateData.MoveUnprocessedToProcessed, tx.ToProcessedBitcoinTx(true))

		s.state.allProcessedInvalid = append(s.state.allProcessedInvalid, tx)
	}

	s.state.updateData.MoveUnprocessedToPending = append(s.state.updateData.MoveUnprocessedToPending, pendingTxs...)
	s.state.updateData.ExpectedProcessed = append(s.state.updateData.ExpectedProcessed, processedExpectedTxs...)

	s.logger.Debug("Checked all unprocessed",
		"for chainID", s.state.blockInfo.ChainID,
		"processedValidTxs", processedValidTxs,
		"processedInvalidTxs", processedInvalidTxs,
		"pendingTxs", pendingTxs,
		"processedExpectedTxs", processedExpectedTxs)
}

// latestConfirmed reads the latest confirmed block of the chain's indexer (nil when it has none).
// It is false when the chain has no view or the read failed: nothing of the chain is claimed then.
func (s *BtcStateProcessor) latestConfirmed(chainID string) (*indexer.BlockPoint, bool) {
	view := s.txViews[chainID]
	if view == nil {
		s.logger.Error("No indexer view of the chain, its txs are not claimed", "chainID", chainID)

		return nil, false
	}

	latest, err := view.GetLatestConfirmedPoint()
	if err != nil {
		s.logger.Error("Failed to read the latest confirmed block of the indexer, no tx is claimed now",
			"chainID", chainID, "err", err)

		return nil, false
	}

	return latest, true
}

// checkConfirmed tells whether a stored tx row may be claimed: the tx must be confirmed at the row's
// height in the current view of its chain's indexer (latest is its latest confirmed block).
//
// The oracle database outlives the indexer database: after a deep reorg an operator re-indexes,
// and the txs stored from the replaced blocks are still unprocessed. Such a tx is not claimed
// until the new chain confirms it. It is never invalidated, as it may still confirm (it went back
// to the mempool or is mined above the latest confirmed block): a deposit the reorg double-spent
// stays unprocessed for good, with a critical alert, until an operator retires it.
func (s *BtcStateProcessor) checkConfirmed(
	tx *core.BitcoinTx, latest *indexer.BlockPoint,
) (txConfirmation, *indexer.Tx) {
	txID := common.BitcoinTxHashBytesToString(tx.TxID[:])
	key := string(tx.UnprocessedDBKey())

	result, indexed, reason, err := checkTxConfirmed(s.txViews[tx.OriginChainID], latest, tx)
	if err != nil {
		// a read error is not remembered: the next one is logged again
		s.logger.Error("Failed to check that the tx is still confirmed, it is not claimed now",
			"chainID", tx.OriginChainID, "txID", txID, "err", err)

		return result, nil
	}

	if result == txConfirmed || result == txSuperseded {
		delete(s.reportedTxs, key)

		if result == txSuperseded {
			s.logger.Info("A tx was confirmed again at another height, its row moves there",
				"chainID", tx.OriginChainID, "txID", txID, "height", tx.Height, "reason", reason)
		}

		return result, indexed
	}

	if reported, ok := s.reportedTxs[key]; ok && reported == result {
		return result, nil
	}

	s.reportedTxs[key] = result

	if result == txReplaced {
		// monitoring counts the stuck deposits; once per tx per process, as the alert
		s.countAlert(tx.OriginChainID, telemetry.BitcoinAlertReplacedTx)

		s.logger.Error("CRITICAL ALERT: a stored tx is no longer confirmed on the chain the indexer follows "+
			"(a deep reorg replaced its block); it is not claimed until the indexer confirms it again. "+
			"If the reorg double-spent it, an operator has to retire it",
			"alert", "critical", "chainID", tx.OriginChainID, "txID", txID, "height", tx.Height)
	} else {
		s.logger.Warn("The indexer cannot confirm the tx yet, it is not claimed now",
			"chainID", tx.OriginChainID, "txID", txID, "height", tx.Height, "reason", reason)
	}

	return result, nil
}

func (s *BtcStateProcessor) UpdateBridgingRequestStates(
	bridgeClaims *oracleCore.BridgeClaims,
	bridgingRequestStateUpdater common.BridgingRequestStateUpdater,
) {
	chainIDConverter := s.appConfig.ChainIDConverter

	if len(bridgeClaims.BridgingRequestClaims) > 0 || len(bridgeClaims.RefundRequestClaims) > 0 {
		notRejectedMap := make(map[string]bool, len(s.state.updateData.MoveUnprocessedToPending))
		for _, tx := range s.state.updateData.MoveUnprocessedToPending {
			notRejectedMap[string(tx.ToBitcoinTxKey())] = true
		}

		updateToSubmittedToBridge := func(
			sourceChainId uint8, observedTransactionHash []byte, destinationChainId uint8, isRefund bool,
		) {
			srcChainID := chainIDConverter.ToChainIDStr(sourceChainId)

			key := core.ToBitcoinTxKey(srcChainID, observedTransactionHash)
			if !notRejectedMap[string(key)] {
				return
			}

			err := bridgingRequestStateUpdater.SubmittedToBridge(
				common.NewBridgingRequestStateKey(srcChainID, observedTransactionHash, isRefund),
				chainIDConverter.ToChainIDStr(destinationChainId))
			if err != nil {
				s.logger.Error(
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

	for _, tx := range s.state.allProcessedInvalid {
		txProcessor, err := s.txProcessors.getSuccess(tx, s.appConfig)
		if err != nil {
			s.logger.Error("Failed to get tx processor for processed tx", "tx", tx, "err", err)
		} else if txProcessor.GetType() == common.BridgingTxTypeBridgingRequest ||
			txProcessor.GetType() == common.TxTypeRefundRequest {
			err := bridgingRequestStateUpdater.Invalid(common.NewBridgingRequestStateKey(
				tx.OriginChainID, tx.TxID[:], false))
			if err != nil {
				s.logger.Error(
					"error while updating a bridging request state to Invalid",
					"sourceChainId", tx.OriginChainID,
					"sourceTxHash", tx.TxID, "err", err)
			}
		}
	}
}
