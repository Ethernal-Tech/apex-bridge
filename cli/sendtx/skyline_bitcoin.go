package clisendtx

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"

	btcprovider "github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	cardanowallet "github.com/Ethernal-Tech/cardano-infrastructure/wallet"
	"github.com/spf13/cobra"

	clibitcoin "github.com/Ethernal-Tech/apex-bridge/cli/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
)

const (
	btcAddressTypeFlag = "address-type"
	btcFeeRateFlag     = "btc-fee-rate"

	btcAddressTypeFlagDesc = "address type of --key: p2wpkh or p2tr"
	btcFeeRateFlagDesc     = "bitcoin fee rate in sat/vB (0 = node estimate)"

	btcDstSuffix = "-dst"
)

// addBitcoinSkylineFlags are the flags of `sendtx skyline bitcoin`: a deposit from Bitcoin.
// Amounts and fees are in satoshis.
func addBitcoinSkylineFlags(cmd *cobra.Command, p *sendSkylineTxParams) {
	p.btcNodeSrc.RegisterFlags(cmd, "", "source")
	cmd.Flags().StringVar(&p.multisigAddrSrc, multisigAddrSrcFlag, "",
		"bitcoin bridging address (taproot); see: bitcoin get-bitcoin-bridge-address")
	cmd.Flags().StringVar(&p.btcAddressType, btcAddressTypeFlag,
		string(clibitcoin.AddressTypeP2WPKH), btcAddressTypeFlagDesc)
	cmd.Flags().Float64Var(&p.btcFeeRate, btcFeeRateFlag, 0, btcFeeRateFlagDesc)
	cmd.Flags().StringVar(&p.ogmiosURLDst, ogmiosURLDstFlag, "", ogmiosURLDstFlagDesc)
	cmd.Flags().StringVar(&p.rpcURL, rpcURLFlag, "", rpcURLFlagDesc)
	cmd.Flags().StringVar(&p.solanaURL, solanaURLFlag, "", solanaURLFlagDesc)

	cmd.MarkFlagsMutuallyExclusive(ogmiosURLDstFlag, rpcURLFlag, solanaURLFlag)
}

// addBitcoinDestinationFlags are the flags that let the other source commands wait for funds on
// Bitcoin.
func addBitcoinDestinationFlags(cmd *cobra.Command, p *sendSkylineTxParams) {
	p.btcNodeDst.RegisterFlags(cmd, btcDstSuffix, "destination")
}

func (p *sendSkylineTxParams) validateBitcoinFlags() error {
	if !p.chainIDConverter.IsBitcoinChainID(p.chainIDSrc) {
		return fmt.Errorf("--%s must be a Bitcoin chain when using chain type %s", srcChainIDFlag, common.ChainTypeBitcoinStr)
	}

	if err := p.btcNodeSrc.Validate(); err != nil {
		return err
	}

	network := p.chainIDConverter.BitcoinNetworks[p.chainIDSrc]

	typ, err := clibitcoin.ParseAddressType(p.btcAddressType)
	if err != nil {
		return fmt.Errorf("--%s: %w", btcAddressTypeFlag, err)
	}

	if p.privateKeyRaw == "" {
		return fmt.Errorf("flag --%s not specified", privateKeyFlag)
	}

	signer, err := clibitcoin.NewSigner(p.privateKeyRaw, typ, network)
	if err != nil {
		return fmt.Errorf("--%s: %w", privateKeyFlag, err)
	}

	p.btcSigner = signer

	if p.multisigAddrSrc == "" {
		return fmt.Errorf("--%s not specified", multisigAddrSrcFlag)
	}

	if err := clibitcoin.CheckAddressIsTaproot(signer, multisigAddrSrcFlag, p.multisigAddrSrc); err != nil {
		return err
	}

	if p.btcFeeRate < 0 || math.IsNaN(p.btcFeeRate) || math.IsInf(p.btcFeeRate, 0) {
		return fmt.Errorf("--%s must not be negative", btcFeeRateFlag)
	}

	if len(p.receiversParsed) != 1 {
		return fmt.Errorf("a bitcoin deposit has exactly one --%s", receiverFlag)
	}

	if err := p.parseBitcoinFees(); err != nil {
		return err
	}

	rec := p.receiversParsed[0]
	if !rec.Amount.IsUint64() {
		return fmt.Errorf("--%s amount too large: %s", receiverFlag, rec.Amount)
	}

	toCardano := p.chainIDConverter.IsCardanoChainID(p.chainIDDst)
	if err := clibitcoin.ValidateDepositAmount(rec.Amount.Uint64(), toCardano); err != nil {
		return fmt.Errorf("--%s: %w", receiverFlag, err)
	}

	if _, err := clibitcoin.ReceiverFor(p.chainIDConverter, p.chainIDDst, rec.ReceiverAddr); err != nil {
		return fmt.Errorf("--%s: %w", receiverFlag, err)
	}

	return p.validateBitcoinWaitFlags()
}

func (p *sendSkylineTxParams) parseBitcoinFees() error {
	if !p.feeAmount.IsUint64() || !p.operationFeeAmount.IsUint64() {
		return errors.New("fees must be satoshi amounts that fit 64 bits")
	}

	if err := clibitcoin.ValidateFees(p.feeAmount.Uint64(), p.operationFeeAmount.Uint64()); err != nil {
		return fmt.Errorf("--%s/--%s: %w", feeAmountFlag, operationFeeFlag, err)
	}

	return nil
}

// validateBitcoinWaitFlags: a Bitcoin deposit never pays the currency of the destination, only a
// wrapped token, so waiting needs to know which one.
func (p *sendSkylineTxParams) validateBitcoinWaitFlags() error {
	switch {
	case p.chainIDConverter.IsEVMChainID(p.chainIDDst) && p.rpcURL != "" && p.tokenContractAddrDst == "":
		return fmt.Errorf("waiting on an EVM destination needs --%s (the wrapped bitcoin token)", tokenContractAddrDstFlag)
	case p.chainIDConverter.IsCardanoChainID(p.chainIDDst) && p.ogmiosURLDst != "" &&
		p.tokenFullNameDst == cardanowallet.AdaTokenName:
		return fmt.Errorf("waiting on a Cardano destination needs --%s (the wrapped bitcoin token)", fullDstTokenNameFlag)
	case p.chainIDConverter.IsSolanaChainID(p.chainIDDst) && p.solanaURL != "" &&
		p.tokenFullNameDst == cardanowallet.AdaTokenName:
		return fmt.Errorf("waiting on a Solana destination needs --%s (the wrapped bitcoin token)", fullDstTokenNameFlag)
	}

	return nil
}

// validateBitcoinDestination checks what a Bitcoin destination needs: the node flags, and
// amounts that Bitcoin can pay out. A source amount that is not a whole number of satoshis, or
// is below the dust of the receiver address, would be refused by the oracle or rounded; the CLI
// refuses it first so that no value is lost silently.
func (p *sendSkylineTxParams) validateBitcoinDestination() error {
	network := p.chainIDConverter.BitcoinNetworks[p.chainIDDst]

	if p.btcNodeDst.IsSet() {
		if err := p.btcNodeDst.Validate(); err != nil {
			return err
		}
	}

	for i, rec := range p.receiversParsed {
		sats, err := p.receiverSats(rec.Amount)
		if err != nil {
			return fmt.Errorf("--%s number %d: %w", receiverFlag, i, err)
		}

		script, err := btcwallet.PkScriptFromAddress(rec.ReceiverAddr, network)
		if err != nil {
			return fmt.Errorf("--%s number %d: %w", receiverFlag, i, err)
		}

		if err := txbuilder.ValidateOutput(script, sats.Int64()); err != nil {
			return fmt.Errorf("--%s number %d: %w", receiverFlag, i, err)
		}
	}

	return nil
}

// receiverSats converts an amount in the units of the source chain to the satoshis a Bitcoin
// destination pays, and fails when it is not a whole number of them.
func (p *sendSkylineTxParams) receiverSats(amount *big.Int) (*big.Int, error) {
	var wei *big.Int

	switch p.txType {
	case common.ChainTypeEVMStr:
		wei = amount
	case common.ChainTypeSolanaStr:
		wei = common.LamportsToWei(amount)
	case common.ChainTypeCardanoStr, "":
		wei = common.DfmToWei(amount)
	default:
		return nil, fmt.Errorf("unsupported source chain type %q for a bitcoin destination", p.txType)
	}

	sats, err := common.WeiToSats(wei)
	if err != nil {
		return nil, fmt.Errorf("amount %s is not a whole number of satoshis: %w", amount, err)
	}

	if !sats.IsInt64() {
		return nil, errors.New("amount too large")
	}

	return sats, nil
}

func (p *sendSkylineTxParams) executeBitcoin(ctx context.Context, outputter common.OutputFormatter) (
	common.ICommandResult, error,
) {
	network := p.chainIDConverter.BitcoinNetworks[p.chainIDSrc]

	prov, err := p.btcNodeSrc.NewProvider(network)
	if err != nil {
		return nil, err
	}

	rec := p.receiversParsed[0]

	receiver, err := clibitcoin.ReceiverFor(p.chainIDConverter, p.chainIDDst, rec.ReceiverAddr)
	if err != nil {
		return nil, err
	}

	_, _ = outputter.Write([]byte("Submiting bridging transaction..."))
	outputter.WriteOutput()

	res, err := clibitcoin.SendDeposit(ctx, prov, p.btcSigner, clibitcoin.DepositRequest{
		BridgeAddr:   p.multisigAddrSrc,
		DstChainID:   p.chainIDConverter.ToChainIDNum(p.chainIDDst),
		Receiver:     receiver,
		Amount:       rec.Amount.Uint64(),
		BridgingFee:  p.feeAmount.Uint64(),
		OperationFee: p.operationFeeAmount.Uint64(),
		FeeRate:      btcprovider.FeeRate(p.btcFeeRate),
	})
	if err != nil {
		return nil, err
	}

	_, _ = outputter.Write([]byte(fmt.Sprintf("transaction has been submitted: %s", res.TxID)))
	outputter.WriteOutput()

	waited, err := p.waitForSkylineDestinationTx(ctx)
	if err != nil {
		return nil, err
	}

	if waited {
		_, _ = outputter.Write([]byte("Transaction has been bridged"))
		outputter.WriteOutput()
	}

	return CmdResult{
		SenderAddr: res.SenderAddr,
		ChainID:    p.chainIDDst,
		Receipts:   p.receiversParsed,
		TxHash:     res.TxID,
	}, nil
}

// waitForBitcoinSkylineTx waits until every receiver has received its amount (satoshis) on
// Bitcoin: the confirmed balance of the address, as the provider reports it, grows by that much
// over its value when the wait started (waitForTx does that through common.WaitForAmount).
func waitForBitcoinSkylineTx(
	ctx context.Context, prov btcprovider.ITxProvider, receivers []*receiverAmount,
) error {
	return waitForTx(ctx, receivers, func(ctx context.Context, addr string) (*big.Int, error) {
		balance, err := clibitcoin.BalanceSats(ctx, prov, addr)
		if err != nil {
			return nil, err
		}

		return new(big.Int).SetUint64(balance), nil
	})
}

// waitForBitcoinDestination polls the receivers on Bitcoin through the node, when one was given.
// The destination only works once the Bitcoin batcher and relayer are in use (AD-1272).
func (p *sendSkylineTxParams) waitForBitcoinDestination(ctx context.Context) (bool, error) {
	if !p.btcNodeDst.IsSet() {
		return false, nil
	}

	prov, err := p.btcNodeDst.NewProvider(p.chainIDConverter.BitcoinNetworks[p.chainIDDst])
	if err != nil {
		return false, err
	}

	receivers := make([]*receiverAmount, len(p.receiversParsed))

	for i, rec := range p.receiversParsed {
		sats, err := p.receiverSats(rec.Amount)
		if err != nil {
			return false, err
		}

		receivers[i] = &receiverAmount{ReceiverAddr: rec.ReceiverAddr, Amount: sats}
	}

	return true, waitForBitcoinSkylineTx(ctx, prov, receivers)
}
