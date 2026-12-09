package eth

import (
	"context"
	"fmt"
	"math/big"
	"strings"

	"github.com/Ethernal-Tech/apex-bridge/contractbinding"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

const setUserTokenGasLimitMultiplier = 1.3

var (
	// TempoFeeManagerAddress is the precompile that keeps each account's fee token preference.
	TempoFeeManagerAddress = ethcommon.HexToAddress("0xfeEC000000000000000000000000000000000000")
	// TempoTIP403RegistryAddress is the precompile that evaluates TIP-20 transfer policies.
	TempoTIP403RegistryAddress = ethcommon.HexToAddress("0x403c000000000000000000000000000000000000")
)

// tempoABI holds the few Tempo precompile, TIP-20 and NativeTokenPredicate functions the bridge calls.
// Each function is called only on the contract that has it.
const tempoABI = `[
{"type":"function","name":"userTokens","stateMutability":"view",
 "inputs":[{"name":"user","type":"address"}],"outputs":[{"name":"","type":"address"}]},
{"type":"function","name":"setUserToken","stateMutability":"nonpayable",
 "inputs":[{"name":"token","type":"address"}],"outputs":[]},
{"type":"function","name":"balanceOf","stateMutability":"view",
 "inputs":[{"name":"account","type":"address"}],"outputs":[{"name":"","type":"uint256"}]},
{"type":"function","name":"decimals","stateMutability":"view",
 "inputs":[],"outputs":[{"name":"","type":"uint8"}]},
{"type":"function","name":"transferPolicyId","stateMutability":"view",
 "inputs":[],"outputs":[{"name":"","type":"uint64"}]},
{"type":"function","name":"isAuthorizedSender","stateMutability":"view",
 "inputs":[{"name":"policyId","type":"uint64"},{"name":"user","type":"address"}],
 "outputs":[{"name":"","type":"bool"}]},
{"type":"function","name":"getNativeTokenWalletAddress","stateMutability":"view",
 "inputs":[],"outputs":[{"name":"","type":"address"}]}
]`

// TempoChain reads and sets the Tempo state that replaces the native balance: gas on Tempo is paid
// in a TIP-20 token chosen by the account's FeeManager preference.
type TempoChain struct {
	ethHelper *EthHelperWrapper
	abi       abi.ABI
}

func NewTempoChain(ethHelper *EthHelperWrapper) (*TempoChain, error) {
	parsedABI, err := abi.JSON(strings.NewReader(tempoABI))
	if err != nil {
		return nil, fmt.Errorf("failed to parse tempo abi: %w", err)
	}

	return &TempoChain{
		ethHelper: ethHelper,
		abi:       parsedABI,
	}, nil
}

// FeeTokenBalance returns the token the account pays gas with and its balance in the token's own units.
func (tc *TempoChain) FeeTokenBalance(
	ctx context.Context, account ethcommon.Address,
) (token ethcommon.Address, balance *big.Int, decimals uint8, err error) {
	token, err = callOne[ethcommon.Address](ctx, tc, TempoFeeManagerAddress, "userTokens", account)
	if err != nil {
		return token, nil, 0, err
	}

	if token == (ethcommon.Address{}) {
		return token, nil, 0, fmt.Errorf(
			"account %s has no fee token set, run bridge-admin set-relayer-fee-token", account)
	}

	balance, err = callOne[*big.Int](ctx, tc, token, "balanceOf", account)
	if err != nil {
		return token, nil, 0, err
	}

	decimals, err = callOne[uint8](ctx, tc, token, "decimals")
	if err != nil {
		return token, nil, 0, err
	}

	return token, balance, decimals, nil
}

// IsGatewayWalletAuthorized reports whether the transfer policy of the Gateway's currency token still
// lets the Gateway's native token wallet send it. Without it every deposit that pays out the currency fails.
func (tc *TempoChain) IsGatewayWalletAuthorized(ctx context.Context, gatewayAddress ethcommon.Address) (bool, error) {
	ethTxHelper, err := tc.ethHelper.GetEthHelper()
	if err != nil {
		return false, fmt.Errorf("error while GetEthHelper: %w", err)
	}

	gateway, err := contractbinding.NewGateway(gatewayAddress, ethTxHelper.GetClient())
	if err != nil {
		return false, fmt.Errorf("error while NewGateway: %w", err)
	}

	callOpts := &bind.CallOpts{Context: ctx}

	currencyToken, err := gateway.CurrencyToken(callOpts)
	if err != nil {
		return false, fmt.Errorf("currencyToken: %w", tc.ethHelper.ProcessError(err))
	}

	predicate, err := gateway.NativeTokenPredicate(callOpts)
	if err != nil {
		return false, fmt.Errorf("nativeTokenPredicate: %w", tc.ethHelper.ProcessError(err))
	}

	wallet, err := callOne[ethcommon.Address](ctx, tc, predicate, "getNativeTokenWalletAddress")
	if err != nil {
		return false, err
	}

	policyID, err := callOne[uint64](ctx, tc, currencyToken, "transferPolicyId")
	if err != nil {
		return false, err
	}

	return callOne[bool](ctx, tc, TempoTIP403RegistryAddress, "isAuthorizedSender", policyID, wallet)
}

// SetUserToken makes the wallet pay gas with the token. The transaction itself is paid with the token,
// so the wallet must already hold some of it.
func (tc *TempoChain) SetUserToken(ctx context.Context, token ethcommon.Address) (*types.Receipt, error) {
	ethTxHelper, err := tc.ethHelper.GetEthHelper()
	if err != nil {
		return nil, fmt.Errorf("error while GetEthHelper: %w", err)
	}

	// an account's first transaction costs about 250k extra gas, so the limit comes from an estimate
	estimatedGas, _, err := ethTxHelper.EstimateGas(
		ctx, tc.ethHelper.wallet.GetAddress(), TempoFeeManagerAddress, nil, setUserTokenGasLimitMultiplier,
		&tc.abi, "setUserToken", token)
	if err != nil {
		return nil, fmt.Errorf("error while EstimateGas: %w", tc.ethHelper.ProcessError(err))
	}

	contract := bind.NewBoundContract(TempoFeeManagerAddress, tc.abi, nil, ethTxHelper.GetClient(), nil)

	receipt, err := tc.ethHelper.SendTx(ctx, func(opts *bind.TransactOpts) (*types.Transaction, error) {
		opts.GasLimit = estimatedGas

		return contract.Transact(opts, "setUserToken", token)
	})
	if err != nil {
		return nil, fmt.Errorf("error while SendTx setUserToken: %w", tc.ethHelper.ProcessError(err))
	}

	return receipt, nil
}

func callOne[T any](ctx context.Context, tc *TempoChain, address ethcommon.Address, method string, args ...any) (
	result T, err error,
) {
	ethTxHelper, err := tc.ethHelper.GetEthHelper()
	if err != nil {
		return result, fmt.Errorf("error while GetEthHelper: %w", err)
	}

	contract := bind.NewBoundContract(address, tc.abi, ethTxHelper.GetClient(), nil, nil)

	var out []any

	if err := contract.Call(&bind.CallOpts{Context: ctx}, &out, method, args...); err != nil {
		return result, fmt.Errorf("%s on %s: %w", method, address, tc.ethHelper.ProcessError(err))
	}

	return *abi.ConvertType(out[0], new(T)).(*T), nil //nolint:forcetypeassert
}
