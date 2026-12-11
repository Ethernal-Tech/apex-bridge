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
	resolver                    core.BitcoinBatchResolver
	txLookup                    core.TxLookup
	logger                      hclog.Logger
}

var _ core.BitcoinTxsReceiver = (*BtcTxsReceiverImpl)(nil)

// NewBtcTxsReceiver builds the receiver. resolver tells what the bridge knows about a batch id
// and txLookup reads the stored txs of the indexer (to recognise a spend of a bridge output by
// its outpoint); both may be nil, then a tagged spend of an unknown batch is only deferred and
// only the prevout script of an input marks a spend of bridge funds.
func NewBtcTxsReceiver(
	appConfig *oCore.AppConfig,
	db core.BitcoinTxsProcessorDB,
	txProcessors *txProcessorsCollection,
	bridgingRequestStateUpdater common.BridgingRequestStateUpdater,
	resolver core.BitcoinBatchResolver,
	txLookup core.TxLookup,
	logger hclog.Logger,
) *BtcTxsReceiverImpl {
	return &BtcTxsReceiverImpl{
		appConfig:                   appConfig,
		db:                          db,
		txProcessors:                txProcessors,
		bridgingRequestStateUpdater: bridgingRequestStateUpdater,
		resolver:                    resolver,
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
	expectedTxs   []*core.BridgeExpectedBitcoinTx
}

// NewUnprocessedTxs classifies the confirmed txs of the indexer outbox:
//   - a tx that spends bridge funds (an input from a bridging or the fee address, found by the
//     prevout script or by the outpoint in the indexer store) is a batch execution when it carries
//     the batch tag (SKYB, batch id) and its txid is the one of the batch of that id; any other
//     such tx is a critical alert (it needs a quorum of validators). A tagged one for a batch the
//     oracle does not know yet is looked up at the bridge: it is claimed when it is the last
//     batch's tx, dropped when the batch is finalised, an alert when it is another tx, and kept
//     in the outbox for at most DeferredBatchTxMaxBlocks while the bridge has not reached the id;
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
		btcTx.Priority = utils.GetTxPriority(txProcessorType)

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

	expectedTxs, err := r.db.GetAllExpectedTxs(originChainID, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to get expected txs: %w", err)
	}

	return &classifier{
		r:             r,
		chainID:       originChainID,
		converter:     r.appConfig.ChainIDConverter,
		config:        config,
		currencyID:    currencyID,
		latestHeight:  latestHeight,
		bridgeScripts: bridgeScripts,
		feeScripts:    feeScripts,
		expectedTxs:   expectedTxs,
	}, nil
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

	switch {
	case spendsBridge:
		res, outc := c.classifyBridgeSpend(btcTx, tx, txHash)

		return res, outc, nil
	case spendsFee:
		// the fee address is the validators' too: what it pays out is never a deposit
		if c.paidToBridge(tx) > 0 {
			c.alert(false, telemetry.BitcoinAlertFeeAddressPayment,
				"a spend of the fee address pays the bridge address, ignoring it", "txHash", txHash)
		}

		return btcTx, outcomeIgnored, nil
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

// batchTag returns the batch id of the one batch tag output of tx.
func batchTag(tx *indexer.Tx) (id uint64, tagged bool) {
	for _, out := range tx.Outputs {
		if tagID, ok := txbuilder.ParseBatchTag(out.PkScript); ok {
			if tagged {
				return 0, false // two tags: not a batch
			}

			id, tagged = tagID, true
		}
	}

	return id, tagged
}

func (c *classifier) classifyBridgeSpend(
	btcTx *core.BitcoinTx, tx *indexer.Tx, txHash string,
) (*core.BitcoinTx, outcome) {
	batchID, tagged := batchTag(tx)
	if !tagged {
		c.unknownSpend(tx, txHash, false, 0)

		return btcTx, outcomeIgnored
	}

	hashKnown, idKnown := false, false

	for _, expected := range c.expectedTxs {
		metadata, err := core.UnmarshalBtcMetadata[core.BatchExecutedBtcMetadata](expected.Metadata)
		if err != nil {
			continue
		}

		if expected.Hash == tx.TxID && metadata.BatchNonceID == batchID &&
			metadata.BridgingTxType == common.BridgingTxTypeBatchExecution {
			return c.batchExecuted(btcTx, expected.Metadata)
		}

		hashKnown = hashKnown || expected.Hash == tx.TxID
		idKnown = idKnown || metadata.BatchNonceID == batchID
	}

	if hashKnown || idKnown {
		// the batch (by txid or by id) is in flight, and this tx is not it
		c.batchMismatch(txHash, batchID, "an expected batch has the same txid or the same batch id")

		return btcTx, outcomeIgnored
	}

	return c.resolveUnknownBatch(btcTx, tx, txHash, batchID)
}

func (c *classifier) batchExecuted(btcTx *core.BitcoinTx, metadata []byte) (*core.BitcoinTx, outcome) {
	btcTx.Metadata = metadata
	btcTx.InnerActionHash = btcTx.TxID

	return btcTx, outcomeRelevant
}

// resolveUnknownBatch handles a tagged spend whose batch is not an expected tx: the oracle only
// knows the last batch of the bridge, so an older batch (a late start, a new validator, a reindex)
// is asked of the bridge.
func (c *classifier) resolveUnknownBatch(
	btcTx *core.BitcoinTx, tx *indexer.Tx, txHash string, batchID uint64,
) (*core.BitcoinTx, outcome) {
	resolution := core.BatchFuture

	if c.r.resolver != nil {
		var err error

		resolution, err = c.r.resolver.ResolveBatch(c.chainID, batchID, tx.TxID)
		if err != nil {
			// the bridge cannot be reached: keep the tx, it is looked at again
			c.r.logger.Warn("Failed to resolve the batch of a spend of bridge UTXOs, deferring it",
				"txHash", txHash, "batchId", batchID, "err", err)

			return btcTx, outcomeDeferred
		}
	}

	switch resolution {
	case core.BatchMatches:
		metadata, err := core.MarshalBtcMetadata(core.BatchExecutedBtcMetadata{
			BridgingTxType: common.BridgingTxTypeBatchExecution, BatchNonceID: batchID,
		})
		if err != nil {
			return btcTx, outcomeDeferred
		}

		// the state processor matches the batch execution to its expected tx: store it
		if err := c.r.db.AddExpectedTxs([]*core.BridgeExpectedBitcoinTx{{
			ChainID: c.chainID, Hash: tx.TxID, Metadata: metadata,
		}}); err != nil {
			c.r.logger.Warn("Failed to store the expected tx of a batch, deferring the tx",
				"txHash", txHash, "batchId", batchID, "err", err)

			return btcTx, outcomeDeferred
		}

		return c.batchExecuted(btcTx, metadata)
	case core.BatchAlreadyExecuted:
		// the batch of this tx is the last one and it is executed: a restart or a reindex shows its tx again
		c.r.logger.Info("Tx of the last batch, which is already executed on the bridge, nothing to claim",
			"txHash", txHash, "batchId", batchID)
		telemetry.UpdateOracleBitcoinAlertCounter(c.chainID, telemetry.BitcoinAlertBatchAlreadyExecuted)

		return btcTx, outcomeIgnored
	case core.BatchFinalised:
		// KNOWN GAP (accepted as a follow-up): the bridge API gives the raw tx of the last batch only,
		// so for an older batch that is executed the txid of this tx is NOT verified. A spend of bridge
		// UTXOs that replays the tag of an old executed batch would be dropped here with a warning.
		// Planned fix: verify the tx through the BEC claim votes in ClaimsHelper, that is
		// numberOfVotes(keccak256(abi.encode("BEC", {0, batchID, chainIdNum, txid}))) >= quorum.
		c.alert(false, telemetry.BitcoinAlertHistoricalBatch,
			"a spend of bridge UTXOs for a batch that is already executed on the bridge, nothing to claim",
			"txHash", txHash, "batchId", batchID)

		return btcTx, outcomeIgnored
	case core.BatchMismatch:
		c.batchMismatch(txHash, batchID, "the bridge has this batch with another transaction or it is not verifiable")

		return btcTx, outcomeIgnored
	default: // core.BatchFuture
		return c.deferTagged(btcTx, tx, txHash, batchID)
	}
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
