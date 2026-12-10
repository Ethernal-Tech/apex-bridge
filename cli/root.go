package cli

import (
	"fmt"
	"os"

	clibitcoin "github.com/Ethernal-Tech/apex-bridge/cli/bitcoin"
	clibridgeadmin "github.com/Ethernal-Tech/apex-bridge/cli/bridge-admin"
	clicreateaddress "github.com/Ethernal-Tech/apex-bridge/cli/create-address"
	clideployevm "github.com/Ethernal-Tech/apex-bridge/cli/deploy-evm"
	clideploysolana "github.com/Ethernal-Tech/apex-bridge/cli/deploy-solana"
	cligenerateconfigs "github.com/Ethernal-Tech/apex-bridge/cli/generateconfigs"
	cliregisterchain "github.com/Ethernal-Tech/apex-bridge/cli/registerchain"
	clirelayer "github.com/Ethernal-Tech/apex-bridge/cli/relayer"
	cliscversion "github.com/Ethernal-Tech/apex-bridge/cli/scversion"
	clisendtx "github.com/Ethernal-Tech/apex-bridge/cli/sendtx"
	clivalidatorcomponents "github.com/Ethernal-Tech/apex-bridge/cli/validatorcomponents"
	cliversion "github.com/Ethernal-Tech/apex-bridge/cli/version"
	cliwalletcreate "github.com/Ethernal-Tech/apex-bridge/cli/walletcreate"
	"github.com/spf13/cobra"
)

type RootCommand struct {
	baseCmd *cobra.Command
}

func NewRootCommand() *RootCommand {
	rootCommand := &RootCommand{
		baseCmd: &cobra.Command{
			Short: "cli commands for apex bridge",
		},
	}

	rootCommand.registerSubCommands()

	return rootCommand
}

func (rc *RootCommand) registerSubCommands() {
	rc.baseCmd.AddCommand(
		cliwalletcreate.GetWalletCreateCommand(),
		cliregisterchain.GetRegisterChainCommand(),
		clivalidatorcomponents.GetValidatorComponentsCommand(),
		clirelayer.GetRunRelayerCommand(),
		clicreateaddress.GetCreateAddressCommand(),
		cligenerateconfigs.GetGenerateConfigsCommand(),
		clisendtx.GetSendTxCommand(),
		clideployevm.GetDeployEVMCommand(),
		clideploysolana.GetDeploySolanaCommand(),
		clibridgeadmin.GetBridgeAdminCommand(),
		clibitcoin.GetBitcoinCommand(),
		cliversion.GetVersionCommand(),
		cliscversion.GetScVersionCommand(),
	)
}

func (rc *RootCommand) Execute() {
	if err := rc.baseCmd.Execute(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)

		os.Exit(1)
	}
}
