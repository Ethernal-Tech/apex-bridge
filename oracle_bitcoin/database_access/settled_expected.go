package databaseaccess

import (
	"encoding/json"
	"fmt"

	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	cDatabaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_common/database_access"
	"go.etcd.io/bbolt"
)

// GetSettledExpectedTx returns the expected tx of batch batchID that was moved to the processed
// expected txs (its record is what the oracle checked the settlement against); nil when there is none.
// A batch id is never 0 (the bridge numbers batches from 1). It scans the bucket, which is fine for
// the rare spend it serves; an index by batch id is a follow-up if that changes.
func (bd *BBoltDatabase) GetSettledExpectedTx(chainID string, batchID uint64) (*core.BridgeExpectedBitcoinTx, error) {
	if !bd.SupportedChains[chainID] {
		return nil, fmt.Errorf("unsupported chain: %s", chainID)
	}

	var result *core.BridgeExpectedBitcoinTx

	err := bd.DB.View(func(tx *bbolt.Tx) error {
		cursor := tx.Bucket(cDatabaseaccess.ChainBucket(cDatabaseaccess.ProcessedExpectedTxsBucket, chainID)).Cursor()

		for k, v := cursor.First(); k != nil; k, v = cursor.Next() {
			var expected core.BridgeExpectedBitcoinTx

			if err := json.Unmarshal(v, &expected); err != nil {
				return err
			}

			metadata, err := core.UnmarshalBtcMetadata[core.BatchExecutedBtcMetadata](expected.Metadata)
			if err != nil || metadata.BatchNonceID != batchID {
				continue
			}

			result = &expected

			return nil
		}

		return nil
	})

	return result, err
}
