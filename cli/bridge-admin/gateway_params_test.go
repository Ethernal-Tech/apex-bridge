package clibridgeadmin

import (
	"math/big"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/stretchr/testify/require"
)

func TestGatewayParams_ValidateFlags(t *testing.T) {
	valid := func(action gatewayAction) *gatewayParams {
		return &gatewayParams{
			action:          action,
			nodeURL:         "http://localhost:8545",
			privateKey:      "0x01",
			contractAddress: "0x0000000000000000000000000000000000000abc",
			amountStr:       "1000000",
		}
	}

	for _, action := range []gatewayAction{gatewayActionPause, gatewayActionUnpause, gatewayActionFund} {
		require.NoError(t, valid(action).ValidateFlags(), action)
	}

	t.Run("fund parses the amount", func(t *testing.T) {
		p := valid(gatewayActionFund)
		require.NoError(t, p.ValidateFlags())
		require.Equal(t, big.NewInt(1_000_000), p.amount)
	})

	t.Run("pause ignores the amount", func(t *testing.T) {
		p := valid(gatewayActionPause)
		p.amountStr = ""

		require.NoError(t, p.ValidateFlags())
	})

	for name, tc := range map[string]struct {
		change func(p *gatewayParams)
		err    string
	}{
		"invalid url":     {func(p *gatewayParams) { p.nodeURL = "localhost" }, nodeFlag},
		"missing key":     {func(p *gatewayParams) { p.privateKey = "" }, evmPrivateKeyFlag},
		"invalid address": {func(p *gatewayParams) { p.contractAddress = "0x12" }, contractAddressFlag},
		"zero amount":     {func(p *gatewayParams) { p.amountStr = "0" }, gatewayFundAmountFlag},
		"invalid amount":  {func(p *gatewayParams) { p.amountStr = "abc" }, gatewayFundAmountFlag},
	} {
		t.Run(name, func(t *testing.T) {
			p := valid(gatewayActionFund)
			tc.change(p)

			require.ErrorContains(t, p.ValidateFlags(), tc.err)
		})
	}
}

func TestSetMinAmountsParams_Decimals(t *testing.T) {
	valid := func() *setMinAmountsParams {
		return &setMinAmountsParams{
			nodeURL:                      "http://localhost:8545",
			privateKey:                   "0x01",
			contractAddress:              "0x0000000000000000000000000000000000000abc",
			decimals:                     common.WeiDecimals,
			minFeeString:                 common.MinFeeForBridgingDefault.String(),
			minBridgingAmountString:      common.MinAmountAllowedToBridgeEVM.String(),
			minTokenBridgingAmountString: common.MinAmountAllowedToBridgeEVM.String(),
			minOperationFeeString:        common.MinOperationFeeDefault.String(),
		}
	}

	require.NoError(t, valid().ValidateFlags())

	p := valid()
	p.decimals = 6
	require.ErrorContains(t, p.ValidateFlags(), "--"+minFeeAmountFlag+" must be set in the chain's units")

	p.minFeeString = "1000000"
	require.NoError(t, p.ValidateFlags())

	p.decimals = 0
	require.ErrorContains(t, p.ValidateFlags(), "--"+decimalsFlag+" must be between 1 and 18")
}
