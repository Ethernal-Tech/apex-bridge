package clibitcoin

import (
	"context"

	"github.com/spf13/cobra"

	"github.com/Ethernal-Tech/apex-bridge/common"
)

type getBridgeAddressParams struct {
	blade BladeFlags
}

func (p *getBridgeAddressParams) setFlags(cmd *cobra.Command) { p.blade.RegisterFlags(cmd) }

func (p *getBridgeAddressParams) validateFlags() error { return p.blade.Validate() }

// Execute derives the bridging and the fee address from the validator keys on Blade, with the
// code the batcher uses (bitcoin.DeriveBridgeScripts).
func (p *getBridgeAddressParams) Execute(_ common.OutputFormatter) (common.ICommandResult, error) {
	addrs, err := p.blade.Resolve(context.Background())
	if err != nil {
		return nil, err
	}

	return AddressesResult{Addresses: addrs}, nil
}
