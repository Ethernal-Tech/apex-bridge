package successtxprocessors

import (
	"math/big"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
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
	addrs     core.TestAddresses
	appConfig *oCore.AppConfig
	userAddr  string
}

func newBridgingFixture(t *testing.T) *bridgingFixture {
	t.Helper()

	addrs := core.NewTestAddresses(t)
	userAddr, _ := core.P2WPKH(t, testUserAddrSeed)

	return &bridgingFixture{addrs: addrs, appConfig: core.NewTestAppConfig(t, addrs), userAddr: userAddr}
}

// metadata is a valid deposit of amount sats to the receiver of the destination chain.
func (f *bridgingFixture) metadata(destChain, receiver string, amountSats int64) core.BridgingRequestBtcMetadata {
	return core.BridgingRequestBtcMetadata{
		BridgingTxType:     common.BridgingTxTypeBridgingRequest,
		DestinationChainID: destChain,
		SenderAddr:         f.userAddr,
		Transactions: []core.BridgingRequestBtcMetadataTransaction{{
			Address: receiver, Amount: core.SatsWei(amountSats), TokenID: core.TestBitcoinCurrencyID,
		}},
		BridgingFee:  core.SatsWei(testBridgingFee),
		OperationFee: core.SatsWei(testOperationFee),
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
		Value:         core.SatsWei(valueSats),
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

		tx := f.tx(t, f.metadata(common.ChainIDStrNexus, core.TestEthAddr, amount), amount+testBridgingFee+testOperationFee)
		claims := &oCore.BridgeClaims{}

		require.NoError(t, p.ValidateAndAddClaim(claims, tx, f.appConfig))
		require.Empty(t, claims.RefundRequestClaims)
		require.Len(t, claims.BridgingRequestClaims, 1)

		claim := claims.BridgingRequestClaims[0]
		require.Equal(t, tx.TxID[:], claim.ObservedTransactionHash)
		require.Equal(t, common.ChainIDIntBitcoin, claim.SourceChainId)
		require.Equal(t, common.ChainIDIntNexus, claim.DestinationChainId)
		require.Len(t, claim.Receivers, 2)
		require.Equal(t, core.TestEthAddr, claim.Receivers[0].DestinationAddress)
		// wrapped BTC on the destination, in wei: 100000 sat * 10^10
		require.Equal(t, big.NewInt(0), claim.Receivers[0].Amount)
		require.Equal(t, core.SatsWei(amount), claim.Receivers[0].AmountWrapped)
		require.Equal(t, core.TestNexusTokenID, claim.Receivers[0].TokenId)
		// the source tracks everything the tx paid: amount, bridging fee and operation fee
		require.Equal(t, core.SatsWei(amount+testBridgingFee+testOperationFee), claim.NativeCurrencyAmountSource)
		require.Equal(t, big.NewInt(0), claim.RetryCounter)
	})

	t.Run("solana destination", func(t *testing.T) {
		t.Parallel()

		cfg := core.NewTestAppConfig(t, f.addrs)
		cfg.SolanaChains = map[string]*oCore.SolanaChainConfig{common.ChainIDStrSolana: {
			SolanaChainConfig: solanaChainConfig(),
		}}
		cfg.FillOut()
		cfg.BitcoinChains[common.ChainIDStrBitcoin].DestinationChains[common.ChainIDStrSolana] = common.TokenPairs{{
			SourceTokenID: core.TestBitcoinCurrencyID, DestinationTokenID: 9, TrackSourceToken: true,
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
			f.metadata(common.ChainIDStrPrime, core.TestCardanoAddr, amountWithRemainder),
			amountWithRemainder+testBridgingFee+testOperationFee)
		claims := &oCore.BridgeClaims{}

		require.NoError(t, p.ValidateAndAddClaim(claims, tx, f.appConfig))
		require.Len(t, claims.BridgingRequestClaims, 1)

		claim := claims.BridgingRequestClaims[0]
		// floor(100037 / 100) * 100 sat is credited, as the wrapped token
		require.Equal(t, core.SatsWei(100_000), claim.Receivers[0].AmountWrapped)
		// the min UTXO of the output is paid in ADA
		require.Equal(t, common.DfmToWei(big.NewInt(1_500_000)), claim.Receivers[0].Amount)
		// the source side stays exact: the remainder is in the bridging fee
		require.Equal(t, core.SatsWei(amountWithRemainder+testBridgingFee+testOperationFee),
			claim.NativeCurrencyAmountSource)
	})

	t.Run("fee address receiver pays nothing out", func(t *testing.T) {
		t.Parallel()

		tx := f.tx(t, f.metadata(common.ChainIDStrPrime, core.TestPrimeFeeAdr, amount),
			amount+testBridgingFee+testOperationFee)
		claims := &oCore.BridgeClaims{}

		require.NoError(t, p.ValidateAndAddClaim(claims, tx, f.appConfig))
		require.Len(t, claims.BridgingRequestClaims, 1)
		// only the fee address receiver
		require.Len(t, claims.BridgingRequestClaims[0].Receivers, 1)
		require.Equal(t, core.TestPrimeFeeAdr, claims.BridgingRequestClaims[0].Receivers[0].DestinationAddress)
	})

	t.Run("exactly the cap and exactly the minimums", func(t *testing.T) {
		t.Parallel()

		cfg := core.NewTestAppConfig(t, f.addrs)
		cfg.BridgingSettings.MaxAmountAllowedToBridge = core.SatsWei(core.TestMinAmountSats)

		md := f.metadata(common.ChainIDStrNexus, core.TestEthAddr, core.TestMinAmountSats)
		md.BridgingFee = core.SatsWei(core.TestMinFeeSats)
		md.OperationFee = core.SatsWei(core.TestMinOperationSats)

		tx := f.tx(t, md, core.TestMinAmountSats+core.TestMinFeeSats+core.TestMinOperationSats)

		require.NoError(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, cfg))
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
				md.Transactions[0].Address = core.TestEthAddr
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
				md.Transactions[0].Amount = core.SatsWei(core.TestMinAmountSats - 1)
				tx.Value = core.SatsWei(core.TestMinAmountSats - 1 + testBridgingFee + testOperationFee)
			},
			message: "below minimum",
		},
		{
			name: "amount above the per transfer cap",
			mutate: func(_ *core.BridgingRequestBtcMetadata, _ *core.BitcoinTx, cfg *oCore.AppConfig) {
				cfg.BridgingSettings.MaxAmountAllowedToBridge = core.SatsWei(amount - 1)
			},
			message: "greater than maximum",
		},
		{
			name: "bridging fee below the minimum",
			mutate: func(md *core.BridgingRequestBtcMetadata, tx *core.BitcoinTx, _ *oCore.AppConfig) {
				md.BridgingFee = core.SatsWei(core.TestMinFeeSats - 1)
				tx.Value = core.SatsWei(amount + core.TestMinFeeSats - 1 + testOperationFee)
			},
			message: "bridging fee in metadata is less than minimum",
		},
		{
			name: "operation fee below the minimum",
			mutate: func(md *core.BridgingRequestBtcMetadata, tx *core.BitcoinTx, _ *oCore.AppConfig) {
				md.OperationFee = core.SatsWei(core.TestMinOperationSats - 1)
				tx.Value = core.SatsWei(amount + testBridgingFee + core.TestMinOperationSats - 1)
			},
			message: "operation fee in metadata is less than minimum",
		},
		{
			name: "value is less than amount + fees",
			mutate: func(_ *core.BridgingRequestBtcMetadata, tx *core.BitcoinTx, _ *oCore.AppConfig) {
				tx.Value = core.SatsWei(total - 1)
			},
			message: "tx value is not equal",
		},
		{
			name: "value is more than amount + fees",
			mutate: func(_ *core.BridgingRequestBtcMetadata, tx *core.BitcoinTx, _ *oCore.AppConfig) {
				tx.Value = core.SatsWei(total + 1)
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

			cfg := core.NewTestAppConfig(t, f.addrs)
			md := f.metadata(common.ChainIDStrNexus, core.TestEthAddr, amount)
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
		tx := f.tx(t, f.metadata(common.ChainIDStrNexus, core.TestEthAddr, amount), total)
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
		require.Equal(t, core.SatsWei(total), claims.RefundRequestClaims[0].TokenAmounts[0].AmountCurrency)
	})
}
