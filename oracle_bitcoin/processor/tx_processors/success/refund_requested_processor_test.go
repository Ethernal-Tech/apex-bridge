package successtxprocessors

import (
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

func refundTx(t *testing.T, sender string, valueSats int64) *core.BitcoinTx {
	t.Helper()

	data, err := core.MarshalBtcMetadata(core.RefundBridgingRequestBtcMetadata{
		BridgingTxType: common.TxTypeRefundRequest, SenderAddr: sender, DestinationChainID: common.ChainIDStrNexus,
	})
	require.NoError(t, err)

	return &core.BitcoinTx{
		OriginChainID: common.ChainIDStrBitcoin, TxID: core.Hash{5}, Value: core.SatsWei(valueSats), Metadata: data,
	}
}

func TestRefundRequestProcessor(t *testing.T) {
	t.Parallel()

	addrs := core.NewTestAddresses(t)
	cfg := core.NewTestAppConfig(t, addrs)
	user, _ := core.P2WPKH(t, testUserAddrSeed)
	p := NewRefundRequestProcessor(hclog.NewNullLogger())

	require.Equal(t, common.TxTypeRefundRequest, p.GetType())

	t.Run("valid", func(t *testing.T) {
		t.Parallel()

		tx := refundTx(t, user, 50_000)
		claims := &oCore.BridgeClaims{}

		require.NoError(t, p.ValidateAndAddClaim(claims, tx, cfg))
		require.Len(t, claims.RefundRequestClaims, 1)

		claim := claims.RefundRequestClaims[0]
		require.Equal(t, user, claim.OriginSenderAddress)
		require.Equal(t, tx.TxID[:], claim.OriginTransactionHash)
		require.Equal(t, core.SatsWei(50_000), claim.OriginAmount) // tracked path
		require.Equal(t, core.SatsWei(50_000), claim.TokenAmounts[0].AmountCurrency)
		require.False(t, claim.ShouldDecrementHotWallet)
	})

	t.Run("decrements the hot wallet after a batch try", func(t *testing.T) {
		t.Parallel()

		tx := refundTx(t, user, 50_000)
		tx.BatchTryCount = 1
		claims := &oCore.BridgeClaims{}

		require.NoError(t, p.ValidateAndAddClaim(claims, tx, cfg))
		require.True(t, claims.RefundRequestClaims[0].ShouldDecrementHotWallet)
	})

	t.Run("refund below the dust limit", func(t *testing.T) {
		t.Parallel()

		// what is left after the minimum bridging fee is dust
		tx := refundTx(t, user, core.TestMinFeeSats+100)

		require.Error(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, cfg))
	})

	t.Run("value does not cover the fee", func(t *testing.T) {
		t.Parallel()

		require.Error(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, refundTx(t, user, core.TestMinFeeSats), cfg))
	})

	t.Run("non standard or invalid refund address", func(t *testing.T) {
		t.Parallel()

		require.Error(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, refundTx(t, "", 50_000), cfg))
		require.Error(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, refundTx(t, "not-an-address", 50_000), cfg))
	})

	t.Run("try count exceeded", func(t *testing.T) {
		t.Parallel()

		tx := refundTx(t, user, 50_000)
		tx.RefundTryCount = 100

		require.ErrorContains(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, cfg), "try count exceeded")
	})

	t.Run("chain not registered and value not set", func(t *testing.T) {
		t.Parallel()

		tx := refundTx(t, user, 50_000)
		tx.OriginChainID = "unknown"
		require.ErrorContains(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, cfg), "unsupported chain")

		tx = refundTx(t, user, 50_000)
		tx.Value = nil
		require.ErrorContains(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, cfg), "value is not set")
	})

	t.Run("bad metadata", func(t *testing.T) {
		t.Parallel()

		tx := refundTx(t, user, 50_000)
		tx.Metadata = nil

		require.Error(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, cfg))
	})

	t.Run("bridging prevalidate checks the try counts", func(t *testing.T) {
		t.Parallel()

		tx := refundTx(t, user, 50_000)
		require.NoError(t, p.HandleBridgingProcessorPreValidate(tx, cfg))

		tx.BatchTryCount = 100
		require.ErrorContains(t, p.HandleBridgingProcessorPreValidate(tx, cfg), "try count exceeded")
	})
}
