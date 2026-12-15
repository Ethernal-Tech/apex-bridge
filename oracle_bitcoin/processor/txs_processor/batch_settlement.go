package processor

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"maps"

	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/wire/v2"
)

// Batch settlement on Bitcoin (ADR-6). A Bitcoin transaction never expires, so a batch never fails
// because a height was reached or time passed. It settles only on a confirmed tx (the indexer hands
// a tx over at depth >= ConfirmationBlockCount) that is b, or that spends the REQUIRED FEE INPUT F
// of b: the fee input every version of b and every cancel of it spends, so at most one of them
// can ever confirm (the batcher builds them so, see requiredFeeInput). Once F is spent, no version
// and no cancel of b can confirm any more. Until then the batch stays IN_PROGRESS on the bridge.
//
// SAFETY INVARIANT: every tx the receiver sees is confirmed at depth >= ConfirmationBlockCount (the
// block indexer stores and hands over a block only at that depth), and a reorg deeper than that is
// fatal to the indexer (DeepReorgFatal, set by the observer). Neither may be weakened for Bitcoin.
// A fatal indexer error stops the whole oracle (AD-1307): no claim is submitted and no pass is
// persisted after it, and after a restart nothing is handed over or processed until every indexer
// has synced cleanly with its node, which finds a persisting deep reorg again. A settlement stored
// before a deep reorg is claimed only while the indexer's current view confirms its tx at the stored
// height (checkTxConfirmed in the state processor): whose block was replaced, it makes no claim and
// settles no expected tx until the indexer confirms it again. A claim already submitted before the
// reorg cannot be taken back by the oracle; an operator has to step in.

// settlement is how a confirmed tx relates to a batch the bridge has in flight.
type settlement int

const (
	// notSettlement: the tx is not b and spends no input of b.
	notSettlement settlement = iota
	// settledExecuted: b, or a version of b (SKYB of its id, the same receivers) that spends F, or
	// any tx that spends F and pays exactly b's receivers (tagged or not): they are paid, and no
	// other version of b can confirm. BatchExecutedClaim.
	settledExecuted
	// settledCancelled: cancel_b, or a cancel of a version (SKYC of its id, no receivers) that
	// spends F. BatchExecutionFailedClaim.
	settledCancelled
	// settledForeign: a tx that spends F and is neither a version nor a cancel of b. It needs a
	// quorum of the fee keys. b can never confirm any more, so it failed: BatchExecutionFailedClaim
	// and a critical alert.
	settledForeign
	// foreignOverlap: as settledForeign, but the tx pays some of b's receivers, not exactly all of
	// them. A failure claim would queue those payouts again and pay them twice, an execution claim
	// would leave the others unpaid: critical alert, no claim, the batch stays in flight. No admin
	// action on the contracts closes such a batch today, so Bitcoin batching for the chain stops
	// until a contract upgrade. It needs a compromised quorum of the fee keys.
	foreignOverlap
	// inputConflict: the tx spends inputs of b but not F. A version of b that does not spend those
	// inputs may still confirm, so this proves nothing: critical alert only.
	inputConflict
	// unknownRequired: a tx that spends a fee input of b while F is unknown, tagged or not (other than
	// b and cancel_b by txid). Whether it spends F cannot be told: it settles nothing yet and is
	// deferred, to be classified again once F is known.
	unknownRequired
)

func (s settlement) String() string {
	switch s {
	case notSettlement:
		return "none"
	case settledExecuted:
		return "executed"
	case settledCancelled:
		return "cancelled"
	case settledForeign:
		return "foreign spend of the required fee input"
	case foreignOverlap:
		return "foreign spend of the required fee input that pays a receiver of the batch"
	case inputConflict:
		return "spend of other inputs of the batch"
	case unknownRequired:
		return "spend of a fee input of the batch while its required fee input is unknown"
	default:
		return fmt.Sprintf("settlement(%d)", int(s))
	}
}

// inFlightBatch is a batch the bridge has in flight, with its decoded record. batch is nil for an
// expected tx stored without its record: such a batch is recognised by its txid only.
type inFlightBatch struct {
	expected *core.BridgeExpectedBitcoinTx
	batch    *wallet.Batch
	id       uint64
	// required is F, nil when it cannot be told (see requiredFeeInput); resolved tells it was looked for.
	required *wire.OutPoint
	resolved bool
}

// newInFlightBatch decodes the metadata and the record of an expected tx. When the record does not
// decode or is another batch, it returns the batch with its id and without the record, and the error.
func newInFlightBatch(expected *core.BridgeExpectedBitcoinTx) (*inFlightBatch, error) {
	metadata, err := core.UnmarshalBtcMetadata[core.BatchExecutedBtcMetadata](expected.Metadata)
	if err != nil {
		return nil, fmt.Errorf("metadata of expected tx %x: %w", expected.Hash, err)
	}

	result := &inFlightBatch{expected: expected, id: metadata.BatchNonceID}

	if len(expected.Record) == 0 {
		return result, nil
	}

	batch, err := wallet.DecodeBatch(expected.Record)
	if err != nil {
		return result, fmt.Errorf("record of expected tx %x: %w", expected.Hash, err)
	}

	if core.Hash(batch.TxHash()) != expected.Hash {
		return result, fmt.Errorf("record of expected tx %x is batch %s", expected.Hash, batch.TxHash())
	}

	result.batch = batch

	return result, nil
}

// touchedBy reports whether tx is b or spends an input of b.
func (b *inFlightBatch) touchedBy(tx *indexer.Tx) bool {
	return tx.TxID == b.expected.Hash || (b.batch != nil && spendsAnyInput(tx, b.batch.Tx.TxIn))
}

// requiredFeeInput tells which fee input of the record is F, the way the batcher chooses it
// (requiredFeeInput on the Bitcoin batcher):
//   - a record with one fee input: that one, as every version spends F;
//   - batch N > 1: the fee change of the tx that settled batch N-1 (a version or a cancel of it). It is
//     the only fee output of that tx, so F is the fee input whose tx carries the SKYB or SKYC tag of
//     N-1;
//   - batch 1: the oldest confirmed non-coinbase fee UTXO, by (height, txid as displayed, vout). F is
//     the oldest of all fee UTXOs, so it is the oldest of the record's fee inputs too.
//
// It returns nil when F cannot be told (a tx is not in the indexer store, or no input matches, or
// two match). A nil F is safe: only liveness is lost. With F unknown only b and cancel_b, matched by
// their exact txids, settle the batch. Any other tx that spends a fee input of b, tagged or not, is
// deferred (unknownRequired) and classified again once F is known: that input may be F, and the fee
// inputs besides F (top-ups) may differ between versions, so a version that spends only a top-up does
// not exclude one that spends F and pays the same receivers again. Meanwhile it holds the confirmed
// blocks of the chain (block_waits_for_tx). A spend of bridging inputs only fails nothing
// (inputConflict, an alert). The batch stays IN_PROGRESS, which never pays anyone twice.
func requiredFeeInput(b *wallet.Batch, id uint64, lookup core.TxLookup) (*wire.OutPoint, error) {
	var fees []wire.OutPoint

	for i, in := range b.Tx.TxIn {
		if b.Groups[i] == wallet.GroupFee {
			fees = append(fees, in.PreviousOutPoint)
		}
	}

	if len(fees) == 1 {
		return &fees[0], nil
	}

	if lookup == nil || len(fees) == 0 {
		return nil, nil
	}

	creators := make([]*indexer.Tx, len(fees))

	for i, op := range fees {
		tx, err := lookup.GetTx(op.Hash)
		if errors.Is(err, indexer.ErrNotFound) {
			return nil, nil
		}

		if err != nil {
			return nil, fmt.Errorf("look up the tx of fee input %s: %w", op, err)
		}

		creators[i] = tx
	}

	var found *wire.OutPoint

	if id > 1 {
		for i, tx := range creators {
			tags := readTags(tx)
			if tags.has(id-1) && !tx.Coinbase {
				if found != nil {
					return nil, nil // two candidates: not the batcher's choice
				}

				found = &fees[i]
			}
		}

		return found, nil
	}

	var oldest int = -1

	for i, tx := range creators {
		if tx.Coinbase {
			continue
		}

		if oldest < 0 || olderOutPoint(tx.Height, fees[i], creators[oldest].Height, fees[oldest]) {
			oldest = i
		}
	}

	if oldest < 0 {
		return nil, nil
	}

	return &fees[oldest], nil
}

// olderOutPoint orders like the batcher's oldestFirst: height, then the txid as displayed (the
// bytes of the hash reversed), then the index.
func olderOutPoint(ha int64, a wire.OutPoint, hb int64, b wire.OutPoint) bool {
	if c := cmp.Compare(ha, hb); c != 0 {
		return c < 0
	}

	for i := len(a.Hash) - 1; i >= 0; i-- {
		if c := cmp.Compare(a.Hash[i], b.Hash[i]); c != 0 {
			return c < 0
		}
	}

	return a.Index < b.Index
}

// settlementOf classifies a confirmed tx against batch id with the record batch and its required
// fee input f (nil when unknown). The version and cancel rules are the batcher's isSettlementOf: a
// version carries the SKYB tag of the id and pays the same receivers as the record (the same
// scripts and amounts, in any order; bridge change, fee change, the anchor and the tags are not
// receivers), a cancel carries the SKYC tag and pays no receiver. A tx is a settlement only when it is
// b or cancel_b by txid, or spends f, which is how the batcher finds the settling tx. A tx that spends
// f and pays exactly the record's receivers executes b whatever its tags: the receivers are paid,
// so a failure claim would pay them twice. One that pays only some of them is foreignOverlap. A
// consolidation record has no receivers: a SKYB version of it pays none and executes it, an untagged
// spend of f is settledForeign (nobody can be paid twice, and no version can confirm any more).
//
// When f is unknown, only b and cancel_b by their exact txids settle the batch. Any other tx that
// spends a fee input of b, tagged or not, is unknownRequired (deferred until f is known, as the input
// may be f); a spend of bridging inputs only is inputConflict: without f, no spend proves that every
// version is dead or that no other one confirms.
func settlementOf(tx *indexer.Tx, batch *wallet.Batch, id uint64, f *wire.OutPoint) settlement {
	switch {
	case tx.TxID == core.Hash(batch.TxHash()):
		return settledExecuted
	case batch.Cancel != nil && tx.TxID == core.Hash(batch.Cancel.TxHash()):
		return settledCancelled
	case !spendsAnyInput(tx, batch.Tx.TxIn):
		return notSettlement
	}

	tags := readTags(tx)
	bridge, fee := batch.Bridge.PkScript(), batch.Fee.PkScript()
	payouts := payoutsOf(tx.Outputs, bridge, fee)
	recorded := payoutsOf(wireOutputs(batch.Tx.TxOut), bridge, fee)
	sameReceivers := maps.Equal(receiverSet(payouts), receiverSet(recorded))
	// a consolidation record has no receivers: its SKYB versions pay none either (as the batcher's
	// isSettlementOf), but an untagged tx that pays none is no payout of it
	isVersion := tags.onlyBatch(id) && sameReceivers
	exactPayout := len(recorded) > 0 && sameReceivers
	isCancel := tags.onlyCancel(id) && len(payouts) == 0

	switch {
	case f == nil && spendsAnyInput(tx, feeInputs(batch)):
		return unknownRequired
	case f == nil || !spendsOutPoint(tx, *f):
		return inputConflict
	case isVersion:
		return settledExecuted
	case isCancel:
		return settledCancelled
	case exactPayout:
		return settledExecuted
	case paysAny(payouts, recorded):
		return foreignOverlap
	default:
		return settledForeign
	}
}

func feeInputs(b *wallet.Batch) []*wire.TxIn {
	var result []*wire.TxIn

	for i, in := range b.Tx.TxIn {
		if b.Groups[i] == wallet.GroupFee {
			result = append(result, in)
		}
	}

	return result
}

func spendsOutPoint(tx *indexer.Tx, op wire.OutPoint) bool {
	for _, in := range tx.Inputs {
		if core.Hash(op.Hash) == in.TxID && op.Index == in.Vout {
			return true
		}
	}

	return false
}

// spendsAnyInput reports whether tx spends an outpoint of ins.
func spendsAnyInput(tx *indexer.Tx, ins []*wire.TxIn) bool {
	for _, in := range ins {
		if spendsOutPoint(tx, in.PreviousOutPoint) {
			return true
		}
	}

	return false
}

func wireOutputs(outs []*wire.TxOut) []indexer.TxOutput {
	result := make([]indexer.TxOutput, len(outs))
	for i, out := range outs {
		result[i] = indexer.TxOutput{Value: out.Value, PkScript: out.PkScript}
	}

	return result
}

// payoutsOf are the outputs that are neither change to the bridge, change to the fee address, the
// anchor nor a tag: the receivers.
func payoutsOf(outs []indexer.TxOutput, bridge, fee []byte) []indexer.TxOutput {
	var result []indexer.TxOutput

	for _, o := range outs {
		if bytes.Equal(o.PkScript, bridge) || bytes.Equal(o.PkScript, fee) || txbuilder.IsAnchorScript(o.PkScript) {
			continue
		}

		if _, ok := txbuilder.ParseBatchTag(o.PkScript); ok {
			continue
		}

		if _, ok := txbuilder.ParseCancelTag(o.PkScript); ok {
			continue
		}

		result = append(result, o)
	}

	return result
}

func receiverSet(payouts []indexer.TxOutput) map[string]int {
	set := make(map[string]int, len(payouts))
	for _, p := range payouts {
		set[fmt.Sprintf("%x/%d", p.PkScript, p.Value)]++
	}

	return set
}

// paysAny reports whether a payout goes to the script of a recorded receiver.
func paysAny(payouts, recorded []indexer.TxOutput) bool {
	for _, p := range payouts {
		for _, r := range recorded {
			if bytes.Equal(p.PkScript, r.PkScript) {
				return true
			}
		}
	}

	return false
}

// txTags are the batch ids of the SKYB and the SKYC tag outputs of a tx.
type txTags struct {
	batch, cancel []uint64
}

func readTags(tx *indexer.Tx) txTags {
	var t txTags

	for _, out := range tx.Outputs {
		if id, ok := txbuilder.ParseBatchTag(out.PkScript); ok {
			t.batch = append(t.batch, id)
		}

		if id, ok := txbuilder.ParseCancelTag(out.PkScript); ok {
			t.cancel = append(t.cancel, id)
		}
	}

	return t
}

// single returns the id of the only tag of the tx and whether that tag is a cancel tag; ok is false
// when the tx has no tag or more than one.
func (t txTags) single() (id uint64, cancel bool, ok bool) {
	switch {
	case len(t.batch) == 1 && len(t.cancel) == 0:
		return t.batch[0], false, true
	case len(t.cancel) == 1 && len(t.batch) == 0:
		return t.cancel[0], true, true
	default:
		return 0, false, false
	}
}

func (t txTags) onlyBatch(id uint64) bool {
	got, cancel, ok := t.single()

	return ok && !cancel && got == id
}

func (t txTags) onlyCancel(id uint64) bool {
	got, cancel, ok := t.single()

	return ok && cancel && got == id
}

// has reports whether a tag of either kind carries id.
func (t txTags) has(id uint64) bool {
	for _, list := range [][]uint64{t.batch, t.cancel} {
		for _, got := range list {
			if got == id {
				return true
			}
		}
	}

	return false
}

func (t txTags) any() bool {
	return len(t.batch)+len(t.cancel) > 0
}

// first is the id of the first tag, for logs.
func (t txTags) first() uint64 {
	switch {
	case len(t.batch) > 0:
		return t.batch[0]
	case len(t.cancel) > 0:
		return t.cancel[0]
	default:
		return 0
	}
}
