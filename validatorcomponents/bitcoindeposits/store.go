package bitcoindeposits

import (
	"encoding/json"
	"time"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"go.etcd.io/bbolt"
)

const (
	dbFileMode    = 0o660
	dbOpenTimeout = 5 * time.Second
)

var depositsBucket = []byte("Deposits")

// deposit is an unconfirmed deposit that is followed.
type deposit struct {
	Tx *indexer.Tx `json:"tx"`
	// SeenAt is when the deposit was seen in the mempool, in Unix seconds
	SeenAt int64 `json:"seenAt"`
	// Since is the latest confirmed block of the indexer at that time. While the indexer syncs it can be
	// much older than SeenAt.
	Since indexer.BlockPoint `json:"since"`
	// Cursor is the last confirmed block that was looked through for this deposit. Each deposit has its
	// own, so following another one or another chain changes nothing for the rest.
	Cursor indexer.BlockPoint `json:"cursor"`
	// Spenders are the other transactions, confirmed up to Cursor, that spend an input of the deposit
	Spenders []*indexer.Tx `json:"spenders,omitempty"`
}

// store keeps the followed deposits.
type store struct {
	db *bbolt.DB
}

func newStore(path string) (*store, error) {
	db, err := bbolt.Open(path, dbFileMode, &bbolt.Options{Timeout: dbOpenTimeout})
	if err != nil {
		return nil, err
	}

	err = db.Update(func(tx *bbolt.Tx) error {
		_, err := tx.CreateBucketIfNotExists(depositsBucket)

		return err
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

func (s *store) all() (deposits []*deposit, err error) {
	err = s.db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket(depositsBucket).ForEach(func(_, data []byte) error {
			var d *deposit
			if err := json.Unmarshal(data, &d); err != nil {
				return err
			}

			deposits = append(deposits, d)

			return nil
		})
	})

	return deposits, err
}

// add starts to follow a deposit.
func (s *store) add(d *deposit, limit int) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(depositsBucket)

		if bucket.Get(d.Tx.TxID[:]) != nil {
			return nil // another request was faster
		}

		if bucket.Stats().KeyN >= limit {
			return errTooManyDeposits
		}

		return putDeposit(tx, d)
	})
}

// update stores the changed deposits and removes those that are not followed any more.
func (s *store) update(changed, removed []*deposit) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		for _, d := range changed {
			if err := putDeposit(tx, d); err != nil {
				return err
			}
		}

		for _, d := range removed {
			if err := tx.Bucket(depositsBucket).Delete(d.Tx.TxID[:]); err != nil {
				return err
			}
		}

		return nil
	})
}

func putDeposit(tx *bbolt.Tx, d *deposit) error {
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}

	return tx.Bucket(depositsBucket).Put(d.Tx.TxID[:], data)
}
