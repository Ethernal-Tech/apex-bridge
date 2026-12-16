package processor

import (
	"fmt"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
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
// fatal to the indexer (DeepReorgFatal, set by the observer). DeepReorgFatal stops only the indexer:
// a settlement already stored here could still be claimed after its tx left the chain. Settlement is
// safe after a deep reorg only with AD-1307 (#500), which stops the oracle on a fatal indexer error
// and checks every unprocessed tx against the indexer's current confirmed view before a claim. It
// must be merged before the Bitcoin oracle is wired (AD-1278).

// The classification of a tx against a batch and the choice of F live in the bitcoin package, shared
// with the batcher (which moves on to the next batch exactly when this oracle settles the batch), so
// that the two cannot drift. See ClassifySettlement and RequiredFeeInput there.

// settlement is how a confirmed tx relates to a batch the bridge has in flight.
type settlement = bitcointx.Settlement

const (
	notSettlement    = bitcointx.NotSettlement
	settledExecuted  = bitcointx.SettledExecuted
	settledCancelled = bitcointx.SettledCancelled
	settledForeign   = bitcointx.SettledForeign
	foreignOverlap   = bitcointx.ForeignOverlap
	inputConflict    = bitcointx.InputConflict
	unknownRequired  = bitcointx.UnknownRequired
)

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

// requiredFeeInput tells which fee input of the record is F, the way the batcher chooses it, without the
// fallback to the oldest fee input when the settlement of batch N-1 is not tagged (see
// bitcointx.RequiredFeeInput).
func requiredFeeInput(b *wallet.Batch, id uint64, lookup core.TxLookup) (*wire.OutPoint, error) {
	return bitcointx.RequiredFeeInput(b, id, lookup, false)
}

// settlementOf classifies a confirmed tx against batch id, see bitcointx.ClassifySettlement.
func settlementOf(tx *indexer.Tx, batch *wallet.Batch, id uint64, f *wire.OutPoint) settlement {
	return bitcointx.ClassifySettlement(tx, batch, id, f)
}

func spendsAnyInput(tx *indexer.Tx, ins []*wire.TxIn) bool { return bitcointx.SpendsAnyInput(tx, ins) }

type txTags = bitcointx.TxTags

func readTags(tx *indexer.Tx) txTags { return bitcointx.ReadTags(tx) }
