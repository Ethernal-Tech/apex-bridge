package databaseaccess

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	cCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	cDatabaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_common/database_access"
	"go.etcd.io/bbolt"
)

type BBoltDatabase struct {
	cDatabaseaccess.BBoltDBBase[
		*core.BitcoinTx,
		*core.ProcessedBitcoinTx,
		*core.BridgeExpectedBitcoinTx,
	]
}

var _ core.Database = (*BBoltDatabase)(nil)

func (bd *BBoltDatabase) Init(db *bbolt.DB, appConfig *cCore.AppConfig, typeRegister common.TypeRegister) {
	bd.BBoltDBBase.DB = db
	bd.SupportedChains = make(map[string]bool, len(appConfig.BitcoinChains))
	bd.TypeRegister = typeRegister
	bd.ExpectedKeyResolver = expectedKeyByHash

	for _, chain := range appConfig.BitcoinChains {
		bd.SupportedChains[chain.ChainID] = true
	}
}

// AddExpectedTxs stores the expected txs whose chain and hash are not stored yet, expected or
// processed. The key of an expected tx holds its TTL; a row stored before the TTL was set has
// another key for the same batch, so the key alone would let a batch in twice (and a batch already
// claimed be expected again).
func (bd *BBoltDatabase) AddExpectedTxs(expectedTxs []*core.BridgeExpectedBitcoinTx) error {
	return bd.AddExpectedTxsUnless(expectedTxs, func(tx *bbolt.Tx, expected *core.BridgeExpectedBitcoinTx) (bool, error) {
		for _, name := range []string{cDatabaseaccess.ExpectedTxsBucket, cDatabaseaccess.ProcessedExpectedTxsBucket} {
			bucket := tx.Bucket(cDatabaseaccess.ChainBucket(name, expected.ChainID))
			if bucket == nil {
				continue
			}

			cursor := bucket.Cursor()

			for k, _ := cursor.First(); k != nil; k, _ = cursor.Next() {
				if bytes.HasSuffix(k, expected.Hash[:]) {
					return true, nil
				}
			}
		}

		return false, nil
	})
}

// expectedKeyByHash returns the key of the stored expected row of the chain and hash of expected (the
// bucket is the chain's). ReplaceExpectedTx changes the key of a row (the TTL is in it) while the state
// processor may hold the old copy, so a move to processed resolves the row by hash, not by the key it
// was read with. The key of expected itself is returned when no row has the hash.
func expectedKeyByHash(bucket *bbolt.Bucket, expected *core.BridgeExpectedBitcoinTx) []byte {
	if key := expected.DBKey(); bucket.Get(key) != nil {
		return key
	}

	cursor := bucket.Cursor()

	for k, _ := cursor.First(); k != nil; k, _ = cursor.Next() {
		if bytes.HasSuffix(k, expected.Hash[:]) {
			return bytes.Clone(k)
		}
	}

	return expected.DBKey()
}

// ReplaceExpectedTx replaces the expected tx old with replacement, of the same chain and hash, in
// one transaction. It does nothing when old is no longer expected (it was claimed meanwhile).
func (bd *BBoltDatabase) ReplaceExpectedTx(old, replacement *core.BridgeExpectedBitcoinTx) error {
	if old.ChainID != replacement.ChainID || old.Hash != replacement.Hash {
		return fmt.Errorf("replacement of expected tx %x is another tx %x", old.Hash, replacement.Hash)
	}

	if !bd.SupportedChains[old.ChainID] {
		return fmt.Errorf("unsupported chain: %s", old.ChainID)
	}

	data, err := json.Marshal(replacement)
	if err != nil {
		return fmt.Errorf("could not marshal expected tx: %w", err)
	}

	return bd.DB.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(cDatabaseaccess.ChainBucket(cDatabaseaccess.ExpectedTxsBucket, old.ChainID))
		if bucket.Get(old.DBKey()) == nil {
			return nil
		}

		if err := bucket.Delete(old.DBKey()); err != nil {
			return err
		}

		return bucket.Put(replacement.DBKey(), data)
	})
}

// GetSettledBatch returns the batch with the id that the oracle settled (its expected tx moved to the
// processed ones, with its record) and the confirmed tx it claimed it with. It returns nil when there
// is none: the batch is not settled, or it was settled before the oracle kept the record. It is what
// the choice of the required fee input of the next batch is derived from.
func (bd *BBoltDatabase) GetSettledBatch(chainID string, batchID uint64) (*core.SettledBatch, error) {
	if !bd.SupportedChains[chainID] {
		return nil, fmt.Errorf("unsupported chain: %s", chainID)
	}

	var expected *core.BridgeExpectedBitcoinTx

	err := bd.DB.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(cDatabaseaccess.ChainBucket(cDatabaseaccess.ProcessedExpectedTxsBucket, chainID))
		if bucket == nil {
			return nil
		}

		return bucket.ForEach(func(_, data []byte) error {
			var row core.BridgeExpectedBitcoinTx
			if err := json.Unmarshal(data, &row); err != nil {
				return err
			}

			metadata, err := core.UnmarshalBtcMetadata[core.BatchExecutedBtcMetadata](row.Metadata)
			if err != nil || metadata.BatchNonceID != batchID || row.IsInvalid {
				return nil // not a batch, or another one
			}

			expected = &row

			return nil
		})
	})
	if err != nil || expected == nil {
		return nil, err
	}

	processed, err := bd.GetProcessedTxByInnerActionTxHash(chainID, expected.Hash[:])
	if err != nil || processed == nil {
		return nil, err
	}

	return &core.SettledBatch{Expected: expected, Processed: processed}, nil
}
