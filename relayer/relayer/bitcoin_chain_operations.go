package relayer

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"path/filepath"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/Ethernal-Tech/apex-bridge/relayer/core"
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
)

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
// in wei (18 decimals, like the other chains).
func (o *BitcoinChainOperations) GetRelayerBalance(ctx context.Context) (*big.Int, error) {
	utxos, err := o.provider.GetUtxos(ctx, o.relayerAddress)
	if err != nil {
		return nil, fmt.Errorf("failed to get relayer balance: %w", err)
	}

	var sats int64
	for _, u := range utxos {
		sats += u.Value
	}

	return common.SatsToWei(big.NewInt(sats))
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
			o.logger.Error("confirmed batch - cancel_b was not assembled", "batchID", data.ID,
				"err", cancelErr, "skipped", skippedCount(report))
		}
	}

	tip, err := o.provider.GetTip(ctx)
	if err != nil {
		return fmt.Errorf("failed to get tip: %w", err)
	}

	submission.HSubmit = tip.Height

	submission.Conflict, err = o.broadcast(ctx, signed)
	if err != nil {
		return err
	}

	if err := o.store.Put(submission); err != nil {
		return fmt.Errorf("failed to store submission: %w", err)
	}

	o.logger.Info("confirmed batch - tx submitted", "batchID", data.ID, "txid", submission.TxID,
		"hSubmit", submission.HSubmit, "conflict", submission.Conflict)

	return nil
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

// assembleChecked assembles b and checks that the result is the transaction of the batch: its
// txid must be the one the validators signed.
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

// broadcast sends tx through the node and then the fallback broadcasters, until one takes it.
// "Already known" and "already in chain" are success. When no one accepts it and some node says
// that the inputs are missing or spent, the batch conflicts with another transaction: that is
// logged, reported as conflict and not as an error, the oracle decides what it means.
func (o *BitcoinChainOperations) broadcast(ctx context.Context, tx *wire.MsgTx) (conflict bool, err error) {
	providers := append([]provider.ITxProvider{o.provider}, o.fallbacks...)

	var errs []error

	for i, p := range providers {
		_, err := p.Broadcast(ctx, tx)

		switch {
		case err == nil:
			return false, nil
		case errors.Is(err, provider.ErrAlreadyKnown), errors.Is(err, provider.ErrAlreadyInChain):
			o.logger.Info("confirmed batch - tx already known to the node", "txid", tx.TxHash().String(), "broadcaster", i)

			return false, nil
		case errors.Is(err, provider.ErrMissingInputs):
			conflict = true

			o.logger.Warn("confirmed batch - inputs missing or spent, the batch conflicts with another tx",
				"txid", tx.TxHash().String(), "broadcaster", i, "err", err)
		default:
			o.logger.Warn("confirmed batch - broadcast failed", "broadcaster", i, "err", err)

			errs = append(errs, err)
		}
	}

	if conflict {
		return true, nil
	}

	return false, fmt.Errorf("failed to broadcast batch tx: %w", errors.Join(errs...))
}
