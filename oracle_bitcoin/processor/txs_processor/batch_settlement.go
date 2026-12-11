package processor

import (
	"bytes"
	"fmt"
	"maps"

	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

// Batch failure on Bitcoin (ADR-6): a Bitcoin transaction never expires, so a batch fails only when
// a tx that conflicts with it (spends one of its inputs) is confirmed, and that tx is a cancel. The
// oracle never derives a failure from a height or from time: until a settlement is confirmed the
// batch stays IN_PROGRESS on the bridge, however long that takes.

// settlement is how a confirmed tx relates to a batch the bridge has in flight.
type settlement int

const (
	// notSettlement: the tx spends no input of the batch and is not the batch.
	notSettlement settlement = iota
	// settledExecuted: the tx is b, or another version of b that pays the same receivers. Its
	// confirmation executes the batch: BatchExecutedClaim.
	settledExecuted
	// settledCancelled: the tx is cancel_b, or a cancel of another version of b, and spends an input
	// of b. b can never confirm any more: BatchExecutionFailedClaim.
	settledCancelled
	// conflictingSpend: the tx spends an input of b and is none of the above. It needs a quorum of the
	// validators' keys: critical alert, and the chain is halted.
	conflictingSpend
)

func (s settlement) String() string {
	switch s {
	case notSettlement:
		return "none"
	case settledExecuted:
		return "executed"
	case settledCancelled:
		return "cancelled"
	case conflictingSpend:
		return "conflicting"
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
}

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
		return nil, fmt.Errorf("record of expected tx %x: %w", expected.Hash, err)
	}

	if core.Hash(batch.TxHash()) != expected.Hash {
		return nil, fmt.Errorf("record of expected tx %x is batch %s", expected.Hash, batch.TxHash())
	}

	result.batch = batch

	return result, nil
}

// touchedBy reports whether tx is b or spends an input of b.
func (b *inFlightBatch) touchedBy(tx *indexer.Tx) bool {
	return tx.TxID == b.expected.Hash || (b.batch != nil && spendsInputOf(tx, b.batch))
}

// settlementOf classifies tx against the batch. Without the record only b itself is recognised.
func (b *inFlightBatch) settlementOf(tx *indexer.Tx) settlement {
	if b.batch == nil {
		// without the record the tag is all there is to check besides the txid
		if id, cancel, ok := readTags(tx).single(); tx.TxID == b.expected.Hash && ok && !cancel && id == b.id {
			return settledExecuted
		}

		return notSettlement
	}

	return settlementOf(tx, b.batch, b.id)
}

// settlementOf classifies a confirmed tx against batch id with the record batch. The rule for what
// settles a batch is the one of the Bitcoin batcher (isSettlementOf, which finds the spender of the
// fee input of the previous batch), so both sides agree on which tx settled it:
//   - b itself, or cancel_b of the record;
//   - a version of b: it carries the SKYB tag of the id and pays the same receivers as the record
//     (the same scripts and amounts, in any order; bridge change, fee change, the anchor and the tags
//     are not receivers);
//   - a cancel version: it carries the SKYC tag of the id and pays no receiver.
//
// The oracle adds what the batcher gets from how it found the tx: the tx must spend an input of b
// (every version and every cancel spends the required fee input of the batch, so they all conflict
// with b). A tx that spends an input of b and is none of the above is a conflicting spend.
func settlementOf(tx *indexer.Tx, batch *wallet.Batch, id uint64) settlement {
	if tx.TxID == core.Hash(batch.TxHash()) {
		return settledExecuted
	}

	if !spendsInputOf(tx, batch) {
		return notSettlement
	}

	if batch.Cancel != nil && tx.TxID == core.Hash(batch.Cancel.TxHash()) {
		return settledCancelled
	}

	var batchTagged, cancelTagged bool

	for _, out := range tx.Outputs {
		if tag, ok := txbuilder.ParseBatchTag(out.PkScript); ok && tag == id {
			batchTagged = true
		}

		if tag, ok := txbuilder.ParseCancelTag(out.PkScript); ok && tag == id {
			cancelTagged = true
		}
	}

	bridge, fee := batch.Bridge.PkScript(), batch.Fee.PkScript()

	got := make([]payout, 0, len(tx.Outputs))
	for _, out := range tx.Outputs {
		got = append(got, payout{out.PkScript, out.Value})
	}

	switch {
	case batchTagged:
		recorded := make([]payout, 0, len(batch.Tx.TxOut))
		for _, out := range batch.Tx.TxOut {
			recorded = append(recorded, payout{out.PkScript, out.Value})
		}

		if maps.Equal(receiverSet(payoutsOf(got, bridge, fee)), receiverSet(payoutsOf(recorded, bridge, fee))) {
			return settledExecuted
		}
	case cancelTagged:
		if len(payoutsOf(got, bridge, fee)) == 0 {
			return settledCancelled
		}
	}

	return conflictingSpend
}

// spendsInputOf reports whether tx spends an outpoint b spends.
func spendsInputOf(tx *indexer.Tx, b *wallet.Batch) bool {
	for _, in := range tx.Inputs {
		for _, bin := range b.Tx.TxIn {
			if core.Hash(bin.PreviousOutPoint.Hash) == in.TxID && bin.PreviousOutPoint.Index == in.Vout {
				return true
			}
		}
	}

	return false
}

type payout struct {
	script []byte
	value  int64
}

// payoutsOf are the outputs that are neither change to the bridge, change to the fee address, the
// anchor nor a tag: the receivers.
func payoutsOf(outs []payout, bridge, fee []byte) []payout {
	var result []payout

	for _, o := range outs {
		if bytes.Equal(o.script, bridge) || bytes.Equal(o.script, fee) || txbuilder.IsAnchorScript(o.script) {
			continue
		}

		if _, ok := txbuilder.ParseBatchTag(o.script); ok {
			continue
		}

		if _, ok := txbuilder.ParseCancelTag(o.script); ok {
			continue
		}

		result = append(result, o)
	}

	return result
}

func receiverSet(payouts []payout) map[string]int {
	set := make(map[string]int, len(payouts))
	for _, p := range payouts {
		set[fmt.Sprintf("%x/%d", p.script, p.value)]++
	}

	return set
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

func (t txTags) any() bool {
	return len(t.batch)+len(t.cancel) > 0
}
