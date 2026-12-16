package bitcointx

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"maps"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/wire/v2"
)

// This file is the one place that decides, for the oracle and for the batcher alike, what settles a
// Bitcoin batch and which fee input F the next batch must spend. Both sides call it, so they cannot
// drift: the oracle claims what ClassifySettlement says and the batcher moves on to the next batch
// exactly then.

// Settlement is how a confirmed tx relates to a batch the bridge has in flight.
type Settlement int

const (
	// NotSettlement: the tx is not b and spends no input of b.
	NotSettlement Settlement = iota
	// SettledExecuted: b, or a version of b (SKYB of its id, the same receivers) that spends F, or
	// any tx that spends F and pays exactly b's receivers (tagged or not): they are paid, and no
	// other version of b can confirm. BatchExecutedClaim.
	SettledExecuted
	// SettledCancelled: cancel_b, or a cancel of a version (SKYC of its id, no receivers) that
	// spends F. BatchExecutionFailedClaim.
	SettledCancelled
	// SettledForeign: a tx that spends F and is neither a version nor a cancel of b. It needs a
	// quorum of the fee keys. b can never confirm any more, so it failed: BatchExecutionFailedClaim
	// and a critical alert.
	SettledForeign
	// ForeignOverlap: as SettledForeign, but the tx pays some of b's receivers, not exactly all of
	// them. A failure claim would queue those payouts again and pay them twice, an execution claim
	// would leave the others unpaid: critical alert, no claim, the batch stays in flight. No admin
	// action on the contracts closes such a batch today, so Bitcoin batching for the chain stops
	// until a contract upgrade. It needs a compromised quorum of the fee keys.
	ForeignOverlap
	// InputConflict: the tx spends inputs of b but not F. A version of b that does not spend those
	// inputs may still confirm, so this proves nothing: critical alert only.
	InputConflict
	// UnknownRequired: a tx that spends a fee input of b while F is unknown, tagged or not (other than
	// b and cancel_b by txid). Whether it spends F cannot be told: it settles nothing yet and is
	// deferred, to be classified again once F is known.
	UnknownRequired
)

func (s Settlement) String() string {
	switch s {
	case NotSettlement:
		return "none"
	case SettledExecuted:
		return "executed"
	case SettledCancelled:
		return "cancelled"
	case SettledForeign:
		return "foreign spend of the required fee input"
	case ForeignOverlap:
		return "foreign spend of the required fee input that pays a receiver of the batch"
	case InputConflict:
		return "spend of other inputs of the batch"
	case UnknownRequired:
		return "spend of a fee input of the batch while its required fee input is unknown"
	default:
		return fmt.Sprintf("settlement(%d)", int(s))
	}
}

// ClassifySettlement classifies a confirmed tx against batch id with the record batch and its required
// fee input f (nil when unknown). A version carries the SKYB tag of the id and pays the same
// receivers as the record (the same scripts and amounts, in any order; bridge change, fee change, the
// anchor and the tags are not receivers), a cancel carries the SKYC tag and pays no receiver. A tx is
// a settlement only when it is b or cancel_b by txid, or spends f, which is how the batcher finds the
// settling tx. A tx that spends f and pays exactly the record's receivers executes b whatever its
// tags: the receivers are paid, so a failure claim would pay them twice. One that pays only some of
// them is ForeignOverlap. A consolidation record has no receivers: a SKYB version of it pays none and
// executes it, an untagged spend of f is SettledForeign (nobody can be paid twice, and no version can
// confirm any more).
//
// When f is unknown, only b and cancel_b by their exact txids settle the batch. Any other tx that
// spends a fee input of b, tagged or not, is UnknownRequired (deferred until f is known, as the input
// may be f); a spend of bridging inputs only is InputConflict: without f, no spend proves that every
// version is dead or that no other one confirms.
func ClassifySettlement(tx *indexer.Tx, batch *wallet.Batch, id uint64, f *wire.OutPoint) Settlement {
	switch {
	case tx.TxID == batch.TxHash():
		return SettledExecuted
	case batch.Cancel != nil && tx.TxID == batch.Cancel.TxHash():
		return SettledCancelled
	case !SpendsAnyInput(tx, batch.Tx.TxIn):
		return NotSettlement
	}

	tags := ReadTags(tx)
	bridge, fee := batch.Bridge.PkScript(), batch.Fee.PkScript()
	payouts := payoutsOf(tx.Outputs, bridge, fee)
	recorded := payoutsOf(wireOutputs(batch.Tx.TxOut), bridge, fee)
	sameReceivers := maps.Equal(receiverSet(payouts), receiverSet(recorded))
	// a consolidation record has no receivers: its SKYB versions pay none either, but an untagged
	// tx that pays none is no payout of it
	isVersion := tags.OnlyBatch(id) && sameReceivers
	exactPayout := len(recorded) > 0 && sameReceivers
	isCancel := tags.OnlyCancel(id) && len(payouts) == 0

	switch {
	case f == nil && SpendsAnyInput(tx, FeeInputs(batch)):
		return UnknownRequired
	case f == nil || !SpendsOutPoint(tx, *f):
		return InputConflict
	case isVersion:
		return SettledExecuted
	case isCancel:
		return SettledCancelled
	case exactPayout:
		return SettledExecuted
	case paysAny(payouts, recorded):
		return ForeignOverlap
	default:
		return SettledForeign
	}
}

// IsExpectedSettlement reports whether tx settles the batch in the form the batcher itself produces:
// b, cancel_b, or a tagged version or cancel. The other forms ClassifySettlement settles (an untagged
// exact payout, a foreign spend) need the fee keys to have been used outside the batcher.
func IsExpectedSettlement(tx *indexer.Tx, batch *wallet.Batch, id uint64, kind Settlement) bool {
	if tx.TxID == batch.TxHash() || (batch.Cancel != nil && tx.TxID == batch.Cancel.TxHash()) {
		return true
	}

	tags := ReadTags(tx)

	return (kind == SettledExecuted && tags.OnlyBatch(id)) || (kind == SettledCancelled && tags.OnlyCancel(id))
}

// TxLookup reads a stored tx of the indexer by txid (indexer.StorageHandler implements it).
type TxLookup interface {
	GetTx(txid indexer.Hash) (*indexer.Tx, error)
}

// SettlementFeeChange is the fee change of tx, the tx that settled batch id-1 (batch id then must
// spend it): tx carries a tag, SKYB or SKYC, of id-1 and has exactly one output to feeScript. ok is
// false for any other tx (an untagged payout, a foreign spend, no fee output, two of them): the next
// batch then falls back to the oldest fee coin, see OldestFeeCoin. The rule looks at the tx alone, so
// the oracle, that sees only the creators of the fee inputs of batch id, applies it too.
func SettlementFeeChange(tx *indexer.Tx, settledID uint64, feeScript []byte) (index uint32, ok bool) {
	if !ReadTags(tx).Has(settledID) {
		return 0, false
	}

	var count int

	for i, out := range tx.Outputs {
		if bytes.Equal(out.PkScript, feeScript) {
			index, count = uint32(i), count+1
		}
	}

	return index, count == 1
}

// FeeCoin is a fee UTXO as the choice of F sees it.
type FeeCoin struct {
	OutPoint wire.OutPoint
	Height   int64
	Coinbase bool
}

// OldestFeeCoin is F when no settlement fee change decides it: the oldest confirmed NON-coinbase
// coin by (height, txid as displayed, vout), which a later top-up never changes. A coinbase coin is
// never F, even a mature one: it would be required only from the block it matures in, so two
// versions built before and after that block would require different inputs, might not conflict and
// could pay out twice (AD-1305). It returns -1 when there is none.
//
// The batcher picks among the fee UTXOs as of the height of the settling tx; the oracle among the fee
// inputs of the batch record, which hold F, and F is the oldest of all of them, so the oldest of the
// record's is F too.
func OldestFeeCoin(coins []FeeCoin) int {
	idx := -1

	for i, c := range coins {
		if c.Coinbase {
			continue
		}

		if idx < 0 || OlderOutPoint(c.Height, c.OutPoint, coins[idx].Height, coins[idx].OutPoint) {
			idx = i
		}
	}

	return idx
}

// OlderOutPoint orders by height, then by the txid as displayed (the bytes of the hash reversed),
// then by the index, as the transaction builder library does.
func OlderOutPoint(ha int64, a wire.OutPoint, hb int64, b wire.OutPoint) bool {
	if c := cmp.Compare(ha, hb); c != 0 {
		return c < 0
	}

	return CompareOutPoints(a, b) < 0
}

// CompareOutPoints orders outpoints as the library does: by the txid as displayed (the bytes of
// the hash, reversed), then by index.
func CompareOutPoints(a, b wire.OutPoint) int {
	for i := len(a.Hash) - 1; i >= 0; i-- {
		if c := cmp.Compare(a.Hash[i], b.Hash[i]); c != 0 {
			return c
		}
	}

	return cmp.Compare(a.Index, b.Index)
}

// RequiredFeeInput tells which fee input of the record b (batch id) is F, the way the batcher chooses it:
//   - a record with one fee input: that one, as every version spends F;
//   - batch N > 1: the fee change of the tx that settled batch N-1 when that tx carries the SKYB or
//     SKYC tag of N-1 and has one fee output (SettlementFeeChange): F is the fee input created by
//     the only tx of the fee inputs that carries such a tag;
//   - otherwise (no tagged creator, or one with two fee outputs; only when fallback is set, which is
//     the case after the settlement of N-1 took an unexpected form) and batch 1: the oldest confirmed
//     non-coinbase fee input of the record, see OldestFeeCoin.
//
// It returns nil when F cannot be told (a tx is not in the indexer store, or two txs of the fee
// inputs carry the tag of N-1). A nil F is safe: only liveness is lost. With F unknown only b and
// cancel_b, matched by their exact txids, settle the batch. Any other tx that spends a fee input of b,
// tagged or not, is deferred (UnknownRequired) and classified again once F is known: that input may
// be F, and the fee inputs besides F (top-ups) may differ between versions, so a version that spends
// only a top-up does not exclude one that spends F and pays the same receivers again.
func RequiredFeeInput(b *wallet.Batch, id uint64, lookup TxLookup, fallback bool) (*wire.OutPoint, error) {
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

	oldest := func() *wire.OutPoint {
		coins := make([]FeeCoin, len(fees))
		for i, tx := range creators {
			coins[i] = FeeCoin{OutPoint: fees[i], Height: tx.Height, Coinbase: tx.Coinbase}
		}

		if idx := OldestFeeCoin(coins); idx >= 0 {
			return &fees[idx]
		}

		return nil
	}

	if id <= 1 {
		return oldest(), nil
	}

	var tagged []int // indexes of the fee inputs whose creator carries a tag of id-1

	for i, tx := range creators {
		if ReadTags(tx).Has(id-1) && !tx.Coinbase {
			tagged = append(tagged, i)
		}
	}

	switch {
	case len(tagged) == 0:
		if fallback {
			return oldest(), nil
		}

		return nil, nil
	case len(tagged) > 1 && !allSameTx(creators, tagged):
		return nil, nil // two candidates: not the batcher's choice
	}

	// one tagged tx; its fee change is F only when it is its only output to the fee script (the
	// output that is the fee input is one of them)
	first := tagged[0]
	feeScript := b.Fee.PkScript()

	var others int

	for i, out := range creators[first].Outputs {
		if bytes.Equal(out.PkScript, feeScript) && uint32(i) != fees[first].Index {
			others++
		}
	}

	if len(tagged) == 1 && others == 0 {
		return &fees[first], nil
	}

	if fallback {
		return oldest(), nil
	}

	return nil, nil
}

func allSameTx(creators []*indexer.Tx, idxs []int) bool {
	for _, i := range idxs[1:] {
		if creators[i].TxID != creators[idxs[0]].TxID {
			return false
		}
	}

	return true
}

// FeeInputs are the fee group inputs of the record.
func FeeInputs(b *wallet.Batch) []*wire.TxIn {
	var result []*wire.TxIn

	for i, in := range b.Tx.TxIn {
		if b.Groups[i] == wallet.GroupFee {
			result = append(result, in)
		}
	}

	return result
}

// SpendsOutPoint reports whether tx spends op.
func SpendsOutPoint(tx *indexer.Tx, op wire.OutPoint) bool {
	for _, in := range tx.Inputs {
		if op.Hash == in.TxID && op.Index == in.Vout {
			return true
		}
	}

	return false
}

// SpendsAnyInput reports whether tx spends an outpoint of ins.
func SpendsAnyInput(tx *indexer.Tx, ins []*wire.TxIn) bool {
	for _, in := range ins {
		if SpendsOutPoint(tx, in.PreviousOutPoint) {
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

// TxTags are the batch ids of the SKYB and the SKYC tag outputs of a tx.
type TxTags struct {
	Batch, Cancel []uint64
}

// ReadTags reads the tags of tx.
func ReadTags(tx *indexer.Tx) TxTags {
	var t TxTags

	for _, out := range tx.Outputs {
		if id, ok := txbuilder.ParseBatchTag(out.PkScript); ok {
			t.Batch = append(t.Batch, id)
		}

		if id, ok := txbuilder.ParseCancelTag(out.PkScript); ok {
			t.Cancel = append(t.Cancel, id)
		}
	}

	return t
}

// Single returns the id of the only tag of the tx and whether that tag is a cancel tag; ok is false
// when the tx has no tag or more than one.
func (t TxTags) Single() (id uint64, cancel bool, ok bool) {
	switch {
	case len(t.Batch) == 1 && len(t.Cancel) == 0:
		return t.Batch[0], false, true
	case len(t.Cancel) == 1 && len(t.Batch) == 0:
		return t.Cancel[0], true, true
	default:
		return 0, false, false
	}
}

// OnlyBatch reports whether the only tag of the tx is the SKYB tag of id.
func (t TxTags) OnlyBatch(id uint64) bool {
	got, cancel, ok := t.Single()

	return ok && !cancel && got == id
}

// OnlyCancel reports whether the only tag of the tx is the SKYC tag of id.
func (t TxTags) OnlyCancel(id uint64) bool {
	got, cancel, ok := t.Single()

	return ok && cancel && got == id
}

// Has reports whether a tag of either kind carries id.
func (t TxTags) Has(id uint64) bool {
	for _, list := range [][]uint64{t.Batch, t.Cancel} {
		for _, got := range list {
			if got == id {
				return true
			}
		}
	}

	return false
}

// Any reports whether the tx has a tag.
func (t TxTags) Any() bool {
	return len(t.Batch)+len(t.Cancel) > 0
}

// First is the id of the first tag, for logs.
func (t TxTags) First() uint64 {
	switch {
	case len(t.Batch) > 0:
		return t.Batch[0]
	case len(t.Cancel) > 0:
		return t.Cancel[0]
	default:
		return 0
	}
}
