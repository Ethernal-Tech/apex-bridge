package successtxprocessors

import (
	"math/big"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

// runeDeposit is a deposit of 5.00000099 of the rune to Prime, which has 6 decimals.
const (
	runeDepositUnits = int64(500_000_099)
	runeDepositSats  = txbuilder.RunePostage + testBridgingFee + testOperationFee
)

func newRuneDeposit(
	t *testing.T, change func(*core.BridgingRequestBtcMetadata, *core.BitcoinTx, *oCore.AppConfig),
) (*core.BitcoinTx, *oCore.AppConfig) {
	t.Helper()

	f := newBridgingFixture(t)
	testutil.AddRune(f.appConfig)

	md := f.metadata(common.ChainIDStrPrime, testutil.TestCardanoAddr, runeDepositUnits)
	md.SenderAddr, _ = testutil.P2TR(t, 3)
	md.Transactions[0].TokenID = testutil.TestRuneTokenID

	tx := f.tx(t, md, runeDepositSats)
	tx.Runes = testutil.SatsWei(runeDepositUnits)

	if change != nil {
		change(&md, tx, f.appConfig)

		data, err := core.MarshalBtcMetadata(md)
		require.NoError(t, err)

		tx.Metadata = data
	}

	return tx, f.appConfig
}

// AD-1280
func TestRuneDeposit(t *testing.T) {
	t.Parallel()

	tx, appConfig := newRuneDeposit(t, nil)
	claims := &oCore.BridgeClaims{}
	bridging, refund := newProcessors(true)

	require.NoError(t, bridging.ValidateAndAddClaim(claims, tx, appConfig))
	require.Empty(t, claims.RefundRequestClaims)
	require.Len(t, claims.BridgingRequestClaims, 1)

	claim := claims.BridgingRequestClaims[0]
	credited, primeFee := common.DfmToWei(big.NewInt(5_000_000)), common.DfmToWei(big.NewInt(1_000_000))

	require.Equal(t, []oCore.BridgingRequestReceiver{
		{DestinationAddress: testutil.TestCardanoAddr, Amount: credited, AmountWrapped: big.NewInt(0),
			TokenId: testutil.TestPrimeTokenID},
		{DestinationAddress: testutil.TestPrimeFeeAdr, Amount: primeFee, AmountWrapped: big.NewInt(0)},
	}, claim.Receivers)
	require.Equal(t, testutil.SatsWei(runeDepositSats), claim.NativeCurrencyAmountSource)
	require.Equal(t, tx.Runes, claim.WrappedTokenAmountSource)
	require.Equal(t, new(big.Int).Add(credited, primeFee), claim.NativeCurrencyAmountDestination)
	require.Zero(t, claim.WrappedTokenAmountDestination.Sign())

	// after a failed batch the refund takes back exactly what the claim added
	tx.BatchTryCount = 1
	refundClaims := &oCore.BridgeClaims{}

	require.NoError(t, refund.ValidateAndAddClaim(refundClaims, tx, appConfig))
	require.Len(t, refundClaims.RefundRequestClaims, 1)

	refunded := refundClaims.RefundRequestClaims[0]
	require.True(t, refunded.ShouldDecrementHotWallet)
	require.Equal(t, claim.NativeCurrencyAmountSource, refunded.OriginAmount)
	require.Equal(t, claim.WrappedTokenAmountSource, refunded.OriginWrappedAmount)
	require.Equal(t, []oCore.RefundTokenAmount{{
		TokenId: testutil.TestRuneTokenID, AmountCurrency: tx.Value, AmountTokens: tx.Runes,
	}}, refunded.TokenAmounts)
}

func TestRuneDepositRefused(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change  func(*core.BridgingRequestBtcMetadata, *core.BitcoinTx, *oCore.AppConfig)
		message string
	}{
		"more than arrived": {func(md *core.BridgingRequestBtcMetadata, _ *core.BitcoinTx, _ *oCore.AppConfig) {
			md.Transactions[0].Amount = testutil.SatsWei(runeDepositUnits + 1)
		}, "that arrived"},
		"nothing arrived": {func(_ *core.BridgingRequestBtcMetadata, tx *core.BitcoinTx, _ *oCore.AppConfig) {
			tx.Runes = nil
		}, "without runes"},
		"bitcoin requested": {func(md *core.BridgingRequestBtcMetadata, _ *core.BitcoinTx, _ *oCore.AppConfig) {
			md.Transactions[0].TokenID = testutil.TestBitcoinCurrencyID
		}, "that arrived"},
		"bitcoin above the postage": {func(_ *core.BridgingRequestBtcMetadata, tx *core.BitcoinTx, _ *oCore.AppConfig) {
			tx.Value = testutil.SatsWei(runeDepositSats + 1)
		}, "tx value is not equal"},
		"bridging fee below the minimum": {func(md *core.BridgingRequestBtcMetadata, tx *core.BitcoinTx, _ *oCore.AppConfig) {
			md.BridgingFee = testutil.SatsWei(testutil.TestMinFeeSats - 1)
			tx.Value = testutil.SatsWei(txbuilder.RunePostage + testutil.TestMinFeeSats - 1 + testOperationFee)
		}, "bridging fee"},
		"fee address of Prime": {func(md *core.BridgingRequestBtcMetadata, _ *core.BitcoinTx, _ *oCore.AppConfig) {
			md.Transactions[0].Address = testutil.TestPrimeFeeAdr
		}, "cannot be a bridging fee"},
		"receiver of another chain": {func(md *core.BridgingRequestBtcMetadata, _ *core.BitcoinTx, _ *oCore.AppConfig) {
			md.Transactions[0].Address = testutil.TestEthAddr
		}, "invalid receiver"},
		"chain without a pair": {func(md *core.BridgingRequestBtcMetadata, _ *core.BitcoinTx, _ *oCore.AppConfig) {
			md.DestinationChainID = common.ChainIDStrNexus
			md.Transactions[0].Address = testutil.TestEthAddr
		}, "no bridging path"},
		"pair to another token": {func(_ *core.BridgingRequestBtcMetadata, _ *core.BitcoinTx, c *oCore.AppConfig) {
			pairs := c.BitcoinChains[common.ChainIDStrBitcoin].DestinationChains[common.ChainIDStrPrime]
			pairs[1].DestinationTokenID = testutil.TestPrimeBTCTokenID
		}, "only to the currency"},
		"below the minimum of Prime": {func(md *core.BridgingRequestBtcMetadata, tx *core.BitcoinTx, _ *oCore.AppConfig) {
			tx.Runes = testutil.SatsWei(99_999_999)
			md.Transactions[0].Amount = tx.Runes
		}, "below minimum"},
		"above the cap": {func(_ *core.BridgingRequestBtcMetadata, tx *core.BitcoinTx, c *oCore.AppConfig) {
			c.BridgingSettings.MaxTokenAmountAllowedToBridge = new(big.Int).Sub(tx.Runes, big.NewInt(1))
		}, "greater than the maximum"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tx, appConfig := newRuneDeposit(t, tc.change)
			bridging, _ := newProcessors(false)

			require.ErrorContains(t, bridging.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, appConfig), tc.message)
		})
	}
}

func TestRuneRefund(t *testing.T) {
	t.Parallel()

	refund := NewRefundRequestProcessor(hclog.NewNullLogger())

	t.Run("a payment without a note", func(t *testing.T) {
		t.Parallel()

		tx, appConfig := newRuneDeposit(t, func(md *core.BridgingRequestBtcMetadata, tx *core.BitcoinTx, _ *oCore.AppConfig) {
			*md = core.BridgingRequestBtcMetadata{BridgingTxType: common.TxTypeRefundRequest, SenderAddr: md.SenderAddr}
			tx.Value = testutil.SatsWei(txbuilder.RunePostage + testutil.TestMinFeeSats)
		})
		claims := &oCore.BridgeClaims{}

		require.NoError(t, refund.ValidateAndAddClaim(claims, tx, appConfig))

		claim := claims.RefundRequestClaims[0]
		require.False(t, claim.ShouldDecrementHotWallet)
		require.Equal(t, tx.Runes, claim.TokenAmounts[0].AmountTokens)
		require.Equal(t, tx.Value, claim.TokenAmounts[0].AmountCurrency)
	})

	t.Run("bitcoin below the minimum bridging fee", func(t *testing.T) {
		t.Parallel()

		tx, appConfig := newRuneDeposit(t, func(_ *core.BridgingRequestBtcMetadata, tx *core.BitcoinTx, _ *oCore.AppConfig) {
			tx.Value = testutil.SatsWei(txbuilder.RunePostage + testutil.TestMinFeeSats - 1)
		})

		require.ErrorContains(t, refund.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, appConfig),
			"does not cover the minimum bridging fee")
	})

	t.Run("not a taproot sender", func(t *testing.T) {
		t.Parallel()

		tx, appConfig := newRuneDeposit(t, func(md *core.BridgingRequestBtcMetadata, _ *core.BitcoinTx, _ *oCore.AppConfig) {
			md.SenderAddr, _ = testutil.P2WPKH(t, 3)
		})

		require.ErrorContains(t, refund.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, appConfig), "not a taproot address")
	})

	t.Run("a chain without a rune", func(t *testing.T) {
		t.Parallel()

		tx, appConfig := newRuneDeposit(t, nil)
		delete(appConfig.BitcoinChains[common.ChainIDStrBitcoin].Tokens, testutil.TestRuneTokenID)

		require.ErrorContains(t, refund.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, appConfig), "has no rune")
	})
}
