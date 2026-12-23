package bitcoindeposits

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"go.etcd.io/bbolt"
)

const (
	dbFileMode    = 0o660
	dbOpenTimeout = 5 * time.Second
)

var (
	depositsBucket = []byte("Deposits")
	cursorBucket   = []byte("Cursor")
	cursorKey      = []byte("cursor")
)

// deposit is an unconfirmed deposit that is followed.
type deposit struct {
	Tx *indexer.Tx `json:"tx"`
	// Since is the latest confirmed block when the deposit was seen in the mempool
	Since indexer.BlockPoint `json:"since"`
	// Spenders are the other confirmed transactions that spend an input of the deposit
	Spenders []*indexer.Tx `json:"spenders,omitempty"`
}

func (d *deposit) hasSpender(txid indexer.Hash) bool {
	return slices.ContainsFunc(d.Spenders, func(tx *indexer.Tx) bool { return tx.TxID == txid })
}

// store keeps the followed deposits and the last block that was looked through for them.
type store struct {
	db *bbolt.DB
}

func newStore(path string) (*store, error) {
	db, err := bbolt.Open(path, dbFileMode, &bbolt.Options{Timeout: dbOpenTimeout})
	if err != nil {
		return nil, err
	}

	err = db.Update(func(tx *bbolt.Tx) error {
		for _, name := range [][]byte{depositsBucket, cursorBucket} {
			if _, err := tx.CreateBucketIfNotExists(name); err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		_ = db.Close()

		return nil, err
	}

	return &store{db: db}, nil
}

func (s *store) close() error {
	return s.db.Close()
}

// get returns nil for a deposit that is not followed.
func (s *store) get(txid indexer.Hash) (result *deposit, err error) {
	err = s.db.View(func(tx *bbolt.Tx) error {
		data := tx.Bucket(depositsBucket).Get(txid[:])
		if data == nil {
			return nil
		}

		return json.Unmarshal(data, &result)
	})

	return result, err
}

// snapshot is what a block is looked through with.
type snapshot struct {
	deposits []*deposit
	// cursor is the last block looked through; it is set when there are deposits
	cursor indexer.BlockPoint
	// added changes with every deposit that is added
	added uint64
}

func (s *store) snapshot() (*snapshot, error) {
	result := &snapshot{}

	err := s.db.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(depositsBucket)
		result.added = bucket.Sequence()

		cursor, err := getCursor(tx)
		if err != nil {
			return err
		}

		if cursor != nil {
			result.cursor = *cursor
		}

		return bucket.ForEach(func(_, data []byte) error {
			var d *deposit
			if err := json.Unmarshal(data, &d); err != nil {
				return err
			}

			result.deposits = append(result.deposits, d)

			return nil
		})
	})

	return result, err
}

// add starts to follow a deposit. A block above d.Since may have been looked through already, without
// this deposit, so the search goes back to d.Since. Finding a spender again changes nothing.
func (s *store) add(d *deposit, limit int) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(depositsBucket)

		if bucket.Get(d.Tx.TxID[:]) != nil {
			return nil // another request was faster
		}

		count := bucket.Stats().KeyN
		if count >= limit {
			return errTooManyDeposits
		}

		cursor, err := getCursor(tx)
		if err != nil {
			return err
		}

		if count == 0 || cursor == nil || cursor.Height > d.Since.Height {
			if err := putCursor(tx, d.Since); err != nil {
				return err
			}
		}

		// a block that is looked through right now is not looked through for this deposit, see advance
		if _, err := bucket.NextSequence(); err != nil {
			return err
		}

		return putDeposit(tx, d)
	})
}

// advance stores what the block to, the one after the snapshot, changed. It does nothing when a deposit
// was added after the snapshot: the block is looked through again then, for the new deposit too.
func (s *store) advance(from *snapshot, to indexer.BlockPoint, changed, done []*deposit) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		if tx.Bucket(depositsBucket).Sequence() != from.added {
			return nil
		}

		for _, d := range changed {
			if err := putDeposit(tx, d); err != nil {
				return err
			}
		}

		for _, d := range done {
			if err := tx.Bucket(depositsBucket).Delete(d.Tx.TxID[:]); err != nil {
				return err
			}
		}

		return putCursor(tx, to)
	})
}

func (s *store) clear() error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		if err := tx.DeleteBucket(depositsBucket); err != nil {
			return err
		}

		_, err := tx.CreateBucket(depositsBucket)

		return err
	})
}

func putDeposit(tx *bbolt.Tx, d *deposit) error {
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}

	return tx.Bucket(depositsBucket).Put(d.Tx.TxID[:], data)
}

func getCursor(tx *bbolt.Tx) (*indexer.BlockPoint, error) {
	data := tx.Bucket(cursorBucket).Get(cursorKey)
	if data == nil {
		return nil, nil
	}

	var result indexer.BlockPoint
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, err
	}

	return &result, nil
}

func putCursor(tx *bbolt.Tx, point indexer.BlockPoint) error {
	data, err := json.Marshal(point)
	if err != nil {
		return err
	}

	return tx.Bucket(cursorBucket).Put(cursorKey, data)
}
