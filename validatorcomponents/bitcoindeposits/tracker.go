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
	// retention is how long after it was seen a deposit is looked for in the blocks: twice the time after
	// which nodes drop an unconfirmed transaction.
	retention = 4 * 7 * 24 * time.Hour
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
// pay the bridge. While the indexer does not have the blocks in which a spender was found (it syncs again,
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

	if len(known.Spenders) > 0 {
		confirmed, err := t.isConfirmed(known.Cursor)
		if err != nil {
			return nil, err
		}

		if !confirmed {
			return nil, fmt.Errorf("%w: the block of a conflicting transaction is not confirmed any more",
				controllers.ErrBitcoinFailureDetectionUnavailable)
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

	result := &deposit{Tx: newTx(txid, msg), SeenAt: time.Now().UTC().Unix(), Since: *latest, Cursor: *latest}

	if err := t.store.add(result, t.maxDeposits); err != nil {
		return nil, err
	}

	t.logger.Debug("Following an unconfirmed bitcoin deposit", "txid", txid, "block", latest)

	return result, nil
}

// isConfirmed tells if the indexer has the block. All blocks below it are the same then too.
func (t *Tracker) isConfirmed(block indexer.BlockPoint) (bool, error) {
	hash, err := t.view.GetBlockHash(block.Height)
	if errors.Is(err, indexer.ErrNotFound) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("confirmed block %d: %w", block.Height, err)
	}

	return hash == block.Hash, nil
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

// scan looks through the confirmed blocks that were not looked through for every deposit yet. There is
// nothing to do while no deposit is followed.
func (t *Tracker) scan(ctx context.Context) error {
	for ctx.Err() == nil {
		latest, err := t.view.GetLatestConfirmedPoint()
		if err != nil {
			return fmt.Errorf("latest confirmed block: %w", err)
		}

		if latest == nil {
			return nil
		}

		deposits, err := t.store.all()
		if err != nil {
			return err
		}

		var next []*deposit

		for _, d := range deposits {
			// a cursor above the latest block: the indexer is syncing again from an earlier one
			if d.Cursor == *latest || d.Cursor.Height > latest.Height {
				continue
			}

			if len(next) > 0 && d.Cursor.Height < next[0].Cursor.Height {
				next = nil
			}

			if len(next) == 0 || d.Cursor.Height == next[0].Cursor.Height {
				next = append(next, d)
			}
		}

		if len(next) == 0 {
			return nil
		}

		if next, err = t.onConfirmedChain(next); err != nil {
			return err
		}

		if len(next) == 0 {
			continue
		}

		if err := t.scanBlock(ctx, next); err != nil {
			return err
		}
	}

	return nil
}

// onConfirmedChain returns the deposits whose cursor is a confirmed block. The others were looked for
// in a chain that the indexer does not have any more: what was found there is dropped, and the search
// starts again where the deposit was seen, or the deposit is dropped when that block is gone too.
func (t *Tracker) onConfirmedChain(deposits []*deposit) (current []*deposit, err error) {
	var restarted, dropped []*deposit

	for _, d := range deposits {
		confirmed, err := t.isConfirmed(d.Cursor)
		if err != nil {
			return nil, err
		}

		if confirmed {
			current = append(current, d)

			continue
		}

		if confirmed, err = t.isConfirmed(d.Since); err != nil {
			return nil, err
		}

		t.logger.Warn("The confirmed bitcoin chain was replaced, a deposit is looked for again",
			"txid", d.Tx.TxID, "block", d.Cursor, "dropped", !confirmed)

		if confirmed {
			d.Cursor, d.Spenders = d.Since, nil
			restarted = append(restarted, d)
		} else {
			dropped = append(dropped, d)
		}
	}

	if len(restarted)+len(dropped) == 0 {
		return current, nil
	}

	return current, t.store.update(restarted, dropped)
}

// scanBlock looks through the block after the cursor of the deposits, which all have the same one.
func (t *Tracker) scanBlock(ctx context.Context, deposits []*deposit) error {
	height := deposits[0].Cursor.Height + 1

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

	for _, d := range deposits {
		for _, in := range d.Tx.Inputs {
			op := wire.OutPoint{Hash: in.TxID, Index: in.Vout}
			followed[op] = append(followed[op], d)
		}
	}

	confirmed := make(map[*deposit]bool)

	for i := range block.Txs {
		spender := &block.Txs[i]
		seen := make(map[*deposit]bool)

		for _, in := range spender.Tx.TxIn {
			for _, d := range followed[in.PreviousOutPoint] {
				if seen[d] {
					continue
				}

				seen[d] = true

				if spender.Txid == d.Tx.TxID {
					confirmed[d] = true // the indexer knows it now

					continue
				}

				tx := newTx(spender.Txid, spender.Tx)
				tx.Height, tx.BlockHash = height, hash
				d.Spenders = append(d.Spenders, tx)
			}
		}
	}

	var changed, removed []*deposit

	for _, d := range deposits {
		if confirmed[d] || block.Time > d.SeenAt+int64(retention/time.Second) {
			removed = append(removed, d)

			continue
		}

		d.Cursor = indexer.BlockPoint{Height: height, Hash: hash}
		changed = append(changed, d)
	}

	return t.store.update(changed, removed)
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
