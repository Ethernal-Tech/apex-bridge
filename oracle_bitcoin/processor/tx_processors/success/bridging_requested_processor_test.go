package successtxprocessors

import (
	"math/big"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/gagliardetto/solana-go"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

const (
	testUserAddrSeed = 7
	testBridgingFee  = int64(1500)
	testOperationFee = int64(600)
)

type bridgingFixture struct {
	addrs     testutil.TestAddresses
	appConfig *oCore.AppConfig
	userAddr  string
}

func newBridgingFixture(t *testing.T) *bridgingFixture {
	t.Helper()

	addrs := testutil.NewTestAddresses(t)
	userAddr, _ := testutil.P2WPKH(t, testUserAddrSeed)

	return &bridgingFixture{addrs: addrs, appConfig: testutil.NewTestAppConfig(t, addrs), userAddr: userAddr}
}

// metadata is a valid deposit of amount sats to the receiver of the destination chain.
func (f *bridgingFixture) metadata(destChain, receiver string, amountSats int64) core.BridgingRequestBtcMetadata {
	return core.BridgingRequestBtcMetadata{
		BridgingTxType:     common.BridgingTxTypeBridgingRequest,
		DestinationChainID: destChain,
		SenderAddr:         f.userAddr,
		Transactions: []core.BridgingRequestBtcMetadataTransaction{{
			Address: receiver, Amount: testutil.SatsWei(amountSats), TokenID: testutil.TestBitcoinCurrencyID,
		}},
		BridgingFee:  testutil.SatsWei(testBridgingFee),
		OperationFee: testutil.SatsWei(testOperationFee),
	}
}

func (f *bridgingFixture) tx(t *testing.T, md core.BridgingRequestBtcMetadata, valueSats int64) *core.BitcoinTx {
	t.Helper()

	data, err := core.MarshalBtcMetadata(md)
	require.NoError(t, err)

	return &core.BitcoinTx{
		OriginChainID: common.ChainIDStrBitcoin,
		Height:        100,
		TxID:          core.Hash{1, 2, 3},
		Value:         testutil.SatsWei(valueSats),
		Metadata:      data,
	}
}

func newProcessors(refundEnabled bool) (*BridgingRequestedProcessorImpl, core.BitcoinTxSuccessRefundProcessor) {
	var refund core.BitcoinTxSuccessRefundProcessor = NewRefundDisabledProcessor()
	if refundEnabled {
		refund = NewRefundRequestProcessor(hclog.NewNullLogger())
	}

	p := NewBitcoinBridgingRequestedProcessor(refund, hclog.NewNullLogger(), nil)
	// the minimum UTXO of a Cardano output with a token: 1.5 ADA
	p.calculateMinUtxo = func(*oCore.CardanoChainConfig, string, map[uint16]*big.Int) (uint64, error) {
		return 1_500_000, nil
	}

	return p, refund
}

func TestBridgingRequestedProcessorType(t *testing.T) {
	t.Parallel()

	p, _ := newProcessors(true)

	require.Equal(t, common.BridgingTxTypeBridgingRequest, p.GetType())
	require.NoError(t, p.PreValidate(&core.BitcoinTx{}, nil))
}

func TestBridgingRequestedProcessorValid(t *testing.T) {
	t.Parallel()

	const amount = int64(100_000)

	f := newBridgingFixture(t)
	p, _ := newProcessors(true)

	t.Run("evm destination", func(t *testing.T) {
		t.Parallel()

		tx := f.tx(t, f.metadata(common.ChainIDStrNexus, testutil.TestEthAddr, amount), amount+testBridgingFee+testOperationFee)
		claims := &oCore.BridgeClaims{}

		require.NoError(t, p.ValidateAndAddClaim(claims, tx, f.appConfig))
		require.Empty(t, claims.RefundRequestClaims)
		require.Len(t, claims.BridgingRequestClaims, 1)

		claim := claims.BridgingRequestClaims[0]
		require.Equal(t, tx.TxID[:], claim.ObservedTransactionHash)
		require.Equal(t, common.ChainIDIntBitcoin, claim.SourceChainId)
		require.Equal(t, common.ChainIDIntNexus, claim.DestinationChainId)
		require.Len(t, claim.Receivers, 2)
		require.Equal(t, testutil.TestEthAddr, claim.Receivers[0].DestinationAddress)
		// wrapped BTC on the destination, in wei: 100000 sat * 10^10
		require.Equal(t, big.NewInt(0), claim.Receivers[0].Amount)
		require.Equal(t, testutil.SatsWei(amount), claim.Receivers[0].AmountWrapped)
		require.Equal(t, testutil.TestNexusTokenID, claim.Receivers[0].TokenId)
		// the source tracks everything the tx paid: amount, bridging fee and operation fee
		require.Equal(t, testutil.SatsWei(amount+testBridgingFee+testOperationFee), claim.NativeCurrencyAmountSource)
		require.Equal(t, big.NewInt(0), claim.RetryCounter)
	})

	t.Run("solana destination", func(t *testing.T) {
		t.Parallel()

		cfg := testutil.NewTestAppConfig(t, f.addrs)
		cfg.SolanaChains = map[string]*oCore.SolanaChainConfig{common.ChainIDStrSolana: {
			SolanaChainConfig: solanaChainConfig(),
		}}
		cfg.FillOut()
		cfg.BitcoinChains[common.ChainIDStrBitcoin].DestinationChains[common.ChainIDStrSolana] = common.TokenPairs{{
			SourceTokenID: testutil.TestBitcoinCurrencyID, DestinationTokenID: 9, TrackSourceToken: true,
		}}

		receiver := solana.NewWallet().PublicKey().String()
		tx := f.tx(t, f.metadata(common.ChainIDStrSolana, receiver, amount), amount+testBridgingFee+testOperationFee)
		claims := &oCore.BridgeClaims{}

		require.NoError(t, p.ValidateAndAddClaim(claims, tx, cfg))
		require.Len(t, claims.BridgingRequestClaims, 1)
		require.Equal(t, receiver, claims.BridgingRequestClaims[0].Receivers[0].DestinationAddress)
	})

	t.Run("cardano destination credits whole DFM and adds the remainder to the fee", func(t *testing.T) {
		t.Parallel()

		const amountWithRemainder = int64(100_037) // 37 sat do not fit 6 decimals

		tx := f.tx(t,
			f.metadata(common.ChainIDStrPrime, testutil.TestCardanoAddr, amountWithRemainder),
			amountWithRemainder+testBridgingFee+testOperationFee)
		claims := &oCore.BridgeClaims{}

		require.NoError(t, p.ValidateAndAddClaim(claims, tx, f.appConfig))
		require.Len(t, claims.BridgingRequestClaims, 1)

		claim := claims.BridgingRequestClaims[0]
		// floor(100037 / 100) * 100 sat is credited, as the wrapped token
		require.Equal(t, testutil.SatsWei(100_000), claim.Receivers[0].AmountWrapped)
		// the min UTXO of the output is paid in ADA
		require.Equal(t, common.DfmToWei(big.NewInt(1_500_000)), claim.Receivers[0].Amount)
		// the source side stays exact: the remainder is in the bridging fee
		require.Equal(t, testutil.SatsWei(amountWithRemainder+testBridgingFee+testOperationFee),
			claim.NativeCurrencyAmountSource)
	})

	t.Run("fee address receiver pays nothing out", func(t *testing.T) {
		t.Parallel()

		tx := f.tx(t, f.metadata(common.ChainIDStrPrime, testutil.TestPrimeFeeAdr, amount),
			amount+testBridgingFee+testOperationFee)
		claims := &oCore.BridgeClaims{}

		require.NoError(t, p.ValidateAndAddClaim(claims, tx, f.appConfig))
		require.Len(t, claims.BridgingRequestClaims, 1)
		// only the fee address receiver
		require.Len(t, claims.BridgingRequestClaims[0].Receivers, 1)
		require.Equal(t, testutil.TestPrimeFeeAdr, claims.BridgingRequestClaims[0].Receivers[0].DestinationAddress)
	})
}

// AD-1271: boundaries of the amount rules.
func TestBridgingRequestedProcessorBoundaries(t *testing.T) {
	t.Parallel()

	f := newBridgingFixture(t)
	p, _ := newProcessors(false)

	run := func(cfg *oCore.AppConfig, md core.BridgingRequestBtcMetadata, valueSats int64) error {
		return p.ValidateAndAddClaim(&oCore.BridgeClaims{}, f.tx(t, md, valueSats), cfg)
	}

	t.Run("exactly the minimums pass", func(t *testing.T) {
		t.Parallel()

		md := f.metadata(common.ChainIDStrNexus, testutil.TestEthAddr, testutil.TestMinAmountSats)
		md.BridgingFee = testutil.SatsWei(testutil.TestMinFeeSats)
		md.OperationFee = testutil.SatsWei(testutil.TestMinOperationSats)

		require.NoError(t, run(f.appConfig, md,
			testutil.TestMinAmountSats+testutil.TestMinFeeSats+testutil.TestMinOperationSats))
	})

	t.Run("the cap in satoshis is checked on the paid value", func(t *testing.T) {
		t.Parallel()

		const amount = int64(100_000)

		total := amount + testBridgingFee + testOperationFee
		md := f.metadata(common.ChainIDStrNexus, testutil.TestEthAddr, amount)

		cfg := testutil.NewTestAppConfig(t, f.addrs)
		cfg.BitcoinChains[common.ChainIDStrBitcoin].MaxAmountAllowedToBridgeSats = uint64(total)
		require.NoError(t, run(cfg, md, total), "paid exactly the cap")

		cfg.BitcoinChains[common.ChainIDStrBitcoin].MaxAmountAllowedToBridgeSats = uint64(total - 1)
		require.ErrorContains(t, run(cfg, md, total), "greater than the maximum allowed")

		// the cap is required: the oracle does not run without it
		cfg.BitcoinChains[common.ChainIDStrBitcoin].MaxAmountAllowedToBridgeSats = 0
		require.ErrorContains(t, run(cfg, md, total), "no maximum amount")
	})

	t.Run("the shared cap in wei is a second bound", func(t *testing.T) {
		t.Parallel()

		const amount = int64(100_000)

		total := amount + testBridgingFee + testOperationFee
		md := f.metadata(common.ChainIDStrNexus, testutil.TestEthAddr, amount)

		cfg := testutil.NewTestAppConfig(t, f.addrs)
		cfg.BridgingSettings.MaxAmountAllowedToBridge = testutil.SatsWei(total)
		require.NoError(t, run(cfg, md, total))

		cfg.BridgingSettings.MaxAmountAllowedToBridge = testutil.SatsWei(total - 1)
		require.ErrorContains(t, run(cfg, md, total), "greater than the maximum allowed")
	})

	// the rounding remainder (99 sat above a multiple of 100) is added to the fee, but it does not
	// count toward the minimum bridging fee
	t.Run("the remainder does not count toward the minimum fee", func(t *testing.T) {
		t.Parallel()

		const amount = int64(100_099)

		md := f.metadata(common.ChainIDStrPrime, testutil.TestCardanoAddr, amount)
		md.BridgingFee = testutil.SatsWei(testutil.TestMinFeeSats)
		total := amount + testutil.TestMinFeeSats + testOperationFee
		require.NoError(t, run(f.appConfig, md, total), "the note fee is exactly the minimum")

		md.BridgingFee = testutil.SatsWei(testutil.TestMinFeeSats - 1)
		total = amount + testutil.TestMinFeeSats - 1 + testOperationFee
		require.ErrorContains(t, run(f.appConfig, md, total), "bridging fee in metadata is less than minimum",
			"1 sat below the minimum is not made up by the 99 sat remainder")
	})

	t.Run("the minimum amount is checked on the delivered amount", func(t *testing.T) {
		t.Parallel()

		cfg := testutil.NewTestAppConfig(t, f.addrs)
		// the minimum of the destination is 1000 DFM = 100_000 sat, so 100_099 sat delivers 100_000
		cfg.CardanoChains[common.ChainIDStrPrime].MinColCoinsAllowedToBridge = 1_000

		md := f.metadata(common.ChainIDStrPrime, testutil.TestCardanoAddr, 100_099)
		require.NoError(t, run(cfg, md, 100_099+testBridgingFee+testOperationFee))

		// 99 sat less than the minimum delivers 99_900 sat after the rounding
		md = f.metadata(common.ChainIDStrPrime, testutil.TestCardanoAddr, 99_999)
		require.Error(t, run(cfg, md, 99_999+testBridgingFee+testOperationFee))
	})

	t.Run("a bitcoin destination is rejected", func(t *testing.T) {
		t.Parallel()

		cfg := testutil.NewTestAppConfig(t, f.addrs)
		cfg.BitcoinChains["bitcoin2"] = &oCore.BitcoinChainConfig{ChainID: "bitcoin2"}

		md := f.metadata("bitcoin2", f.userAddr, 100_000)

		require.ErrorContains(t, run(cfg, md, 100_000+testBridgingFee+testOperationFee), "bitcoin destination is not supported")
	})
}

func TestBridgingRequestedProcessorInvalid(t *testing.T) {
	t.Parallel()

	const amount = int64(100_000)

	f := newBridgingFixture(t)
	total := amount + testBridgingFee + testOperationFee

	tests := []struct {
		name    string
		mutate  func(md *core.BridgingRequestBtcMetadata, tx *core.BitcoinTx, cfg *oCore.AppConfig)
		message string
	}{
		{
			name: "invalid evm receiver",
			mutate: func(md *core.BridgingRequestBtcMetadata, _ *core.BitcoinTx, _ *oCore.AppConfig) {
				md.Transactions[0].Address = "0x12"
			},
			message: "invalid eth receiver addr",
		},
		{
			name: "invalid cardano receiver",
			mutate: func(md *core.BridgingRequestBtcMetadata, _ *core.BitcoinTx, _ *oCore.AppConfig) {
				md.DestinationChainID = common.ChainIDStrPrime
				md.Transactions[0].Address = testutil.TestEthAddr
			},
			message: "invalid receiver addr",
		},
		{
			name: "destination chain not registered",
			mutate: func(md *core.BridgingRequestBtcMetadata, _ *core.BitcoinTx, _ *oCore.AppConfig) {
				md.DestinationChainID = ""
			},
			message: "unsupported chain id",
		},
		{
			name: "destination chain is the origin chain",
			mutate: func(md *core.BridgingRequestBtcMetadata, _ *core.BitcoinTx, _ *oCore.AppConfig) {
				md.DestinationChainID = common.ChainIDStrBitcoin
			},
			message: "origin chain",
		},
		{
			name: "no bridging path to the destination",
			mutate: func(_ *core.BridgingRequestBtcMetadata, _ *core.BitcoinTx, cfg *oCore.AppConfig) {
				delete(cfg.BitcoinChains[common.ChainIDStrBitcoin].DestinationChains, common.ChainIDStrNexus)
			},
			message: "no bridging path",
		},
		{
			name: "token that is not the currency",
			mutate: func(md *core.BridgingRequestBtcMetadata, _ *core.BitcoinTx, _ *oCore.AppConfig) {
				md.Transactions[0].TokenID = 55
			},
			message: "only the currency",
		},
		{
			name: "two receivers",
			mutate: func(md *core.BridgingRequestBtcMetadata, _ *core.BitcoinTx, _ *oCore.AppConfig) {
				md.Transactions = append(md.Transactions, md.Transactions[0])
			},
			message: "exactly one receiver",
		},
		{
			name: "amount below the minimum",
			mutate: func(md *core.BridgingRequestBtcMetadata, tx *core.BitcoinTx, _ *oCore.AppConfig) {
				md.Transactions[0].Amount = testutil.SatsWei(testutil.TestMinAmountSats - 1)
				tx.Value = testutil.SatsWei(testutil.TestMinAmountSats - 1 + testBridgingFee + testOperationFee)
			},
			message: "below minimum",
		},
		{
			name: "amount above the per transfer cap",
			mutate: func(_ *core.BridgingRequestBtcMetadata, _ *core.BitcoinTx, cfg *oCore.AppConfig) {
				cfg.BridgingSettings.MaxAmountAllowedToBridge = testutil.SatsWei(amount - 1)
			},
			message: "greater than the maximum allowed",
		},
		{
			name: "bridging fee below the minimum",
			mutate: func(md *core.BridgingRequestBtcMetadata, tx *core.BitcoinTx, _ *oCore.AppConfig) {
				md.BridgingFee = testutil.SatsWei(testutil.TestMinFeeSats - 1)
				tx.Value = testutil.SatsWei(amount + testutil.TestMinFeeSats - 1 + testOperationFee)
			},
			message: "bridging fee in metadata is less than minimum",
		},
		{
			name: "operation fee below the minimum",
			mutate: func(md *core.BridgingRequestBtcMetadata, tx *core.BitcoinTx, _ *oCore.AppConfig) {
				md.OperationFee = testutil.SatsWei(testutil.TestMinOperationSats - 1)
				tx.Value = testutil.SatsWei(amount + testBridgingFee + testutil.TestMinOperationSats - 1)
			},
			message: "operation fee in metadata is less than minimum",
		},
		{
			name: "value is less than amount + fees",
			mutate: func(_ *core.BridgingRequestBtcMetadata, tx *core.BitcoinTx, _ *oCore.AppConfig) {
				tx.Value = testutil.SatsWei(total - 1)
			},
			message: "tx value is not equal",
		},
		{
			name: "value is more than amount + fees",
			mutate: func(_ *core.BridgingRequestBtcMetadata, tx *core.BitcoinTx, _ *oCore.AppConfig) {
				tx.Value = testutil.SatsWei(total + 1)
			},
			message: "tx value is not equal",
		},
		{
			name:    "value is not set",
			mutate:  func(_ *core.BridgingRequestBtcMetadata, tx *core.BitcoinTx, _ *oCore.AppConfig) { tx.Value = nil },
			message: "tx value is not equal",
		},
		{
			name: "non positive amount",
			mutate: func(md *core.BridgingRequestBtcMetadata, _ *core.BitcoinTx, _ *oCore.AppConfig) {
				md.Transactions[0].Amount = big.NewInt(0)
			},
			message: "amounts missing",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := testutil.NewTestAppConfig(t, f.addrs)
			md := f.metadata(common.ChainIDStrNexus, testutil.TestEthAddr, amount)
			tx := f.tx(t, md, total)

			tc.mutate(&md, tx, cfg)

			data, err := core.MarshalBtcMetadata(md)
			require.NoError(t, err)

			tx.Metadata = data

			// with the refund disabled the error of the validation is the error of the tx
			p, _ := newProcessors(false)

			err = p.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, cfg)
			require.ErrorContains(t, err, tc.message)
		})
	}

	t.Run("not a bridging metadata", func(t *testing.T) {
		t.Parallel()

		p, _ := newProcessors(false)
		tx := f.tx(t, f.metadata(common.ChainIDStrNexus, testutil.TestEthAddr, amount), total)
		tx.Metadata = []byte(`{"t":"batch","n":1}`)

		require.ErrorContains(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, f.appConfig), "irrelevant")

		tx.Metadata = []byte(`not json`)
		require.Error(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, f.appConfig))
	})

	t.Run("a failed validation is handed over to the refund when it is enabled", func(t *testing.T) {
		t.Parallel()

		p, _ := newProcessors(true)
		md := f.metadata(common.ChainIDStrNexus, "0x12", amount) // invalid receiver
		tx := f.tx(t, md, total)
		claims := &oCore.BridgeClaims{}

		require.NoError(t, p.ValidateAndAddClaim(claims, tx, f.appConfig))
		require.Empty(t, claims.BridgingRequestClaims)
		require.Len(t, claims.RefundRequestClaims, 1)
		require.Equal(t, f.userAddr, claims.RefundRequestClaims[0].OriginSenderAddress)
		require.Equal(t, testutil.SatsWei(total), claims.RefundRequestClaims[0].TokenAmounts[0].AmountCurrency)
	})
}
