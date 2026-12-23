package clibridgeadmin

import (
	"context"
	"fmt"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	ethtxhelper "github.com/Ethernal-Tech/apex-bridge/eth/txhelper"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/hashicorp/go-hclog"
	"github.com/spf13/cobra"
)

const (
	relayerDataDirFlag    = "relayer-data-dir"
	relayerConfigPathFlag = "relayer-config"
	feeTokenFlag          = "fee-token"

	relayerDataDirFlagDesc    = "path to relayer secret directory when using local secrets manager"
	relayerConfigPathFlagDesc = "path to relayer secrets manager config file"
	feeTokenFlagDesc          = "TIP-20 token the relayer pays gas with; the relayer must hold some" //nolint:gosec
)

// setRelayerFeeTokenParams sets the token a relayer pays gas with on a chain that has no native token (Tempo).
// The preference belongs to the sender, so the transaction is signed with the relayer's own key.
type setRelayerFeeTokenParams struct {
	chainID           string
	nodeURL           string
	relayerDataDir    string
	relayerConfigPath string
	feeToken          string
}

// ValidateFlags implements common.CliCommandValidator.
func (p *setRelayerFeeTokenParams) ValidateFlags() error {
	if p.chainID == "" {
		return fmt.Errorf("--%s flag not specified", chainIDFlag)
	}

	if !common.IsValidHTTPURL(p.nodeURL) {
		return fmt.Errorf("invalid --%s flag", nodeURLFlag)
	}

	if p.relayerDataDir == "" && p.relayerConfigPath == "" {
		return fmt.Errorf("specify at least one of: --%s, --%s", relayerDataDirFlag, relayerConfigPathFlag)
	}

	if !ethcommon.IsHexAddress(p.feeToken) || ethcommon.HexToAddress(p.feeToken) == (ethcommon.Address{}) {
		return fmt.Errorf("invalid address: --%s", feeTokenFlag)
	}

	return nil
}

// Execute implements common.CliCommandExecutor.
func (p *setRelayerFeeTokenParams) Execute(outputter common.OutputFormatter) (common.ICommandResult, error) {
	ctx := context.Background()

	secretsManager, err := common.GetSecretsManager(p.relayerDataDir, p.relayerConfigPath, true)
	if err != nil {
		return nil, fmt.Errorf("failed to create secrets manager: %w", err)
	}

	wallet, err := eth.GetRelayerEVMPrivateKey(secretsManager, p.chainID)
	if err != nil {
		return nil, fmt.Errorf("failed to load relayer wallet: %w", err)
	}

	txHelper := eth.NewEthHelperWrapperWithWallet(wallet, hclog.NewNullLogger(),
		ethtxhelper.WithNodeURL(p.nodeURL),
		ethtxhelper.WithInitClientAndChainIDFn(ctx),
		ethtxhelper.WithDynamicTx(true),
		ethtxhelper.WithGasFeeMultiplier(defaultGasFeeMultiplier),
	)

	tempoChain, err := eth.NewTempoChain(txHelper)
	if err != nil {
		return nil, err
	}

	feeToken := ethcommon.HexToAddress(p.feeToken)

	_, _ = outputter.Write(fmt.Appendf(nil, "Setting fee token %s for relayer %s...", feeToken, wallet.GetAddress()))
	outputter.WriteOutput()

	receipt, err := tempoChain.SetUserToken(ctx, feeToken)
	if err != nil {
		return nil, err
	}

	_, balance, _, err := tempoChain.FeeTokenBalance(ctx, wallet.GetAddress())
	if err != nil {
		return nil, err
	}

	return &setRelayerFeeTokenResult{
		relayer:  wallet.GetAddress(),
		feeToken: feeToken,
		txHash:   receipt.TxHash,
		balance:  balance.String(),
	}, nil
}

func (p *setRelayerFeeTokenParams) RegisterFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(
		&p.chainID,
		chainIDFlag,
		"",
		chainIDFlagDesc,
	)
	cmd.Flags().StringVar(
		&p.nodeURL,
		nodeURLFlag,
		"",
		nodeURLFlagDesc,
	)
	cmd.Flags().StringVar(
		&p.relayerDataDir,
		relayerDataDirFlag,
		"",
		relayerDataDirFlagDesc,
	)
	cmd.Flags().StringVar(
		&p.relayerConfigPath,
		relayerConfigPathFlag,
		"",
		relayerConfigPathFlagDesc,
	)
	cmd.Flags().StringVar(
		&p.feeToken,
		feeTokenFlag,
		"",
		feeTokenFlagDesc,
	)

	cmd.MarkFlagsMutuallyExclusive(relayerDataDirFlag, relayerConfigPathFlag)
}

var (
	_ common.CliCommandExecutor = (*setRelayerFeeTokenParams)(nil)
)
