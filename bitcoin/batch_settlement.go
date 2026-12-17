package bitcointx

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"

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

	form := versionFormOf(tx, batch, id)
	payouts, recorded := form.payouts, form.recorded
	exactPayout := len(recorded) > 0 && form.sameReceivers

	switch {
	case f == nil && SpendsAnyInput(tx, FeeInputs(batch)):
		return UnknownRequired
	case f == nil || !SpendsOutPoint(tx, *f):
		return InputConflict
	case form.isVersion:
		return SettledExecuted
	case form.isCancel:
		return SettledCancelled
	case exactPayout:
		return SettledExecuted
	case paysAny(payouts, recorded):
		return ForeignOverlap
	default:
		return SettledForeign
	}
}

// versionForm tells whether a tx is a version of the record (the SKYB tag of id and the receivers of the
// record) or a cancel of one (the SKYC tag of id and no receiver), and what it pays.
type versionForm struct {
	isVersion, isCancel, sameReceivers bool
	payouts, recorded                  []indexer.TxOutput
}

func versionFormOf(tx *indexer.Tx, batch *wallet.Batch, id uint64) versionForm {
	tags := ReadTags(tx)
	bridge, fee := batch.Bridge.PkScript(), batch.Fee.PkScript()
	form := versionForm{
		payouts:  payoutsOf(tx.Outputs, bridge, fee),
		recorded: payoutsOf(wireOutputs(batch.Tx.TxOut), bridge, fee),
	}

	form.sameReceivers = maps.Equal(receiverSet(form.payouts), receiverSet(form.recorded))
	// a consolidation record has no receivers: its SKYB versions pay none either, but an untagged
	// tx that pays none is no payout of it
	form.isVersion = tags.OnlyBatch(id) && form.sameReceivers
	form.isCancel = tags.OnlyCancel(id) && len(form.payouts) == 0

	return form
}

// IsExpectedSettlement reports whether tx has the form of what the batcher itself produces for the
// batch: b, cancel_b by txid, or an exact tagged version or cancel of it. The other forms
// ClassifySettlement settles (an untagged exact payout, a foreign spend) need the fee keys to have been
// used outside the batcher, and so does a tx that carries the right tag but not the shape the library
// builds, so it is not "expected" either (an oversized anchor that anyone can sweep, one more output):
//
//   - exactly one tag, SKYB of id with the receivers of the record, or SKYC of id and no receiver;
//   - exactly one anchor output, of AnchorValue;
//   - at most one output to the bridge script (change), exactly one to the fee script (fee change);
//   - no other output than those and the receivers;
//   - the inputs of the builders: a version spends at least one bridge coin, a cancel only fee coins.
//
// It says nothing about F: a tx that settled the batch has spent it already.
func IsExpectedSettlement(tx *indexer.Tx, batch *wallet.Batch, id uint64) bool {
	if tx.TxID == batch.TxHash() || (batch.Cancel != nil && tx.TxID == batch.Cancel.TxHash()) {
		return true
	}

	form := versionFormOf(tx, batch, id)
	if !form.isVersion && !form.isCancel {
		return false
	}

	bridge, fee := batch.Bridge.PkScript(), batch.Fee.PkScript()

	var anchors, bridgeOuts, feeOuts, tags int

	for _, out := range tx.Outputs {
		switch {
		case txbuilder.IsAnchorScript(out.PkScript):
			if out.Value != txbuilder.AnchorValue {
				return false
			}

			anchors++
		case bytes.Equal(out.PkScript, bridge):
			bridgeOuts++
		case bytes.Equal(out.PkScript, fee):
			feeOuts++
		default:
			if _, ok := txbuilder.ParseBatchTag(out.PkScript); ok {
				tags++
			} else if _, ok := txbuilder.ParseCancelTag(out.PkScript); ok {
				tags++
			}
		}
	}

	// every other output is a receiver (payoutsOf), and a version pays exactly the receivers of the record
	if anchors != 1 || tags != 1 || bridgeOuts > 1 || feeOuts != 1 {
		return false
	}

	// the inputs the library builds: a payout or consolidation version always spends bridge coins (it
	// pays from them), a cancel spends exactly the fee inputs of its batch and nothing else
	if form.isCancel {
		return len(tx.Inputs) > 0 && !slices.ContainsFunc(tx.Inputs, func(in indexer.TxInput) bool {
			return in.Prevout == nil || !bytes.Equal(in.Prevout.PkScript, fee)
		})
	}

	return slices.ContainsFunc(tx.Inputs, func(in indexer.TxInput) bool {
		return in.Prevout != nil && bytes.Equal(in.Prevout.PkScript, bridge)
	})
}

// spendsFeeCoin reports whether tx spends a coin of the fee address: the settlement of a batch spends its
// required fee input, so a tx that only copied a tag does not, unless the fee keys signed it.
func spendsFeeCoin(tx *indexer.Tx, feeScript []byte) bool {
	return slices.ContainsFunc(tx.Inputs, func(in indexer.TxInput) bool {
		return in.Prevout != nil && bytes.Equal(in.Prevout.PkScript, feeScript)
	})
}

// FeeInputCandidates are the fee inputs of the record b (batch id) that can be its required fee input F:
// the oldest non-coinbase one (the batch 1 rule and the fallback after an unexpected settlement), and the
// ones whose creator carries a tag of id-1, spends a coin of the fee address itself (a genuine settlement
// spends its F) and has no other fee output (the fee change of a genuine settlement of id-1). F is always
// one of them. It is for a batcher that cannot derive F (it has not built the record, and the record of
// id-2 is not available to it): the oracle, which settled id-1, decides what is a settlement, the batcher
// only needs to find which tx it was. nil when a creator is not in the indexer store.
func FeeInputCandidates(b *wallet.Batch, id uint64, lookup TxLookup) ([]wire.OutPoint, error) {
	var fees []wire.OutPoint

	for i, in := range b.Tx.TxIn {
		if b.Groups[i] == wallet.GroupFee {
			fees = append(fees, in.PreviousOutPoint)
		}
	}

	coins := make([]FeeCoin, len(fees))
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
		coins[i] = FeeCoin{OutPoint: op, Height: tx.Height, Coinbase: tx.Coinbase}
	}

	var result []wire.OutPoint

	if idx := OldestFeeCoin(coins); idx >= 0 {
		result = append(result, fees[idx])
	}

	feeScript := b.Fee.PkScript()

	for i, tx := range creators {
		if id <= 1 || tx.Coinbase || !ReadTags(tx).Has(id-1) || slices.Contains(result, fees[i]) ||
			!spendsFeeCoin(tx, feeScript) {
			continue
		}

		var others int

		for j, out := range tx.Outputs {
			if bytes.Equal(out.PkScript, feeScript) && uint32(j) != fees[i].Index {
				others++
			}
		}

		if others == 0 {
			result = append(result, fees[i])
		}
	}

	return result, nil
}

// PreviousSettlement is the record of batch N-1 and the confirmed tx that settled it, what the choice of
// F of batch N depends on. Never a tag alone: tags are plain data that anyone can write.
type PreviousSettlement struct {
	Batch *wallet.Batch
	Tx    *indexer.Tx
}

// NextFeeChange is the fee change of the settlement of batch id that batch id+1 must spend: the
// settling tx is b, cancel_b or a tagged version or cancel of the record (IsExpectedSettlement) and has
// exactly one output to the fee script. ok is false for any other settling tx (an untagged payout, a
// foreign spend, a tagged tx without a fee output or with two: none of them can be signed by the
// batcher): the next batch then falls back to the oldest fee coin, see OldestFeeCoin.
func NextFeeChange(prev PreviousSettlement, id uint64) (wire.OutPoint, bool) {
	if !IsExpectedSettlement(prev.Tx, prev.Batch, id) {
		return wire.OutPoint{}, false
	}

	i, ok := SettlementFeeChange(prev.Tx, id, prev.Batch.Fee.PkScript())

	return wire.OutPoint{Hash: prev.Tx.TxID, Index: i}, ok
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
//   - batch N > 1: from the settlement of N-1 (prev): its fee change when NextFeeChange says so, otherwise
//     the oldest non-coinbase fee input of the record, see OldestFeeCoin. F is never derived from a tag
//     of a creator of a fee input: a tag is data anyone can write, so a coin sent by an attacker could
//     be taken for the fee change. Without prev (the settlement of N-1 is not known) F is unknown;
//   - batch 1: the oldest confirmed non-coinbase fee input of the record.
//
// It returns nil when F cannot be told (a tx is not in the indexer store, the settlement of N-1 is not
// known, or its fee change is not an input of the record). A nil F is safe: only liveness is lost. With F
// unknown only b and cancel_b, matched by their exact txids, settle the batch. Any other tx that spends
// a fee input of b, tagged or not, is deferred (UnknownRequired) and classified again once F is known:
// that input may be F, and the fee inputs besides F (top-ups) may differ between versions, so a version
// that spends only a top-up does not exclude one that spends F and pays the same receivers again.
func RequiredFeeInput(b *wallet.Batch, id uint64, lookup TxLookup, prev *PreviousSettlement) (*wire.OutPoint, error) {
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

	if id > 1 {
		if prev == nil {
			return nil, nil
		}

		if change, ok := NextFeeChange(*prev, id-1); ok {
			if i := slices.Index(fees, change); i >= 0 {
				return &fees[i], nil
			}

			return nil, nil
		}
	}

	coins := make([]FeeCoin, len(fees))

	for i, op := range fees {
		tx, err := lookup.GetTx(op.Hash)
		if errors.Is(err, indexer.ErrNotFound) {
			return nil, nil
		}

		if err != nil {
			return nil, fmt.Errorf("look up the tx of fee input %s: %w", op, err)
		}

		coins[i] = FeeCoin{OutPoint: op, Height: tx.Height, Coinbase: tx.Coinbase}
	}

	if idx := OldestFeeCoin(coins); idx >= 0 {
		return &fees[idx], nil
	}

	return nil, nil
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
