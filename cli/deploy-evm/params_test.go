package clideployevm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	ethcontracts "github.com/Ethernal-Tech/apex-bridge/eth/contracts"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/stretchr/testify/require"
)

func newValidDeployEVMParams(t *testing.T) *deployEVMParams {
	t.Helper()

	chainIDsConfig := filepath.Join(t.TempDir(), "chain_ids.json")
	require.NoError(t, os.WriteFile(chainIDsConfig,
		[]byte(`{"chainIDs":[{"chainID":"nexus","chainIDNum":3,"chainType":"evm"}]}`), 0o600))

	return &deployEVMParams{
		evmNodeURL:                   "http://localhost:8545",
		evmPrivateKey:                "0x01",
		evmChainID:                   common.ChainIDStrNexus,
		evmBlsKeys:                   []string{"0x01"},
		chainIDsConfig:               chainIDsConfig,
		treasuryAddressStr:           "0x0000000000000000000000000000000000000001",
		minFeeString:                 common.MinFeeForBridgingDefault.String(),
		minBridgingAmountString:      common.MinAmountAllowedToBridgeEVM.String(),
		minTokenBridgingAmountString: common.MinAmountAllowedToBridgeEVM.String(),
		minOperationFeeString:        common.MinOperationFeeDefault.String(),
		currencyTokenID:              1,
		decimals:                     common.WeiDecimals,
	}
}

func TestDeployEVMParams_Decimals(t *testing.T) {
	t.Run("18 decimals accept the default min fee", func(t *testing.T) {
		require.NoError(t, newValidDeployEVMParams(t).validateFlags())
	})

	t.Run("6 decimals reject the default min fee", func(t *testing.T) {
		p := newValidDeployEVMParams(t)
		p.decimals = 6

		require.ErrorContains(t, p.validateFlags(), "--"+minFeeAmountFlag+" must be set in the chain's units")
	})

	t.Run("6 decimals with an explicit min fee", func(t *testing.T) {
		p := newValidDeployEVMParams(t)
		p.decimals = 6
		p.minFeeString = "1000000"

		require.NoError(t, p.validateFlags())
	})

	t.Run("out of range", func(t *testing.T) {
		for _, decimals := range []uint8{0, 19} {
			p := newValidDeployEVMParams(t)
			p.decimals = decimals

			require.ErrorContains(t, p.validateFlags(), "--"+decimalsFlag+" must be between 1 and 18")
		}
	})

	t.Run("invalid currency token", func(t *testing.T) {
		p := newValidDeployEVMParams(t)
		p.currencyTokenStr = "0x12"

		require.ErrorContains(t, p.validateFlags(), "--"+currencyTokenFlag)
	})
}

func nativeTokenWalletArtifact(t *testing.T, initializeInputs string) *ethcontracts.Artifact {
	t.Helper()

	parsed, err := abi.JSON(strings.NewReader(
		`[{"type":"function","name":"initialize","stateMutability":"nonpayable","inputs":[` +
			initializeInputs + `],"outputs":[]}]`))
	require.NoError(t, err)

	return &ethcontracts.Artifact{Abi: &parsed}
}

func TestDeployEVMParams_CurrencyToken(t *testing.T) {
	const currencyToken = "0x20c0000000000000000000006a37da5c996874be"

	var (
		tempoWallet   = nativeTokenWalletArtifact(t, `{"name":"_currencyToken","type":"address"}`)
		skylineWallet = nativeTokenWalletArtifact(t, ``)
	)

	t.Run("tempo contracts with a currency token", func(t *testing.T) {
		p := newValidDeployEVMParams(t)
		p.currencyTokenStr = currencyToken
		require.NoError(t, p.validateFlags())
		require.NoError(t, p.validateCurrencyToken(tempoWallet))

		params, err := p.getInitParams(NativeTokenWallet, nil, nil)
		require.NoError(t, err)
		require.Equal(t, []any{p.currencyToken}, params)
	})

	t.Run("tempo contracts without a currency token", func(t *testing.T) {
		require.ErrorContains(t, newValidDeployEVMParams(t).validateCurrencyToken(tempoWallet),
			"--"+currencyTokenFlag+" is required")
	})

	t.Run("skyline contracts with a currency token", func(t *testing.T) {
		p := newValidDeployEVMParams(t)
		p.currencyTokenStr = currencyToken

		require.ErrorContains(t, p.validateCurrencyToken(skylineWallet), "--"+currencyTokenFlag+" is not supported")
	})

	t.Run("skyline contracts without a currency token", func(t *testing.T) {
		p := newValidDeployEVMParams(t)
		require.NoError(t, p.validateCurrencyToken(skylineWallet))

		params, err := p.getInitParams(NativeTokenWallet, nil, nil)
		require.NoError(t, err)
		require.Nil(t, params)
	})
}

func TestDeployEVMParams_ConstructorArgs(t *testing.T) {
	myToken := func(t *testing.T, constructorInputs string) *ethcontracts.Artifact {
		t.Helper()

		parsed, err := abi.JSON(strings.NewReader(
			`[{"type":"constructor","stateMutability":"nonpayable","inputs":[` + constructorInputs + `]}]`))
		require.NoError(t, err)

		return &ethcontracts.Artifact{Abi: &parsed}
	}

	p := newValidDeployEVMParams(t)
	p.decimals = 6

	t.Run("tempo MyToken takes the chain decimals", func(t *testing.T) {
		args := p.getConstructorArgs(MyToken, myToken(t, `{"name":"decimals_","type":"uint8"}`))
		require.Equal(t, []any{uint8(6)}, args)

		packed, err := myToken(t, `{"name":"decimals_","type":"uint8"}`).Abi.Pack("", args...)
		require.NoError(t, err)
		require.Len(t, packed, 32)
	})

	t.Run("skyline MyToken takes no arguments", func(t *testing.T) {
		require.Nil(t, p.getConstructorArgs(MyToken, myToken(t, ``)))
	})

	t.Run("MyToken with another constructor argument does not get the decimals", func(t *testing.T) {
		require.Nil(t, p.getConstructorArgs(MyToken, myToken(t, `{"name":"owner","type":"address"}`)))
	})

	t.Run("other contracts take no arguments", func(t *testing.T) {
		require.Nil(t, p.getConstructorArgs(TokenFactory, myToken(t, ``)))
	})
}
