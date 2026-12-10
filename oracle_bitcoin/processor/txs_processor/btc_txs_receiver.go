package processor

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	btcutils "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/utils"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_common/utils"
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
	// outcomeDeferred: the tx cannot be classified yet; it stays in the indexer outbox.
	outcomeDeferred
)

type BtcTxsReceiverImpl struct {
	appConfig                   *oCore.AppConfig
	db                          core.BitcoinTxsProcessorDB
	txProcessors                *txProcessorsCollection
	bridgingRequestStateUpdater common.BridgingRequestStateUpdater
	logger                      hclog.Logger
}

var _ core.BitcoinTxsReceiver = (*BtcTxsReceiverImpl)(nil)

func NewBtcTxsReceiver(
	appConfig *oCore.AppConfig,
	db core.BitcoinTxsProcessorDB,
	txProcessors *txProcessorsCollection,
	bridgingRequestStateUpdater common.BridgingRequestStateUpdater,
	logger hclog.Logger,
) *BtcTxsReceiverImpl {
	return &BtcTxsReceiverImpl{
		appConfig:                   appConfig,
		db:                          db,
		txProcessors:                txProcessors,
		bridgingRequestStateUpdater: bridgingRequestStateUpdater,
		logger:                      logger,
	}
}

// classifier holds what classifying the txs of one chain needs.
type classifier struct {
	chainID       string
	converter     *common.ChainIDConverter
	config        *oCore.BitcoinChainConfig
	currencyID    uint16
	bridgeScripts [][]byte
	expectedTxs   []*core.BridgeExpectedBitcoinTx
}

// NewUnprocessedTxs classifies the confirmed txs of the indexer outbox:
//   - a spend of bridge UTXOs is a batch execution when its txid is the one of an expected batch
//     and it carries the batch tag (SKYB, batch id) of that batch; any other spend is a critical
//     alert (it needs a quorum of validators), and a tagged one for a batch not known yet is left
//     in the outbox;
//   - a tx that pays the bridge address with a valid SKY note is a deposit (bridge) or a hot
//     wallet increment (fund);
//   - a tx that pays the bridge address without a valid note is refunded when the paid amount
//     covers the minimum fee and the first input can take the refund, else it is ignored with an
//     alert.
//
// It returns the txs that may be marked processed in the outbox.
func (r *BtcTxsReceiverImpl) NewUnprocessedTxs(originChainID string, txs []*indexer.Tx) ([]*indexer.Tx, error) {
	cl, err := r.newClassifier(originChainID)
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
		btcTx, result := cl.classify(r.logger, tx)

		switch result {
		case outcomeDeferred:
			continue
		case outcomeIgnored:
			processedTxs = append(processedTxs, btcTx.ToProcessedBitcoinTx(false))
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

func (r *BtcTxsReceiverImpl) newClassifier(originChainID string) (*classifier, error) {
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

	expectedTxs, err := r.db.GetAllExpectedTxs(originChainID, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to get expected txs: %w", err)
	}

	return &classifier{
		chainID:       originChainID,
		converter:     r.appConfig.ChainIDConverter,
		config:        config,
		currencyID:    currencyID,
		bridgeScripts: bridgeScripts,
		expectedTxs:   expectedTxs,
	}, nil
}

func (c *classifier) isBridgeScript(script []byte) bool {
	for _, s := range c.bridgeScripts {
		if bytes.Equal(s, script) {
			return true
		}
	}

	return false
}

func (c *classifier) classify(logger hclog.Logger, tx *indexer.Tx) (*core.BitcoinTx, outcome) {
	btcTx := &core.BitcoinTx{
		OriginChainID: c.chainID,
		Height:        uint64(tx.Height), //nolint:gosec // heights are not negative
		BlockHash:     tx.BlockHash,
		TxID:          tx.TxID,
	}
	txHash := common.BitcoinTxHashBytesToString(tx.TxID[:])

	if tx.Coinbase {
		return btcTx, outcomeIgnored
	}

	spendsBridge := false

	for _, in := range tx.Inputs {
		if in.Prevout != nil && c.isBridgeScript(in.Prevout.PkScript) {
			spendsBridge = true

			break
		}
	}

	if spendsBridge {
		return c.classifyBridgeSpend(logger, btcTx, tx, txHash)
	}

	var paid int64

	for _, out := range tx.Outputs {
		if c.isBridgeScript(out.PkScript) {
			paid += out.Value
		}
	}

	if paid == 0 {
		// does not touch the bridge address (it pays the fee address, for example)
		logger.Debug("Tx does not pay the bridge address", "txHash", txHash)

		return btcTx, outcomeIgnored
	}

	return c.classifyPayment(logger, btcTx, tx, txHash)
}

func (c *classifier) classifyBridgeSpend(
	logger hclog.Logger, btcTx *core.BitcoinTx, tx *indexer.Tx, txHash string,
) (*core.BitcoinTx, outcome) {
	var (
		tagged  bool
		batchID uint64
	)

	for _, out := range tx.Outputs {
		if id, ok := txbuilder.ParseBatchTag(out.PkScript); ok {
			if tagged {
				tagged = false // two tags: not a batch

				break
			}

			tagged, batchID = true, id
		}
	}

	if tagged {
		known := false

		for _, expected := range c.expectedTxs {
			metadata, err := core.UnmarshalBtcMetadata[core.BatchExecutedBtcMetadata](expected.Metadata)
			if err != nil {
				continue
			}

			if expected.Hash == tx.TxID && metadata.BatchNonceID == batchID &&
				metadata.BridgingTxType == common.BridgingTxTypeBatchExecution {
				btcTx.Metadata = expected.Metadata
				btcTx.InnerActionHash = tx.TxID

				return btcTx, outcomeRelevant
			}

			if expected.Hash == tx.TxID || metadata.BatchNonceID == batchID {
				known = true
			}
		}

		if !known {
			// the bridge may not have told this oracle about the batch yet: look at the tx again
			logger.Warn("Spend of bridge UTXOs with a batch tag of a batch that is not in flight (yet)",
				"txHash", txHash, "batchId", batchID)

			return btcTx, outcomeDeferred
		}
	}

	logger.Error("CRITICAL ALERT: unknown spend of bridge UTXOs. It needs a quorum of validators, "+
		"the bridge keys may be compromised",
		"alert", "critical", "chainID", c.chainID, "txHash", txHash, "height", tx.Height,
		"batchTagged", tagged, "batchId", batchID)

	return btcTx, outcomeIgnored
}

// classifyPayment handles a tx that pays the bridge address and spends none of its UTXOs.
func (c *classifier) classifyPayment(
	logger hclog.Logger, btcTx *core.BitcoinTx, tx *indexer.Tx, txHash string,
) (*core.BitcoinTx, outcome) {
	first := tx.Inputs[0].Prevout
	if first == nil {
		logger.Error("ALERT: payment to the bridge address without the prevout of the first input",
			"alert", "payment-ignored", "chainID", c.chainID, "txHash", txHash)

		return btcTx, outcomeIgnored
	}

	refundAddr := ""
	if sendtx.IsStandardRefundScript(first.PkScript) {
		refundAddr = first.Address
	}

	deposit, err := sendtx.ParseDeposit(toWireTx(tx), c.bridgeScripts, first.PkScript)
	if err != nil {
		logger.Warn("Payment to the bridge address without a valid SKY note", "txHash", txHash, "err", err)

		return c.refundOrIgnore(logger, btcTx, tx, txHash, refundAddr, err)
	}

	value, err := common.SatsToWei(big.NewInt(deposit.Value))
	if err != nil {
		logger.Error("ALERT: deposit value out of range", "alert", "payment-ignored",
			"chainID", c.chainID, "txHash", txHash, "err", err)

		return btcTx, outcomeIgnored
	}

	btcTx.Value = value

	if deposit.Note.Type == sendtx.TypeFund {
		return btcTx, outcomeRelevant
	}

	metadata, err := c.bridgingMetadata(deposit, refundAddr)
	if err != nil {
		logger.Warn("Failed to build the bridging metadata of a deposit", "txHash", txHash, "err", err)

		return c.refundOrIgnore(logger, btcTx, tx, txHash, refundAddr, err)
	}

	btcTx.Metadata = metadata

	return btcTx, outcomeRelevant
}

// refundOrIgnore makes a refund request of a payment that cannot be bridged. The refund needs the
// paid amount to cover the minimum bridging fee and a refund address that is a standard script
// with a refund above the dust limit; without them the funds stay in the bridge address as
// unaccounted liquidity (an admin can defund) and an alert is raised.
func (c *classifier) refundOrIgnore(
	logger hclog.Logger, btcTx *core.BitcoinTx, tx *indexer.Tx, txHash, refundAddr string, cause error,
) (*core.BitcoinTx, outcome) {
	var paid int64

	for _, out := range tx.Outputs {
		if c.isBridgeScript(out.PkScript) {
			paid += out.Value
		}
	}

	value, err := common.SatsToWei(big.NewInt(paid))
	if err == nil {
		err = btcutils.ValidateRefundTarget(c.config, refundAddr, value)
	}

	if err != nil {
		logger.Error("ALERT: payment to the bridge address is neither bridged nor refundable, ignoring it",
			"alert", "payment-ignored", "chainID", c.chainID, "txHash", txHash, "paidSats", paid,
			"cause", cause, "refundErr", err)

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
			// not a Cardano address: keep the bytes, no destination accepts this form
			return "0x" + hex.EncodeToString(receiver.Bytes), nil //nolint:nilerr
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
