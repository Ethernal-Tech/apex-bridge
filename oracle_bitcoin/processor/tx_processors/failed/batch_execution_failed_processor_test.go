package failedtxprocessors

import (
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

func cancelTx(t *testing.T, txType common.BridgingTxType, batchID uint64) *core.BitcoinTx {
	t.Helper()

	data, err := core.MarshalBtcMetadata(core.BatchExecutedBtcMetadata{BridgingTxType: txType, BatchNonceID: batchID})
	require.NoError(t, err)

	return &core.BitcoinTx{
		OriginChainID: common.ChainIDStrBitcoin, TxID: core.Hash{0xca}, InnerActionHash: core.Hash{0xb0},
		Metadata: data,
	}
}

// AD-1276: the claim names the batch the bridge confirmed (txid of b), not the cancel.
func TestBatchExecutionFailedProcessor(t *testing.T) {
	t.Parallel()

	cfg := testutil.NewTestAppConfig(t, testutil.NewTestAddresses(t))
	p := NewBitcoinBatchExecutionFailedProcessor(hclog.NewNullLogger())

	require.Equal(t, core.BtcTxTypeBatchExecutionFailed, p.GetType())
	require.NoError(t, p.PreValidate(nil, cfg))

	t.Run("valid", func(t *testing.T) {
		t.Parallel()

		claims := &oCore.BridgeClaims{}
		tx := cancelTx(t, core.BtcTxTypeBatchExecutionFailed, 4)

		require.NoError(t, p.ValidateAndAddClaim(claims, tx, cfg))
		require.Len(t, claims.BatchExecutionFailedClaims, 1)
		require.Empty(t, claims.BatchExecutedClaims)

		claim := claims.BatchExecutionFailedClaims[0]
		require.Equal(t, tx.InnerActionHash[:], claim.ObservedTransactionHash)
		require.Equal(t, uint64(4), claim.BatchNonceId)
		require.Equal(t, common.ChainIDIntBitcoin, claim.ChainId)
	})

	t.Run("errors", func(t *testing.T) {
		t.Parallel()

		claims := &oCore.BridgeClaims{}

		require.ErrorContains(t,
			p.ValidateAndAddClaim(claims, cancelTx(t, common.BridgingTxTypeBatchExecution, 4), cfg), "irrelevant")

		tx := cancelTx(t, core.BtcTxTypeBatchExecutionFailed, 4)
		tx.OriginChainID = "unknown"
		require.ErrorContains(t, p.ValidateAndAddClaim(claims, tx, cfg), "not registered")

		tx = cancelTx(t, core.BtcTxTypeBatchExecutionFailed, 4)
		tx.InnerActionHash = core.Hash{}
		require.ErrorContains(t, p.ValidateAndAddClaim(claims, tx, cfg), "without the txid")

		tx.Metadata = nil
		require.Error(t, p.ValidateAndAddClaim(claims, tx, cfg))

		require.Empty(t, claims.BatchExecutionFailedClaims)
	})
}
