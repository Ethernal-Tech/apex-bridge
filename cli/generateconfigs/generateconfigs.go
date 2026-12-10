package cligenerateconfigs

import (
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/spf13/cobra"
)

const skylineUse = "skyline"

const cardanoChainUse = "cardano-chain"
const evmChainUse = "evm-chain"
const solanaChainUse = "solana-chain"
const bitcoinChainUse = "bitcoin-chain"

var (
	paramsData        = &generateConfigsParams{}
	skylineParamsData = &skylineGenerateConfigsParams{}

	cardanoChainParamsData = &cardanoChainGenerateConfigsParams{}
	evmChainParamsData     = &evmChainGenerateConfigsParams{}
	solanaChainParamsData  = &solanaChainGenerateConfigsParams{}
	bitcoinChainParamsData = &bitcoinChainGenerateConfigsParams{}
)

func GetGenerateConfigsCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "generate-configs",
		Short:   "generates default config json files",
		PreRunE: runPreRun,
		Run:     common.GetCliRunCommand(paramsData),
	}
	cmdSkyline := &cobra.Command{
		Use:     skylineUse,
		Short:   "generate default config json files for skyline",
		PreRunE: runPreRun,
		Run:     common.GetCliRunCommand(skylineParamsData),
	}

	cmdCardanoChain := &cobra.Command{
		Use:     cardanoChainUse,
		Short:   "add cardano chain config to config json file",
		PreRunE: runPreRun,
		Run:     common.GetCliRunCommand(cardanoChainParamsData),
	}
	cmdEvmChain := &cobra.Command{
		Use:     evmChainUse,
		Short:   "add evm chain config to config json file",
		PreRunE: runPreRun,
		Run:     common.GetCliRunCommand(evmChainParamsData),
	}
	cmdSolanaChain := &cobra.Command{
		Use:     solanaChainUse,
		Short:   "add solana chain config to config json file",
		PreRunE: runPreRun,
		Run:     common.GetCliRunCommand(solanaChainParamsData),
	}

	cmdBitcoinChain := &cobra.Command{
		Use:     bitcoinChainUse,
		Short:   "add bitcoin chain config to config json file",
		PreRunE: runPreRun,
		Run:     common.GetCliRunCommand(bitcoinChainParamsData),
	}

	paramsData.setFlags(cmd)
	skylineParamsData.setFlags(cmdSkyline)

	cardanoChainParamsData.setFlags(cmdCardanoChain)
	evmChainParamsData.setFlags(cmdEvmChain)
	solanaChainParamsData.setFlags(cmdSolanaChain)
	bitcoinChainParamsData.setFlags(cmdBitcoinChain)

	cmd.AddCommand(cmdSkyline)

	cmd.AddCommand(cmdCardanoChain)
	cmd.AddCommand(cmdEvmChain)
	cmd.AddCommand(cmdSolanaChain)
	cmd.AddCommand(cmdBitcoinChain)

	return cmd
}

func runPreRun(cb *cobra.Command, _ []string) error {
	switch cb.Use {
	case skylineUse:
		return skylineParamsData.validateFlags()
	case cardanoChainUse:
		return cardanoChainParamsData.validateFlags()
	case evmChainUse:
		return evmChainParamsData.validateFlags()
	case solanaChainUse:
		return solanaChainParamsData.validateFlags()
	case bitcoinChainUse:
		return bitcoinChainParamsData.validateFlags()
	default:
		return paramsData.validateFlags()
	}
}
