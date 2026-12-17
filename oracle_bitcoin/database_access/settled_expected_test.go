package databaseaccess

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	cDatabaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_common/database_access"
	"github.com/stretchr/testify/require"
)

func TestGetSettledExpectedTx(t *testing.T) {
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
		BridgingTxType: common.BridgingTxTypeBatchExecution, BatchNonceID: 5,
	})
	require.NoError(t, err)

	expected := &core.BridgeExpectedBitcoinTx{
		ChainID: common.ChainIDStrBitcoin, Hash: core.Hash{9}, Metadata: md, Record: []byte{1, 2},
	}
	require.NoError(t, db.AddExpectedTxs([]*core.BridgeExpectedBitcoinTx{expected}))

	// still in flight: not a settled batch
	got, err := db.GetSettledExpectedTx(common.ChainIDStrBitcoin, 5)
	require.NoError(t, err)
	require.Nil(t, got)

	require.NoError(t, db.UpdateTxs(
		&core.BitcoinUpdateTxsData{ExpectedProcessed: []*core.BridgeExpectedBitcoinTx{expected}},
		cfg.ChainIDConverter))

	got, err = db.GetSettledExpectedTx(common.ChainIDStrBitcoin, 5)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, expected.Hash, got.Hash)
	require.Equal(t, []byte{1, 2}, got.Record)

	got, err = db.GetSettledExpectedTx(common.ChainIDStrBitcoin, 6)
	require.NoError(t, err)
	require.Nil(t, got)

	_, err = db.GetSettledExpectedTx("unknown", 5)
	require.Error(t, err)
}
