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

// txConfirmation is what the indexer's current view says about a tx of the oracle database.
type txConfirmation int

const (
	// txConfirmed: the indexer holds the tx in a confirmed block.
	txConfirmed txConfirmation = iota
	// txReplaced: the indexer has a different confirmed block at the tx's height and does not hold
	// the tx: a deep reorg replaced its block (a re-index keeps the oracle database).
	txReplaced
	// txUndecided: the view cannot tell yet (the height is not confirmed or not indexed, or a read
	// failed). The tx is neither claimed nor dropped.
	txUndecided
)

// checkTxConfirmed tells whether the tx, stored in the oracle database when it was confirmed, is
// still confirmed in the indexer's current view. The indexer stores every confirmed tx that touches
// an address of interest, as every tx the oracle stores does; a tx that confirmed again in another
// block of the new chain is found by its txid.
func checkTxConfirmed(view ConfirmedTxView, tx *core.BitcoinTx) (txConfirmation, string, error) {
	latest, err := view.GetLatestConfirmedPoint()
	if err != nil {
		return txUndecided, "", fmt.Errorf("failed to read the latest confirmed block: %w", err)
	}

	if latest == nil {
		return txUndecided, "the indexer has confirmed no block yet", nil
	}

	indexed, err := view.GetTx(indexer.Hash(tx.TxID))
	if err == nil {
		if indexed.Height > latest.Height {
			return txUndecided, "the indexer holds the tx above its latest confirmed block", nil
		}

		return txConfirmed, "", nil
	}

	if !errors.Is(err, indexer.ErrNotFound) {
		return txUndecided, "", fmt.Errorf("failed to read the tx from the indexer: %w", err)
	}

	height := int64(tx.Height) //nolint:gosec // heights are not negative
	if height > latest.Height {
		return txUndecided, "the indexer has not confirmed the tx's height yet", nil
	}

	hash, err := view.GetBlockHash(height)
	if errors.Is(err, indexer.ErrNotFound) {
		return txUndecided, "the indexer does not hold the tx's height (indexed from a higher start)", nil
	}

	if err != nil {
		return txUndecided, "", fmt.Errorf("failed to read the confirmed block at height %d: %w", height, err)
	}

	if hash == indexer.Hash(tx.BlockHash) {
		// the same block without the tx: not a reorg (the addresses of interest changed?)
		return txUndecided, "the indexer holds the tx's block but not the tx", nil
	}

	return txReplaced, "", nil
}
