package successtxprocessors

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	brAddrManager "github.com/Ethernal-Tech/apex-bridge/bridging_addresses_manager"
	cardanotx "github.com/Ethernal-Tech/apex-bridge/cardano"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	"github.com/Ethernal-Tech/apex-bridge/oracle_cardano/core"
	cChain "github.com/Ethernal-Tech/apex-bridge/oracle_common/chain"
	cCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/cardano-infrastructure/indexer"
	"github.com/Ethernal-Tech/cardano-infrastructure/sendtx"
	"github.com/Ethernal-Tech/cardano-infrastructure/wallet"
	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestBridgingRequestedProcessorSkyline_BitcoinDestination(t *testing.T) {
	const (
		primeBridgingAddr = "addr_test1vq6xsx99frfepnsjuhzac48vl9s2lc9awkvfknkgs89srqqslj660"
		primeFeeAddr      = "addr_test1vqqj5apwf5npsmudw0ranypkj9jw98t25wk4h83jy5mwypswekttt"
		primeTreasuryAddr = "addr_test1wrz24vv4tvfqsywkxn36rv6zagys2d7euafcgv50gmggqpq4ju9av"
		policyID          = "29f8873beb52e126f207a2dfd50f7cff556806b5b4cba9834a7b26a8"

		utxoMinValue    = uint64(1_000_000)
		minFeeTokens    = uint64(2_000_010)
		minOperationFee = uint64(1_000_010)
		bridgingFee     = 2 * minFeeTokens // covers the min utxo of the token output plus the fee

		primeCurrencyID = uint16(1)
		primeWBTCID     = uint16(2)
		usdtID          = uint16(3)
		otherID         = uint16(4)
		btcID           = uint16(10)
		runeID          = uint16(11)

		feeAddrBridgingSats = int64(2000)
	)

	wbtc, err := wallet.NewTokenWithFullName(fmt.Sprintf("%s.%s", policyID, hex.EncodeToString([]byte("wBTC"))), true)
	require.NoError(t, err)

	usdt, err := wallet.NewTokenWithFullName(fmt.Sprintf("%s.%s", policyID, hex.EncodeToString([]byte("USDT"))), true)
	require.NoError(t, err)

	other, err := wallet.NewTokenWithFullName(fmt.Sprintf("%s.%s", policyID, hex.EncodeToString([]byte("OTHER"))), true)
	require.NoError(t, err)

	addrs := testutil.NewTestAddresses(t)
	minFeeForBridging := testutil.SatsWei(testutil.TestMinFeeSats)

	getAppConfig := func(btcBridging []string) *cCore.AppConfig {
		mgr := &brAddrManager.BridgingAddressesManagerMock{}
		mgr.On("GetAllPaymentAddresses", common.ChainIDIntPrime).Return([]string{primeBridgingAddr}, nil)
		mgr.On("GetPaymentAddressFromIndex", common.ChainIDIntPrime, uint8(0)).Return(primeBridgingAddr, true)
		mgr.On("GetFeeMultisigAddress", common.ChainIDIntPrime).Return(primeFeeAddr)
		mgr.On("GetAllPaymentAddresses", common.ChainIDIntBitcoin).Return(btcBridging, nil)
		mgr.On("GetFeeMultisigAddress", common.ChainIDIntBitcoin).Return(addrs.Fee)

		appConfig := &cCore.AppConfig{
			BridgingAddressesManager: mgr,
			ChainIDConverter:         testutil.NewTestChainIDConverter(),
			RefundEnabled:            true,
			CardanoChains: map[string]*cCore.CardanoChainConfig{
				common.ChainIDStrPrime: {
					CardanoChainConfig: cardanotx.CardanoChainConfig{
						NetworkID:     wallet.TestNetNetwork,
						UtxoMinAmount: utxoMinValue,
						DestinationChains: map[string]common.TokenPairs{
							common.ChainIDStrBitcoin: {
								{SourceTokenID: primeWBTCID, DestinationTokenID: btcID, TrackSourceToken: true, TrackDestinationToken: true},
								// misconfigured pairs: the oracle must still refuse them
								{SourceTokenID: primeCurrencyID, DestinationTokenID: btcID, TrackSourceToken: true, TrackDestinationToken: true},
								{SourceTokenID: usdtID, DestinationTokenID: usdtID},
								{SourceTokenID: otherID, DestinationTokenID: btcID, TrackSourceToken: true, TrackDestinationToken: true},
								{SourceTokenID: usdtID, DestinationTokenID: runeID, TrackSourceToken: true, TrackDestinationToken: true},
							},
						},
						Tokens: map[uint16]common.Token{
							primeCurrencyID: {ChainSpecific: wallet.AdaTokenName, LockUnlock: true},
							primeWBTCID:     {ChainSpecific: wbtc.String(), IsWrappedCurrency: true},
							usdtID:          {ChainSpecific: usdt.String()},
							otherID:         {ChainSpecific: other.String()},
						},
						DefaultMinFeeForBridging: minFeeTokens,
						MinFeeForBridgingTokens:  minFeeTokens,
					},
					MinOperationFee:            minOperationFee,
					TreasuryAddress:            primeTreasuryAddr,
					FeeAddrBridgingAmount:      utxoMinValue,
					MinColCoinsAllowedToBridge: 1,
				},
			},
			BitcoinChains: map[string]*cCore.BitcoinChainConfig{
				common.ChainIDStrBitcoin: {
					BitcoinChainConfig: bitcointx.BitcoinChainConfig{
						Network:           "regtest",
						MinFeeForBridging: minFeeForBridging,
						Tokens: map[uint16]common.Token{
							btcID: {ChainSpecific: bitcointx.CurrencyTokenName, LockUnlock: true},
						},
						DestinationChains: map[string]common.TokenPairs{
							common.ChainIDStrPrime: {
								{SourceTokenID: btcID, DestinationTokenID: primeWBTCID, TrackSourceToken: true, TrackDestinationToken: true},
							},
						},
					},
					FeeAddrBridgingAmount:        uint64(feeAddrBridgingSats),
					MaxAmountAllowedToBridgeSats: 1_000_000_000,
				},
			},
			BridgingSettings: cCore.BridgingSettings{
				MaxReceiversPerBridgingRequest: 3,
				MaxAmountAllowedToBridge:       common.DfmToWei(big.NewInt(1_000_000_000_000)),
				MaxTokenAmountAllowedToBridge:  common.DfmToWei(big.NewInt(1_000_000_000_000)),
			},
		}
		appConfig.FillOut()

		return appConfig
	}

	chainInfos := make(map[string]*cChain.CardanoChainInfo)

	for _, cc := range getAppConfig(nil).CardanoChains {
		cc.OgmiosURL = mockOgmiosURL

		db := &cCore.ProtocolParamsDBMock{Params: protocolParameters, ExpiresAt: time.Now().UTC().Add(time.Hour)}

		info, err := cChain.NewCardanoChainInfo(context.Background(), cc, db, hclog.NewNullLogger())
		require.NoError(t, err)

		chainInfos[cc.ChainID] = info
	}

	wpkh, _ := testutil.P2WPKH(t, 9)

	pkhHash := make([]byte, 20)
	pkhHash[0] = 9
	pkhAddr, err := address.NewAddressPubKeyHash(pkhHash, &chaincfg.RegressionNetParams)
	require.NoError(t, err)

	pkh := pkhAddr.EncodeAddress()

	mainnetAddr, err := address.NewAddressWitnessPubKeyHash(pkhHash, &chaincfg.MainNetParams)
	require.NoError(t, err)

	type receiver struct {
		addr    string
		amount  uint64 // DFM of wrapped BTC: 1 DFM = 100 sat
		tokenID uint16
	}

	// run sends a request toward Bitcoin; it returns the claims and the error handed to the
	// refund processor (nil when the request was admitted)
	run := func(t *testing.T, appConfig *cCore.AppConfig, receivers ...receiver) (*cCore.BridgeClaims, error) {
		t.Helper()

		txs := make([]sendtx.BridgingRequestMetadataTransaction, len(receivers))
		tokens, currency := uint64(0), bridgingFee

		for i, r := range receivers {
			txs[i] = sendtx.BridgingRequestMetadataTransaction{
				Address: sendtx.AddrToMetaDataAddr(r.addr), Amount: r.amount, TokenID: r.tokenID,
			}

			switch {
			case r.tokenID == primeWBTCID:
				tokens += r.amount
			case r.tokenID == primeCurrencyID && r.addr != addrs.Fee:
				currency += r.amount
			}
		}

		metadata, err := common.SimulateRealMetadata(common.MetadataEncodingTypeCbor, common.BridgingRequestMetadata{
			BridgingTxType:     sendtx.BridgingRequestType(common.BridgingTxTypeBridgingRequest),
			DestinationChainID: common.ChainIDStrBitcoin,
			SenderAddr:         sendtx.AddrToMetaDataAddr("addr1"),
			Transactions:       txs,
			BridgingFee:        bridgingFee,
			OperationFee:       minOperationFee,
		})
		require.NoError(t, err)

		bridgingOut := &indexer.TxOutput{Address: primeBridgingAddr, Amount: currency}
		if tokens > 0 {
			bridgingOut.Tokens = []indexer.TokenAmount{{PolicyID: policyID, Name: wbtc.Name, Amount: tokens}}
		}

		tx := &core.CardanoTx{
			Tx: indexer.Tx{
				Hash:     [32]byte(common.NewHashFromHexString("0xB7C0")),
				Metadata: metadata,
				Outputs:  []*indexer.TxOutput{bridgingOut, {Address: primeTreasuryAddr, Amount: minOperationFee}},
			},
			OriginChainID: common.ChainIDStrPrime,
		}

		var refunded error

		refundMock := &core.CardanoTxSuccessRefundProcessorMock{}
		refundMock.On("HandleBridgingProcessorPreValidate", tx, appConfig).Return(nil)
		refundMock.On("HandleBridgingProcessorError", mock.Anything, tx, appConfig, mock.Anything, mock.Anything).
			Run(func(args mock.Arguments) { refunded, _ = args.Get(3).(error) }).
			Return(errors.New("refunded"))

		claims := &cCore.BridgeClaims{}
		proc := NewSkylineBridgingRequestedProcessor(refundMock, hclog.NewNullLogger(), chainInfos)

		err = proc.ValidateAndAddClaim(claims, tx, appConfig)
		if refunded != nil {
			require.ErrorContains(t, err, "refunded")
			require.Empty(t, claims.BridgingRequestClaims)

			return claims, refunded
		}

		require.NoError(t, err)

		return claims, nil
	}

	t.Run("valid BTC destination", func(t *testing.T) {
		claims, refunded := run(t, getAppConfig([]string{addrs.Bridge}), receiver{wpkh, 10_000, primeWBTCID})
		require.NoError(t, refunded)
		require.Len(t, claims.BridgingRequestClaims, 1)

		claim := claims.BridgingRequestClaims[0]
		amountWei := common.DfmToWei(big.NewInt(10_000)) // 1,000,000 sat
		feeWei := testutil.SatsWei(feeAddrBridgingSats)

		require.Equal(t, common.ChainIDIntBitcoin, claim.DestinationChainId)
		require.Equal(t, []cCore.BridgingRequestReceiver{
			{DestinationAddress: wpkh, Amount: amountWei, AmountWrapped: big.NewInt(0), TokenId: btcID},
			{DestinationAddress: addrs.Fee, Amount: feeWei, AmountWrapped: big.NewInt(0), TokenId: 0},
		}, claim.Receivers)
		require.Equal(t, new(big.Int).Add(amountWei, feeWei), claim.NativeCurrencyAmountDestination)
		require.Equal(t, amountWei, claim.WrappedTokenAmountSource)
		require.Equal(t, common.DfmToWei(new(big.Int).SetUint64(bridgingFee)), claim.NativeCurrencyAmountSource)

		sats, err := common.WeiToSats(claim.Receivers[0].Amount)
		require.NoError(t, err)
		require.Equal(t, int64(1_000_000), sats.Int64())

		testutil.RequireBitcoinBatcherAccepts(t, claim.Receivers, addrs, minFeeForBridging)
	})

	t.Run("valid at the dust limit, several receivers", func(t *testing.T) {
		claims, refunded := run(t, getAppConfig([]string{addrs.Bridge}),
			receiver{wpkh, 3, primeWBTCID}, // 300 sat >= 294 (P2WPKH)
			receiver{pkh, 6, primeWBTCID},  // 600 sat >= 546 (P2PKH)
			receiver{wpkh, 7, primeWBTCID})
		require.NoError(t, refunded)
		require.Len(t, claims.BridgingRequestClaims[0].Receivers, 4)
		testutil.RequireBitcoinBatcherAccepts(t, claims.BridgingRequestClaims[0].Receivers, addrs, minFeeForBridging)
	})

	// AD-1272: processReceiverBitcoin is the only shaping of a receiver toward Bitcoin; it pays the
	// currency only, even if validation were bypassed, and tracks the destination per pair
	t.Run("processReceiverBitcoin refuses a non-currency destination token", func(t *testing.T) {
		appConfig := getAppConfig([]string{addrs.Bridge})
		proc := NewSkylineBridgingRequestedProcessor(nil, hclog.NewNullLogger(), chainInfos)

		_, err := proc.processReceiverBitcoin(appConfig.CardanoChains[common.ChainIDStrPrime], appConfig.BitcoinChains[common.ChainIDStrBitcoin],
			&sendtx.BridgingRequestMetadataTransaction{Address: sendtx.AddrToMetaDataAddr(wpkh), Amount: 10_000, TokenID: usdtID}, primeCurrencyID, btcID, cCore.NewTotalTokensAmount())
		require.ErrorContains(t, err, "pays BTC only")
	})

	t.Run("processReceiverBitcoin tracks the destination only per pair", func(t *testing.T) {
		appConfig := getAppConfig([]string{addrs.Bridge})
		proc := NewSkylineBridgingRequestedProcessor(nil, hclog.NewNullLogger(), chainInfos)

		pairs := appConfig.CardanoChains[common.ChainIDStrPrime].DestinationChains[common.ChainIDStrBitcoin]
		pairs[0].TrackDestinationToken = false

		totals := cCore.NewTotalTokensAmount()
		recv, err := proc.processReceiverBitcoin(appConfig.CardanoChains[common.ChainIDStrPrime], appConfig.BitcoinChains[common.ChainIDStrBitcoin],
			&sendtx.BridgingRequestMetadataTransaction{Address: sendtx.AddrToMetaDataAddr(wpkh), Amount: 10_000, TokenID: primeWBTCID}, primeCurrencyID, btcID, totals)
		require.NoError(t, err)
		require.Equal(t, common.DfmToWei(big.NewInt(10_000)), recv.Amount)
		require.Zero(t, recv.AmountWrapped.Sign())
		require.Zero(t, totals.TotalAmountCurrencyDst.Sign())
		require.Equal(t, common.DfmToWei(big.NewInt(10_000)), totals.TotalAmountWrappedSrc)

		pairs[0].TrackDestinationToken = true
		totals = cCore.NewTotalTokensAmount()
		_, err = proc.processReceiverBitcoin(appConfig.CardanoChains[common.ChainIDStrPrime], appConfig.BitcoinChains[common.ChainIDStrBitcoin],
			&sendtx.BridgingRequestMetadataTransaction{Address: sendtx.AddrToMetaDataAddr(wpkh), Amount: 10_000, TokenID: primeWBTCID}, primeCurrencyID, btcID, totals)
		require.NoError(t, err)
		require.Equal(t, common.DfmToWei(big.NewInt(10_000)), totals.TotalAmountCurrencyDst)
	})

	// AD-1280: AP3X toward the rune
	taproot, _ := testutil.P2TR(t, 9)

	runeConfig := func(c *cCore.AppConfig) {
		c.BitcoinChains[common.ChainIDStrBitcoin].Tokens[runeID] = common.Token{
			ChainSpecific: "840000:3", LockUnlock: true, IsWrappedCurrency: true,
		}
		c.BitcoinChains[common.ChainIDStrBitcoin].DestinationChains[common.ChainIDStrPrime] = append(
			c.BitcoinChains[common.ChainIDStrBitcoin].DestinationChains[common.ChainIDStrPrime],
			common.TokenPair{SourceTokenID: runeID, DestinationTokenID: primeCurrencyID,
				TrackSourceToken: true, TrackDestinationToken: true})
		// the currency of Prime goes to the rune instead of BTC
		c.CardanoChains[common.ChainIDStrPrime].DestinationChains[common.ChainIDStrBitcoin][1].DestinationTokenID = runeID
	}

	t.Run("AP3X toward the rune", func(t *testing.T) {
		appConfig := getAppConfig([]string{addrs.Bridge})
		runeConfig(appConfig)

		// 30,000,000 AP3X have more units than there are satoshis
		claims, refunded := run(t, appConfig,
			receiver{taproot, 2_500_000, primeCurrencyID}, receiver{taproot, 30_000_000_000_000, primeCurrencyID})
		require.ErrorContains(t, refunded, "greater than maximum allowed")
		require.Empty(t, claims.BridgingRequestClaims)

		appConfig.BridgingSettings.MaxAmountAllowedToBridge = nil

		claims, refunded = run(t, appConfig,
			receiver{taproot, 2_500_000, primeCurrencyID}, receiver{taproot, 30_000_000_000_000, primeCurrencyID})
		require.NoError(t, refunded)

		claim := claims.BridgingRequestClaims[0]
		postage, feeWei := testutil.SatsWei(330), testutil.SatsWei(feeAddrBridgingSats)
		first, second := common.DfmToWei(big.NewInt(2_500_000)), common.DfmToWei(big.NewInt(30_000_000_000_000))
		sum := new(big.Int).Add(first, second)

		require.Equal(t, []cCore.BridgingRequestReceiver{
			{DestinationAddress: taproot, Amount: postage, AmountWrapped: first, TokenId: runeID},
			{DestinationAddress: taproot, Amount: postage, AmountWrapped: second, TokenId: runeID},
			{DestinationAddress: addrs.Fee, Amount: feeWei, AmountWrapped: big.NewInt(0), TokenId: 0},
		}, claim.Receivers)
		require.Equal(t, testutil.SatsWei(2*330+feeAddrBridgingSats), claim.NativeCurrencyAmountDestination)
		require.Equal(t, sum, claim.WrappedTokenAmountDestination)
		require.Zero(t, claim.WrappedTokenAmountSource.Sign())
		require.Equal(t, new(big.Int).Add(sum, common.DfmToWei(new(big.Int).SetUint64(bridgingFee))),
			claim.NativeCurrencyAmountSource)

		units, err := bitcointx.WeiToRunes(first)
		require.NoError(t, err)
		require.Equal(t, "250000000", units.String()) // 2.5 with 8 decimals
	})

	for name, tc := range map[string]struct {
		receiver receiver
		tweak    func(*cCore.AppConfig)
		wantErr  string
	}{
		"P2WPKH receiver":            {receiver{wpkh, 2_500_000, primeCurrencyID}, nil, "not a taproot address"},
		"bridging address":           {receiver{addrs.Bridge, 2_500_000, primeCurrencyID}, nil, "bridging or the fee address"},
		"another token to the rune":  {receiver{taproot, 2_500_000, usdtID}, dropFirstUSDTPair, "only the currency of chain prime"},
		"another token to a rune id": {receiver{taproot, 2_500_000, otherID}, nil, "is not the wrapped BTC"},
		"no pair back": {receiver{taproot, 2_500_000, primeCurrencyID}, func(c *cCore.AppConfig) {
			chain := c.BitcoinChains[common.ChainIDStrBitcoin]
			chain.DestinationChains[common.ChainIDStrPrime] = chain.DestinationChains[common.ChainIDStrPrime][:1]
		}, "cannot be bridged back"},
	} {
		t.Run("rune refused: "+name, func(t *testing.T) {
			appConfig := getAppConfig([]string{addrs.Bridge})
			runeConfig(appConfig)

			if tc.tweak != nil {
				tc.tweak(appConfig)
			}

			_, refunded := run(t, appConfig, tc.receiver)
			require.ErrorContains(t, refunded, tc.wantErr)
		})
	}

	refusals := []struct {
		name      string
		bridging  []string
		receivers []receiver
		wantErr   string
		tweak     func(*cCore.AppConfig)
	}{
		{"invalid address", nil, []receiver{{"bcrt1qnotanaddress", 10_000, primeWBTCID}}, "invalid bitcoin address", nil},
		{"cardano address", nil, []receiver{{primeTreasuryAddr, 10_000, primeWBTCID}}, "invalid bitcoin address", nil},
		{"wrong network", nil, []receiver{{mainnetAddr.EncodeAddress(), 10_000, primeWBTCID}}, "invalid bitcoin address", nil},
		{"below dust P2WPKH", nil, []receiver{{wpkh, 2, primeWBTCID}}, "dust", nil},
		{"below dust P2PKH", nil, []receiver{{pkh, 5, primeWBTCID}}, "dust", nil},
		{"non-BTC token", nil, []receiver{{wpkh, 10_000, usdtID}}, "pays BTC only", nil},
		{"source currency toward BTC", nil, []receiver{{wpkh, 10_000, primeCurrencyID}}, "currency of the source chain", nil},
		{"bridging address as receiver", nil, []receiver{{addrs.Bridge, 10_000, primeWBTCID}}, "bridging or the fee address", nil},
		{"fee address as receiver of wrapped BTC", nil, []receiver{{addrs.Fee, 10_000, primeWBTCID}}, "fee receiver metadata invalid", nil},
		{"fee address in upper case", nil, []receiver{{strings.ToUpper(addrs.Fee), 10_000, primeWBTCID}}, "fee receiver metadata invalid", nil},
		{"one bad receiver among good ones", nil, []receiver{{wpkh, 10_000, primeWBTCID}, {wpkh, 1, primeWBTCID}}, "dust", nil},
		{"more receivers than allowed", nil, []receiver{
			{wpkh, 10, primeWBTCID}, {wpkh, 10, primeWBTCID}, {wpkh, 10, primeWBTCID}, {wpkh, 10, primeWBTCID},
		}, "number of receivers", nil},
		{"no bridging address known for bitcoin", []string{}, []receiver{{wpkh, 10_000, primeWBTCID}}, "no bridging address", nil},
		// AD-1272 review round 1: no payout left, the per chain cap, the source token limit, an
		// unknown pair and another token mapped to BTC are all refunded
		{"only receiver is the bitcoin fee address", nil, []receiver{{addrs.Fee, 10_000, primeCurrencyID}}, "pays no receiver", nil},
		{"only receiver is the bitcoin fee address in upper case", nil,
			[]receiver{{strings.ToUpper(addrs.Fee), 10_000, primeCurrencyID}}, "pays no receiver", nil},
		{"no receivers", nil, nil, "pays no receiver", nil},
		{"above the bitcoin chain's cap", nil, []receiver{{wpkh, 10_000, primeWBTCID}}, // 1,000,000 sat
			"greater than the maximum allowed: 500000 sat", func(c *cCore.AppConfig) {
				c.BitcoinChains[common.ChainIDStrBitcoin].MaxAmountAllowedToBridgeSats = 500_000
			}},
		{"sum of receivers above the bitcoin chain's cap", nil,
			[]receiver{{wpkh, 3_000, primeWBTCID}, {pkh, 3_000, primeWBTCID}}, // 2 x 300,000 sat
			"greater than the maximum allowed: 500000 sat", func(c *cCore.AppConfig) {
				c.BitcoinChains[common.ChainIDStrBitcoin].MaxAmountAllowedToBridgeSats = 500_000
			}},
		{"above the source chain's MaxTokenAmountAllowedToBridge", nil, []receiver{{wpkh, 10_000, primeWBTCID}},
			"sum of native token with ID 2", func(c *cCore.AppConfig) {
				c.BridgingSettings.MaxTokenAmountAllowedToBridge = common.DfmToWei(big.NewInt(5_000))
			}},
		{"unknown token pair", nil, []receiver{{wpkh, 10_000, 77}}, "no bridging path", nil},
		{"another token mapped to BTC", nil, []receiver{{wpkh, 10_000, otherID}}, "is not the wrapped BTC", nil},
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

// dropFirstUSDTPair leaves the pair of USDT to the rune as its only one.
func dropFirstUSDTPair(c *cCore.AppConfig) {
	pairs := c.CardanoChains[common.ChainIDStrPrime].DestinationChains
	pairs[common.ChainIDStrBitcoin] = slices.Delete(pairs[common.ChainIDStrBitcoin], 2, 3)
}
