package processor

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"sync"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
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
	"github.com/btcsuite/btcd/txscript/v2"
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
	// alertHook, when set, is called with the kind of every alert (tests read the alerts with it).
	alertHook func(kind string)
	// unconfirmed holds the txs above the latest confirmed height that were alerted already, with
	// their heights: the alert is raised once per tx, not on every tick (pruned once confirmed).
	unconfirmedLock sync.Mutex
	unconfirmed     map[unconfirmedKey]int64
}

type unconfirmedKey struct {
	chainID string
	txID    core.Hash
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
	// rune is the bridged rune, nil when the chain has none.
	rune *bitcointx.RuneToken
	// inFlight are the batches the bridge has in flight (the expected txs), with their records.
	inFlight []*inFlightBatch
	// settled maps the txid of a batch (its expected tx) to the tx that settled it: a settlement
	// waiting for its claim, already claimed, or classified earlier in this call.
	settled map[core.Hash]core.Hash
	// unprocessed holds the txids of the txs that wait for their claim.
	unprocessed map[core.Hash]struct{}
	// legacy holds the ids of in-flight batches stored without their record that could not be
	// upgraded yet: a tagged spend of such an id is deferred.
	legacy map[uint64]bool
	// lastCache is the bridge's last batch, asked once per call (nil until asked).
	lastCache *lastBatch
}

// NewUnprocessedTxs classifies the confirmed txs of the indexer outbox. Every tx in the outbox is
// confirmed: the indexer hands a block over only once it is ConfirmationBlockCount deep.
//   - a tx that is a batch in flight, or spends one of its inputs, is classified by the settlement
//     rules (batch_settlement.go): a version of b executes it (BatchExecutedClaim); a cancel, or any
//     tx that spends the required fee input F of b, fails it (BatchExecutionFailedClaim, with a
//     critical alert for a foreign spend); a spend of other inputs of b is a critical alert only. The
//     batches in flight are the oracle's expected txs and the bridge's last batch. No height and no
//     time ever fails a batch;
//   - any other tx that spends bridge or fee funds (an input from a bridging or the fee address,
//     found by the prevout script or by the outpoint in the indexer store) is never credited: an
//     untagged spend of bridge funds is a critical alert, a SKYB/SKYC tagged one that settles no
//     batch is an alert, and a tagged one whose id the bridge has not reached is kept in the outbox
//     for at most DeferredBatchTxMaxBlocks (then dropped with an alert);
//   - a tx the oracle stored already (a reindex offers it again) is not classified again;
//   - a tx that pays the bridge address with a valid SKY note is a deposit (bridge) or a hot
//     wallet increment (fund);
//   - a tx that moves the bridged rune to the bridge address with a valid SKY note is a deposit of the rune,
//     whatever the note or the runestone claims about the amount: the indexer worked out what arrived;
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

	r.pruneUnconfirmed(originChainID, latestConfirmedHeight)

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

	runeToken, err := config.GetRuneToken()
	if err != nil {
		return nil, fmt.Errorf("chain %s: %w", originChainID, err)
	}

	cl := &classifier{
		rune:          runeToken,
		r:             r,
		chainID:       originChainID,
		converter:     r.appConfig.ChainIDConverter,
		config:        config,
		currencyID:    currencyID,
		latestHeight:  latestHeight,
		bridgeScripts: bridgeScripts,
		feeScripts:    feeScripts,
		settled:       map[core.Hash]core.Hash{},
		legacy:        map[uint64]bool{},
	}

	if err := cl.loadBatches(); err != nil {
		return nil, err
	}

	return cl, nil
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

	c.count(kind)
}

// firstUnconfirmed records a tx seen above the latest confirmed height and reports whether it is the
// first time.
func (r *BtcTxsReceiverImpl) firstUnconfirmed(chainID string, txID core.Hash, height int64) bool {
	r.unconfirmedLock.Lock()
	defer r.unconfirmedLock.Unlock()

	key := unconfirmedKey{chainID: chainID, txID: txID}
	if _, seen := r.unconfirmed[key]; seen {
		return false
	}

	if r.unconfirmed == nil {
		r.unconfirmed = make(map[unconfirmedKey]int64)
	}

	r.unconfirmed[key] = height

	return true
}

// pruneUnconfirmed forgets the txs of chainID at or below the latest confirmed height: they are
// confirmed now, and an alert for one of them again means it went back above the height.
func (r *BtcTxsReceiverImpl) pruneUnconfirmed(chainID string, latestConfirmedHeight int64) {
	r.unconfirmedLock.Lock()
	defer r.unconfirmedLock.Unlock()

	for key, height := range r.unconfirmed {
		if key.chainID == chainID && height <= latestConfirmedHeight {
			delete(r.unconfirmed, key)
		}
	}
}

// count counts an event of the given kind without logging it.
func (c *classifier) count(kind string) {
	telemetry.UpdateOracleBitcoinAlertCounter(c.chainID, kind)

	if c.r.alertHook != nil {
		c.r.alertHook(kind)
	}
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

	// SAFETY INVARIANT (batch_settlement.go): every tx is confirmed, at or below the latest confirmed
	// height. One above it would settle a batch on an unconfirmed view: it is never classified.
	if tx.Height > c.latestHeight {
		if c.r.firstUnconfirmed(c.chainID, tx.TxID, tx.Height) {
			c.alert(true, telemetry.BitcoinAlertUnconfirmedTx,
				"a tx above the latest confirmed height reached the oracle, it is not classified",
				"txHash", txHash, "height", tx.Height, "latestConfirmedHeight", c.latestHeight)
		}

		return btcTx, outcomeDeferred, nil
	}

	// settlement matching needs only the outpoints the tx spends, so it comes before the check that
	// the tx is complete: a spend of F whose prevout the node did not report still settles the batch
	if result, out, err, matched := c.matchInFlight(btcTx, tx, txHash); matched {
		return result, out, err
	}

	// a tx that cannot be read completely cannot be told from a spend of bridge funds
	if len(tx.Inputs) == 0 || hasNilPrevout(tx) {
		if len(tx.Inputs) > 0 {
			// the bridge's last batch is matched by outpoints too (a complete tx gets to it through
			// classifyControlledSpend)
			last, err := c.last()
			if err != nil {
				c.r.logger.Warn("Failed to look up the bridge's last batch, deferring an incomplete tx",
					"txHash", txHash, "err", err)

				return btcTx, outcomeDeferred, nil
			}

			if last != nil && last.b != nil && last.b.touchedBy(tx) {
				return c.settleLast(btcTx, tx, txHash, last)
			}
		}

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

	if spendsBridge || spendsFee {
		return c.classifyControlledSpend(btcTx, tx, txHash, spendsBridge)
	}

	if c.paidToBridge(tx) == 0 {
		// runes can arrive at an output of 0 satoshis
		if runesWei, err := c.runesToBridge(tx); err == nil && runesWei == nil {
			// does not touch the bridge address (it pays the fee address, for example)
			c.r.logger.Debug("Tx does not pay the bridge address", "txHash", txHash)

			return btcTx, outcomeIgnored, nil
		}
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

// classifyPayment handles a tx that pays the bridge address and spends no funds of the bridge.
func (c *classifier) classifyPayment(
	btcTx *core.BitcoinTx, tx *indexer.Tx, txHash string,
) (*core.BitcoinTx, outcome) {
	first := tx.Inputs[0].Prevout

	refundAddr := ""
	if sendtx.IsStandardRefundScript(first.PkScript) {
		refundAddr = first.Address
	}

	runesWei, err := c.runesToBridge(tx)
	if err != nil {
		return c.refundOrIgnore(btcTx, tx, txHash, refundAddr, err)
	}

	if runesWei != nil {
		btcTx.Runes = runesWei
		refundAddr = runeRefundAddress(tx)
	}

	if tx.Runes != nil && len(tx.Runes.ForeignRunes) > 0 {
		c.alert(true, telemetry.BitcoinAlertForeignRunes,
			"a payment to the bridge address sends other runes than the bridged one, they cannot be refunded",
			"txHash", txHash, "runes", tx.Runes.ForeignRunes)

		return c.refundOrIgnore(btcTx, tx, txHash, refundAddr, errors.New("other runes in a deposit"))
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

	if deposit.Note.Type == sendtx.TypeFund && btcTx.Runes != nil {
		return c.refundOrIgnore(btcTx, tx, txHash, refundAddr, errors.New("runes in a fund deposit"))
	}

	if refundAddr == "" {
		// the deposit is bridged, but a refund after a failure has nowhere to go
		c.alert(false, telemetry.BitcoinAlertNonRefundableDeposit,
			"deposit without an input a refund can be paid to: it cannot be refunded if the bridging fails",
			"txHash", txHash)
	}

	btcTx.Value = value

	if deposit.Note.Type == sendtx.TypeFund {
		return c.fund(btcTx, tx, txHash, refundAddr, value)
	}

	metadata, err := c.bridgingMetadata(deposit, btcTx.Runes, refundAddr)
	if err != nil {
		c.r.logger.Warn("Failed to build the bridging metadata of a deposit", "txHash", txHash, "err", err)

		return c.refundOrIgnore(btcTx, tx, txHash, refundAddr, err)
	}

	btcTx.Metadata = metadata

	return btcTx, outcomeRelevant
}

// runesToBridge returns what arrived of the bridged rune at the bridge addresses, in wei; nil for none.
func (c *classifier) runesToBridge(tx *indexer.Tx) (*big.Int, error) {
	if tx.Runes == nil {
		return nil, nil //nolint:nilnil
	}

	total := new(big.Int)

	for _, out := range tx.Runes.Outputs {
		if int(out.Vout) >= len(tx.Outputs) {
			return nil, fmt.Errorf("runes at output %d of a tx with %d outputs", out.Vout, len(tx.Outputs))
		}

		if c.isBridgeScript(tx.Outputs[out.Vout].PkScript) {
			total.Add(total, bitcointx.RunesToWei(out.Amount))
		}
	}

	if total.Sign() == 0 {
		return nil, nil //nolint:nilnil
	}

	if c.rune == nil {
		return nil, errors.New("runes at the bridge address of a chain without a rune")
	}

	return total, nil
}

// runeRefundAddress is the address of the first taproot input: runes are refunded to such an address only.
// A wallet that keeps runes at a taproot address may pay the fee from another one.
func runeRefundAddress(tx *indexer.Tx) string {
	for _, in := range tx.Inputs {
		if txscript.IsPayToTaproot(in.Prevout.PkScript) {
			return in.Prevout.Address
		}
	}

	return ""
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
// The bitcoin of a payment with runes has to cover the postage of the runes as well
// (bitcointx.ValidateRuneRefund), and its refund address has to be a taproot address.
//
// The refund address is the address of the first input as the node reported it (the indexer's
// prevout). It is trusted as such; a follow-up can derive it from the previous tx with
// sendtx.RefundScript.
func (c *classifier) refundOrIgnore(
	btcTx *core.BitcoinTx, tx *indexer.Tx, txHash, refundAddr string, cause error,
) (*core.BitcoinTx, outcome) {
	paid := c.paidToBridge(tx)

	value, err := common.SatsToWei(big.NewInt(paid))

	switch {
	case err != nil:
	case btcTx.Runes != nil:
		err = btcutils.ValidateRuneRefundTarget(c.config, c.r.appConfig, refundAddr, value, btcTx.Runes)
	default:
		err = btcutils.ValidateRefundTarget(c.config, refundAddr, value)
	}

	if err != nil {
		c.alert(btcTx.Runes != nil, telemetry.BitcoinAlertIgnoredPayment,
			"payment to the bridge address is neither bridged nor refundable, ignoring it",
			"txHash", txHash, "paidSats", paid, "paidRunesWei", btcTx.Runes, "cause", cause, "refundErr", err)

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

// bridgingMetadata is the request of a deposit: of runesWei of the rune when it is not nil, else of the
// bitcoin above the fees. The fees are bitcoin in both cases.
func (c *classifier) bridgingMetadata(
	deposit *sendtx.Deposit, runesWei *big.Int, refundAddr string,
) ([]byte, error) {
	note := deposit.Note

	receiver, err := receiverAddress(note.Receiver)
	if err != nil {
		return nil, err
	}

	amount, err := common.SatsToWei(big.NewInt(deposit.BridgedAmount))
	if err != nil {
		return nil, err
	}

	tokenID := c.currencyID

	if runesWei != nil {
		// one request bridges one token: bitcoin above the postage would be lost for the user
		if deposit.BridgedAmount != txbuilder.RunePostage {
			return nil, fmt.Errorf("a deposit of runes pays %d sat above the fees instead of the postage of %d sat",
				deposit.BridgedAmount, txbuilder.RunePostage)
		}

		amount, tokenID = runesWei, c.rune.TokenID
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
			TokenID: tokenID,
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
