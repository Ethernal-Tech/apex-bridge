package clibridgeadmin

import (
	"context"
	"fmt"
	"math/big"
	"strings"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/contractbinding"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	ethtxhelper "github.com/Ethernal-Tech/apex-bridge/eth/txhelper"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/spf13/cobra"
)

const (
	gatewayFundAmountFlag     = "amount"
	gatewayFundAmountFlagDesc = "amount of the currency token to add, in the token's units"

	gatewayGasLimitMultiplier = 1.2

	erc20ApproveABI = `[{"type":"function","name":"approve","stateMutability":"nonpayable",
"inputs":[{"name":"spender","type":"address"},{"name":"amount","type":"uint256"}],
"outputs":[{"name":"","type":"bool"}]}]`
)

type gatewayAction string

const (
	gatewayActionPause   gatewayAction = "pause"
	gatewayActionUnpause gatewayAction = "unpause"
	gatewayActionFund    gatewayAction = "fund"
)

// gatewayParams pauses, unpauses or funds the Gateway of a chain without a native coin (Tempo).
// Pause and unpause are owner only. Fund is open to any account: it pulls the currency token
// from the sender into NativeTokenWallet, the token counterpart of sending ETH to the Gateway.
type gatewayParams struct {
	action gatewayAction

	nodeURL          string
	privateKey       string
	privateKeyConfig string
	contractAddress  string
	amountStr        string

	amount *big.Int
}

// ValidateFlags implements common.CliCommandValidator.
func (ip *gatewayParams) ValidateFlags() error {
	if !common.IsValidHTTPURL(ip.nodeURL) {
		return fmt.Errorf("invalid --%s flag", nodeFlag)
	}

	if ip.privateKey == "" && ip.privateKeyConfig == "" {
		return fmt.Errorf("specify at least one: --%s or --%s", evmPrivateKeyFlag, privateKeyConfigFlag)
	}

	if !ethcommon.IsHexAddress(ip.contractAddress) {
		return fmt.Errorf("invalid --%s flag", contractAddressFlag)
	}

	if ip.action == gatewayActionFund {
		amount, ok := new(big.Int).SetString(ip.amountStr, 0)
		if !ok || amount.Sign() <= 0 {
			return fmt.Errorf("--%s invalid amount", gatewayFundAmountFlag)
		}

		ip.amount = amount
	}

	return nil
}

// Execute implements common.CliCommandExecutor.
func (ip *gatewayParams) Execute(outputter common.OutputFormatter) (common.ICommandResult, error) {
	ctx := context.Background()

	wallet, err := eth.GetEthWalletForBladeAdmin(true, ip.privateKey, ip.privateKeyConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create gateway admin wallet: %w", err)
	}

	txHelper, err := ethtxhelper.NewEThTxHelper(
		ethtxhelper.WithNodeURL(ip.nodeURL), ethtxhelper.WithGasFeeMultiplier(150),
		ethtxhelper.WithZeroGasPrice(false), ethtxhelper.WithDefaultGasLimit(0))
	if err != nil {
		return nil, err
	}

	gatewayABI, err := contractbinding.GatewayMetaData.GetAbi()
	if err != nil {
		return nil, fmt.Errorf("failed to parse gateway smart contract abi: %w", err)
	}

	gatewayAddress := ethcommon.HexToAddress(ip.contractAddress)

	switch ip.action {
	case gatewayActionPause, gatewayActionUnpause:
		err = sendAndWait(ctx, txHelper, wallet, outputter, gatewayAddress, gatewayABI, string(ip.action))
	case gatewayActionFund:
		err = ip.fund(ctx, txHelper, wallet, outputter, gatewayAddress, gatewayABI)
	}

	if err != nil {
		return nil, err
	}

	return &successResult{}, nil
}

func (ip *gatewayParams) fund(
	ctx context.Context, txHelper ethtxhelper.IEthTxHelper, wallet ethtxhelper.IEthTxWallet,
	outputter common.OutputFormatter, gatewayAddress ethcommon.Address, gatewayABI *abi.ABI,
) error {
	gateway, err := contractbinding.NewGateway(gatewayAddress, txHelper.GetClient())
	if err != nil {
		return fmt.Errorf("failed to connect to gateway smart contract: %w", err)
	}

	currencyToken, err := gateway.CurrencyToken(&bind.CallOpts{Context: ctx})
	if err != nil {
		return fmt.Errorf("failed to read the gateway currency token: %w", err)
	}

	approveABI, err := abi.JSON(strings.NewReader(erc20ApproveABI))
	if err != nil {
		return fmt.Errorf("failed to parse approve abi: %w", err)
	}

	if err := sendAndWait(
		ctx, txHelper, wallet, outputter, currencyToken, &approveABI, "approve", gatewayAddress, ip.amount,
	); err != nil {
		return err
	}

	return sendAndWait(ctx, txHelper, wallet, outputter, gatewayAddress, gatewayABI, "fund", ip.amount)
}

func sendAndWait(
	ctx context.Context, txHelper ethtxhelper.IEthTxHelper, wallet ethtxhelper.IEthTxWallet,
	outputter common.OutputFormatter, address ethcommon.Address, contractABI *abi.ABI, method string, args ...any,
) error {
	estimatedGas, _, err := txHelper.EstimateGas(
		ctx, wallet.GetAddress(), address, nil, gatewayGasLimitMultiplier, contractABI, method, args...)
	if err != nil {
		return fmt.Errorf("failed to estimate gas for %s: %w", method, err)
	}

	contract := bind.NewBoundContract(address, *contractABI, nil, txHelper.GetClient(), nil)

	tx, err := txHelper.SendTx(ctx, wallet, bind.TransactOpts{},
		func(txOpts *bind.TransactOpts) (*types.Transaction, error) {
			txOpts.GasLimit = estimatedGas

			return contract.Transact(txOpts, method, args...)
		})
	if err != nil {
		return fmt.Errorf("failed to send %s: %w", method, err)
	}

	_, _ = outputter.Write(fmt.Appendf(nil, "%s transaction has been submitted: %s", method, tx.Hash()))
	outputter.WriteOutput()

	receipt, err := txHelper.WaitForReceipt(ctx, tx.Hash().String())
	if err != nil {
		return err
	} else if receipt.Status != types.ReceiptStatusSuccessful {
		return fmt.Errorf("%s transaction receipt status is unsuccessful, receipt: %+v", method, receipt)
	}

	return nil
}

func (ip *gatewayParams) RegisterFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(
		&ip.nodeURL,
		nodeFlag,
		"",
		nodeFlagDesc,
	)
	cmd.Flags().StringVar(
		&ip.privateKey,
		evmPrivateKeyFlag,
		"",
		evmPrivateKeyFlagDesc,
	)
	cmd.Flags().StringVar(
		&ip.privateKeyConfig,
		privateKeyConfigFlag,
		"",
		privateKeyConfigFlagDesc,
	)
	cmd.Flags().StringVar(
		&ip.contractAddress,
		contractAddressFlag,
		"",
		contractAddressFlagDesc,
	)

	if ip.action == gatewayActionFund {
		cmd.Flags().StringVar(
			&ip.amountStr,
			gatewayFundAmountFlag,
			"",
			gatewayFundAmountFlagDesc,
		)
	}

	cmd.MarkFlagsMutuallyExclusive(privateKeyConfigFlag, evmPrivateKeyFlag)
}

var (
	_ common.CliCommandExecutor = (*gatewayParams)(nil)
)
