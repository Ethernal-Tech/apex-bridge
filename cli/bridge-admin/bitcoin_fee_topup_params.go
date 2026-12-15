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
	btcKeyFlag         = "btc-key"
)

// bitcoinFeeTopUpParams pays BTC to the fee address, the one that pays every network fee of the
// batches. It is a plain transfer with no SKY note: the oracle ignores a payment that has no
// output to the bridging address, and the fee address holds no bridged value, so it must not be
// counted in the chain tokens (a fund note would be).
type bitcoinFeeTopUpParams struct {
	blade       clibitcoin.BladeFlags
	node        clibitcoin.NodeFlags
	key         clibitcoin.KeyFlags
	fee         clibitcoin.FeeFlags
	addressType string
	amount      uint64

	signer *clibitcoin.Signer
}

func (p *bitcoinFeeTopUpParams) RegisterFlags(cmd *cobra.Command) {
	p.blade.RegisterFlags(cmd)
	p.node.RegisterFlags(cmd, "", "")
	p.key.RegisterFlags(cmd, btcKeyFlag, true)
	p.fee.RegisterFlags(cmd)
	cmd.Flags().StringVar(&p.addressType, btcAddressTypeFlag, string(clibitcoin.AddressTypeP2WPKH),
		"address type of the key: p2wpkh or p2tr")
	cmd.Flags().Uint64Var(&p.amount, amountFlag, 0, "amount to send to the fee address, in satoshis")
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

	if err := p.fee.Validate(); err != nil {
		return err
	}

	signer, err := p.key.Signer(p.addressType, p.blade.Converter.BitcoinNetworks[p.blade.ChainID])
	if err != nil {
		return err
	}

	p.signer = signer

	return nil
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

	return p.send(ctx, outputter, prov, addrs)
}

func (p *bitcoinFeeTopUpParams) send(
	ctx context.Context, outputter common.OutputFormatter, prov provider.ITxProvider, addrs *clibitcoin.BridgeAddresses,
) (common.ICommandResult, error) {
	_, _ = outputter.Write([]byte("Sending to the fee address " + addrs.Fee + "..."))
	outputter.WriteOutput()

	res, err := clibitcoin.SendPlain(ctx, prov, p.signer, addrs.Fee, p.amount, p.fee.Options(func(s string) {
		_, _ = outputter.Write([]byte(s))
		outputter.WriteOutput()
	}))
	if err != nil {
		return nil, err
	}

	return clibitcoin.SendResultOutput{
		Chain: addrs.ChainID, Kind: "fee address top-up", Target: addrs.Fee, Result: res,
	}, nil
}

var _ common.CliCommandExecutor = (*bitcoinFeeTopUpParams)(nil)
