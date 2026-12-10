package relayer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/big"
	"path/filepath"
	"strings"
	"sync"
	"time"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/Ethernal-Tech/apex-bridge/relayer/core"
	"github.com/Ethernal-Tech/apex-bridge/telemetry"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"
)

var (
	_ core.ChainOperations = (*BitcoinChainOperations)(nil)
	_ core.BalanceReporter = (*BitcoinChainOperations)(nil)
	_ io.Closer            = (*BitcoinChainOperations)(nil)
)

// balanceCacheTTL is how long GetRelayerBalance reuses its last answer. bitcoind's GetUtxos is a
// scantxoutset walk over the whole UTXO set (slow, one at a time, confirmed outputs only), so it
// must not run on every telemetry poll.
const balanceCacheTTL = 60 * time.Second

// assembleFunc is btcwallet.AssembleTxWitnessesWithReport; it is a field so that tests can
// check the guards around it.
type assembleFunc func(
	batch *btcwallet.Batch, witnesses []*btcwallet.BitcoinKeyWitness,
) (*wire.MsgTx, *btcwallet.AssembleReport, error)

// BitcoinChainOperations submits the batches Blade has confirmed to Bitcoin. Unlike on Cardano
// the relayer adds no signature: the transaction is assembled from the validators' witnesses.
// The relayer key only owns the UTXOs that pay for fee boosts (stuck-transaction routine).
type BitcoinChainOperations struct {
	chainID        string
	provider       provider.ITxProvider
	fallbacks      []provider.ITxProvider
	relayerAddress string
	store          *BitcoinSubmissionStore
	assemble       assembleFunc
	logger         hclog.Logger

	balanceMu  sync.Mutex
	balance    *big.Int
	balanceAt  time.Time
	balanceTTL time.Duration
	now        func() time.Time
}

// NewBitcoinChainOperations creates the operations of a Bitcoin chain from the chain config:
// the node (and fallback) providers, the relayer key and the submission store.
func NewBitcoinChainOperations(
	chainConfig core.ChainConfig, logger hclog.Logger,
) (*BitcoinChainOperations, error) {
	config, err := bitcointx.NewBitcoinChainConfig(chainConfig.ChainSpecific)
	if err != nil {
		return nil, err
	}

	network, err := config.ParsedNetwork()
	if err != nil {
		return nil, err
	}

	primary, err := newBitcoindProvider(config.NodeRPC, network, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to create tx provider: %w", err)
	}

	fallbacks := make([]provider.ITxProvider, 0, len(config.FallbackBroadcasters))

	for i, rpc := range config.FallbackBroadcasters {
		fb, err := newBitcoindProvider(rpc, network, logger)
		if err != nil {
			return nil, fmt.Errorf("failed to create fallback broadcaster %d: %w", i, err)
		}

		fallbacks = append(fallbacks, fb)
	}

	secretsManager, err := common.GetSecretsManager(
		chainConfig.RelayerDataDir, chainConfig.RelayerConfigPath, true)
	if err != nil {
		return nil, fmt.Errorf("failed to create secrets manager: %w", err)
	}

	key, err := bitcointx.LoadRelayerBitcoinKey(secretsManager, chainConfig.ChainID)
	if err != nil {
		return nil, fmt.Errorf("failed to load relayer bitcoin key: %w", err)
	}

	address, err := bitcointx.RelayerAddress(key, network)
	if err != nil {
		return nil, err
	}

	if chainConfig.DbsPath == "" {
		return nil, errors.New("bitcoin relayer needs a dbsPath for its submission store")
	}

	store, err := NewBitcoinSubmissionStore(
		filepath.Join(chainConfig.DbsPath, chainConfig.ChainID+"_bitcoin_relayer.db"), chainConfig.ChainID)
	if err != nil {
		return nil, err
	}

	return &BitcoinChainOperations{
		chainID:        chainConfig.ChainID,
		provider:       primary,
		fallbacks:      fallbacks,
		relayerAddress: address,
		store:          store,
		assemble:       btcwallet.AssembleTxWitnessesWithReport,
		logger:         logger,
		balanceTTL:     balanceCacheTTL,
		now:            time.Now,
	}, nil
}

// newBitcoindProvider creates a JSON-RPC client. Errors of the provider are already redacted;
// the endpoint is never logged other than through NodeRPC.String.
func newBitcoindProvider(
	rpc bitcointx.NodeRPC, network btccommon.Network, logger hclog.Logger,
) (provider.ITxProvider, error) {
	return provider.NewBitcoindClient(provider.BitcoindConfig{
		URL:        rpc.URL,
		User:       rpc.User,
		Password:   rpc.Password,
		CookieFile: rpc.CookieFile,
		Network:    network,
		Logger:     logger,
	})
}

// GetRelayerAddress implements core.BalanceReporter.
func (o *BitcoinChainOperations) GetRelayerAddress() string {
	return o.relayerAddress
}

// GetRelayerBalance implements core.BalanceReporter. It returns the sum of the relayer's UTXOs
// in wei (18 decimals, like the other chains). The answer is cached for balanceCacheTTL; on
// bitcoind it covers confirmed outputs only (scantxoutset).
func (o *BitcoinChainOperations) GetRelayerBalance(ctx context.Context) (*big.Int, error) {
	o.balanceMu.Lock()
	defer o.balanceMu.Unlock()

	if o.balance != nil && o.now().Sub(o.balanceAt) < o.balanceTTL {
		return new(big.Int).Set(o.balance), nil
	}

	utxos, err := o.provider.GetUtxos(ctx, o.relayerAddress)
	if err != nil {
		return nil, fmt.Errorf("failed to get relayer balance: %w", err)
	}

	var sats int64
	for _, u := range utxos {
		sats += u.Value
	}

	wei, err := common.SatsToWei(big.NewInt(sats))
	if err != nil {
		return nil, err
	}

	o.balance, o.balanceAt = wei, o.now()

	return new(big.Int).Set(wei), nil
}

// Close releases the submission store.
func (o *BitcoinChainOperations) Close() error {
	return o.store.Close()
}

// SendTx implements core.ChainOperations.
func (o *BitcoinChainOperations) SendTx(
	ctx context.Context, _ eth.IBridgeSmartContract, data *eth.ConfirmedBatch,
) error {
	o.logger.Debug("confirmed batch - sending tx", "batchID", data.ID)

	if len(data.Signatures) != len(data.FeeSignatures) {
		return fmt.Errorf("wrong number of signatures: %d, %d", len(data.Signatures), len(data.FeeSignatures))
	}

	batch, err := btcwallet.DecodeBatch(data.RawTransaction)
	if err != nil {
		return fmt.Errorf("failed to decode batch record: %w", err)
	}

	witnesses := o.decodeWitnesses(data)

	signed, err := o.assembleChecked(batch, witnesses, batch.TxHash(), o.assemble)
	if err != nil {
		return fmt.Errorf("failed to assemble batch tx: %w", err)
	}

	submission := &BitcoinSubmission{BatchID: data.ID, TxID: signed.TxHash().String()}

	if submission.RawTx, err = serializeTx(signed); err != nil {
		return err
	}

	if batch.Cancel != nil {
		// cancel_b is a safety net for the stuck-tx routine. Every valid witness covers b and
		// cancel_b, so it cannot fail where b succeeded in practice; it must not hold back the
		// payout if it does.
		cancel, report, cancelErr := btcwallet.AssembleCancelWitnessesWithReport(batch, witnesses)
		if cancelErr == nil {
			submission.CancelRawTx, cancelErr = serializeTx(cancel)
		}

		if cancelErr != nil {
			telemetry.UpdateRelayerBitcoinCancelAssemblyFailed(o.chainID)
			o.logger.Error("confirmed batch - cancel_b was not assembled", "batchID", data.ID,
				"err", cancelErr, "skipped", skippedCount(report))
		}
	}

	// The record is written before the broadcast, so a crash after a successful broadcast
	// keeps the first H_submit (the store keeps the stored one for the same batch tx).
	// The height read here is never above the real one, so a boost is at most a block early.
	if height, ok := o.tipHeight(ctx); ok {
		submission.HSubmit = height
	}

	if err := o.store.Put(submission); err != nil {
		return fmt.Errorf("failed to store submission: %w", err)
	}

	outcome, err := o.broadcast(ctx, signed)
	submission.Conflict = outcome.conflict

	if err != nil {
		// the record stays (Accepted false) for the stuck-tx routine
		if storeErr := o.store.Put(submission); storeErr != nil {
			o.logger.Error("confirmed batch - failed to store submission", "batchID", data.ID, "err", storeErr)
		}

		return err
	}

	submission.Accepted = true

	// no node answered the tip before the broadcast: take it now, else keep what is stored
	if submission.HSubmit == 0 {
		if height, ok := o.tipHeight(ctx); ok {
			submission.HSubmit = height
		}
	}

	if err := o.store.Put(submission); err != nil {
		return fmt.Errorf("failed to store submission: %w", err)
	}

	stored, err := o.store.Get()
	if err != nil {
		return err
	}

	o.logger.Info("confirmed batch - tx submitted", "batchID", data.ID, "txid", submission.TxID,
		"hSubmit", stored.HSubmit, "acceptedBy", outcome.acceptedBy)

	return nil
}

// providers returns the node first, then the fallback broadcasters.
func (o *BitcoinChainOperations) providers() []provider.ITxProvider {
	return append([]provider.ITxProvider{o.provider}, o.fallbacks...)
}

// tipHeight returns the height of the node's tip, or of the first fallback that answers when the
// node does not. ok is false when none does; that is not an error, the broadcast goes on.
func (o *BitcoinChainOperations) tipHeight(ctx context.Context) (height int64, ok bool) {
	for i, p := range o.providers() {
		tip, err := p.GetTip(ctx)
		if err == nil {
			return tip.Height, true
		}

		o.logger.Warn("confirmed batch - tip not available", "provider", i, "err", err)
	}

	return 0, false
}

// decodeWitnesses collects every non-empty witness of both arrays. A blob that does not decode
// is dropped: it can only be garbage (Blade verifies witnesses), and the assembly decides
// whether enough valid ones remain. The order does not matter, signatures are attributed by the
// public key inside each witness.
func (o *BitcoinChainOperations) decodeWitnesses(data *eth.ConfirmedBatch) []*btcwallet.BitcoinKeyWitness {
	witnesses := make([]*btcwallet.BitcoinKeyWitness, 0, len(data.Signatures)+len(data.FeeSignatures))
	dropped := 0

	for _, group := range [][][]byte{data.Signatures, data.FeeSignatures} {
		for _, blob := range group {
			if len(blob) == 0 {
				continue
			}

			w, err := btcwallet.DecodeBitcoinKeyWitness(blob)
			if err != nil {
				dropped++

				continue
			}

			witnesses = append(witnesses, w)
		}
	}

	if dropped > 0 {
		o.logger.Warn("confirmed batch - undecodable witnesses dropped", "batchID", data.ID, "count", dropped)
	}

	return witnesses
}

// assembleChecked assembles b and checks that the result is the transaction of the batch (its
// txid must be the one the validators signed). This is defence in depth against a bug in the
// library: the real binding of a signature to the batch is the per-signature verification of the
// assembly against the sighash computed from the record, and Blade has verified every witness
// against the same record.
func (o *BitcoinChainOperations) assembleChecked(
	batch *btcwallet.Batch, witnesses []*btcwallet.BitcoinKeyWitness, want chainhash.Hash, assemble assembleFunc,
) (*wire.MsgTx, error) {
	signed, report, err := assemble(batch, witnesses)
	if err != nil {
		if report != nil && len(report.Skipped) > 0 {
			o.logger.Warn("confirmed batch - witness entries skipped", "count", len(report.Skipped))
		}

		return nil, err
	}

	if signed == nil || signed.TxHash() != want {
		return nil, errors.New("assembled transaction is not the batch transaction")
	}

	if n := skippedCount(report); n > 0 {
		o.logger.Warn("confirmed batch - witness entries skipped", "count", n)
	}

	return signed, nil
}

func skippedCount(report *btcwallet.AssembleReport) int {
	if report == nil {
		return 0
	}

	return len(report.Skipped)
}

type broadcastOutcome struct {
	// acceptedBy is the index of the broadcaster that took the tx (0 is the node), -1 if none did.
	acceptedBy int
	// conflict is set when some broadcaster said that the inputs are missing or spent.
	conflict bool
}

// broadcast sends tx through the node and then the fallback broadcasters, until one takes it.
// "Already known" and "already in chain" count as success, from any broadcaster: the tx is on
// the network. The accepting broadcaster is logged.
//
// "Inputs missing or spent" is NOT success (ADR-6, agent/05 section 4.1, 6.4). It is either a
// real conflict, in which case the oracle files a batch failure claim and Blade replaces the
// confirmed batch, so retrying the old one costs one failed RPC per poll, or a false one (a node
// that lags behind, a fallback that lies, a timeout of the node followed by a fallback's
// answer), which must never end the batch. So it is an error, it is counted in telemetry and
// logged at Error level, and the next broadcaster is still tried.
func (o *BitcoinChainOperations) broadcast(ctx context.Context, tx *wire.MsgTx) (broadcastOutcome, error) {
	outcome := broadcastOutcome{acceptedBy: -1}
	txid := tx.TxHash().String()

	var errs []error

	for i, p := range o.providers() {
		_, err := p.Broadcast(ctx, tx)

		switch {
		case err == nil:
			o.logger.Info("confirmed batch - tx accepted", "txid", txid, "broadcaster", i)

			outcome.acceptedBy = i

			return outcome, nil
		case errors.Is(err, provider.ErrAlreadyKnown), errors.Is(err, provider.ErrAlreadyInChain):
			o.logger.Info("confirmed batch - tx already known to the node", "txid", txid, "broadcaster", i)

			outcome.acceptedBy = i

			return outcome, nil
		case errors.Is(err, provider.ErrMissingInputs):
			outcome.conflict = true

			o.logger.Error("confirmed batch - inputs missing or spent, the batch conflicts with another tx",
				"txid", txid, "broadcaster", i, "err", err)

			errs = append(errs, err)
		default:
			o.logger.Warn("confirmed batch - broadcast failed", "txid", txid, "broadcaster", i,
				"reason", rejectionReason(err), "err", err)

			errs = append(errs, err)
		}
	}

	if outcome.conflict {
		telemetry.UpdateRelayerBitcoinConflict(o.chainID)

		return outcome, fmt.Errorf("batch tx %s: inputs missing or spent, conflict with another transaction: %w",
			txid, errors.Join(errs...))
	}

	return outcome, fmt.Errorf("failed to broadcast batch tx: %w", errors.Join(errs...))
}

// rejectionReason names why a node refused a transaction, from the message of its error, for
// the log. The provider may have redacted the message, then the reason is unknown.
func rejectionReason(err error) string {
	msg := strings.ToLower(err.Error())

	switch {
	case strings.Contains(msg, "mempool-conflict"):
		return "mempool conflict: an input is spent by another transaction in the mempool"
	case strings.Contains(msg, "fee"):
		return "fee too low"
	case errors.Is(err, provider.ErrRejected):
		return "rejected by node policy"
	default:
		return "unknown"
	}
}
