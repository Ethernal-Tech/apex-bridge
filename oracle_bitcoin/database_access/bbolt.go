package databaseaccess

import (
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

	for _, chain := range appConfig.BitcoinChains {
		bd.SupportedChains[chain.ChainID] = true
	}
}

// batchSettlementHaltsBucket holds the BatchSettlementHalt of each chain, keyed by chain id. It is
// Bitcoin-only and is created on the first halt.
var batchSettlementHaltsBucket = []byte("BitcoinBatchSettlementHalts")

// SetBatchSettlementHalt stores the halt of a chain unless the chain is halted already: the first
// conflicting spend is the one an operator must investigate.
func (bd *BBoltDatabase) SetBatchSettlementHalt(halt *core.BatchSettlementHalt) (stored bool, err error) {
	if !bd.SupportedChains[halt.ChainID] {
		return false, fmt.Errorf("unsupported chain: %s", halt.ChainID)
	}

	data, err := json.Marshal(halt)
	if err != nil {
		return false, fmt.Errorf("could not marshal batch settlement halt: %w", err)
	}

	err = bd.DB.Update(func(tx *bbolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists(batchSettlementHaltsBucket)
		if err != nil {
			return err
		}

		if bucket.Get([]byte(halt.ChainID)) != nil {
			return nil
		}

		stored = true

		return bucket.Put([]byte(halt.ChainID), data)
	})

	return stored, err
}

// GetBatchSettlementHalt returns the halt of a chain, nil when the chain is not halted.
func (bd *BBoltDatabase) GetBatchSettlementHalt(chainID string) (*core.BatchSettlementHalt, error) {
	var halt *core.BatchSettlementHalt

	err := bd.DB.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket(batchSettlementHaltsBucket)
		if bucket == nil {
			return nil
		}

		data := bucket.Get([]byte(chainID))
		if data == nil {
			return nil
		}

		return json.Unmarshal(data, &halt)
	})

	return halt, err
}
