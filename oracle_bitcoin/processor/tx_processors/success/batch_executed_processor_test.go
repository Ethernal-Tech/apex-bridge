package successtxprocessors

import (
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

func batchTx(t *testing.T, batchID uint64) *core.BitcoinTx {
	t.Helper()

	data, err := core.MarshalBtcMetadata(core.BatchExecutedBtcMetadata{
		BridgingTxType: common.BridgingTxTypeBatchExecution, BatchNonceID: batchID,
	})
	require.NoError(t, err)

	id := core.Hash{9, 9}

	return &core.BitcoinTx{OriginChainID: common.ChainIDStrBitcoin, TxID: id, InnerActionHash: id, Metadata: data}
}

func TestBatchExecutedProcessor(t *testing.T) {
	t.Parallel()

	cfg := testutil.NewTestAppConfig(t, testutil.NewTestAddresses(t))
	p := NewBitcoinBatchExecutedProcessor(hclog.NewNullLogger())

	require.Equal(t, common.BridgingTxTypeBatchExecution, p.GetType())

	t.Run("valid", func(t *testing.T) {
		t.Parallel()

		tx := batchTx(t, 7)
		claims := &oCore.BridgeClaims{}

		require.NoError(t, p.ValidateAndAddClaim(claims, tx, cfg))
		require.Len(t, claims.BatchExecutedClaims, 1)
		require.Equal(t, tx.TxID[:], claims.BatchExecutedClaims[0].ObservedTransactionHash)
		require.Equal(t, uint64(7), claims.BatchExecutedClaims[0].BatchNonceId)
		require.Equal(t, common.ChainIDIntBitcoin, claims.BatchExecutedClaims[0].ChainId)
	})

	t.Run("inner action hash is not the txid", func(t *testing.T) {
		t.Parallel()

		tx := batchTx(t, 7)
		tx.InnerActionHash = core.Hash{1}

		require.ErrorContains(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, cfg), "inner action hash")
	})

	t.Run("chain not registered", func(t *testing.T) {
		t.Parallel()

		tx := batchTx(t, 7)
		tx.OriginChainID = "unknown"

		require.ErrorContains(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, cfg), "not registered")
	})

	t.Run("other metadata type", func(t *testing.T) {
		t.Parallel()

		tx := batchTx(t, 7)
		tx.Metadata = []byte(`{"t":"bridge"}`)

		require.ErrorContains(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, cfg), "irrelevant")
	})

	t.Run("bad metadata", func(t *testing.T) {
		t.Parallel()

		tx := batchTx(t, 7)
		tx.Metadata = nil

		require.Error(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, cfg))
	})
}
