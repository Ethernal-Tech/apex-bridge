package clibitcoin

import (
	"context"
	"fmt"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	btcsendtx "github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
	"github.com/spf13/cobra"

	"github.com/Ethernal-Tech/apex-bridge/common"
)

const minIncrementFlag = "min-increment"

// hotWalletIncrementParams sends BTC to the bridging address with a SKY fund note: the oracle
// turns it into a hot wallet increment claim.
type hotWalletIncrementParams struct {
	blade        BladeFlags
	node         NodeFlags
	key          KeyFlags
	fee          FeeFlags
	addressType  string
	amount       uint64
	minIncrement uint64

	signer  *Signer
	network btccommon.Network
}

func (p *hotWalletIncrementParams) setFlags(cmd *cobra.Command) {
	p.blade.RegisterFlags(cmd)
	p.node.RegisterFlags(cmd, "", "")
	p.key.RegisterFlags(cmd, privateKeyFlag, true)
	p.fee.RegisterFlags(cmd)
	cmd.Flags().StringVar(&p.addressType, addressTypeFlag, string(AddressTypeP2WPKH),
		"address type of the key: p2wpkh or p2tr")
	cmd.Flags().Uint64Var(&p.amount, amountFlag, 0,
		"amount to add to the hot wallet, in satoshis; the oracle ignores one below the chain's "+
			"MinHotWalletIncrementSats (see --"+minIncrementFlag+") and refunds it")
	cmd.Flags().Uint64Var(&p.minIncrement, minIncrementFlag, MinHotWalletIncrementSats,
		"the chain's MinHotWalletIncrementSats in satoshis, when it is higher than the default")
}

func (p *hotWalletIncrementParams) validateFlags() error {
	if err := p.blade.Validate(); err != nil {
		return err
	}

	if err := p.node.Validate(); err != nil {
		return err
	}

	if err := p.fee.Validate(); err != nil {
		return err
	}

	minimum := max(p.minIncrement, MinHotWalletIncrementSats)
	if p.amount < minimum {
		return fmt.Errorf("--%s must be at least %d sat, the least the oracle takes as a hot wallet increment",
			amountFlag, minimum)
	}

	p.network = p.blade.Converter.BitcoinNetworks[p.blade.ChainID]

	signer, err := p.key.Signer(p.addressType, p.network)
	if err != nil {
		return err
	}

	p.signer = signer

	return nil
}

func (p *hotWalletIncrementParams) Execute(outputter common.OutputFormatter) (common.ICommandResult, error) {
	ctx := context.Background()

	addrs, err := p.blade.Resolve(ctx)
	if err != nil {
		return nil, err
	}

	// a deposit to an address Blade does not agree with would be lost
	if err := addrs.RequireConsistent(); err != nil {
		return nil, err
	}

	prov, err := p.node.NewProvider(addrs.Network)
	if err != nil {
		return nil, err
	}

	return p.send(ctx, outputter, prov, addrs)
}

func (p *hotWalletIncrementParams) send(
	ctx context.Context, outputter common.OutputFormatter, prov provider.ITxProvider, addrs *BridgeAddresses,
) (common.ICommandResult, error) {
	_, _ = outputter.Write([]byte("Submitting hot wallet increment..."))
	outputter.WriteOutput()

	return sendFund(ctx, prov, p.signer, addrs, p.blade.Converter.ToChainIDNum(p.blade.ChainID), p.amount,
		p.fee.Options(func(s string) {
			_, _ = outputter.Write([]byte(s))
			outputter.WriteOutput()
		}))
}

func sendFund(
	ctx context.Context, prov provider.ITxProvider, signer *Signer, addrs *BridgeAddresses,
	chainNum uint8, amount uint64, opts SendOptions,
) (common.ICommandResult, error) {
	res, err := SendDeposit(ctx, prov, signer, DepositRequest{
		BridgeAddr: addrs.Bridge,
		// a fund note still carries a receiver; it is not used
		DstChainID:  chainNum,
		Receiver:    btcsendtx.Receiver{Encoding: btcsendtx.EncodingEVM, Bytes: make([]byte, 20)},
		Amount:      amount,
		Fund:        true,
		SendOptions: opts,
	})
	if err != nil {
		return nil, err
	}

	return SendResultOutput{Chain: addrs.ChainID, Kind: "hot wallet increment", Target: addrs.Bridge, Result: res}, nil
}
