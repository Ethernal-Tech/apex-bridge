// Package bitcoindeposits follows the unconfirmed Bitcoin deposits the API is asked about, so that the
// API can tell when one can never confirm because something else spent its inputs.
//
// It is used by the API only. Nothing the validators vote on reads it: what it knows depends on the
// requests this validator got and on the mempool of its node.
package bitcoindeposits

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/api/controllers"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"
)

const (
	// retentionBlocks is how long a deposit is kept, about four weeks: twice the time after which nodes
	// drop an unconfirmed transaction.
	retentionBlocks = 4032
	// maxDeposits bounds the store. Each entry was a real transaction in the mempool of the node.
	maxDeposits = 10_000

	pollInterval  = 5 * time.Second
	retryInterval = time.Minute
	nodeTimeout   = 10 * time.Second
	blockTimeout  = 2 * time.Minute
)

var errTooManyDeposits = errors.New("too many unconfirmed bitcoin deposits are followed")

// Node is what the tracker asks the Bitcoin node.
type Node interface {
	GetTx(ctx context.Context, txid indexer.Hash) (*wire.MsgTx, error)
	GetBlockAtHeight(ctx context.Context, hash indexer.Hash, height int64) (*provider.Block, error)
}

// ConfirmedView is what the tracker reads of the indexer of the chain.
type ConfirmedView interface {
	GetLatestConfirmedPoint() (*indexer.BlockPoint, error)
	GetBlockHash(height int64) (indexer.Hash, error)
}

// Tracker records the inputs of a deposit when the API is first asked about it, and then looks for
// them in every block that gets confirmed. A deposit that was replaced before the first request is
// not known to it.
type Tracker struct {
	ctx           context.Context //nolint:containedctx // the requests to the node end with the components
	node          Node
	view          ConfirmedView
	store         *store
	bridgeScripts [][]byte
	maxDeposits   int
	logger        hclog.Logger
}

var _ controllers.BitcoinConflictSource = (*Tracker)(nil)

// NewTracker opens the database of the tracker at dbPath. The caller runs Run and calls Close after it
// has returned.
func NewTracker(
	ctx context.Context, dbPath string, node Node, view ConfirmedView, bridgeScripts [][]byte, logger hclog.Logger,
) (*Tracker, error) {
	store, err := newStore(dbPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open the bitcoin deposits db: %w", err)
	}

	return &Tracker{
		ctx: ctx, node: node, view: view, store: store, bridgeScripts: bridgeScripts,
		maxDeposits: maxDeposits, logger: logger,
	}, nil
}

func (t *Tracker) Close() error {
	return t.store.close()
}

// Deposit returns what is known about the deposit. If it is not followed yet and the node has it, it
// is followed from now on. nil is returned for a transaction the node does not know or that does not
// pay the bridge. While the indexer does not have the block of a spender that was found (it syncs again,
// maybe another chain), the answer is ErrBitcoinFailureDetectionUnavailable.
func (t *Tracker) Deposit(txid indexer.Hash) (*controllers.BitcoinDeposit, error) {
	known, err := t.store.get(txid)
	if err != nil {
		return nil, err
	}

	if known == nil {
		if known, err = t.follow(txid); err != nil || known == nil {
			return nil, err
		}
	}

	for _, spender := range known.Spenders {
		hash, err := t.view.GetBlockHash(spender.Height)
		if err != nil && !errors.Is(err, indexer.ErrNotFound) {
			return nil, fmt.Errorf("confirmed block %d: %w", spender.Height, err)
		}

		if err != nil || hash != spender.BlockHash {
			return nil, fmt.Errorf("%w: block %d of a conflicting transaction is not confirmed any more",
				controllers.ErrBitcoinFailureDetectionUnavailable, spender.Height)
		}
	}

	return &controllers.BitcoinDeposit{Tx: known.Tx, Spenders: known.Spenders}, nil
}

func (t *Tracker) follow(txid indexer.Hash) (*deposit, error) {
	// Read before the node is asked. The node has the deposit in its mempool after that, so no block up
	// to this one spends its inputs, and the search can start above it.
	latest, err := t.view.GetLatestConfirmedPoint()
	if err != nil {
		return nil, fmt.Errorf("latest confirmed block: %w", err)
	}

	if latest == nil {
		return nil, errors.New("no block is confirmed yet")
	}

	ctx, cancel := context.WithTimeout(t.ctx, nodeTimeout)
	defer cancel()

	msg, err := t.node.GetTx(ctx, txid)

	switch {
	// a node without a transaction index says ErrTxIndexRequired for one that is not in its mempool
	case errors.Is(err, provider.ErrNotFound), errors.Is(err, provider.ErrTxIndexRequired):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("failed to get the deposit from the node: %w", err)
	}

	if !t.paysBridge(msg) {
		return nil, nil
	}

	result := &deposit{Tx: newTx(txid, msg), Since: *latest}

	if err := t.store.add(result, t.maxDeposits); err != nil {
		return nil, err
	}

	t.logger.Debug("Following an unconfirmed bitcoin deposit", "txid", txid, "block", latest)

	return result, nil
}

func (t *Tracker) paysBridge(tx *wire.MsgTx) bool {
	for _, out := range tx.TxOut {
		for _, script := range t.bridgeScripts {
			if bytes.Equal(out.PkScript, script) {
				return true
			}
		}
	}

	return false
}

// Run looks through the blocks as they get confirmed, until ctx is cancelled.
func (t *Tracker) Run(ctx context.Context) {
	wait := pollInterval

	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}

		wait = pollInterval

		if err := t.scan(ctx); err != nil && ctx.Err() == nil {
			t.logger.Warn("Failed to look for the inputs of bitcoin deposits in the confirmed blocks", "err", err)

			wait = retryInterval
		}
	}
}

// scan looks through the confirmed blocks it has not seen. There is nothing to do while no deposit is
// followed.
func (t *Tracker) scan(ctx context.Context) error {
	for ctx.Err() == nil {
		snap, err := t.store.snapshot()
		if err != nil || len(snap.deposits) == 0 {
			return err
		}

		cursor := snap.cursor

		latest, err := t.view.GetLatestConfirmedPoint()
		if err != nil {
			return fmt.Errorf("latest confirmed block: %w", err)
		}

		// below the cursor the indexer is syncing again from an earlier block
		if latest == nil || latest.Height < cursor.Height {
			return nil
		}

		hash, err := t.view.GetBlockHash(cursor.Height)
		if err != nil && !errors.Is(err, indexer.ErrNotFound) {
			return fmt.Errorf("confirmed block %d: %w", cursor.Height, err)
		}

		if err != nil || hash != cursor.Hash {
			// the indexer was set up again on another chain: nothing found so far can be relied on
			t.logger.Warn("The confirmed bitcoin chain was replaced, the followed deposits are dropped", "block", cursor)

			return t.store.clear()
		}

		if latest.Height == cursor.Height {
			return nil
		}

		if err := t.scanBlock(ctx, snap); err != nil {
			return err
		}
	}

	return nil
}

func (t *Tracker) scanBlock(ctx context.Context, snap *snapshot) error {
	height := snap.cursor.Height + 1

	hash, err := t.view.GetBlockHash(height)
	if err != nil {
		return fmt.Errorf("confirmed block %d: %w", height, err)
	}

	ctx, cancel := context.WithTimeout(ctx, blockTimeout)
	defer cancel()

	block, err := t.node.GetBlockAtHeight(ctx, hash, height)
	if err != nil {
		return fmt.Errorf("failed to get block %d from the node: %w", height, err)
	}

	followed := make(map[wire.OutPoint][]*deposit)

	for _, d := range snap.deposits {
		for _, in := range d.Tx.Inputs {
			op := wire.OutPoint{Hash: in.TxID, Index: in.Vout}
			followed[op] = append(followed[op], d)
		}
	}

	var changed, done []*deposit

	for i := range block.Txs {
		spender := &block.Txs[i]
		seen := make(map[*deposit]struct{})

		for _, in := range spender.Tx.TxIn {
			for _, d := range followed[in.PreviousOutPoint] {
				if _, ok := seen[d]; ok {
					continue
				}

				seen[d] = struct{}{}

				if spender.Txid == d.Tx.TxID {
					done = append(done, d) // confirmed: the indexer knows it now

					continue
				}

				if d.hasSpender(spender.Txid) {
					continue // the block is looked through again
				}

				tx := newTx(spender.Txid, spender.Tx)
				tx.Height, tx.BlockHash = height, hash
				d.Spenders = append(d.Spenders, tx)
				changed = append(changed, d)
			}
		}
	}

	for _, d := range snap.deposits {
		if d.Since.Height+retentionBlocks < height {
			done = append(done, d)
		}
	}

	return t.store.advance(snap, indexer.BlockPoint{Height: height, Hash: hash}, changed, done)
}

// newTx keeps what the API needs of a transaction: what it spends and what it pays.
func newTx(txid indexer.Hash, msg *wire.MsgTx) *indexer.Tx {
	tx := &indexer.Tx{
		TxID:    txid,
		Inputs:  make([]indexer.TxInput, len(msg.TxIn)),
		Outputs: make([]indexer.TxOutput, len(msg.TxOut)),
	}

	for i, in := range msg.TxIn {
		tx.Inputs[i] = indexer.TxInput{TxID: in.PreviousOutPoint.Hash, Vout: in.PreviousOutPoint.Index}
	}

	for i, out := range msg.TxOut {
		tx.Outputs[i] = indexer.TxOutput{Value: out.Value, PkScript: out.PkScript}
	}

	return tx
}
