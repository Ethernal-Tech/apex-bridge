package relayer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/btcsuite/btcd/wire/v2"
	"go.etcd.io/bbolt"
)

var bitcoinSubmissionBucket = []byte("bitcoinSubmission")

// BitcoinSubmission is what the Bitcoin relayer remembers about the last batch it submitted. It
// is the input of the stuck-transaction routine: it rebroadcasts RawTx if the node evicted it,
// boosts it HSubmit + BoostAfterBlocks and broadcasts CancelRawTx (cancel_b) at
// HSubmit + CancelAfterBlocks.
type BitcoinSubmission struct {
	BatchID uint64 `json:"batchId"`
	// TxID is the txid (hex) of the batch transaction b.
	TxID string `json:"txId"`
	// HSubmit is the height of the chain tip when the batch was first submitted; 0 when no node
	// could tell it yet.
	HSubmit int64 `json:"hSubmit"`
	// Accepted is set once a broadcaster took b (or already knew it). A record written before the
	// broadcast has it unset.
	Accepted bool `json:"accepted,omitempty"`
	// Conflict is set when a node reported that inputs of b are missing or spent.
	Conflict bool `json:"conflict,omitempty"`
	// RawTx is the signed batch transaction b (witness serialization).
	RawTx []byte `json:"rawTx"`
	// CancelRawTx is the signed cancel_b; empty when the batch has none.
	CancelRawTx []byte `json:"cancelRawTx,omitempty"`
}

// BitcoinSubmissionStore keeps the last BitcoinSubmission of a chain in its own bbolt file.
type BitcoinSubmissionStore struct {
	db      *bbolt.DB
	chainID string
}

// NewBitcoinSubmissionStore opens (and creates) the bbolt file at filePath.
func NewBitcoinSubmissionStore(filePath, chainID string) (*BitcoinSubmissionStore, error) {
	if err := os.MkdirAll(filepath.Dir(filePath), 0o750); err != nil {
		return nil, fmt.Errorf("could not create db directory: %w", err)
	}

	// the timeout turns a file that another process holds into an error instead of a hang
	db, err := bbolt.Open(filePath, 0o600, &bbolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, fmt.Errorf("could not open bitcoin relayer db %s (is another process using it?): %w",
			filePath, err)
	}

	err = db.Update(func(tx *bbolt.Tx) error {
		_, err := tx.CreateBucketIfNotExists(bitcoinSubmissionBucket)

		return err
	})
	if err != nil {
		_ = db.Close()

		return nil, fmt.Errorf("could not create bucket: %w", err)
	}

	return &BitcoinSubmissionStore{db: db, chainID: chainID}, nil
}

// Close closes the database.
func (s *BitcoinSubmissionStore) Close() error { return s.db.Close() }

// Get returns the last submission, or nil when there is none.
func (s *BitcoinSubmissionStore) Get() (*BitcoinSubmission, error) {
	var result *BitcoinSubmission

	err := s.db.View(func(tx *bbolt.Tx) error {
		raw := tx.Bucket(bitcoinSubmissionBucket).Get([]byte(s.chainID))
		if raw == nil {
			return nil
		}

		result = new(BitcoinSubmission)

		return json.Unmarshal(raw, result)
	})
	if err != nil {
		return nil, fmt.Errorf("could not read bitcoin submission: %w", err)
	}

	return result, nil
}

// Put stores the submission. The record of the same batch transaction keeps its first known
// HSubmit: a retry, or the update after the broadcast, must not push the boost and cancel heights
// forward.
func (s *BitcoinSubmissionStore) Put(sub *BitcoinSubmission) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(bitcoinSubmissionBucket)
		key := []byte(s.chainID)

		if raw := bucket.Get(key); raw != nil {
			var prev BitcoinSubmission
			if err := json.Unmarshal(raw, &prev); err != nil {
				return fmt.Errorf("could not read previous bitcoin submission: %w", err)
			}

			if prev.BatchID == sub.BatchID && prev.TxID == sub.TxID && prev.HSubmit > 0 {
				sub.HSubmit = prev.HSubmit
			}
		}

		raw, err := json.Marshal(sub)
		if err != nil {
			return err
		}

		return bucket.Put(key, raw)
	})
}

func serializeTx(tx *wire.MsgTx) ([]byte, error) {
	if tx == nil {
		return nil, errors.New("nil transaction")
	}

	var buf bytes.Buffer
	if err := tx.Serialize(&buf); err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}
