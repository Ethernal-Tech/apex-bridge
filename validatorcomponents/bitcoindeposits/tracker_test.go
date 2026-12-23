package bitcoindeposits

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/api/controllers"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

var bridgeScript = append([]byte{0x51, 0x20}, make([]byte, 32)...)

// chain is a node and an indexer that has confirmed all its blocks.
type chain struct {
	blocks  []*provider.Block
	mempool map[indexer.Hash]*wire.MsgTx
	nodeErr error
	fetched []int64
	onFetch func()
}

func newChain() *chain {
	c := &chain{mempool: map[indexer.Hash]*wire.MsgTx{}}
	c.mine()

	return c
}

func (c *chain) mine(txs ...*wire.MsgTx) {
	height := int64(len(c.blocks))
	block := &provider.Block{BlockHeader: provider.BlockHeader{Height: height, Hash: indexer.Hash{0xb, byte(height), byte(height >> 8)}}}

	for _, tx := range txs {
		block.Txs = append(block.Txs, provider.BlockTx{Tx: tx, Txid: tx.TxHash()})
		delete(c.mempool, tx.TxHash())
	}

	c.blocks = append(c.blocks, block)
}

func (c *chain) send(tx *wire.MsgTx) indexer.Hash {
	c.mempool[tx.TxHash()] = tx

	return tx.TxHash()
}

func (c *chain) GetTx(_ context.Context, txid indexer.Hash) (*wire.MsgTx, error) {
	if c.nodeErr != nil {
		return nil, c.nodeErr
	}

	if tx := c.mempool[txid]; tx != nil {
		return tx, nil
	}

	return nil, provider.ErrTxIndexRequired
}

func (c *chain) GetBlockAtHeight(_ context.Context, hash indexer.Hash, height int64) (*provider.Block, error) {
	if c.nodeErr != nil {
		return nil, c.nodeErr
	}

	if c.onFetch != nil {
		c.onFetch()
	}

	c.fetched = append(c.fetched, height)

	if c.blocks[height].Hash != hash {
		return nil, provider.ErrNotOnBestChain
	}

	return c.blocks[height], nil
}

func (c *chain) GetLatestConfirmedPoint() (*indexer.BlockPoint, error) {
	if len(c.blocks) == 0 {
		return nil, nil
	}

	last := c.blocks[len(c.blocks)-1]

	return &indexer.BlockPoint{Height: last.Height, Hash: last.Hash}, nil
}

func (c *chain) GetBlockHash(height int64) (indexer.Hash, error) {
	if height >= int64(len(c.blocks)) {
		return indexer.Hash{}, indexer.ErrNotFound
	}

	return c.blocks[height].Hash, nil
}

func tx(script []byte, value int64, coins ...byte) *wire.MsgTx {
	msg := wire.NewMsgTx(wire.TxVersion)

	for _, coin := range coins {
		msg.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&indexer.Hash{coin}, 0), nil, nil))
	}

	msg.AddTxOut(wire.NewTxOut(value, script))

	return msg
}

func newTestTracker(t *testing.T, c *chain, path string) *Tracker {
	t.Helper()

	tracker, err := NewTracker(t.Context(), path, c, c, [][]byte{bridgeScript}, hclog.NewNullLogger())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tracker.Close() })

	return tracker
}

func spenders(t *testing.T, tracker *Tracker, txid indexer.Hash) []indexer.Hash {
	t.Helper()

	deposit, err := tracker.Deposit(txid)
	require.NoError(t, err)
	require.NotNil(t, deposit)
	require.Equal(t, txid, deposit.Tx.TxID)

	result := make([]indexer.Hash, 0, len(deposit.Spenders))
	for _, s := range deposit.Spenders {
		result = append(result, s.TxID)
	}

	return result
}

// AD-1310: a deposit seen in the mempool is found to be conflicted once a block with a spend of its
// input is confirmed, also after a restart.
func TestTrackerFindsConflict(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "d.db")
	c := newChain()
	tracker := newTestTracker(t, c, path)

	// nothing is followed: no block is fetched
	c.mine()
	require.NoError(t, tracker.scan(t.Context()))
	require.Empty(t, c.fetched)

	deposit := c.send(tx(bridgeScript, 5, 1, 2))
	require.Empty(t, spenders(t, tracker, deposit))

	c.mine(tx([]byte{0x51}, 1, 9)) // unrelated
	require.NoError(t, tracker.scan(t.Context()))
	require.Empty(t, spenders(t, tracker, deposit))

	conflict := tx([]byte{0x51}, 7, 2)

	delete(c.mempool, deposit)
	require.NoError(t, tracker.Close())

	tracker = newTestTracker(t, c, path)

	c.mine()
	c.mine(conflict)
	require.NoError(t, tracker.scan(t.Context()))
	require.Equal(t, []indexer.Hash{conflict.TxHash()}, spenders(t, tracker, deposit))
	require.Equal(t, []int64{2, 3, 4}, c.fetched, "each block once, none below the deposit")

	found, err := tracker.Deposit(deposit)
	require.NoError(t, err)
	require.Equal(t, int64(4), found.Spenders[0].Height)
	require.Equal(t, int64(7), found.Spenders[0].Outputs[0].Value)
}

func TestTrackerDeposit(t *testing.T) {
	t.Parallel()

	c := newChain()
	tracker := newTestTracker(t, c, filepath.Join(t.TempDir(), "d.db"))

	requireNotFollowed := func(txid indexer.Hash) {
		t.Helper()

		deposit, err := tracker.Deposit(txid)
		require.NoError(t, err)
		require.Nil(t, deposit)

		stored, err := tracker.store.get(txid)
		require.NoError(t, err)
		require.Nil(t, stored)
	}

	requireNotFollowed(indexer.Hash{1})                // unknown to the node
	requireNotFollowed(c.send(tx([]byte{0x51}, 5, 1))) // does not pay the bridge
	confirmed := c.send(tx(bridgeScript, 5, 3))        // gets confirmed itself
	require.Empty(t, spenders(t, tracker, confirmed))
	c.mine(c.mempool[confirmed])
	require.NoError(t, tracker.scan(t.Context()))
	requireNotFollowed(confirmed) // the indexer has it now

	c.nodeErr = errors.New("node is down")
	_, err := tracker.Deposit(indexer.Hash{2})
	require.ErrorContains(t, err, "node is down")

	c.nodeErr = nil
	tracker.maxDeposits = 1
	require.Empty(t, spenders(t, tracker, c.send(tx(bridgeScript, 5, 4))))

	_, err = tracker.Deposit(c.send(tx(bridgeScript, 5, 5)))
	require.ErrorIs(t, err, errTooManyDeposits)
}

// AD-1310: a deposit is kept for a time after it was seen. How many blocks the indexer is behind then
// does not matter.
func TestTrackerKeepsDepositsForAWhile(t *testing.T) {
	t.Parallel()

	c := newChain()
	tracker := newTestTracker(t, c, filepath.Join(t.TempDir(), "d.db"))
	txid := c.send(tx(bridgeScript, 5, 1))
	require.Empty(t, spenders(t, tracker, txid))

	delete(c.mempool, txid)

	d, err := tracker.store.get(txid)
	require.NoError(t, err)

	end := d.SeenAt + int64(retention/time.Second)

	for range 5000 {
		c.mine()
	}

	// only the last blocks matter here
	last := c.blocks[len(c.blocks)-1]
	d.Cursor = indexer.BlockPoint{Height: last.Height, Hash: last.Hash}
	require.NoError(t, tracker.store.update([]*deposit{d}, nil))

	c.mine()
	c.blocks[len(c.blocks)-1].Time = end

	require.NoError(t, tracker.scan(t.Context()))
	require.Empty(t, spenders(t, tracker, txid))

	c.mine()
	c.blocks[len(c.blocks)-1].Time = end + 1

	require.NoError(t, tracker.scan(t.Context()))

	found, err := tracker.Deposit(txid)
	require.NoError(t, err)
	require.Nil(t, found)
}

// AD-1310: a deposit that is added while a block is looked through may have its input spent in that
// block, so that block is looked through for it too, wherever the search for the others is.
func TestTrackerDepositAddedDuringScan(t *testing.T) {
	t.Parallel()

	for name, addAtFetch := range map[string]int{"at the block of the scan": 0, "below the block of the scan": 1} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			c := newChain()
			tracker := newTestTracker(t, c, filepath.Join(t.TempDir(), "d.db"))
			first := c.send(tx(bridgeScript, 5, 1))
			require.Empty(t, spenders(t, tracker, first))

			late := tx(bridgeScript, 5, 2)
			since := indexer.BlockPoint{Height: 0, Hash: c.blocks[0].Hash}
			conflict1, conflict2 := tx([]byte{0x51}, 5, 1), tx([]byte{0x51}, 5, 2)

			c.mine(conflict1, conflict2)
			c.mine()

			c.onFetch = func() {
				if len(c.fetched) == addAtFetch {
					require.NoError(t, tracker.store.add(&deposit{Tx: newTx(late.TxHash(), late), Since: since, Cursor: since}, 10))
				}
			}

			require.NoError(t, tracker.scan(t.Context()))
			require.Equal(t, []indexer.Hash{conflict1.TxHash()}, spenders(t, tracker, first), "listed once")
			require.Equal(t, []indexer.Hash{conflict2.TxHash()}, spenders(t, tracker, late.TxHash()))
		})
	}
}

// AD-1310: the indexer syncs again and comes to another chain. What was found in the old one is not
// used, and a deposit that is followed meanwhile neither hides the replacement nor gets lost.
func TestTrackerReplacedChain(t *testing.T) {
	t.Parallel()

	c := newChain()
	tracker := newTestTracker(t, c, filepath.Join(t.TempDir(), "d.db"))

	old := c.send(tx(bridgeScript, 5, 1))
	require.Empty(t, spenders(t, tracker, old))
	c.mine()

	gone := c.send(tx(bridgeScript, 5, 2)) // seen at a block that will be replaced
	require.Empty(t, spenders(t, tracker, gone))

	conflict := tx([]byte{0x51}, 5, 1)
	c.mine(conflict)
	require.NoError(t, tracker.scan(t.Context()))
	require.Len(t, spenders(t, tracker, old), 1)

	requireUnavailable := func() {
		t.Helper()

		require.NoError(t, tracker.scan(t.Context()))

		_, err := tracker.Deposit(old)
		require.ErrorIs(t, err, controllers.ErrBitcoinFailureDetectionUnavailable)
	}

	mineOther := func(txs ...*wire.MsgTx) {
		c.mine(txs...)
		c.blocks[len(c.blocks)-1].Hash[31] = 0xff
	}

	c.blocks = c.blocks[:1]

	requireUnavailable()

	mineOther()
	requireUnavailable()

	during := c.send(tx(bridgeScript, 5, 3))
	require.Empty(t, spenders(t, tracker, during))

	// the new chain reaches the height of the search in the old one
	mineOther()
	require.NoError(t, tracker.scan(t.Context()))
	require.Empty(t, spenders(t, tracker, old), "the conflict is not in the new chain")

	stored, err := tracker.store.get(gone)
	require.NoError(t, err)
	require.Nil(t, stored)

	// the same transaction is found again, in its new block, and so is the one of the later deposit
	delete(c.mempool, during)

	conflict3 := tx([]byte{0x51}, 5, 3)
	mineOther(conflict, conflict3)
	require.NoError(t, tracker.scan(t.Context()))
	require.Equal(t, []indexer.Hash{conflict.TxHash()}, spenders(t, tracker, old))
	require.Equal(t, []indexer.Hash{conflict3.TxHash()}, spenders(t, tracker, during))

	found, err := tracker.Deposit(old)
	require.NoError(t, err)
	require.Equal(t, int64(3), found.Spenders[0].Height)
	require.Equal(t, c.blocks[3].Hash, found.Spenders[0].BlockHash)
}

func TestTrackerRetriesAFailedBlock(t *testing.T) {
	t.Parallel()

	c := newChain()
	tracker := newTestTracker(t, c, filepath.Join(t.TempDir(), "d.db"))
	deposit := c.send(tx(bridgeScript, 5, 1))
	require.Empty(t, spenders(t, tracker, deposit))

	conflict := tx([]byte{0x51}, 5, 1)
	c.mine(conflict)

	c.nodeErr = errors.New("node is down")

	require.ErrorContains(t, tracker.scan(t.Context()), "node is down")
	require.Empty(t, spenders(t, tracker, deposit))

	c.nodeErr = nil

	require.NoError(t, tracker.scan(t.Context()))
	require.Equal(t, []indexer.Hash{conflict.TxHash()}, spenders(t, tracker, deposit))
}
