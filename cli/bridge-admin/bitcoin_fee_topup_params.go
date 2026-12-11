package clibridgeadmin

import (
	"context"
	"fmt"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/spf13/cobra"

	clibitcoin "github.com/Ethernal-Tech/apex-bridge/cli/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
)

const (
	btcAddressTypeFlag = "address-type"
	btcFeeRateFlag     = "btc-fee-rate"
	btcKeyFlag         = "btc-key"
)

// bitcoinFeeTopUpParams pays BTC to the fee address, the one that pays every network fee of the
// batches. It is a plain transfer with no SKY note: the oracle ignores a payment that has no
// output to the bridging address, and the fee address holds no bridged value, so it must not be
// counted in the chain tokens (a fund note would be).
type bitcoinFeeTopUpParams struct {
	blade       clibitcoin.BladeFlags
	node        clibitcoin.NodeFlags
	keyRaw      string
	addressType string
	amount      uint64
	feeRate     float64

	signer *clibitcoin.Signer
}

func (p *bitcoinFeeTopUpParams) RegisterFlags(cmd *cobra.Command) {
	p.blade.RegisterFlags(cmd)
	p.node.RegisterFlags(cmd, "", "")
	cmd.Flags().StringVar(&p.keyRaw, btcKeyFlag, "", "bitcoin private key (64 hex characters) that pays")
	cmd.Flags().StringVar(&p.addressType, btcAddressTypeFlag, string(clibitcoin.AddressTypeP2WPKH),
		"address type of the key: p2wpkh or p2tr")
	cmd.Flags().Uint64Var(&p.amount, amountFlag, 0, "amount to send to the fee address, in satoshis")
	cmd.Flags().Float64Var(&p.feeRate, btcFeeRateFlag, 0, "bitcoin fee rate in sat/vB (0 = node estimate)")
}

func (p *bitcoinFeeTopUpParams) ValidateFlags() error {
	if err := p.blade.Validate(); err != nil {
		return err
	}

	if err := p.node.Validate(); err != nil {
		return err
	}

	if p.amount == 0 {
		return fmt.Errorf("--%s must be greater than 0", amountFlag)
	}

	return clibitcoin.NewSignerFromFlags(
		p.keyRaw, p.addressType, p.blade.Converter.BitcoinNetworks[p.blade.ChainID], &p.signer)
}

func (p *bitcoinFeeTopUpParams) Execute(outputter common.OutputFormatter) (common.ICommandResult, error) {
	ctx := context.Background()

	addrs, err := p.blade.Resolve(ctx)
	if err != nil {
		return nil, err
	}

	if err := addrs.RequireConsistent(); err != nil {
		return nil, err
	}

	prov, err := p.node.NewProvider(addrs.Network)
	if err != nil {
		return nil, err
	}

	_, _ = outputter.Write([]byte("Sending to the fee address " + addrs.Fee + "..."))
	outputter.WriteOutput()

	res, err := clibitcoin.SendPlain(ctx, prov, p.signer, addrs.Fee, p.amount, provider.FeeRate(p.feeRate))
	if err != nil {
		return nil, err
	}

	return clibitcoin.SendResultOutput{
		Chain: addrs.ChainID, Kind: "fee address top-up", Target: addrs.Fee, Result: res,
	}, nil
}

var _ common.CliCommandExecutor = (*bitcoinFeeTopUpParams)(nil)
