package clibitcoin

import (
	"github.com/spf13/cobra"

	"github.com/Ethernal-Tech/apex-bridge/common"
)

const (
	getBridgeAddressCommandUse   = "get-bitcoin-bridge-address"
	verifyAddressCommandUse      = "verify-address"
	hotWalletIncrementCommandUse = "hot-wallet-increment"
)

var (
	getBridgeAddressParamsData   = &getBridgeAddressParams{}
	verifyAddressParamsData      = &verifyAddressParams{}
	hotWalletIncrementParamsData = &hotWalletIncrementParams{}
)

// GetBitcoinCommand is the bitcoin helper command group.
//
// There is no consolidation trigger: the batcher consolidates on its own (MinBridgingInputs, the
// input cap) and the bridge has no call to ask for it.
func GetBitcoinCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "bitcoin",
		Short: "bitcoin bridge helpers: derive and check the bridge addresses, increase the hot wallet",
	}

	getAddr := &cobra.Command{
		Use:   getBridgeAddressCommandUse,
		Short: "derive the bridging and fee address of a bitcoin chain from the validator keys on Blade",
		PreRunE: func(_ *cobra.Command, _ []string) error {
			return getBridgeAddressParamsData.validateFlags()
		},
		Run: common.GetCliRunCommand(getBridgeAddressParamsData),
	}
	verifyAddr := &cobra.Command{
		Use:   verifyAddressCommandUse,
		Short: "check addresses (or the ones stored on Blade) against the ones derived from the validator keys",
		PreRunE: func(_ *cobra.Command, _ []string) error {
			return verifyAddressParamsData.validateFlags()
		},
		Run: common.GetCliRunCommand(verifyAddressParamsData),
	}
	hotWallet := &cobra.Command{
		Use:   hotWalletIncrementCommandUse,
		Short: "increase the hot wallet of a bitcoin chain: send BTC to the bridging address with a SKY fund note",
		PreRunE: func(_ *cobra.Command, _ []string) error {
			return hotWalletIncrementParamsData.validateFlags()
		},
		Run: common.GetCliRunCommand(hotWalletIncrementParamsData),
	}

	getBridgeAddressParamsData.setFlags(getAddr)
	verifyAddressParamsData.setFlags(verifyAddr)
	hotWalletIncrementParamsData.setFlags(hotWallet)

	cmd.AddCommand(getAddr, verifyAddr, hotWallet)

	return cmd
}
