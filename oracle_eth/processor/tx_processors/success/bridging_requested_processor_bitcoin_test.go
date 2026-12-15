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
	"github.com/Ethernal-Tech/apex-bridge/oracle_eth/core"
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
	_ *oCore.BridgeClaims, _ *core.EthTx, _ *oCore.AppConfig, err error, _ string,
) error {
	p.refunded = err

	return errors.New("refunded")
}

func TestEthBridgingRequestedProcessorSkyline_BitcoinDestination(t *testing.T) {
	const (
		nexusCurrencyID = uint16(1)
		nexusWBTCID     = uint16(2)
		usdtID          = uint16(3)
		otherID         = uint16(4)
		btcID           = uint16(10)

		feeAddrBridgingSats = int64(2000)
	)

	minFeeForBridging := common.DfmToWei(big.NewInt(1_000_010))
	minOperationFee := common.DfmToWei(big.NewInt(1_000_010))
	btcMinFee := testutil.SatsWei(testutil.TestMinFeeSats)
	addrs := testutil.NewTestAddresses(t)

	getAppConfig := func(btcBridging []string) *oCore.AppConfig {
		mgr := &brAddrManager.BridgingAddressesManagerMock{}
		mgr.On("GetAllPaymentAddresses", common.ChainIDIntBitcoin).Return(btcBridging, nil)
		mgr.On("GetFeeMultisigAddress", common.ChainIDIntBitcoin).Return(addrs.Fee)

		appConfig := &oCore.AppConfig{
			BridgingAddressesManager: mgr,
			ChainIDConverter:         testutil.NewTestChainIDConverter(),
			EthChains: map[string]*oCore.EthChainConfig{
				common.ChainIDStrNexus: {
					MinFeeForBridging:          minFeeForBridging,
					MinOperationFee:            minOperationFee,
					MinColCoinsAllowedToBridge: big.NewInt(0),
					FeeAddrBridgingAmount:      big.NewInt(0),
					DestinationChains: map[string]common.TokenPairs{
						common.ChainIDStrBitcoin: {
							{SourceTokenID: nexusWBTCID, DestinationTokenID: btcID, TrackSourceToken: true, TrackDestinationToken: true},
							// misconfigured pairs: the oracle must still refuse them
							{SourceTokenID: nexusCurrencyID, DestinationTokenID: btcID, TrackSourceToken: true, TrackDestinationToken: true},
							{SourceTokenID: usdtID, DestinationTokenID: usdtID},
							{SourceTokenID: otherID, DestinationTokenID: btcID, TrackSourceToken: true, TrackDestinationToken: true},
						},
					},
					Tokens: map[uint16]common.Token{
						nexusCurrencyID: {ChainSpecific: wallet.AdaTokenName, LockUnlock: true},
						nexusWBTCID:     {ChainSpecific: "0x33", IsWrappedCurrency: true},
						usdtID:          {ChainSpecific: "0x11"},
						otherID:         {ChainSpecific: "0x44"},
					},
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
							common.ChainIDStrNexus: {
								{SourceTokenID: btcID, DestinationTokenID: nexusWBTCID, TrackSourceToken: true, TrackDestinationToken: true},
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
		t *testing.T, appConfig *oCore.AppConfig, receivers ...core.BridgingRequestEthMetadataTransaction,
	) (*oCore.BridgeClaims, error) {
		t.Helper()

		metadata, err := core.MarshalEthMetadata(core.BridgingRequestEthMetadata{
			BridgingTxType:     common.BridgingTxTypeBridgingRequest,
			DestinationChainID: common.ChainIDStrBitcoin,
			SenderAddr:         "0xA4d1233A67776575425Ab185f6a9251aa00fEA25",
			Transactions:       receivers,
			BridgingFee:        minFeeForBridging,
			OperationFee:       minOperationFee,
		})
		require.NoError(t, err)

		value := new(big.Int).Set(minFeeForBridging)

		for _, r := range receivers {
			if r.TokenID == nexusCurrencyID {
				value.Add(value, r.Amount)
			}
		}

		tx := &core.EthTx{
			Hash:          [32]byte(common.NewHashFromHexString("0xB7C1")),
			Metadata:      metadata,
			OriginChainID: common.ChainIDStrNexus,
			Value:         value,
		}

		refund := &capturingRefundProcessor{}
		claims := &oCore.BridgeClaims{}
		proc := NewEthBridgingRequestedProcessorSkyline(refund, hclog.NewNullLogger(), nil)

		err = proc.ValidateAndAddClaim(claims, tx, appConfig)
		if refund.refunded != nil {
			require.ErrorContains(t, err, "refunded")
			require.Empty(t, claims.BridgingRequestClaims)

			return claims, refund.refunded
		}

		require.NoError(t, err)

		return claims, nil
	}

	recv := func(addr string, amount *big.Int, tokenID uint16) core.BridgingRequestEthMetadataTransaction {
		return core.BridgingRequestEthMetadataTransaction{Address: addr, Amount: amount, TokenID: tokenID}
	}

	t.Run("valid BTC destination", func(t *testing.T) {
		amountWei := testutil.SatsWei(1_000_000)

		claims, refunded := run(t, getAppConfig([]string{addrs.Bridge}), recv(wpkh, amountWei, nexusWBTCID))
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
		require.Equal(t, amountWei, claim.WrappedTokenAmountSource)

		testutil.RequireBitcoinBatcherAccepts(t, claim.Receivers, addrs, btcMinFee)
	})

	t.Run("valid at the dust limit, several receivers", func(t *testing.T) {
		claims, refunded := run(t, getAppConfig([]string{addrs.Bridge}),
			recv(wpkh, testutil.SatsWei(294), nexusWBTCID),
			recv(wpkh, testutil.SatsWei(1_000), nexusWBTCID))
		require.NoError(t, refunded)
		testutil.RequireBitcoinBatcherAccepts(t, claims.BridgingRequestClaims[0].Receivers, addrs, btcMinFee)
	})

	subSat := new(big.Int).Add(testutil.SatsWei(1_000_000), big.NewInt(5_000_000_000)) // + 0.5 sat

	// AD-1272: processReceiverBitcoin is the only shaping of a receiver toward Bitcoin; it pays the
	// currency only, even if validation were bypassed, and tracks the destination per pair
	t.Run("processReceiverBitcoin refuses a non-currency destination token", func(t *testing.T) {
		appConfig := getAppConfig([]string{addrs.Bridge})
		proc := NewEthBridgingRequestedProcessorSkyline(nil, hclog.NewNullLogger(), nil)

		_, err := proc.processReceiverBitcoin(appConfig.EthChains[common.ChainIDStrNexus], common.ChainIDStrBitcoin,
			&core.BridgingRequestEthMetadataTransaction{Address: wpkh, Amount: testutil.SatsWei(10_000), TokenID: usdtID}, nexusCurrencyID, btcID, oCore.NewTotalTokensAmount())
		require.ErrorContains(t, err, "pays BTC only")
	})

	t.Run("processReceiverBitcoin tracks the destination only per pair", func(t *testing.T) {
		appConfig := getAppConfig([]string{addrs.Bridge})
		proc := NewEthBridgingRequestedProcessorSkyline(nil, hclog.NewNullLogger(), nil)

		pairs := appConfig.EthChains[common.ChainIDStrNexus].DestinationChains[common.ChainIDStrBitcoin]
		pairs[0].TrackDestinationToken = false

		totals := oCore.NewTotalTokensAmount()
		recv, err := proc.processReceiverBitcoin(appConfig.EthChains[common.ChainIDStrNexus], common.ChainIDStrBitcoin,
			&core.BridgingRequestEthMetadataTransaction{Address: wpkh, Amount: testutil.SatsWei(10_000), TokenID: nexusWBTCID}, nexusCurrencyID, btcID, totals)
		require.NoError(t, err)
		require.Equal(t, testutil.SatsWei(10_000), recv.Amount)
		require.Zero(t, recv.AmountWrapped.Sign())
		require.Zero(t, totals.TotalAmountCurrencyDst.Sign())
		require.Equal(t, testutil.SatsWei(10_000), totals.TotalAmountWrappedSrc)

		pairs[0].TrackDestinationToken = true
		totals = oCore.NewTotalTokensAmount()
		_, err = proc.processReceiverBitcoin(appConfig.EthChains[common.ChainIDStrNexus], common.ChainIDStrBitcoin,
			&core.BridgingRequestEthMetadataTransaction{Address: wpkh, Amount: testutil.SatsWei(10_000), TokenID: nexusWBTCID}, nexusCurrencyID, btcID, totals)
		require.NoError(t, err)
		require.Equal(t, testutil.SatsWei(10_000), totals.TotalAmountCurrencyDst)
	})

	refusals := []struct {
		name      string
		bridging  []string
		receivers []core.BridgingRequestEthMetadataTransaction
		wantErr   string
		tweak     func(*oCore.AppConfig)
	}{
		{"invalid address", nil, []core.BridgingRequestEthMetadataTransaction{
			recv("bcrt1qnotanaddress", testutil.SatsWei(10_000), nexusWBTCID)}, "invalid bitcoin address", nil},
		{"EVM address", nil, []core.BridgingRequestEthMetadataTransaction{
			recv("0xA4d1233A67776575425Ab185f6a9251aa00fEA26", testutil.SatsWei(10_000), nexusWBTCID)}, "invalid bitcoin address", nil},
		{"wrong network", nil, []core.BridgingRequestEthMetadataTransaction{
			recv(mainnetAddr.EncodeAddress(), testutil.SatsWei(10_000), nexusWBTCID)}, "invalid bitcoin address", nil},
		{"below dust", nil, []core.BridgingRequestEthMetadataTransaction{
			recv(wpkh, testutil.SatsWei(293), nexusWBTCID)}, "dust", nil},
		{"sub-satoshi remainder", nil, []core.BridgingRequestEthMetadataTransaction{
			recv(wpkh, subSat, nexusWBTCID)}, "whole number of satoshis", nil},
		{"one wei over whole satoshis", nil, []core.BridgingRequestEthMetadataTransaction{
			recv(wpkh, new(big.Int).Add(testutil.SatsWei(10_000), big.NewInt(1)), nexusWBTCID)}, "whole number of satoshis", nil},
		{"non-BTC token", nil, []core.BridgingRequestEthMetadataTransaction{
			recv(wpkh, testutil.SatsWei(10_000), usdtID)}, "pays BTC only", nil},
		{"source currency toward BTC", nil, []core.BridgingRequestEthMetadataTransaction{
			recv(wpkh, testutil.SatsWei(10_000), nexusCurrencyID)}, "currency of the source chain", nil},
		{"bridging address as receiver", nil, []core.BridgingRequestEthMetadataTransaction{
			recv(addrs.Bridge, testutil.SatsWei(10_000), nexusWBTCID)}, "bridging or the fee address", nil},
		{"fee address as receiver of wrapped BTC", nil, []core.BridgingRequestEthMetadataTransaction{
			recv(addrs.Fee, testutil.SatsWei(10_000), nexusWBTCID)}, "fee receiver metadata invalid", nil},
		{"fee address in upper case", nil, []core.BridgingRequestEthMetadataTransaction{
			recv(strings.ToUpper(addrs.Fee), testutil.SatsWei(10_000), nexusWBTCID)}, "fee receiver metadata invalid", nil},
		{"more receivers than allowed", nil, []core.BridgingRequestEthMetadataTransaction{
			recv(wpkh, testutil.SatsWei(1_000), nexusWBTCID), recv(wpkh, testutil.SatsWei(1_000), nexusWBTCID),
			recv(wpkh, testutil.SatsWei(1_000), nexusWBTCID), recv(wpkh, testutil.SatsWei(1_000), nexusWBTCID),
		}, "number of receivers", nil},
		{"no bridging address known for bitcoin", []string{}, []core.BridgingRequestEthMetadataTransaction{
			recv(wpkh, testutil.SatsWei(10_000), nexusWBTCID)}, "no bridging address", nil},
		// AD-1272 review round 1: no payout left, the per chain cap, the source token limit, an
		// unknown pair and another token mapped to BTC are all refunded
		{"only receiver is the bitcoin fee address", nil, []core.BridgingRequestEthMetadataTransaction{
			recv(addrs.Fee, testutil.SatsWei(10_000), nexusCurrencyID)}, "pays no receiver", nil},
		{"only receiver is the bitcoin fee address in upper case", nil, []core.BridgingRequestEthMetadataTransaction{
			recv(strings.ToUpper(addrs.Fee), testutil.SatsWei(10_000), nexusCurrencyID)}, "pays no receiver", nil},
		{"no receivers", nil, nil, "pays no receiver", nil},
		{"above the bitcoin chain's cap", nil, []core.BridgingRequestEthMetadataTransaction{
			recv(wpkh, testutil.SatsWei(1_000_000), nexusWBTCID)},
			"greater than the maximum allowed: 500000 sat", func(c *oCore.AppConfig) {
				c.BitcoinChains[common.ChainIDStrBitcoin].MaxAmountAllowedToBridgeSats = 500_000
			}},
		{"sum of receivers above the bitcoin chain's cap", nil, []core.BridgingRequestEthMetadataTransaction{
			recv(wpkh, testutil.SatsWei(300_000), nexusWBTCID), recv(wpkh, testutil.SatsWei(300_000), nexusWBTCID)},
			"greater than the maximum allowed: 500000 sat", func(c *oCore.AppConfig) {
				c.BitcoinChains[common.ChainIDStrBitcoin].MaxAmountAllowedToBridgeSats = 500_000
			}},
		{"above the source chain's MaxTokenAmountAllowedToBridge", nil, []core.BridgingRequestEthMetadataTransaction{
			recv(wpkh, testutil.SatsWei(1_000_000), nexusWBTCID)},
			"amount of tokens for receivers too high", func(c *oCore.AppConfig) {
				c.BridgingSettings.MaxTokenAmountAllowedToBridge = testutil.SatsWei(500_000)
			}},
		{"unknown token pair", nil, []core.BridgingRequestEthMetadataTransaction{
			recv(wpkh, testutil.SatsWei(10_000), 77)}, "no bridging path", nil},
		{"another token mapped to BTC", nil, []core.BridgingRequestEthMetadataTransaction{
			recv(wpkh, testutil.SatsWei(10_000), otherID)}, "is not the wrapped BTC", nil},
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
