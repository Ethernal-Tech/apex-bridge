package successtxprocessors

import (
	"errors"
	"math/big"
	"strings"
	"testing"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	brAddrManager "github.com/Ethernal-Tech/apex-bridge/bridging_addresses_manager"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_solana/core"
	solanatx "github.com/Ethernal-Tech/apex-bridge/solana"
	"github.com/Ethernal-Tech/cardano-infrastructure/wallet"
	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

// capturingRefundProcessor records the error a bridging request is refunded with.
type capturingRefundProcessor struct {
	RefundDisabledProcessorImpl
	refunded error
}

func (p *capturingRefundProcessor) HandleBridgingProcessorError(
	_ *oCore.BridgeClaims, _ *core.SolanaTx, _ *oCore.AppConfig, err error, _ string,
) error {
	p.refunded = err

	return errors.New("refunded")
}

// lamports converts a 9 decimal amount to the wei the Solana oracle works in.
func lamports(v int64) *big.Int {
	return common.LamportToWei(big.NewInt(v))
}

func TestSolanaBridgingRequestedProcessor_BitcoinDestination(t *testing.T) {
	const (
		solCurrencyID = uint16(1)
		solWBTCID     = uint16(2)
		usdtID        = uint16(3)
		otherID       = uint16(4)
		btcID         = uint16(10)

		feeAddrBridgingSats = int64(2000)
	)

	minFeeLamports := big.NewInt(1_000_010)
	btcMinFee := testutil.SatsWei(testutil.TestMinFeeSats)
	addrs := testutil.NewTestAddresses(t)

	getAppConfig := func(btcBridging []string) *oCore.AppConfig {
		mgr := &brAddrManager.BridgingAddressesManagerMock{}
		mgr.On("GetAllPaymentAddresses", common.ChainIDIntBitcoin).Return(btcBridging, nil)
		mgr.On("GetFeeMultisigAddress", common.ChainIDIntBitcoin).Return(addrs.Fee)

		appConfig := &oCore.AppConfig{
			BridgingAddressesManager: mgr,
			ChainIDConverter:         testutil.NewTestChainIDConverter(),
			SolanaChains: map[string]*oCore.SolanaChainConfig{
				common.ChainIDStrSolana: {
					SolanaChainConfig: solanatx.SolanaChainConfig{
						MinFeeForBridging: minFeeLamports,
						DestinationChains: map[string]common.TokenPairs{
							common.ChainIDStrBitcoin: {
								{SourceTokenID: solWBTCID, DestinationTokenID: btcID, TrackSourceToken: true, TrackDestinationToken: true},
								// misconfigured pairs: the oracle must still refuse them
								{SourceTokenID: solCurrencyID, DestinationTokenID: btcID, TrackSourceToken: true, TrackDestinationToken: true},
								{SourceTokenID: usdtID, DestinationTokenID: usdtID},
								{SourceTokenID: otherID, DestinationTokenID: btcID, TrackSourceToken: true, TrackDestinationToken: true},
							},
						},
						Tokens: map[uint16]common.Token{
							solCurrencyID: {ChainSpecific: wallet.AdaTokenName, LockUnlock: true},
							solWBTCID:     {ChainSpecific: "wBTCmint1111111111111111111111111111111111", IsWrappedCurrency: true},
							usdtID:        {ChainSpecific: "USDTmint111111111111111111111111111111111"},
							otherID:       {ChainSpecific: "OTHRmint111111111111111111111111111111111"},
						},
					},
					MinOperationFee: 500,
				},
			},
			BitcoinChains: map[string]*oCore.BitcoinChainConfig{
				common.ChainIDStrBitcoin: {
					BitcoinChainConfig: bitcointx.BitcoinChainConfig{
						Network:           "regtest",
						MinFeeForBridging: btcMinFee,
						Tokens: map[uint16]common.Token{
							btcID: {ChainSpecific: bitcointx.CurrencyTokenName, LockUnlock: true},
						},
						DestinationChains: map[string]common.TokenPairs{
							common.ChainIDStrSolana: {
								{SourceTokenID: btcID, DestinationTokenID: solWBTCID, TrackSourceToken: true, TrackDestinationToken: true},
							},
						},
					},
					FeeAddrBridgingAmount:        uint64(feeAddrBridgingSats),
					MaxAmountAllowedToBridgeSats: 1_000_000_000,
				},
			},
			BridgingSettings: oCore.BridgingSettings{
				MaxReceiversPerBridgingRequest: 3,
				MaxAmountAllowedToBridge:       testutil.SatsWei(1_000_000_000_000),
				MaxTokenAmountAllowedToBridge:  testutil.SatsWei(1_000_000_000_000),
			},
		}
		appConfig.FillOut()

		return appConfig
	}

	wpkh, _ := testutil.P2WPKH(t, 9)

	hash := make([]byte, 20)
	hash[0] = 9
	mainnetAddr, err := address.NewAddressWitnessPubKeyHash(hash, &chaincfg.MainNetParams)
	require.NoError(t, err)

	// run sends a request toward Bitcoin; it returns the claims and the error the request was
	// refunded with (nil when it was admitted)
	run := func(
		t *testing.T, appConfig *oCore.AppConfig, receivers ...core.BridgingRequestSolMetadataTransaction,
	) (*oCore.BridgeClaims, error) {
		t.Helper()

		fee := common.LamportToWei(minFeeLamports)

		metadata, err := core.MarshalSolMetadata(core.BridgingRequestSolMetadata{
			BridgingTxType:     common.BridgingTxTypeBridgingRequest,
			DestinationChainID: common.ChainIDStrBitcoin,
			SenderAddr:         "sender",
			Transactions:       receivers,
			BridgingFee:        fee,
			OperationFee:       lamports(500),
		})
		require.NoError(t, err)

		value := new(big.Int).Set(fee)

		for _, r := range receivers {
			if r.TokenID == solCurrencyID {
				value.Add(value, r.Amount)
			}
		}

		tx := &core.SolanaTx{
			Metadata:      metadata,
			OriginChainID: common.ChainIDStrSolana,
			Value:         value,
		}

		refund := &capturingRefundProcessor{}
		claims := &oCore.BridgeClaims{}
		proc := NewSolanaBridgingRequestedProcessor(refund, hclog.NewNullLogger(), nil)

		err = proc.ValidateAndAddClaim(claims, tx, appConfig)
		if refund.refunded != nil {
			require.ErrorContains(t, err, "refunded")
			require.Empty(t, claims.BridgingRequestClaims)

			return claims, refund.refunded
		}

		require.NoError(t, err)

		return claims, nil
	}

	recv := func(addr string, amount *big.Int, tokenID uint16) core.BridgingRequestSolMetadataTransaction {
		return core.BridgingRequestSolMetadataTransaction{Address: addr, Amount: amount, TokenID: tokenID}
	}

	t.Run("valid BTC destination", func(t *testing.T) {
		amountWei := lamports(10_000_000) // 0.01 wBTC = 1,000,000 sat

		claims, refunded := run(t, getAppConfig([]string{addrs.Bridge}), recv(wpkh, amountWei, solWBTCID))
		require.NoError(t, refunded)
		require.Len(t, claims.BridgingRequestClaims, 1)

		claim := claims.BridgingRequestClaims[0]
		feeWei := testutil.SatsWei(feeAddrBridgingSats)

		require.Equal(t, common.ChainIDIntBitcoin, claim.DestinationChainId)
		require.Equal(t, []oCore.BridgingRequestReceiver{
			{DestinationAddress: wpkh, Amount: amountWei, AmountWrapped: big.NewInt(0), TokenId: btcID},
			{DestinationAddress: addrs.Fee, Amount: feeWei, AmountWrapped: big.NewInt(0), TokenId: 0},
		}, claim.Receivers)
		require.Equal(t, new(big.Int).Add(amountWei, feeWei), claim.NativeCurrencyAmountDestination)

		sats, err := common.WeiToSats(claim.Receivers[0].Amount)
		require.NoError(t, err)
		require.Equal(t, int64(1_000_000), sats.Int64())

		testutil.RequireBitcoinBatcherAccepts(t, claim.Receivers, addrs, btcMinFee)
	})

	t.Run("valid at the dust limit, several receivers", func(t *testing.T) {
		claims, refunded := run(t, getAppConfig([]string{addrs.Bridge}),
			recv(wpkh, lamports(2_940), solWBTCID), // 294 sat (P2WPKH dust)
			recv(wpkh, lamports(10_000), solWBTCID))
		require.NoError(t, refunded)
		testutil.RequireBitcoinBatcherAccepts(t, claims.BridgingRequestClaims[0].Receivers, addrs, btcMinFee)
	})

	// AD-1272: processReceiverBitcoin is the only shaping of a receiver toward Bitcoin; it pays the
	// currency only, even if validation were bypassed, and tracks the destination per pair
	t.Run("processReceiverBitcoin refuses a non-currency destination token", func(t *testing.T) {
		appConfig := getAppConfig([]string{addrs.Bridge})
		proc := NewSolanaBridgingRequestedProcessor(nil, hclog.NewNullLogger(), nil)

		_, err := proc.processReceiverBitcoin(appConfig.SolanaChains[common.ChainIDStrSolana], common.ChainIDStrBitcoin,
			&core.BridgingRequestSolMetadataTransaction{Address: wpkh, Amount: lamports(100_000), TokenID: usdtID}, solCurrencyID, btcID, oCore.NewTotalTokensAmount())
		require.ErrorContains(t, err, "pays BTC only")
	})

	t.Run("processReceiverBitcoin tracks the destination only per pair", func(t *testing.T) {
		appConfig := getAppConfig([]string{addrs.Bridge})
		proc := NewSolanaBridgingRequestedProcessor(nil, hclog.NewNullLogger(), nil)

		pairs := appConfig.SolanaChains[common.ChainIDStrSolana].DestinationChains[common.ChainIDStrBitcoin]
		pairs[0].TrackDestinationToken = false

		totals := oCore.NewTotalTokensAmount()
		recv, err := proc.processReceiverBitcoin(appConfig.SolanaChains[common.ChainIDStrSolana], common.ChainIDStrBitcoin,
			&core.BridgingRequestSolMetadataTransaction{Address: wpkh, Amount: lamports(100_000), TokenID: solWBTCID}, solCurrencyID, btcID, totals)
		require.NoError(t, err)
		require.Equal(t, lamports(100_000), recv.Amount)
		require.Zero(t, recv.AmountWrapped.Sign())
		require.Zero(t, totals.TotalAmountCurrencyDst.Sign())
		require.Equal(t, lamports(100_000), totals.TotalAmountWrappedSrc)

		pairs[0].TrackDestinationToken = true
		totals = oCore.NewTotalTokensAmount()
		_, err = proc.processReceiverBitcoin(appConfig.SolanaChains[common.ChainIDStrSolana], common.ChainIDStrBitcoin,
			&core.BridgingRequestSolMetadataTransaction{Address: wpkh, Amount: lamports(100_000), TokenID: solWBTCID}, solCurrencyID, btcID, totals)
		require.NoError(t, err)
		require.Equal(t, lamports(100_000), totals.TotalAmountCurrencyDst)
	})

	refusals := []struct {
		name      string
		bridging  []string
		receivers []core.BridgingRequestSolMetadataTransaction
		wantErr   string
		tweak     func(*oCore.AppConfig)
	}{
		{"invalid address", nil, []core.BridgingRequestSolMetadataTransaction{
			recv("bcrt1qnotanaddress", lamports(100_000), solWBTCID)}, "invalid bitcoin address", nil},
		{"Solana address", nil, []core.BridgingRequestSolMetadataTransaction{
			recv("11111111111111111111111111111111", lamports(100_000), solWBTCID)}, "invalid bitcoin address", nil},
		{"wrong network", nil, []core.BridgingRequestSolMetadataTransaction{
			recv(mainnetAddr.EncodeAddress(), lamports(100_000), solWBTCID)}, "invalid bitcoin address", nil},
		{"below dust", nil, []core.BridgingRequestSolMetadataTransaction{
			recv(wpkh, lamports(2_930), solWBTCID)}, "dust", nil},
		{"sub-satoshi remainder", nil, []core.BridgingRequestSolMetadataTransaction{
			recv(wpkh, lamports(10_000_001), solWBTCID)}, "whole number of satoshis", nil},
		{"non-BTC token", nil, []core.BridgingRequestSolMetadataTransaction{
			recv(wpkh, lamports(100_000), usdtID)}, "pays BTC only", nil},
		{"source currency toward BTC", nil, []core.BridgingRequestSolMetadataTransaction{
			recv(wpkh, lamports(100_000), solCurrencyID)}, "currency of the source chain", nil},
		{"bridging address as receiver", nil, []core.BridgingRequestSolMetadataTransaction{
			recv(addrs.Bridge, lamports(100_000), solWBTCID)}, "bridging or the fee address", nil},
		{"fee address as receiver of wrapped BTC", nil, []core.BridgingRequestSolMetadataTransaction{
			recv(addrs.Fee, lamports(100_000), solWBTCID)}, "fee receiver metadata invalid", nil},
		{"fee address in upper case", nil, []core.BridgingRequestSolMetadataTransaction{
			recv(strings.ToUpper(addrs.Fee), lamports(100_000), solWBTCID)}, "fee receiver metadata invalid", nil},
		{"more receivers than allowed", nil, []core.BridgingRequestSolMetadataTransaction{
			recv(wpkh, lamports(10_000), solWBTCID), recv(wpkh, lamports(10_000), solWBTCID),
			recv(wpkh, lamports(10_000), solWBTCID), recv(wpkh, lamports(10_000), solWBTCID),
		}, "number of receivers", nil},
		{"no bridging address known for bitcoin", []string{}, []core.BridgingRequestSolMetadataTransaction{
			recv(wpkh, lamports(100_000), solWBTCID)}, "no bridging address", nil},
		// AD-1272 review round 1: no payout left, the per chain cap, the source token limit, an
		// unknown pair and another token mapped to BTC are all refunded
		{"only receiver is the bitcoin fee address", nil, []core.BridgingRequestSolMetadataTransaction{
			recv(addrs.Fee, lamports(100_000), solCurrencyID)}, "pays no receiver", nil},
		{"only receiver is the bitcoin fee address in upper case", nil, []core.BridgingRequestSolMetadataTransaction{
			recv(strings.ToUpper(addrs.Fee), lamports(100_000), solCurrencyID)}, "pays no receiver", nil},
		{"no receivers", nil, nil, "pays no receiver", nil},
		{"above the bitcoin chain's cap", nil, []core.BridgingRequestSolMetadataTransaction{
			recv(wpkh, lamports(10_000_000), solWBTCID)}, // 1,000,000 sat
			"greater than the maximum allowed: 500000 sat", func(c *oCore.AppConfig) {
				c.BitcoinChains[common.ChainIDStrBitcoin].MaxAmountAllowedToBridgeSats = 500_000
			}},
		{"sum of receivers above the bitcoin chain's cap", nil, []core.BridgingRequestSolMetadataTransaction{
			recv(wpkh, lamports(3_000_000), solWBTCID), recv(wpkh, lamports(3_000_000), solWBTCID)}, // 2 x 300,000 sat
			"greater than the maximum allowed: 500000 sat", func(c *oCore.AppConfig) {
				c.BitcoinChains[common.ChainIDStrBitcoin].MaxAmountAllowedToBridgeSats = 500_000
			}},
		{"above the source chain's MaxTokenAmountAllowedToBridge", nil, []core.BridgingRequestSolMetadataTransaction{
			recv(wpkh, lamports(10_000_000), solWBTCID)},
			"amount of tokens for receivers too high", func(c *oCore.AppConfig) {
				c.BridgingSettings.MaxTokenAmountAllowedToBridge = lamports(5_000_000)
			}},
		{"unknown token pair", nil, []core.BridgingRequestSolMetadataTransaction{
			recv(wpkh, lamports(100_000), 77)}, "no bridging path", nil},
		{"another token mapped to BTC", nil, []core.BridgingRequestSolMetadataTransaction{
			recv(wpkh, lamports(100_000), otherID)}, "is not the wrapped BTC", nil},
	}

	for _, tc := range refusals {
		t.Run("refunded: "+tc.name, func(t *testing.T) {
			bridging := tc.bridging
			if bridging == nil {
				bridging = []string{addrs.Bridge}
			}

			appConfig := getAppConfig(bridging)
			if tc.tweak != nil {
				tc.tweak(appConfig)
			}

			_, refunded := run(t, appConfig, tc.receivers...)
			require.ErrorContains(t, refunded, tc.wantErr)
		})
	}
}
