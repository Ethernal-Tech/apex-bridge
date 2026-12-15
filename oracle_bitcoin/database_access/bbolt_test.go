package databaseaccess

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	cCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	cDatabaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_common/database_access"
	"github.com/stretchr/testify/require"
)

// AD-1276 (Codex round 5): the state processor holds the copy of an expected tx it read; the receiver
// then upgrades the row (ReplaceExpectedTx gives it another key, with the TTL). Moving the old copy to
// processed must still move the row, found by its hash, so the batch is not expected for good.
func TestMoveExpectedTxAfterUpgrade(t *testing.T) {
	t.Parallel()

	cfg := testutil.NewTestAppConfig(t, testutil.NewTestAddresses(t))

	boltDB, err := cDatabaseaccess.NewDatabase(filepath.Join(t.TempDir(), "oracle.db"), cfg)
	require.NoError(t, err)

	t.Cleanup(func() { _ = boltDB.Close() })

	register := common.NewTypeRegister()
	register.SetType(common.ChainIDStrBitcoin, reflect.TypeOf(core.BitcoinTx{}))

	db := &BBoltDatabase{}
	db.Init(boltDB, cfg, register)

	md, err := core.MarshalBtcMetadata(core.BatchExecutedBtcMetadata{
		BridgingTxType: common.BridgingTxTypeBatchExecution, BatchNonceID: 4,
	})
	require.NoError(t, err)

	old := &core.BridgeExpectedBitcoinTx{ChainID: common.ChainIDStrBitcoin, Hash: core.Hash{0xab, 4}, Metadata: md}
	upgraded := *old
	upgraded.TTL = 4_242
	upgraded.Record = []byte{1, 2, 3}
	require.NotEqual(t, old.DBKey(), upgraded.DBKey())

	require.NoError(t, db.AddExpectedTxs([]*core.BridgeExpectedBitcoinTx{old}))

	held, err := db.GetAllExpectedTxs(common.ChainIDStrBitcoin, 0) // the state processor's copy
	require.NoError(t, err)
	require.Len(t, held, 1)

	require.NoError(t, db.ReplaceExpectedTx(held[0], &upgraded))

	require.NoError(t, db.UpdateTxs(&cCore.UpdateTxsData[
		*core.BitcoinTx, *core.ProcessedBitcoinTx, *core.BridgeExpectedBitcoinTx,
	]{ExpectedProcessed: []*core.BridgeExpectedBitcoinTx{held[0]}}, nil))

	left, err := db.GetAllExpectedTxs(common.ChainIDStrBitcoin, 0)
	require.NoError(t, err)
	require.Empty(t, left, "no expected row remains for the hash")

	// the batch is processed under its upgraded row, so it is never expected again
	require.NoError(t, db.AddExpectedTxs([]*core.BridgeExpectedBitcoinTx{&upgraded}))

	left, err = db.GetAllExpectedTxs(common.ChainIDStrBitcoin, 0)
	require.NoError(t, err)
	require.Empty(t, left)
}
