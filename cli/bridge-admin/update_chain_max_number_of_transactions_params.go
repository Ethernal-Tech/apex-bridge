//nolint:dupl
package clibridgeadmin

import (
	"context"
	"fmt"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/contractbinding"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	ethtxhelper "github.com/Ethernal-Tech/apex-bridge/eth/txhelper"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/spf13/cobra"
)

const (
	maxNumberOfTransactionsFlag = "max-number-of-transactions"

	maxNumberOfTransactionsFlagDesc = "max number of transactions per chain batch. For a Bitcoin chain, " +
		"this x MaxReceiversPerBridgingRequest x 43 vB must fit the batch receiver output budget (see README)"
)

type updateChainMaxNumberOfTransactionsParams struct {
	chainID                 string
	maxNumberOfTransactions uint16
	bridgeNodeURL           string
	bridgePrivateKey        string
	privateKeyConfig        string
	chainIDsConfig          string
}

// ValidateFlags implements common.CliCommandValidator.
func (params *updateChainMaxNumberOfTransactionsParams) ValidateFlags() error {
	if !common.IsValidHTTPURL(params.bridgeNodeURL) {
		return fmt.Errorf("invalid --%s flag", bridgeNodeURLFlag)
	}

	if params.chainID == "" {
		return fmt.Errorf("--%s flag not specified", chainIDFlag)
	}

	if params.maxNumberOfTransactions < 1 {
		return fmt.Errorf("--%s flag not specified or less than 1", maxNumberOfTransactionsFlag)
	}

	if params.bridgePrivateKey == "" && params.privateKeyConfig == "" {
		return fmt.Errorf("specify at least one: --%s or --%s", privateKeyFlag, privateKeyConfigFlag)
	}

	if err := validateConfigFilePath(params.chainIDsConfig, chainIDsConfigFlag); err != nil {
		return err
	}

	return nil
}

// Execute implements common.CliCommandExecutor.
func (params *updateChainMaxNumberOfTransactionsParams) Execute(
	outputter common.OutputFormatter,
) (common.ICommandResult, error) {
	ctx := context.Background()

	chainIDsConfig, err := common.LoadChainIDsConfig(params.chainIDsConfig, "")
	if err != nil {
		return nil, fmt.Errorf("failed to load chain IDs config: %w", err)
	}

	chainIDInt := chainIDsConfig.ToChainIDConverter().ToChainIDNum(params.chainID)

	_, _ = outputter.Write([]byte("creating and sending transaction..."))
	outputter.WriteOutput()

	wallet, err := eth.GetEthWalletForBladeAdmin(false, params.bridgePrivateKey, params.privateKeyConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create bridge admin wallet: %w", err)
	}

	txHelper, err := ethtxhelper.NewEThTxHelper(ethtxhelper.WithNodeURL(params.bridgeNodeURL))
	if err != nil {
		return nil, err
	}

	contract, err := contractbinding.NewAdminContract(
		apexBridgeAdminScAddress,
		txHelper.GetClient())
	if err != nil {
		return nil, err
	}

	abi, err := contractbinding.AdminContractMetaData.GetAbi()
	if err != nil {
		return nil, err
	}

	estimatedGas, _, err := txHelper.EstimateGas(
		ctx, wallet.GetAddress(), apexBridgeAdminScAddress, nil, gasLimitMultiplier, abi,
		"updateChainMaxNumberOfTransactions", chainIDInt, params.maxNumberOfTransactions)
	if err != nil {
		return nil, err
	}

	tx, err := txHelper.SendTx(
		ctx, wallet, bind.TransactOpts{}, func(opts *bind.TransactOpts) (*types.Transaction, error) {
			opts.GasLimit = estimatedGas

			return contract.UpdateChainMaxNumberOfTransactions(opts, chainIDInt, params.maxNumberOfTransactions)
		})
	if err != nil {
		return nil, err
	}

	_, _ = outputter.Write(fmt.Appendf(nil, "transaction has been submitted: %s", tx.Hash()))
	outputter.WriteOutput()

	receipt, err := txHelper.WaitForReceipt(ctx, tx.Hash().String())
	if err != nil {
		return nil, err
	} else if receipt.Status != types.ReceiptStatusSuccessful {
		return nil, fmt.Errorf("transaction receipt status is unsuccessful, receipt: %+v", receipt)
	}

	return &successResult{}, err
}

func (params *updateChainMaxNumberOfTransactionsParams) RegisterFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(
		&params.chainID,
		chainIDFlag,
		"",
		chainIDFlagDesc,
	)

	cmd.Flags().Uint16Var(
		&params.maxNumberOfTransactions,
		maxNumberOfTransactionsFlag,
		0,
		maxNumberOfTransactionsFlagDesc,
	)

	cmd.Flags().StringVar(
		&params.bridgeNodeURL,
		bridgeNodeURLFlag,
		"",
		bridgeNodeURLFlagDesc,
	)

	cmd.Flags().StringVar(
		&params.bridgePrivateKey,
		privateKeyFlag,
		"",
		bridgePrivateKeyFlagDesc,
	)

	cmd.Flags().StringVar(
		&params.privateKeyConfig,
		privateKeyConfigFlag,
		"",
		privateKeyConfigFlagDesc,
	)

	cmd.Flags().StringVar(
		&params.chainIDsConfig,
		chainIDsConfigFlag,
		"",
		chainIDsConfigFlagDesc,
	)

	cmd.MarkFlagsMutuallyExclusive(privateKeyConfigFlag, privateKeyFlag)
}

var (
	_ common.CliCommandExecutor = (*updateChainMaxNumberOfTransactionsParams)(nil)
)
