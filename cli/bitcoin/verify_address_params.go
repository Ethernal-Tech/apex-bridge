package clibitcoin

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/Ethernal-Tech/apex-bridge/common"
)

const (
	bridgingAddrFlag = "bridging-addr"
	feeAddrFlag      = "fee-addr"
)

type verifyAddressParams struct {
	blade        BladeFlags
	bridgingAddr string
	feeAddr      string
}

func (p *verifyAddressParams) setFlags(cmd *cobra.Command) {
	p.blade.RegisterFlags(cmd)
	cmd.Flags().StringVar(&p.bridgingAddr, bridgingAddrFlag, "", "bridging address to verify")
	cmd.Flags().StringVar(&p.feeAddr, feeAddrFlag, "", "fee address to verify")
}

func (p *verifyAddressParams) validateFlags() error { return p.blade.Validate() }

// Execute checks the given addresses (or, when none is given, the ones stored on Blade) against
// the addresses derived from the validator keys. It fails when any of them differs.
func (p *verifyAddressParams) Execute(_ common.OutputFormatter) (common.ICommandResult, error) {
	addrs, err := p.blade.Resolve(context.Background())
	if err != nil {
		return nil, err
	}

	return verify(addrs, p.bridgingAddr, p.feeAddr)
}

func verify(addrs *BridgeAddresses, bridging, fee string) (common.ICommandResult, error) {
	type check struct{ name, got, want string }

	var checks []check

	if bridging != "" {
		checks = append(checks, check{"Bridging Address", bridging, addrs.Bridge})
	}

	if fee != "" {
		checks = append(checks, check{"Fee Address", fee, addrs.Fee})
	}

	if len(checks) == 0 {
		// nothing given: check what Blade holds
		checks = append(checks,
			check{"Bridging Address on Blade", addrs.RegisteredBridge, addrs.Bridge},
			check{"Fee Address on Blade", addrs.RegisteredFee, addrs.Fee})
	}

	var (
		lines = make([]string, 0, len(checks))
		errs  []error
	)

	for _, c := range checks {
		status := "OK"

		switch {
		case c.got == "":
			status = "NOT SET"

			errs = append(errs, fmt.Errorf("%s is not set", c.name))
		case !addrs.SameAddress(c.got, c.want):
			status = "MISMATCH"

			errs = append(errs, fmt.Errorf("%s %s differs from the derived %s", c.name, c.got, c.want))
		}

		lines = append(lines, fmt.Sprintf("%s|%s (derived %s)", c.name, status, c.want))
	}

	if len(errs) > 0 {
		return nil, fmt.Errorf("verification failed: %w", errors.Join(errs...))
	}

	return VerifyResult{Lines: lines}, nil
}
