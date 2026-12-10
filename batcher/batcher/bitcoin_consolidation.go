package batcher

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/wire/v2"
)

const (
	// a consolidation pays no receiver: one bridging change and one fee change
	consolidationOutputs = 2
	satsPerKvBPerSat     = 1000
	percent              = 100
)

// buildConsolidation builds a batch that moves the bridging UTXOs into one: the largest ones, as
// many as one batch can spend (the TRUC size limit, and MaxInputsPerBatch when it is set), go to a
// single bridging change output. It is the way out when the payout cannot be funded within the
// input cap: the next payout finds the merged coin.
//
// The bridging address loses nothing (the change is exactly the sum of the inputs, so ChainTokens
// stays exact) and the network fee comes only from the fee inputs, as in every batch. cancel_b is
// built and signed with it. The transaction is built from the same parameters as a payout, so it
// is as deterministic.
func (bco *BitcoinChainOperations) buildConsolidation(
	p txbuilder.BatchParams, required provider.Utxo, otherFees []provider.Utxo,
) (*btcwallet.Batch, error) {
	if len(p.BridgingUtxos) < 2 {
		return nil, fmt.Errorf("%w: %d", errBitcoinNothingToConsolidate, len(p.BridgingUtxos))
	}

	// largest first: they are what the next payout needs; ties by outpoint
	candidates := slices.Clone(p.BridgingUtxos)
	slices.SortFunc(candidates, func(a, b provider.Utxo) int {
		if c := cmp.Compare(b.Value, a.Value); c != 0 {
			return c
		}

		return compareOutPoints(a.OutPoint, b.OutPoint)
	})

	// the fee input every version of the batch must spend comes first (see GenerateBatchTransaction)
	fees := append([]provider.Utxo{required}, otherFees...)

	maxFee := min(max(p.MaxFeeUtxoCount, 1), len(fees))

	var poolErr error

	for nFee := 1; nFee <= maxFee; nFee++ {
		limit := bco.consolidationInputLimit(p, nFee)

		// a batch that is too large once signed is retried with fewer inputs
		for count := min(limit, len(candidates)); count >= 2; count-- {
			batch, err := assembleConsolidation(p, candidates[:count], fees[:nFee])
			if err == nil {
				return batch, nil
			}

			if errors.Is(err, txbuilder.ErrFeePoolInsufficient) {
				poolErr = err

				break
			}

			if !errors.Is(err, btcwallet.ErrInvalidBatch) {
				return nil, err
			}
		}
	}

	if poolErr != nil {
		return nil, poolErr
	}

	return nil, fmt.Errorf("%w: the inputs do not fit one batch", errBitcoinNothingToConsolidate)
}

// consolidationInputLimit is how many bridging inputs a consolidation may try: the TRUC size
// bound (with the fee inputs taking their share), the signature limit of a witness and the
// configured maximum. assembleConsolidation measures the real size and has the final say.
func (bco *BitcoinChainOperations) consolidationInputLimit(p txbuilder.BatchParams, feeInputs int) int {
	feeWU, bridgeWU := txbuilder.InputWeight(p.Fee), txbuilder.InputWeight(p.Bridge)
	reserved := (feeInputs*feeWU + bridgeWU - 1) / bridgeWU // the fee inputs, in bridging inputs

	limit := min(txbuilder.MaxInputsPerBatch(consolidationOutputs, p.Bridge)-reserved, btcwallet.MaxWitnessSignatures)
	if bco.config.MaxInputsPerBatch > 0 {
		limit = min(limit, bco.config.MaxInputsPerBatch)
	}

	return limit
}

// assembleConsolidation builds b and cancel_b for the chosen inputs. As in the payout builder, the
// signed size does not depend on the values of the outputs, so one measurement of a draft whose fee
// change pays no fee fixes the fee.
func assembleConsolidation(
	p txbuilder.BatchParams, bridgingIns, feeIns []provider.Utxo,
) (*btcwallet.Batch, error) {
	var bridgingIn, feeIn int64

	for _, u := range bridgingIns {
		bridgingIn += u.Value
	}

	for _, u := range feeIns {
		feeIn += u.Value
	}

	if dust := txbuilder.DustThreshold(p.Bridge.PkScript()); bridgingIn < dust {
		return nil, fmt.Errorf("%w: the bridging inputs hold %d sat, below the dust limit of %d sat",
			txbuilder.ErrInsufficientFunds, bridgingIn, dust)
	}

	feeDust := txbuilder.DustThreshold(p.Fee.PkScript())
	if feeIn < txbuilder.AnchorValue+feeDust {
		return nil, fmt.Errorf("%w: %d sat of fee inputs do not cover the anchor and a fee change",
			txbuilder.ErrFeePoolInsufficient, feeIn)
	}

	batch := &btcwallet.Batch{Tx: wire.NewMsgTx(btcwallet.BatchTxVersion), Bridge: p.Bridge, Fee: p.Fee}
	batch.Tx.LockTime = p.Height

	for _, group := range []struct {
		utxos []provider.Utxo
		group btcwallet.InputGroup
	}{{sortedUtxos(bridgingIns), btcwallet.GroupBridging}, {sortedUtxos(feeIns), btcwallet.GroupFee}} {
		for _, u := range group.utxos {
			in := wire.NewTxIn(&u.OutPoint, nil, nil)
			in.Sequence = txbuilder.BatchSequence

			batch.Tx.AddTxIn(in)
			batch.Amounts = append(batch.Amounts, u.Value)
			batch.Groups = append(batch.Groups, group.group)
		}
	}

	batch.Tx.AddTxOut(wire.NewTxOut(bridgingIn, p.Bridge.PkScript()))

	feeChangeIndex := len(batch.Tx.TxOut)

	batch.Tx.AddTxOut(wire.NewTxOut(feeIn-txbuilder.AnchorValue, p.Fee.PkScript()))
	batch.Tx.AddTxOut(wire.NewTxOut(txbuilder.AnchorValue, txbuilder.AnchorScript()))
	batch.Tx.AddTxOut(wire.NewTxOut(0, txbuilder.BatchTagScript(p.BatchID)))

	vsize, _, err := batch.SignedVSize()
	if err != nil {
		return nil, fmt.Errorf("measure consolidation: %w", err)
	}

	fee := batchFee(vsize, p)

	if feeIn-txbuilder.AnchorValue-fee < feeDust {
		return nil, fmt.Errorf("%w: a fee of %d sat leaves %d sat of the fee inputs",
			txbuilder.ErrFeePoolInsufficient, fee, feeIn)
	}

	batch.Tx.TxOut[feeChangeIndex].Value = feeIn - txbuilder.AnchorValue - fee

	cancel, err := txbuilder.BuildCancel(batch, txbuilder.CancelParams{
		BatchID:                p.BatchID,
		SigningHeight:          p.SigningHeight,
		CancelAfterBlocks:      p.CancelAfterBlocks,
		BaseFeeRate:            p.BaseFeeRate,
		MinRelayFee:            p.MinRelayFee,
		CancelFeeMultiplierPct: p.CancelFeeMultiplierPct,
		IncrementalRelayFee:    p.IncrementalRelayFee,
	})
	if err != nil {
		return nil, err
	}

	batch.Cancel = cancel

	if err := batch.Validate(); err != nil {
		return nil, fmt.Errorf("validate consolidation: %w", err)
	}

	return batch, nil
}

// batchFee is the fee of a batch of the given signed vsize: ceil(vsize x base rate x multiplier), at
// least the minimum relay fee. It is the formula of txbuilder.BuildBatch, kept equal by a test.
func batchFee(vsize int, p txbuilder.BatchParams) int64 {
	return max(
		ceilDiv(int64(vsize)*p.BaseFeeRate*p.BatchFeeMultiplierPct, satsPerKvBPerSat*percent),
		ceilDiv(int64(vsize)*p.MinRelayFee, satsPerKvBPerSat),
	)
}

// ceilDiv is ceil(a / b) for a >= 0, b > 0.
func ceilDiv(a, b int64) int64 {
	return (a + b - 1) / b
}

func sortedUtxos(in []provider.Utxo) []provider.Utxo {
	out := slices.Clone(in)
	slices.SortFunc(out, func(a, b provider.Utxo) int { return compareOutPoints(a.OutPoint, b.OutPoint) })

	return out
}

// compareOutPoints orders outpoints as the library does: by the txid as displayed (the bytes of
// the hash, reversed), then by index.
func compareOutPoints(a, b wire.OutPoint) int {
	for i := len(a.Hash) - 1; i >= 0; i-- {
		if c := cmp.Compare(a.Hash[i], b.Hash[i]); c != 0 {
			return c
		}
	}

	return cmp.Compare(a.Index, b.Index)
}
