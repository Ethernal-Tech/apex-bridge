package clibitcoin

import (
	"fmt"

	"github.com/Ethernal-Tech/apex-bridge/common"
)

// AddressesResult is the output of get-bitcoin-bridge-address.
type AddressesResult struct {
	Addresses *BridgeAddresses
}

func (r AddressesResult) GetOutput() string {
	a := r.Addresses

	return common.FormatKV([]string{
		fmt.Sprintf("Chain|%s", a.ChainID),
		fmt.Sprintf("Network|%s", a.Network),
		fmt.Sprintf("Validators|%d", a.Validators),
		fmt.Sprintf("Threshold|%d", a.Threshold),
		fmt.Sprintf("Bridging Address|%s", a.Bridge),
		fmt.Sprintf("Fee Address|%s", a.Fee),
		fmt.Sprintf("Bridging Address on Blade|%s", a.RegisteredBridge),
		fmt.Sprintf("Fee Address on Blade|%s", a.RegisteredFee),
	})
}

// VerifyResult is the output of verify-address.
type VerifyResult struct {
	Lines []string
}

func (r VerifyResult) GetOutput() string { return common.FormatKV(r.Lines) }

// SendResultOutput is the output of a command that broadcast a transaction.
type SendResultOutput struct {
	Chain  string
	Kind   string
	Target string
	Result *SendResult
}

func (r SendResultOutput) GetOutput() string {
	return common.FormatKV([]string{
		fmt.Sprintf("Chain|%s", r.Chain),
		fmt.Sprintf("Kind|%s", r.Kind),
		fmt.Sprintf("Sender|%s", r.Result.SenderAddr),
		fmt.Sprintf("Target|%s", r.Target),
		fmt.Sprintf("Tx Hash|%s", r.Result.TxID),
		fmt.Sprintf("Value (sat)|%d", r.Result.Value),
		fmt.Sprintf("Network Fee (sat)|%d", r.Result.Fee),
	})
}
