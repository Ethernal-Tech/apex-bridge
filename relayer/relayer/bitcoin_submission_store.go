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
	// Accepted is set once a broadcaster took b (or already knew it), and, for a fallback, the
	// node itself knows b. false means UNKNOWN, not rejected: a record written before the
	// broadcast, or after an attempt that failed, has it unset, and the tx can still be live on
	// the network (a fallback may have relayed it). The stuck-tx routine needs its own rule for
	// such a record (ask its node) and must not use AttemptHeight as HSubmit.
	Accepted bool `json:"accepted,omitempty"`
	// AcceptedBy is the index of the broadcaster that accepted b (0 is the node, 1.. the
	// fallbacks); meaningful only when Accepted.
	AcceptedBy int `json:"acceptedBy,omitempty"`
	// HSubmit is the height of the node's chain tip at the FIRST acceptance of b. It is set only
	// together with Accepted, from the primary node only, and never changes afterwards. 0 means
	// UNKNOWN (the node did not answer the tip): the stuck-tx routine fills it from its own node.
	HSubmit int64 `json:"hSubmit"`
	// AttemptHeight is the height the node reported at the latest attempt; informational, it is
	// not an acceptance height and the stuck-tx routine must not use it as HSubmit.
	AttemptHeight int64 `json:"attemptHeight,omitempty"`
	// Conflict is set when a node reported that inputs of b are missing or spent. An acceptance
	// clears it: it proves that the inputs exist.
	Conflict bool `json:"conflict,omitempty"`
	// RawTx is the signed batch transaction b (witness serialization).
	RawTx []byte `json:"rawTx"`
	// CancelRawTx is the signed cancel_b; empty when the batch has none.
	CancelRawTx []byte `json:"cancelRawTx,omitempty"`
	// BatchRecord is the batch record (btcwallet.EncodeBatch) b and cancel_b were assembled
	// from; the stuck-tx routine reads the fees and sizes of the parents of its CPFP children
	// from it, which a node that has evicted b cannot tell.
	BatchRecord []byte `json:"batchRecord,omitempty"`

	// The fields below belong to the stuck-tx routine; Put carries them over for the same batch.

	// Boost is the CPFP child of b the routine built last. It is stored before it is sent, so a
	// restart never builds a second one for the same target rate.
	Boost *BitcoinBoost `json:"boost,omitempty"`
	// CancelStarted is set when the routine began to broadcast cancel_b; from then on it never
	// rebroadcasts b.
	CancelStarted bool `json:"cancelStarted,omitempty"`
	// CancelBoost is the CPFP child that goes with cancel_b in a package.
	CancelBoost *BitcoinBoost `json:"cancelBoost,omitempty"`
}

// BitcoinBoost is a CPFP child of the relayer.
type BitcoinBoost struct {
	TxID string `json:"txId"`
	// RawTx is the signed child.
	RawTx []byte `json:"rawTx"`
	// FeeRateSatPerKvB is the target rate it was built for; FeeSats what it pays.
	FeeRateSatPerKvB int64 `json:"feeRate"`
	FeeSats          int64 `json:"fee"`
	// Height is the chain height at which it was built.
	Height int64 `json:"height"`
	// SiblingFee and ReplacedFee are what the child was built to pay for (foreign children of b,
	// what cancel_b replaces); a child is rebuilt when they have grown.
	SiblingFee  int64 `json:"siblingFee,omitempty"`
	ReplacedFee int64 `json:"replacedFee,omitempty"`
	// Accepted is set when the node took the child. Rejected holds the node's reason when it
	// refused it for good (a replacement the node will not take); it is cleared by a new boost.
	Accepted bool   `json:"accepted,omitempty"`
	Rejected string `json:"rejected,omitempty"`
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

// Put stores the submission and writes the merged record back into sub. For the same batch and
// txid as the stored record, an acceptance is never lost and its height is never replaced: the
// first accepted HSubmit and AcceptedBy are kept, a later attempt only updates AttemptHeight.
// A record that is not accepted carries no HSubmit (a height taken before an acceptance is
// not one) and keeps the Conflict of the stored record of the same tx; an accepted one carries no
// Conflict.
func (s *BitcoinSubmissionStore) Put(sub *BitcoinSubmission) error {
	return s.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(bitcoinSubmissionBucket)
		key := []byte(s.chainID)

		if raw := bucket.Get(key); raw != nil {
			var prev BitcoinSubmission
			if err := json.Unmarshal(raw, &prev); err != nil {
				return fmt.Errorf("could not read previous bitcoin submission: %w", err)
			}

			if prev.BatchID == sub.BatchID && prev.TxID == sub.TxID {
				sub.Boost, sub.CancelStarted, sub.CancelBoost = prev.Boost, prev.CancelStarted, prev.CancelBoost

				if prev.Accepted {
					sub.Accepted, sub.AcceptedBy, sub.HSubmit = true, prev.AcceptedBy, prev.HSubmit
				} else {
					// a poll in which nothing answered must not forget a conflict; only an
					// acceptance clears it (below)
					sub.Conflict = sub.Conflict || prev.Conflict
				}
			}
		}

		if !sub.Accepted {
			sub.HSubmit, sub.AcceptedBy = 0, 0
		} else {
			sub.Conflict = false
		}

		raw, err := json.Marshal(sub)
		if err != nil {
			return err
		}

		return bucket.Put(key, raw)
	})
}

// Update applies mutate to the stored submission of batchID and txID and writes it back as it
// is (Put's merge rules do not apply). It returns false, without calling mutate, when the store
// holds another batch: a routine that read a record earlier must never write over its successor.
func (s *BitcoinSubmissionStore) Update(
	batchID uint64, txID string, mutate func(*BitcoinSubmission),
) (bool, error) {
	var ok bool

	err := s.db.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(bitcoinSubmissionBucket)
		key := []byte(s.chainID)

		raw := bucket.Get(key)
		if raw == nil {
			return nil
		}

		var sub BitcoinSubmission
		if err := json.Unmarshal(raw, &sub); err != nil {
			return fmt.Errorf("could not read bitcoin submission: %w", err)
		}

		if sub.BatchID != batchID || sub.TxID != txID {
			return nil
		}

		mutate(&sub)

		out, err := json.Marshal(&sub)
		if err != nil {
			return err
		}

		ok = true

		return bucket.Put(key, out)
	})

	return ok, err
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
