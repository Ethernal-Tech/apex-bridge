package databaseaccess_test

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	cDatabaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_common/database_access"
	"github.com/stretchr/testify/require"
)

type btcDB = cDatabaseaccess.BBoltDBBase[*core.BitcoinTx, *core.ProcessedBitcoinTx, *core.BridgeExpectedBitcoinTx]

func newBtcDB(t *testing.T) (*btcDB, *oCore.AppConfig) {
	t.Helper()

	cfg := testutil.NewTestAppConfig(t, testutil.NewTestAddresses(t))

	boltDB, err := cDatabaseaccess.NewDatabase(filepath.Join(t.TempDir(), "oracle.db"), cfg)
	require.NoError(t, err)

	t.Cleanup(func() { _ = boltDB.Close() })

	register := common.NewTypeRegister()
	register.SetType(common.ChainIDStrBitcoin, reflect.TypeOf(core.BitcoinTx{}))

	return &btcDB{
		DB: boltDB, SupportedChains: map[string]bool{common.ChainIDStrBitcoin: true}, TypeRegister: register,
	}, cfg
}

func row(seed byte, height uint64) *core.BitcoinTx {
	return &core.BitcoinTx{
		OriginChainID: common.ChainIDStrBitcoin, TxID: core.Hash{seed}, Height: height, BlockHash: core.Hash{seed, byte(height)},
	}
}

func moved(tx *core.BitcoinTx, height uint64) *core.BitcoinTx {
	to := *tx
	to.Height = height
	to.BlockHash = core.Hash{tx.TxID[0], byte(height)}

	return &to
}

func unprocessedByKey(t *testing.T, db *btcDB) map[string]*core.BitcoinTx {
	t.Helper()

	txs, err := db.GetAllUnprocessedTxs(common.ChainIDStrBitcoin, 0)
	require.NoError(t, err)

	result := make(map[string]*core.BitcoinTx, len(txs))
	for _, tx := range txs {
		result[string(tx.UnprocessedDBKey())] = tx
	}

	return result
}

func move(from, to *core.BitcoinTx) oCore.UnprocessedTxMove[*core.BitcoinTx] {
	return oCore.UnprocessedTxMove[*core.BitcoinTx]{From: from, To: to}
}

// AD-1307: MoveUnprocessed re-keys a row: it touches only the given keys and keeps the try counts.
// When the tx is already stored under the new key, or is pending, only the old row is deleted. An
// unsupported chain rolls the whole update back.
func TestMoveUnprocessed(t *testing.T) {
	t.Parallel()

	t.Run("re-keys only the given row and keeps its try counts", func(t *testing.T) {
		t.Parallel()

		db, cfg := newBtcDB(t)

		a, b := row(1, 100), row(2, 100)
		a.SubmitTryCount, a.BatchTryCount, a.RefundTryCount = 2, 3, 4

		require.NoError(t, db.AddTxs(nil, []*core.BitcoinTx{a, b}))
		require.NoError(t, db.UpdateTxs(&oCore.UpdateTxsData[*core.BitcoinTx, *core.ProcessedBitcoinTx,
			*core.BridgeExpectedBitcoinTx]{MoveUnprocessed: []oCore.UnprocessedTxMove[*core.BitcoinTx]{move(a, moved(a, 104))}},
			cfg.ChainIDConverter))

		rows := unprocessedByKey(t, db)
		require.Len(t, rows, 2)
		require.Equal(t, b, rows[string(b.UnprocessedDBKey())], "another row is not touched")

		got := rows[string(moved(a, 104).UnprocessedDBKey())]
		require.NotNil(t, got)
		require.Equal(t, uint64(104), got.Height)
		require.Equal(t, core.Hash{1, 104}, got.BlockHash)
		require.Equal(t, []uint32{2, 3, 4}, []uint32{got.SubmitTryCount, got.BatchTryCount, got.RefundTryCount})
	})

	t.Run("only deletes when the new key is taken", func(t *testing.T) {
		t.Parallel()

		db, cfg := newBtcDB(t)

		old, current := row(1, 100), row(1, 104)
		current.SubmitTryCount = 7

		require.NoError(t, db.AddTxs(nil, []*core.BitcoinTx{old, current}))
		require.NoError(t, db.UpdateTxs(&oCore.UpdateTxsData[*core.BitcoinTx, *core.ProcessedBitcoinTx,
			*core.BridgeExpectedBitcoinTx]{MoveUnprocessed: []oCore.UnprocessedTxMove[*core.BitcoinTx]{move(old, moved(old, 104))}},
			cfg.ChainIDConverter))

		rows := unprocessedByKey(t, db)
		require.Len(t, rows, 1)
		require.Equal(t, uint32(7), rows[string(current.UnprocessedDBKey())].SubmitTryCount, "the stored row is kept")
	})

	t.Run("only deletes when the tx is pending", func(t *testing.T) {
		t.Parallel()

		db, cfg := newBtcDB(t)

		pending, old := row(1, 104), row(1, 100)

		require.NoError(t, db.AddTxs(nil, []*core.BitcoinTx{pending}))
		require.NoError(t, db.UpdateTxs(&oCore.UpdateTxsData[*core.BitcoinTx, *core.ProcessedBitcoinTx,
			*core.BridgeExpectedBitcoinTx]{MoveUnprocessedToPending: []*core.BitcoinTx{pending}}, cfg.ChainIDConverter))
		require.NoError(t, db.AddTxs(nil, []*core.BitcoinTx{old}))

		require.NoError(t, db.UpdateTxs(&oCore.UpdateTxsData[*core.BitcoinTx, *core.ProcessedBitcoinTx,
			*core.BridgeExpectedBitcoinTx]{MoveUnprocessed: []oCore.UnprocessedTxMove[*core.BitcoinTx]{move(old, moved(old, 104))}},
			cfg.ChainIDConverter))

		require.Empty(t, unprocessedByKey(t, db))
	})

	// AD-1307 (security review): a tx that was already processed is not put back to be claimed
	t.Run("only deletes when the tx is processed", func(t *testing.T) {
		t.Parallel()

		db, cfg := newBtcDB(t)

		old := row(1, 100)
		processed := moved(old, 104).ToProcessedBitcoinTx(false)

		require.NoError(t, db.AddTxs([]*core.ProcessedBitcoinTx{processed}, []*core.BitcoinTx{old}))
		require.Len(t, unprocessedByKey(t, db), 1)

		require.NoError(t, db.UpdateTxs(&oCore.UpdateTxsData[*core.BitcoinTx, *core.ProcessedBitcoinTx,
			*core.BridgeExpectedBitcoinTx]{MoveUnprocessed: []oCore.UnprocessedTxMove[*core.BitcoinTx]{move(old, moved(old, 104))}},
			cfg.ChainIDConverter))

		require.Empty(t, unprocessedByKey(t, db), "the row at 100 is gone and nothing is put at 104")

		stored, err := db.GetProcessedTx(oCore.DBTxID{ChainID: common.ChainIDStrBitcoin, DBKey: processed.GetTxHash()})
		require.NoError(t, err)
		require.NotNil(t, stored, "the processed tx is kept")
	})

	t.Run("an unsupported chain rolls the update back", func(t *testing.T) {
		t.Parallel()

		db, cfg := newBtcDB(t)

		a := row(1, 100)
		other := row(2, 100)
		other.OriginChainID = "unknown"

		require.NoError(t, db.AddTxs(nil, []*core.BitcoinTx{a}))

		err := db.UpdateTxs(&oCore.UpdateTxsData[*core.BitcoinTx, *core.ProcessedBitcoinTx,
			*core.BridgeExpectedBitcoinTx]{MoveUnprocessed: []oCore.UnprocessedTxMove[*core.BitcoinTx]{
			move(a, moved(a, 104)), move(other, moved(other, 104)),
		}}, cfg.ChainIDConverter)
		require.ErrorContains(t, err, "unsupported chain")

		rows := unprocessedByKey(t, db)
		require.Len(t, rows, 1)
		require.Equal(t, a, rows[string(a.UnprocessedDBKey())], "the first move is rolled back")
	})
}
