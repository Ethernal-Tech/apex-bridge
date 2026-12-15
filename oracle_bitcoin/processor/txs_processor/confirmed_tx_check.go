package processor

import (
	"errors"
	"fmt"

	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
)

// ConfirmedTxView is what the state processor reads of a chain's indexer to tell whether a stored
// tx is still confirmed on the chain the indexer follows. indexer.Database implements it.
type ConfirmedTxView interface {
	GetTx(txid indexer.Hash) (*indexer.Tx, error)
	GetBlockHash(height int64) (indexer.Hash, error)
	GetLatestConfirmedPoint() (*indexer.BlockPoint, error)
}

var _ ConfirmedTxView = (indexer.Database)(nil)

// txConfirmation is what the indexer's current view says about a tx row of the oracle database.
type txConfirmation int

const (
	// txConfirmed: the indexer holds the tx, confirmed at the row's height. Only such a row is
	// claimed.
	txConfirmed txConfirmation = iota
	// txSuperseded: the indexer holds the tx confirmed at another height: it was mined again after
	// a deep reorg. With the indexer's DeepReorgFatal policy that is seen only after an operator
	// re-indexed. The row is moved to the indexed height and block (the row key holds the height),
	// unless the tx is already stored there or is pending or processed: then the row is only
	// removed. So the tx is claimed once, whether or not the receiver delivers it again: a row put
	// back from pending (a failed batch) keeps its old height and is not delivered again.
	txSuperseded
	// txReplaced: the indexer has a different confirmed block at the row's height and does not
	// hold the tx: a deep reorg replaced its block. The tx may still confirm again (it went back to
	// the mempool, or is mined above the latest confirmed block), so it is never invalidated: it
	// stays unprocessed, unclaimed, and is claimed once the indexer confirms it. A double-spent tx
	// stays so for good; an operator retires it after review.
	txReplaced
	// txUndecided: the view cannot tell yet (the height is not confirmed or not indexed, the block
	// is there without the tx, or a read failed). The tx stays unprocessed and unclaimed.
	txUndecided
)

// checkTxConfirmed tells what the indexer's current view says about a tx row stored in the oracle
// database when the tx was confirmed. latest is the indexer's latest confirmed block (nil when it
// has none), read once per pass. The indexer stores every confirmed tx that touches an address of
// interest, as every tx the oracle stores does, so a tx is found by its txid wherever it confirmed.
// indexed is the tx as the indexer holds it, for txSuperseded.
func checkTxConfirmed(
	view ConfirmedTxView, latest *indexer.BlockPoint, tx *core.BitcoinTx,
) (txConfirmation, *indexer.Tx, string, error) {
	if latest == nil {
		return txUndecided, nil, "the indexer has confirmed no block yet", nil
	}

	height := int64(tx.Height) //nolint:gosec // heights are not negative

	indexed, err := view.GetTx(indexer.Hash(tx.TxID))
	if err == nil {
		switch {
		case indexed.Height > latest.Height:
			return txUndecided, nil, "the indexer holds the tx above its latest confirmed block", nil
		case indexed.Height != height:
			return txSuperseded, indexed, fmt.Sprintf("the indexer holds the tx at height %d", indexed.Height), nil
		default:
			// The block hash may differ from the row's: the tx was mined again at the same height in
			// another block. The claim carries neither the height nor the block.
			return txConfirmed, nil, "", nil
		}
	}

	if !errors.Is(err, indexer.ErrNotFound) {
		return txUndecided, nil, "", fmt.Errorf("failed to read the tx from the indexer: %w", err)
	}

	if height > latest.Height {
		return txUndecided, nil, "the indexer has not confirmed the tx's height yet", nil
	}

	hash, err := view.GetBlockHash(height)
	if errors.Is(err, indexer.ErrNotFound) {
		return txUndecided, nil, "the indexer does not hold the tx's height (indexed from a higher start)", nil
	}

	if err != nil {
		return txUndecided, nil, "", fmt.Errorf("failed to read the confirmed block at height %d: %w", height, err)
	}

	if hash == indexer.Hash(tx.BlockHash) {
		// the same block without the tx: not a reorg (the addresses of interest changed?)
		return txUndecided, nil, "the indexer holds the tx's block but not the tx", nil
	}

	return txReplaced, nil, "", nil
}
