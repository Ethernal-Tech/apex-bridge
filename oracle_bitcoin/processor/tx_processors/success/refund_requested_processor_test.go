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

func refundTx(t *testing.T, sender string, valueSats int64) *core.BitcoinTx {
	t.Helper()

	data, err := core.MarshalBtcMetadata(core.RefundBridgingRequestBtcMetadata{
		BridgingTxType: common.TxTypeRefundRequest, SenderAddr: sender, DestinationChainID: common.ChainIDStrNexus,
	})
	require.NoError(t, err)

	return &core.BitcoinTx{
		OriginChainID: common.ChainIDStrBitcoin, TxID: core.Hash{5}, Value: testutil.SatsWei(valueSats), Metadata: data,
	}
}

func TestRefundRequestProcessor(t *testing.T) {
	t.Parallel()

	addrs := testutil.NewTestAddresses(t)
	cfg := testutil.NewTestAppConfig(t, addrs)
	user, _ := testutil.P2WPKH(t, testUserAddrSeed)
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
		require.Equal(t, testutil.SatsWei(50_000), claim.OriginAmount) // tracked path
		require.Equal(t, testutil.SatsWei(50_000), claim.TokenAmounts[0].AmountCurrency)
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

	// AD-1271: the refund tracks at the source what the bridging claim would: the fees always, the
	// whole value only on a tracked path
	t.Run("untracked path tracks the fees only", func(t *testing.T) {
		t.Parallel()

		cfg2 := testutil.NewTestAppConfig(t, addrs)
		cfg2.BitcoinChains[common.ChainIDStrBitcoin].DestinationChains[common.ChainIDStrNexus][0].TrackSourceToken = false

		tx := refundTx(t, user, 50_000)
		tx.BatchTryCount = 1 // refund after a failed batch
		md := core.RefundBridgingRequestBtcMetadata{
			BridgingTxType: common.TxTypeRefundRequest, SenderAddr: user, DestinationChainID: common.ChainIDStrNexus,
			BridgingFee: testutil.SatsWei(1_500), OperationFee: testutil.SatsWei(600),
		}
		data, err := core.MarshalBtcMetadata(md)
		require.NoError(t, err)

		tx.Metadata = data
		claims := &oCore.BridgeClaims{}

		require.NoError(t, p.ValidateAndAddClaim(claims, tx, cfg2))
		claim := claims.RefundRequestClaims[0]
		require.Equal(t, testutil.SatsWei(2_100), claim.OriginAmount)
		require.True(t, claim.ShouldDecrementHotWallet)
		require.Equal(t, testutil.SatsWei(50_000), claim.TokenAmounts[0].AmountCurrency)

		// without fees in the metadata nothing is tracked
		tx = refundTx(t, user, 50_000)
		claims = &oCore.BridgeClaims{}

		require.NoError(t, p.ValidateAndAddClaim(claims, tx, cfg2))
		require.Zero(t, claims.RefundRequestClaims[0].OriginAmount.Sign())
	})

	t.Run("refund below the dust limit", func(t *testing.T) {
		t.Parallel()

		// what is left after the minimum bridging fee is dust
		tx := refundTx(t, user, testutil.TestMinFeeSats+100)

		require.Error(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, cfg))
	})

	t.Run("value does not cover the fee", func(t *testing.T) {
		t.Parallel()

		require.Error(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, refundTx(t, user, testutil.TestMinFeeSats), cfg))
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

// AD-1271: a refund after a failed batch tracks exactly the source total the bridging claim added,
// with the rounding remainder and the amount of a fee address receiver included.
func TestRefundOriginAmountEqualsBridgingSourceTotal(t *testing.T) {
	t.Parallel()

	f := newBridgingFixture(t)
	refund := NewRefundRequestProcessor(hclog.NewNullLogger())
	bridging, _ := newProcessors(false)

	tests := []struct {
		name     string
		dest     string
		receiver string
		amount   int64
		tracked  bool
	}{
		{"evm tracked", common.ChainIDStrNexus, testutil.TestEthAddr, 100_000, true},
		{"cardano with remainder, tracked", common.ChainIDStrPrime, testutil.TestCardanoAddr, 100_099, true},
		{"cardano with remainder, untracked", common.ChainIDStrPrime, testutil.TestCardanoAddr, 100_099, false},
		{"fee address receiver, tracked", common.ChainIDStrPrime, testutil.TestPrimeFeeAdr, 100_037, true},
		{"fee address receiver, untracked", common.ChainIDStrPrime, testutil.TestPrimeFeeAdr, 100_037, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := testutil.NewTestAppConfig(t, f.addrs)

			pairs := cfg.BitcoinChains[common.ChainIDStrBitcoin].DestinationChains[tc.dest]
			for i := range pairs {
				pairs[i].TrackSourceToken = tc.tracked
			}

			md := f.metadata(tc.dest, tc.receiver, tc.amount)
			tx := f.tx(t, md, tc.amount+testBridgingFee+testOperationFee)
			tx.BatchTryCount = 1

			bridgingClaims := &oCore.BridgeClaims{}
			require.NoError(t, bridging.ValidateAndAddClaim(bridgingClaims, tx, cfg))
			require.Len(t, bridgingClaims.BridgingRequestClaims, 1)

			refundClaims := &oCore.BridgeClaims{}
			require.NoError(t, refund.ValidateAndAddClaim(refundClaims, tx, cfg))
			require.Len(t, refundClaims.RefundRequestClaims, 1)

			require.True(t, refundClaims.RefundRequestClaims[0].ShouldDecrementHotWallet)
			require.Equal(t, bridgingClaims.BridgingRequestClaims[0].NativeCurrencyAmountSource,
				refundClaims.RefundRequestClaims[0].OriginAmount)
		})
	}
}
