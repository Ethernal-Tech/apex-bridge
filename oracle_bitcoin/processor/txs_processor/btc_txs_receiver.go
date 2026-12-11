package processor

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	btcutils "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/utils"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_common/utils"
	"github.com/Ethernal-Tech/apex-bridge/telemetry"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	cardanowallet "github.com/Ethernal-Tech/cardano-infrastructure/wallet"
	"github.com/btcsuite/btcd/wire/v2"
	goEthCommon "github.com/ethereum/go-ethereum/common"
	"github.com/gagliardetto/solana-go"
	"github.com/hashicorp/go-hclog"
)

type outcome int

const (
	// outcomeRelevant: the tx is stored for the claim processing.
	outcomeRelevant outcome = iota
	// outcomeIgnored: the tx is stored as processed, nothing is claimed.
	outcomeIgnored
	// outcomeInvalid: the tx cannot be classified; it is stored as processed and invalid.
	outcomeInvalid
	// outcomeDeferred: the tx cannot be classified yet; it stays in the indexer outbox.
	outcomeDeferred
)

type BtcTxsReceiverImpl struct {
	appConfig                   *oCore.AppConfig
	db                          core.BitcoinTxsProcessorDB
	txProcessors                *txProcessorsCollection
	bridgingRequestStateUpdater common.BridgingRequestStateUpdater
	batchLookup                 core.BitcoinBatchLookup
	txLookup                    core.TxLookup
	logger                      hclog.Logger
}

var _ core.BitcoinTxsReceiver = (*BtcTxsReceiverImpl)(nil)

// NewBtcTxsReceiver builds the receiver. batchLookup tells what the bridge knows about a batch id
// and txLookup reads the stored txs of the indexer (to recognise a spend of a bridge output by
// its outpoint); both may be nil, then a tagged spend of an unknown batch is only deferred and
// only the prevout script of an input marks a spend of bridge funds.
func NewBtcTxsReceiver(
	appConfig *oCore.AppConfig,
	db core.BitcoinTxsProcessorDB,
	txProcessors *txProcessorsCollection,
	bridgingRequestStateUpdater common.BridgingRequestStateUpdater,
	batchLookup core.BitcoinBatchLookup,
	txLookup core.TxLookup,
	logger hclog.Logger,
) *BtcTxsReceiverImpl {
	return &BtcTxsReceiverImpl{
		appConfig:                   appConfig,
		db:                          db,
		txProcessors:                txProcessors,
		bridgingRequestStateUpdater: bridgingRequestStateUpdater,
		batchLookup:                 batchLookup,
		txLookup:                    txLookup,
		logger:                      logger,
	}
}

// classifier holds what classifying the txs of one chain needs.
type classifier struct {
	r            *BtcTxsReceiverImpl
	chainID      string
	converter    *common.ChainIDConverter
	config       *oCore.BitcoinChainConfig
	currencyID   uint16
	latestHeight int64
	// bridgeScripts are the bridging addresses, feeScripts the fee address: the funds of both are
	// controlled by the validators, so an input that spends either is never a deposit.
	bridgeScripts [][]byte
	feeScripts    [][]byte
	// inFlight are the batches the bridge has in flight (the expected txs), with their records.
	inFlight []*inFlightBatch
	// settled maps the txid of a batch (its expected tx) to the tx that settled it: a settlement
	// waiting for its claim, already claimed, or classified earlier in this call.
	settled map[core.Hash]core.Hash
	// halt is set when the chain is halted: no batch of it is settled by this oracle.
	halt *core.BatchSettlementHalt
	// unprocessed holds the txids of the txs that wait for their claim.
	unprocessed map[core.Hash]struct{}
}

// known reports whether the oracle stored the tx already: processed, or waiting for its claim.
func (c *classifier) known(txID core.Hash) (bool, error) {
	if _, ok := c.unprocessed[txID]; ok {
		return true, nil
	}

	processed, err := c.r.db.GetProcessedTx(oCore.DBTxID{ChainID: c.chainID, DBKey: txID[:]})
	if err != nil {
		return false, fmt.Errorf("failed to check whether tx %x is processed: %w", txID, err)
	}

	return processed != nil, nil
}

// NewUnprocessedTxs classifies the confirmed txs of the indexer outbox. Every tx in the outbox is
// confirmed: the indexer hands a block over only once it is ConfirmationBlockCount deep.
//   - a tx that spends an input of a batch the bridge has in flight settles it (batch_settlement.go):
//     b or another version of b is a batch execution (BatchExecutedClaim), cancel_b or a cancel of
//     another version is a batch failure (BatchExecutionFailedClaim), and any other such tx is a
//     critical alert that halts the batches of the chain. No height and no time ever fails a batch;
//   - any other tx that spends bridge or fee funds (an input from a bridging or the fee address,
//     found by the prevout script or by the outpoint in the indexer store) is never credited: an
//     untagged spend of bridge funds is a critical alert, a SKYB/SKYC tagged one whose id is an
//     in-flight batch it does not settle is an alert. A tagged one for a batch the oracle does not
//     know yet is looked up at the bridge: it settles the bridge's last batch when that batch is in
//     progress and the tx settles it as above, it is dropped (with a counter or an alert) when the
//     batch is already settled, and it is kept in the outbox for at most DeferredBatchTxMaxBlocks
//     while the bridge has not reached the id (then dropped with an alert, never failed);
//   - a tx the oracle stored already (a reindex offers it again) is not classified again;
//   - a tx that pays the bridge address with a valid SKY note is a deposit (bridge) or a hot
//     wallet increment (fund);
//   - a tx that pays the bridge address without a valid note is refunded when the paid amount
//     covers the minimum fee and the first input can take the refund, else it is ignored (warning
//     and counter).
//
// It returns the txs that may be marked processed in the outbox.
func (r *BtcTxsReceiverImpl) NewUnprocessedTxs(
	originChainID string, txs []*indexer.Tx, latestConfirmedHeight int64,
) ([]*indexer.Tx, error) {
	cl, err := r.newClassifier(originChainID, latestConfirmedHeight)
	if err != nil {
		return nil, err
	}

	var (
		bridgingRequests []*common.NewBridgingRequestStateModel
		relevantTxs      = make([]*core.BitcoinTx, 0)
		processedTxs     []*core.ProcessedBitcoinTx
		handled          = make([]*indexer.Tx, 0, len(txs))
	)

	for _, tx := range txs {
		// the indexer offers a tx again after a reindex: one the oracle stored already is not
		// classified again, so a replay has no side effects (no second claim, lookup or alert)
		known, err := cl.known(tx.TxID)
		if err != nil {
			return nil, err
		}

		if known {
			handled = append(handled, tx)

			continue
		}

		btcTx, result, err := cl.classify(tx)
		if err != nil {
			return nil, err
		}

		switch result {
		case outcomeDeferred:
			continue
		case outcomeIgnored, outcomeInvalid:
			processedTxs = append(processedTxs, btcTx.ToProcessedBitcoinTx(result == outcomeInvalid))
			handled = append(handled, tx)

			continue
		}

		handled = append(handled, tx)

		txProcessor, err := r.txProcessors.getSuccess(btcTx, r.appConfig)
		if err != nil {
			r.logger.Error("Failed to get tx processor for new tx",
				"txHash", common.BitcoinTxHashBytesToString(btcTx.TxID[:]), "err", err)

			processedTxs = append(processedTxs, btcTx.ToProcessedBitcoinTx(false))

			continue
		}

		txProcessorType := txProcessor.GetType()
		btcTx.Priority = txPriority(txProcessorType)

		relevantTxs = append(relevantTxs, btcTx)

		if txProcessorType == common.BridgingTxTypeBridgingRequest || txProcessorType == common.TxTypeRefundRequest {
			bridgingRequests = append(bridgingRequests, &common.NewBridgingRequestStateModel{
				SourceTxHash: btcTx.TxID[:],
				IsRefund:     txProcessorType == common.TxTypeRefundRequest,
			})
		}
	}

	if len(processedTxs)+len(relevantTxs) == 0 {
		return handled, nil
	}

	// the indexer offers a tx again after a reindex: skip the ones that are already known
	addedProcessed, addedRelevant, err := r.db.AddNewTxs(processedTxs, relevantTxs)
	if err != nil {
		r.logger.Error("Failed to add processed and unprocessed txs", "err", err)

		return nil, err
	}

	added := make(map[string]struct{}, len(addedRelevant))
	for _, tx := range addedRelevant {
		added[string(tx.TxID[:])] = struct{}{}
	}

	newRequests := bridgingRequests[:0]

	for _, req := range bridgingRequests {
		if _, ok := added[string(req.SourceTxHash)]; ok {
			newRequests = append(newRequests, req)
		}
	}

	if len(newRequests) > 0 {
		r.logger.Debug("Adding multiple new bridging request states to db",
			"chainID", originChainID, "states", newRequests)

		if err := r.bridgingRequestStateUpdater.NewMultiple(originChainID, newRequests); err != nil {
			r.logger.Error("error while adding new bridging request states", "err", err)
		}
	}

	utils.UpdateTxReceivedTelemetry(originChainID, addedProcessed, len(addedRelevant))

	return handled, nil
}

// txPriority is the priority of the common processors, and that of a batch execution for a batch
// failure: both settle a batch.
func txPriority(txType common.BridgingTxType) uint8 {
	if txType == core.BtcTxTypeBatchExecutionFailed {
		return utils.GetTxPriority(common.BridgingTxTypeBatchExecution)
	}

	return utils.GetTxPriority(txType)
}

func (r *BtcTxsReceiverImpl) newClassifier(originChainID string, latestHeight int64) (*classifier, error) {
	config := r.appConfig.BitcoinChains[originChainID]
	if config == nil {
		r.logger.Error("originChainID not registered", "originChainID", originChainID)

		return nil, fmt.Errorf("originChainID not registered. originChainID: %s", originChainID)
	}

	network, err := btcutils.Network(config)
	if err != nil {
		return nil, err
	}

	currencyID, err := config.GetCurrencyID()
	if err != nil {
		return nil, err
	}

	bridgeScripts, err := btcutils.PkScripts(network, r.appConfig.GetBridgingMultisigAddresses(originChainID)...)
	if err != nil {
		return nil, fmt.Errorf("bridging addresses of chain %s: %w", originChainID, err)
	}

	if len(bridgeScripts) == 0 {
		return nil, fmt.Errorf("no bridging address for chain %s", originChainID)
	}

	var feeScripts [][]byte

	if feeAddr := r.appConfig.GetFeeMultisigAddress(originChainID); feeAddr != "" {
		feeScripts, err = btcutils.PkScripts(network, feeAddr)
		if err != nil {
			return nil, fmt.Errorf("fee address of chain %s: %w", originChainID, err)
		}
	}

	cl := &classifier{
		r:             r,
		chainID:       originChainID,
		converter:     r.appConfig.ChainIDConverter,
		config:        config,
		currencyID:    currencyID,
		latestHeight:  latestHeight,
		bridgeScripts: bridgeScripts,
		feeScripts:    feeScripts,
		settled:       map[core.Hash]core.Hash{},
	}

	if err := cl.loadBatches(); err != nil {
		return nil, err
	}

	return cl, nil
}

// loadBatches reads the in-flight batches, the settlements already recorded and the halt.
func (c *classifier) loadBatches() error {
	expectedTxs, err := c.r.db.GetAllExpectedTxs(c.chainID, 0)
	if err != nil {
		return fmt.Errorf("failed to get expected txs: %w", err)
	}

	for _, expected := range expectedTxs {
		b, err := newInFlightBatch(expected)
		if err != nil {
			// the record of the bridge did not decode: only b itself can be recognised
			c.alert(true, telemetry.BitcoinAlertBatchTxMismatch, "the record of an expected batch does not decode",
				"txHash", common.BitcoinTxHashBytesToString(expected.Hash[:]), "err", err)

			b = &inFlightBatch{expected: expected}
		}

		c.inFlight = append(c.inFlight, b)

		processed, err := c.r.db.GetProcessedTxByInnerActionTxHash(c.chainID, expected.Hash[:])
		if err != nil {
			return fmt.Errorf("failed to get the settlement of an expected tx: %w", err)
		}

		if processed != nil {
			c.settled[expected.Hash] = processed.TxID
		}
	}

	unprocessed, err := c.r.db.GetAllUnprocessedTxs(c.chainID, 0)
	if err != nil {
		return fmt.Errorf("failed to get unprocessed txs: %w", err)
	}

	c.unprocessed = make(map[core.Hash]struct{}, len(unprocessed))

	for _, tx := range unprocessed {
		c.unprocessed[tx.TxID] = struct{}{}

		if tx.InnerActionHash != (core.Hash{}) {
			c.settled[tx.InnerActionHash] = tx.TxID
		}
	}

	c.halt, err = c.r.db.GetBatchSettlementHalt(c.chainID)
	if err != nil {
		return fmt.Errorf("failed to get the batch settlement halt: %w", err)
	}

	return nil
}

func containsScript(scripts [][]byte, script []byte) bool {
	for _, s := range scripts {
		if bytes.Equal(s, script) {
			return true
		}
	}

	return false
}

func (c *classifier) isBridgeScript(script []byte) bool {
	return containsScript(c.bridgeScripts, script)
}

func (c *classifier) isControlledScript(script []byte) bool {
	return c.isBridgeScript(script) || containsScript(c.feeScripts, script)
}

// alert logs an event that needs attention and counts it. critical ones are logged as errors.
func (c *classifier) alert(critical bool, kind, msg string, keyvals ...any) {
	keyvals = append([]any{"alert", kind, "chainID", c.chainID}, keyvals...)

	if critical {
		c.r.logger.Error("CRITICAL ALERT: "+msg, keyvals...)
	} else {
		c.r.logger.Warn("ALERT: "+msg, keyvals...)
	}

	telemetry.UpdateOracleBitcoinAlertCounter(c.chainID, kind)
}

// spentScripts returns the scripts of the funds the inputs of tx spend. For every input it uses
// the prevout script the node reported and, when the indexer store has the tx the input spends,
// the script of that output too: a spend of bridge funds is recognised by either.
func (c *classifier) spentScripts(tx *indexer.Tx) ([][]byte, error) {
	scripts := make([][]byte, 0, 2*len(tx.Inputs))

	for _, in := range tx.Inputs {
		scripts = append(scripts, in.Prevout.PkScript)

		if c.r.txLookup == nil {
			continue
		}

		prev, err := c.r.txLookup.GetTx(in.TxID)
		if err != nil {
			if errors.Is(err, indexer.ErrNotFound) {
				continue // not a tx that touches the bridge addresses
			}

			return nil, fmt.Errorf("failed to look up the tx spent by an input: %w", err)
		}

		if int(in.Vout) < len(prev.Outputs) {
			scripts = append(scripts, prev.Outputs[in.Vout].PkScript)
		}
	}

	return scripts, nil
}

func (c *classifier) classify(tx *indexer.Tx) (*core.BitcoinTx, outcome, error) {
	btcTx := &core.BitcoinTx{
		OriginChainID: c.chainID,
		Height:        uint64(tx.Height), //nolint:gosec // heights are not negative
		BlockHash:     tx.BlockHash,
		TxID:          tx.TxID,
	}
	txHash := common.BitcoinTxHashBytesToString(tx.TxID[:])

	// A coinbase tx is the block reward the miner pays out. It is relevant only when the miner
	// paid one of its outputs to the bridging or fee address. It is never a bridging request:
	// it has no inputs, so it has no sender to refund, and it carries no SKY note. Nothing is
	// claimed for it and the value is an untracked donation, like a manual top-up. The output
	// still lands in the indexer's UTXO set. Bitcoin lets it be spent only 100 blocks later
	// (coinbase maturity), so the batcher must handle that when it selects coins (AD-1305).
	if tx.Coinbase {
		return btcTx, outcomeIgnored, nil
	}

	// a tx that cannot be read completely cannot be told from a spend of bridge funds
	if len(tx.Inputs) == 0 || hasNilPrevout(tx) {
		c.alert(true, telemetry.BitcoinAlertUnclassifiableTx, "tx without inputs or without the prevout of an input",
			"txHash", txHash, "inputs", len(tx.Inputs))

		return btcTx, outcomeInvalid, nil
	}

	// a tx that spends an input of an in-flight batch settles it, whatever scripts its inputs have
	if b := c.unsettledTouchedBy(tx); b != nil {
		res, outc := c.settle(btcTx, tx, txHash, b)

		return res, outc, nil
	}

	scripts, err := c.spentScripts(tx)
	if err != nil {
		// the indexer store failed for this tx: look at it again later, the other txs go on
		c.r.logger.Warn("Failed to look up the txs spent by a tx, deferring it", "txHash", txHash, "err", err)

		return btcTx, outcomeDeferred, nil
	}

	var spendsBridge, spendsFee bool

	for _, script := range scripts {
		switch {
		case c.isBridgeScript(script):
			spendsBridge = true
		case containsScript(c.feeScripts, script):
			spendsFee = true
		}
	}

	if spendsBridge || spendsFee {
		res, outc := c.classifyControlledSpend(btcTx, tx, txHash, spendsBridge)

		return res, outc, nil
	}

	if c.paidToBridge(tx) == 0 {
		// does not touch the bridge address (it pays the fee address, for example)
		c.r.logger.Debug("Tx does not pay the bridge address", "txHash", txHash)

		return btcTx, outcomeIgnored, nil
	}

	res, outc := c.classifyPayment(btcTx, tx, txHash)

	return res, outc, nil
}

func hasNilPrevout(tx *indexer.Tx) bool {
	for _, in := range tx.Inputs {
		if in.Prevout == nil {
			return true
		}
	}

	return false
}

func (c *classifier) paidToBridge(tx *indexer.Tx) int64 {
	var paid int64

	for _, out := range tx.Outputs {
		if c.isBridgeScript(out.PkScript) {
			paid += out.Value
		}
	}

	return paid
}

// classifyControlledSpend handles a tx that spends funds of the bridging or the fee address and
// settles no in-flight batch (it spends none of their inputs).
func (c *classifier) classifyControlledSpend(
	btcTx *core.BitcoinTx, tx *indexer.Tx, txHash string, spendsBridge bool,
) (*core.BitcoinTx, outcome) {
	tags := readTags(tx)

	if !tags.any() {
		if spendsBridge {
			c.unknownSpend(tx, txHash, false, 0)

			return btcTx, outcomeIgnored
		}

		// the fee address is the validators' too: what it pays out is never a deposit
		if c.paidToBridge(tx) > 0 {
			c.alert(false, telemetry.BitcoinAlertFeeAddressPayment,
				"a spend of the fee address pays the bridge address, ignoring it", "txHash", txHash)
		}

		return btcTx, outcomeIgnored
	}

	batchID, isCancel, ok := tags.single()
	if !ok {
		c.tagMismatch(txHash, tags, "more than one batch or cancel tag")

		return btcTx, outcomeIgnored
	}

	for _, b := range c.inFlight {
		if b.id != batchID {
			continue
		}

		if settler, settled := c.settled[b.expected.Hash]; settled && settler != tx.TxID {
			c.doubleSettlement(txHash, b, settler, "the batch is already settled by another tx")

			return btcTx, outcomeIgnored
		}

		// every version and every cancel of the batch spends its required fee input
		c.tagMismatch(txHash, tags, "tagged with the id of an in-flight batch but spends none of its inputs")

		return btcTx, outcomeIgnored
	}

	return c.lookupBatch(btcTx, tx, txHash, batchID, isCancel)
}

// unsettledTouchedBy returns the in-flight batch tx is or spends an input of, skipping a batch that
// another tx settled already: a later batch may spend a bridging UTXO that the record of an earlier
// batch held but the version that executed it did not spend.
func (c *classifier) unsettledTouchedBy(tx *indexer.Tx) *inFlightBatch {
	for _, b := range c.inFlight {
		if settler, settled := c.settled[b.expected.Hash]; settled && settler != tx.TxID {
			continue
		}

		if b.touchedBy(tx) {
			return b
		}
	}

	return nil
}

// settle claims the settlement of an in-flight batch b by tx, a tx that is b or spends an input of
// b. b, another version of b or a cancel is relevant (its processor submits the claim); any other
// tx halts the chain.
func (c *classifier) settle(
	btcTx *core.BitcoinTx, tx *indexer.Tx, txHash string, b *inFlightBatch,
) (*core.BitcoinTx, outcome) {
	kind := b.settlementOf(tx)

	if b.batch == nil && kind != settledExecuted {
		// an expected tx without its record: the txid is the batch's, the tag is another id
		c.batchMismatch(txHash, readTagsID(tx), "an expected batch has the same txid and another batch id")

		return btcTx, outcomeIgnored
	}

	var txType common.BridgingTxType

	switch kind {
	case settledExecuted:
		txType = common.BridgingTxTypeBatchExecution
	case settledCancelled:
		txType = core.BtcTxTypeBatchExecutionFailed
	case conflictingSpend:
		return c.haltChain(btcTx, tx, txHash, b)
	default:
		return btcTx, outcomeIgnored // not reached: tx touches b
	}

	if c.halt != nil {
		c.alert(true, telemetry.BitcoinAlertSettlementWithheld,
			"the batch settlement of this chain is halted, no claim is submitted for the batch",
			"txHash", txHash, "batchId", b.id, "settlement", kind.String(),
			"haltBatchId", c.halt.BatchID,
			"haltSpender", common.BitcoinTxHashBytesToString(c.halt.SpenderTxID[:]))

		return btcTx, outcomeIgnored
	}

	metadata, err := core.MarshalBtcMetadata(core.BatchExecutedBtcMetadata{
		BridgingTxType: txType, BatchNonceID: b.id,
	})
	if err != nil {
		return btcTx, outcomeDeferred
	}

	c.settled[b.expected.Hash] = tx.TxID

	c.r.logger.Info("Confirmed settlement of a batch",
		"chainID", c.chainID, "batchId", b.id, "settlement", kind.String(), "txHash", txHash,
		"batchTxHash", common.BitcoinTxHashBytesToString(b.expected.Hash[:]), "height", tx.Height)

	btcTx.Metadata = metadata
	// the inner action is the batch the bridge confirmed; TxID is the tx that settled it
	btcTx.InnerActionHash = b.expected.Hash

	return btcTx, outcomeRelevant
}

// haltChain records that tx, a confirmed tx that spends an input of batch b and is neither b, a
// version of b nor a cancel of it, halts the batch settlement of the chain. Such a tx needs a quorum
// of the validators' keys. While the chain is halted this oracle submits no BatchExecutedClaim and
// no BatchExecutionFailedClaim for it, so the batch stays IN_PROGRESS on the bridge and the bridge
// creates no new batch for the chain (Claims.shouldCreateBatch): the chain's batcher has nothing to
// build or sign. Other chains and deposits from this chain go on. An operator lifts the halt.
func (c *classifier) haltChain(
	btcTx *core.BitcoinTx, tx *indexer.Tx, txHash string, b *inFlightBatch,
) (*core.BitcoinTx, outcome) {
	halt := &core.BatchSettlementHalt{
		ChainID: c.chainID, BatchID: b.id, BatchHash: b.expected.Hash, SpenderTxID: tx.TxID, Height: tx.Height,
	}

	if _, err := c.r.db.SetBatchSettlementHalt(halt); err != nil {
		// the halt must be stored before the tx is let go: look at the tx again
		c.r.logger.Error("Failed to store the batch settlement halt, deferring the tx", "txHash", txHash, "err", err)

		return btcTx, outcomeDeferred
	}

	if c.halt == nil {
		c.halt = halt
	}

	c.alert(true, telemetry.BitcoinAlertConflictingBatchSpend,
		"a confirmed tx spends an input of an in-flight batch and is neither the batch, a version of it "+
			"nor its cancel. It needs a quorum of the validators' keys, which may be compromised. The batch "+
			"settlement of this chain is HALTED: no claim is submitted for its batches, so the bridge creates "+
			"no new batch for it until an operator lifts the halt",
		"txHash", txHash, "height", tx.Height, "batchId", b.id,
		"batchTxHash", common.BitcoinTxHashBytesToString(b.expected.Hash[:]))

	return btcTx, outcomeIgnored
}

// lookupBatch handles a tagged spend of bridge or fee funds whose batch id is not an in-flight batch
// of this oracle: the oracle only knows the last batch of the bridge, so the bridge is asked (a late
// start, a new validator, a reindex). It credits nothing unless the batch is the bridge's last batch,
// still in progress, and the tx settles it.
func (c *classifier) lookupBatch(
	btcTx *core.BitcoinTx, tx *indexer.Tx, txHash string, batchID uint64, isCancel bool,
) (*core.BitcoinTx, outcome) {
	if c.r.batchLookup == nil {
		return c.deferTagged(btcTx, tx, txHash, batchID)
	}

	lookup, err := c.r.batchLookup.LookupBatch(c.chainID, batchID)
	if err != nil {
		// the bridge cannot be reached: keep the tx, it is looked at again
		c.r.logger.Warn("Failed to look up the batch of a tagged spend, deferring it",
			"txHash", txHash, "batchId", batchID, "err", err)

		return btcTx, outcomeDeferred
	}

	if !lookup.Reached {
		return c.deferTagged(btcTx, tx, txHash, batchID)
	}

	if lookup.Expected == nil {
		return c.olderBatch(btcTx, txHash, batchID, isCancel, lookup.Status)
	}

	b, err := newInFlightBatch(lookup.Expected)
	if err != nil {
		c.batchMismatch(txHash, batchID, "the record of the bridge's last batch does not decode: "+err.Error())

		return btcTx, outcomeIgnored
	}

	kind := b.settlementOf(tx)

	switch {
	case kind == notSettlement:
		c.tagMismatch(txHash, readTags(tx), "tagged with the id of the bridge's last batch but spends none of its inputs")

		return btcTx, outcomeIgnored
	case kind == conflictingSpend:
		return c.haltChain(btcTx, tx, txHash, b)
	case lookup.Status == core.BatchStatusExecuted && kind == settledExecuted:
		// the batch of this tx is the last one and it is executed: a restart or a reindex shows it again
		c.r.logger.Info("Tx of the last batch, which is already executed on the bridge, nothing to claim",
			"txHash", txHash, "batchId", batchID)
		telemetry.UpdateOracleBitcoinAlertCounter(c.chainID, telemetry.BitcoinAlertBatchAlreadyExecuted)

		return btcTx, outcomeIgnored
	case lookup.Status == core.BatchStatusFailed && kind == settledCancelled:
		c.r.logger.Info("Cancel of the last batch, which already failed on the bridge, nothing to claim",
			"txHash", txHash, "batchId", batchID)
		telemetry.UpdateOracleBitcoinAlertCounter(c.chainID, telemetry.BitcoinAlertBatchAlreadyFailed)

		return btcTx, outcomeIgnored
	case lookup.Status != core.BatchStatusInProgress:
		c.doubleSettlement(txHash, b, core.Hash{}, fmt.Sprintf(
			"a %s settlement of a batch whose status on the bridge is %d", kind, lookup.Status))

		return btcTx, outcomeIgnored
	}

	processed, err := c.r.db.GetProcessedTxByInnerActionTxHash(c.chainID, b.expected.Hash[:])
	if err != nil {
		return btcTx, outcomeDeferred
	}

	if processed != nil {
		if processed.TxID != tx.TxID {
			c.doubleSettlement(txHash, b, processed.TxID, "this oracle already claimed another settlement of the batch")
		}

		return btcTx, outcomeIgnored
	}

	// the state processor matches the settlement to its expected tx: store it (the fetcher builds the
	// same expected tx, so the key is the same and nothing is stored twice)
	if err := c.r.db.AddExpectedTxs([]*core.BridgeExpectedBitcoinTx{lookup.Expected}); err != nil {
		c.r.logger.Warn("Failed to store the expected tx of a batch, deferring the tx",
			"txHash", txHash, "batchId", batchID, "err", err)

		return btcTx, outcomeDeferred
	}

	c.inFlight = append(c.inFlight, b)

	return c.settle(btcTx, tx, txHash, b)
}

// olderBatch handles a tagged spend for a batch older than the bridge's last one. Its record is not
// available, so the tx cannot be verified; nothing is ever claimed for it.
func (c *classifier) olderBatch(
	btcTx *core.BitcoinTx, txHash string, batchID uint64, isCancel bool, status uint8,
) (*core.BitcoinTx, outcome) {
	switch {
	case status == core.BatchStatusExecuted && !isCancel,
		status == core.BatchStatusFailed && isCancel:
		// KNOWN GAP (accepted as a follow-up): the bridge API gives the raw tx of the last batch only,
		// so for an older batch the txid of this tx is NOT verified. A spend of bridge UTXOs that
		// replays the tag of an old settled batch would be dropped here with a warning. Planned fix:
		// verify the tx through the claim votes in ClaimsHelper, that is
		// numberOfVotes(keccak256(abi.encode("BEC"|"BEFC", {0, batchID, chainIdNum, txid}))) >= quorum.
		c.alert(false, telemetry.BitcoinAlertHistoricalBatch,
			"a tagged spend for an older batch the bridge already settled, nothing to claim",
			"txHash", txHash, "batchId", batchID, "cancel", isCancel, "status", status)
	case status == core.BatchStatusExecuted || status == core.BatchStatusFailed:
		// a cancel of an executed batch, or a batch tx of a failed one: both cannot happen on one chain
		c.alert(true, telemetry.BitcoinAlertDoubleSettlement,
			"a tagged spend contradicts how the bridge settled an older batch: its receivers may be paid twice",
			"txHash", txHash, "batchId", batchID, "cancel", isCancel, "status", status)
	default:
		c.batchMismatch(txHash, batchID, "an older batch that is not settled on the bridge")
	}

	return btcTx, outcomeIgnored
}

// deferTagged keeps a tx whose batch id the bridge has not reached for DeferredBatchTxMaxBlocks
// confirmed blocks. The confirmed blocks submitter waits for it meanwhile (it logs and counts it).
func (c *classifier) deferTagged(btcTx *core.BitcoinTx, tx *indexer.Tx, txHash string, batchID uint64,
) (*core.BitcoinTx, outcome) {
	maxBlocks := int64(c.config.DeferredBatchTxMaxBlocksOrDefault()) //nolint:gosec

	if c.latestHeight-tx.Height >= maxBlocks {
		c.alert(true, telemetry.BitcoinAlertDeferralExpired,
			"a spend of bridge UTXOs carries a batch id the bridge never reached, it is not a batch of the bridge",
			"txHash", txHash, "batchId", batchID, "height", tx.Height, "latestConfirmedHeight", c.latestHeight)

		return btcTx, outcomeIgnored
	}

	c.alert(false, telemetry.BitcoinAlertDeferredBridgeSpend,
		"a spend of bridge UTXOs for a batch the bridge has not reached yet, waiting for it",
		"txHash", txHash, "batchId", batchID, "height", tx.Height, "latestConfirmedHeight", c.latestHeight)

	return btcTx, outcomeDeferred
}

func (c *classifier) unknownSpend(tx *indexer.Tx, txHash string, tagged bool, batchID uint64) {
	c.alert(true, telemetry.BitcoinAlertUnknownBridgeSpend,
		"unknown spend of bridge UTXOs. It needs a quorum of validators, the bridge keys may be compromised",
		"txHash", txHash, "height", tx.Height, "batchTagged", tagged, "batchId", batchID)
}

// batchMismatch is the alert that needs an operator (the oracle itself goes on). A batch id that
// the bridge has with another transaction means a batch was executed that the bridge did not
// build, or the bridge state and the chain disagree.
func (c *classifier) batchMismatch(txHash string, batchID uint64, reason string) {
	c.alert(true, telemetry.BitcoinAlertBatchTxMismatch,
		"ALERT, operator action required; the oracle does not stop: a spend of bridge UTXOs carries the "+
			"tag of a batch but is not the transaction of that batch",
		"txHash", txHash, "batchId", batchID, "reason", reason)
}

// tagMismatch is the alert for a SKYB/SKYC tagged spend that settles no in-flight batch: it is
// never credited.
func (c *classifier) tagMismatch(txHash string, tags txTags, reason string) {
	c.alert(true, telemetry.BitcoinAlertBatchTagMismatch,
		"a spend of bridge or fee UTXOs carries a batch or cancel tag but settles no in-flight batch, "+
			"nothing is claimed",
		"txHash", txHash, "batchTags", tags.batch, "cancelTags", tags.cancel, "reason", reason)
}

// doubleSettlement is the alert for a second, different settlement of one batch. On one chain the
// batch and its cancel cannot both confirm; both seen means a reorg deeper than the confirmation
// depth or a wrong view of the chain. The first settlement stands; nothing is claimed for this one.
func (c *classifier) doubleSettlement(txHash string, b *inFlightBatch, first core.Hash, reason string) {
	c.alert(true, telemetry.BitcoinAlertDoubleSettlement,
		"a second settlement of a batch was confirmed, nothing is claimed for it; check for a deep reorg",
		"txHash", txHash, "batchId", b.id, "batchTxHash", common.BitcoinTxHashBytesToString(b.expected.Hash[:]),
		"firstSettlement", common.BitcoinTxHashBytesToString(first[:]), "reason", reason)
}

// readTagsID is the batch id of the first tag of tx, for logs.
func readTagsID(tx *indexer.Tx) uint64 {
	tags := readTags(tx)

	switch {
	case len(tags.batch) > 0:
		return tags.batch[0]
	case len(tags.cancel) > 0:
		return tags.cancel[0]
	default:
		return 0
	}
}

// classifyPayment handles a tx that pays the bridge address and spends no funds of the bridge.
func (c *classifier) classifyPayment(
	btcTx *core.BitcoinTx, tx *indexer.Tx, txHash string,
) (*core.BitcoinTx, outcome) {
	first := tx.Inputs[0].Prevout

	refundAddr := ""
	if sendtx.IsStandardRefundScript(first.PkScript) {
		refundAddr = first.Address
	}

	// a user cannot make a batch or a cancel: such a tag in a deposit is refunded
	for _, out := range tx.Outputs {
		if _, ok := txbuilder.ParseBatchTag(out.PkScript); ok {
			return c.refundOrIgnore(btcTx, tx, txHash, refundAddr, errors.New("a batch tag in a deposit"))
		}

		if _, ok := txbuilder.ParseCancelTag(out.PkScript); ok {
			return c.refundOrIgnore(btcTx, tx, txHash, refundAddr, errors.New("a cancel tag in a deposit"))
		}
	}

	deposit, err := sendtx.ParseDeposit(toWireTx(tx), c.bridgeScripts, first.PkScript)
	if err != nil {
		c.r.logger.Warn("Payment to the bridge address without a valid SKY note", "txHash", txHash, "err", err)

		return c.refundOrIgnore(btcTx, tx, txHash, refundAddr, err)
	}

	value, err := common.SatsToWei(big.NewInt(deposit.Value))
	if err != nil {
		return c.refundOrIgnore(btcTx, tx, txHash, refundAddr, err)
	}

	if refundAddr == "" {
		// the deposit is bridged, but a refund after a failure has nowhere to go
		c.alert(false, telemetry.BitcoinAlertNonRefundableDeposit,
			"deposit whose first input is not a standard script: it cannot be refunded if the bridging fails",
			"txHash", txHash)
	}

	btcTx.Value = value

	if deposit.Note.Type == sendtx.TypeFund {
		return c.fund(btcTx, tx, txHash, refundAddr, value)
	}

	metadata, err := c.bridgingMetadata(deposit, refundAddr)
	if err != nil {
		c.r.logger.Warn("Failed to build the bridging metadata of a deposit", "txHash", txHash, "err", err)

		return c.refundOrIgnore(btcTx, tx, txHash, refundAddr, err)
	}

	btcTx.Metadata = metadata

	return btcTx, outcomeRelevant
}

// fund keeps a fund note of at least the minimum hot wallet increment; a smaller one is not worth
// a claim and goes the refund or ignore way.
func (c *classifier) fund(
	btcTx *core.BitcoinTx, tx *indexer.Tx, txHash, refundAddr string, value *big.Int,
) (*core.BitcoinTx, outcome) {
	minSats, err := btcutils.MinHotWalletIncrementSats(c.config)
	if err == nil {
		var minWei *big.Int

		if minWei, err = common.SatsToWei(minSats); err == nil && value.Cmp(minWei) < 0 {
			err = fmt.Errorf("fund value %v is below the minimum hot wallet increment %v", value, minWei)
		}
	}

	if err != nil {
		btcTx.Value = nil

		return c.refundOrIgnore(btcTx, tx, txHash, refundAddr, err)
	}

	return btcTx, outcomeRelevant
}

// refundOrIgnore makes a refund request of a payment that cannot be bridged. The refund needs the
// paid amount to cover the minimum bridging fee and a refund address that is a standard script
// with a refund above the dust limit; without them the funds stay in the bridge address as
// unaccounted liquidity (an admin can defund) and the tx is ignored with a warning and a counter.
//
// The refund address is the address of the first input as the node reported it (the indexer's
// prevout). It is trusted as such; a follow-up can derive it from the previous tx with
// sendtx.RefundScript.
func (c *classifier) refundOrIgnore(
	btcTx *core.BitcoinTx, tx *indexer.Tx, txHash, refundAddr string, cause error,
) (*core.BitcoinTx, outcome) {
	paid := c.paidToBridge(tx)

	value, err := common.SatsToWei(big.NewInt(paid))
	if err == nil {
		err = btcutils.ValidateRefundTarget(c.config, refundAddr, value)
	}

	if err != nil {
		c.alert(false, telemetry.BitcoinAlertIgnoredPayment,
			"payment to the bridge address is neither bridged nor refundable, ignoring it",
			"txHash", txHash, "paidSats", paid, "cause", cause, "refundErr", err)

		return btcTx, outcomeIgnored
	}

	metadata, err := core.MarshalBtcMetadata(core.RefundBridgingRequestBtcMetadata{
		BridgingTxType: common.TxTypeRefundRequest,
		SenderAddr:     refundAddr,
	})
	if err != nil {
		return btcTx, outcomeIgnored
	}

	btcTx.Value = value
	btcTx.Metadata = metadata

	return btcTx, outcomeRelevant
}

func (c *classifier) bridgingMetadata(deposit *sendtx.Deposit, refundAddr string) ([]byte, error) {
	note := deposit.Note

	receiver, err := receiverAddress(note.Receiver)
	if err != nil {
		return nil, err
	}

	amount, err := common.SatsToWei(big.NewInt(deposit.BridgedAmount))
	if err != nil {
		return nil, err
	}

	bridgingFee, err := common.SatsToWei(new(big.Int).SetUint64(note.BridgingFee))
	if err != nil {
		return nil, err
	}

	operationFee, err := common.SatsToWei(new(big.Int).SetUint64(note.OperationFee))
	if err != nil {
		return nil, err
	}

	return core.MarshalBtcMetadata(core.BridgingRequestBtcMetadata{
		BridgingTxType:     common.BridgingTxTypeBridgingRequest,
		DestinationChainID: c.destinationChainID(note.DestChainID),
		SenderAddr:         refundAddr,
		Transactions: []core.BridgingRequestBtcMetadataTransaction{{
			Address: receiver,
			Amount:  amount,
			TokenID: c.currencyID,
		}},
		BridgingFee:  bridgingFee,
		OperationFee: operationFee,
	})
}

// receiverAddress is the string form of the receiver of a note. The processors check it against the
// address format of the destination chain, so a receiver whose encoding does not match the
// destination does not validate there and the deposit is refunded.
func receiverAddress(receiver sendtx.Receiver) (string, error) {
	switch receiver.Encoding {
	case sendtx.EncodingEVM:
		return goEthCommon.BytesToAddress(receiver.Bytes).Hex(), nil
	case sendtx.EncodingSolana:
		return solana.PublicKeyFromBytes(receiver.Bytes).String(), nil
	case sendtx.EncodingCardano:
		addr, err := cardanowallet.NewCardanoAddress(receiver.Bytes)
		if err != nil {
			// The deposit is refunded. It must not be bridged under another form of these bytes:
			// 20 of them in hex would be a valid EVM address.
			return "", fmt.Errorf("receiver is not a Cardano address: %w", err)
		}

		return addr.String(), nil
	default:
		return "", errors.New("unknown receiver encoding")
	}
}

func (c *classifier) destinationChainID(id uint8) string {
	// an unknown id gives an empty chain id, which no processor accepts
	return c.converter.ToChainIDStr(id)
}

// toWireTx builds the part of the transaction ParseDeposit reads: the outpoints, the outputs.
// Its txid is not the txid of the real transaction (no witnesses, version, locktime): the oracle
// takes the txid from the indexer, in its internal byte order.
func toWireTx(tx *indexer.Tx) *wire.MsgTx {
	msg := wire.NewMsgTx(wire.TxVersion)

	for _, in := range tx.Inputs {
		hash := in.TxID
		msg.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&hash, in.Vout), nil, nil))
	}

	for _, out := range tx.Outputs {
		msg.AddTxOut(wire.NewTxOut(out.Value, out.PkScript))
	}

	return msg
}
