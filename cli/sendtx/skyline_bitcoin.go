package clisendtx

import (
	"context"
	"errors"
	"fmt"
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

	btcAddressTypeFlagDesc = "address type of --key: p2wpkh or p2tr"

	btcDstSuffix = "-dst"
)

// addBitcoinSkylineFlags are the flags of `sendtx skyline bitcoin`: a deposit from Bitcoin.
// Amounts and fees are in satoshis.
func addBitcoinSkylineFlags(cmd *cobra.Command, p *sendSkylineTxParams) {
	p.btcNodeSrc.RegisterFlags(cmd, "", "source")
	cmd.Flags().StringVar(&p.multisigAddrSrc, multisigAddrSrcFlag, "",
		"bitcoin bridging address (taproot); see: bitcoin get-bitcoin-bridge-address. "+
			"Optional with --bridge-url: it is then derived from Blade and a different value is refused")
	p.btcBlade.RegisterConnectionFlags(cmd,
		"node URL of the bridge chain (Blade): derive the bridging address from the validator keys and check it")
	p.btcKey.RegisterFlags(cmd, privateKeyFlag, false)
	p.btcFee.RegisterFlags(cmd)
	cmd.Flags().StringVar(&p.btcAddressType, btcAddressTypeFlag,
		string(clibitcoin.AddressTypeP2WPKH), btcAddressTypeFlagDesc)

	// the oracle refunds a deposit that breaks a limit of the chain config; the CLI only knows
	// the defaults
	setUsage(cmd, feeAmountFlag, "bridging fee in satoshis, at least the chain's MinFeeForBridging (CLI minimum 1000)")
	setUsage(cmd, operationFeeFlag, "operation fee in satoshis, at least the chain's MinOperationFee")
	setUsage(cmd, receiverFlag, "receiver addr:amount in satoshis, at least the chain's MinColCoinsAllowedToBridge "+
		"and at most MaxAmountAllowedToBridgeSats; a Cardano destination needs a multiple of 100")
	cmd.Flags().StringVar(&p.ogmiosURLDst, ogmiosURLDstFlag, "", ogmiosURLDstFlagDesc)
	cmd.Flags().StringVar(&p.rpcURL, rpcURLFlag, "", rpcURLFlagDesc)
	cmd.Flags().StringVar(&p.solanaURL, solanaURLFlag, "", solanaURLFlagDesc)

	cmd.MarkFlagsMutuallyExclusive(ogmiosURLDstFlag, rpcURLFlag, solanaURLFlag)
}

// addBitcoinDestinationFlags are the flags that let the other source commands wait for funds on
// Bitcoin.
func setUsage(cmd *cobra.Command, name, usage string) {
	if fl := cmd.Flags().Lookup(name); fl != nil {
		fl.Usage = usage
	}
}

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

	if err := p.btcBlade.ValidateConnection(); err != nil {
		return err
	}

	if err := p.btcFee.Validate(); err != nil {
		return err
	}

	network := p.chainIDConverter.BitcoinNetworks[p.chainIDSrc]
	p.btcKey.Key = p.privateKeyRaw

	signer, err := p.btcKey.Signer(p.btcAddressType, network)
	if err != nil {
		return err
	}

	p.btcSigner = signer

	switch {
	case p.multisigAddrSrc != "":
		if err := clibitcoin.CheckAddressIsTaproot(signer, multisigAddrSrcFlag, p.multisigAddrSrc); err != nil {
			return err
		}
	case !p.btcBlade.IsSet():
		return fmt.Errorf("specify --%s, or --bridge-url to derive it from Blade", multisigAddrSrcFlag)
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

// resolveBridgeAddress returns the bridging address to pay. With Blade (--bridge-url) it is derived
// from the validator keys: an --addr-multisig-src that differs is refused, and without the flag
// the derived address is used. Without Blade the address is taken as given, with a warning.
func (p *sendSkylineTxParams) resolveBridgeAddress(
	ctx context.Context, outputter common.OutputFormatter,
) (string, error) {
	if !p.btcBlade.IsSet() {
		_, _ = outputter.Write([]byte("WARNING: the bridging address was not checked against Blade; " +
			"a deposit to a wrong address is lost. Pass --bridge-url to derive and check it."))
		outputter.WriteOutput()

		return p.multisigAddrSrc, nil
	}

	p.btcBlade.Converter = p.chainIDConverter
	p.btcBlade.ChainID = p.chainIDSrc

	addrs, err := p.btcBlade.Resolve(ctx)
	if err != nil {
		return "", err
	}

	if err := addrs.RequireConsistent(); err != nil {
		return "", err
	}

	if p.multisigAddrSrc != "" && !addrs.SameAddress(p.multisigAddrSrc, addrs.Bridge) {
		return "", fmt.Errorf("--%s %s is not the bridging address the validator keys give: %s",
			multisigAddrSrcFlag, p.multisigAddrSrc, addrs.Bridge)
	}

	return addrs.Bridge, nil
}

func (p *sendSkylineTxParams) executeBitcoin(ctx context.Context, outputter common.OutputFormatter) (
	common.ICommandResult, error,
) {
	network := p.chainIDConverter.BitcoinNetworks[p.chainIDSrc]

	bridgeAddr, err := p.resolveBridgeAddress(ctx, outputter)
	if err != nil {
		return nil, err
	}

	prov, err := p.btcNodeSrc.NewProvider(network)
	if err != nil {
		return nil, err
	}

	rec := p.receiversParsed[0]

	receiver, err := clibitcoin.ReceiverFor(p.chainIDConverter, p.chainIDDst, rec.ReceiverAddr)
	if err != nil {
		return nil, err
	}

	_, _ = outputter.Write([]byte("Submitting bridging transaction..."))
	outputter.WriteOutput()

	res, err := clibitcoin.SendDeposit(ctx, prov, p.btcSigner, clibitcoin.DepositRequest{
		BridgeAddr:   bridgeAddr,
		DstChainID:   p.chainIDConverter.ToChainIDNum(p.chainIDDst),
		Receiver:     receiver,
		Amount:       rec.Amount.Uint64(),
		BridgingFee:  p.feeAmount.Uint64(),
		OperationFee: p.operationFeeAmount.Uint64(),
		SendOptions: p.btcFee.Options(func(s string) {
			_, _ = outputter.Write([]byte(s))
			outputter.WriteOutput()
		}),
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

// mergeReceivers sums the amounts per receiver address, so that one address is waited for once,
// and refuses an amount that is not positive: a wait for 0 would end at once.
func mergeReceivers(receivers []*receiverAmount) ([]*receiverAmount, error) {
	merged := make([]*receiverAmount, 0, len(receivers))
	index := make(map[string]*receiverAmount, len(receivers))

	for _, r := range receivers {
		if r.Amount == nil || r.Amount.Sign() <= 0 {
			return nil, fmt.Errorf("receiver %s: the amount to wait for must be positive", r.ReceiverAddr)
		}

		if m, ok := index[r.ReceiverAddr]; ok {
			m.Amount = new(big.Int).Add(m.Amount, r.Amount)

			continue
		}

		m := &receiverAmount{ReceiverAddr: r.ReceiverAddr, Amount: new(big.Int).Set(r.Amount)}
		index[r.ReceiverAddr] = m
		merged = append(merged, m)
	}

	return merged, nil
}

// Decimals of the destination currencies against satoshis (8 decimals).
const (
	weiPerSat      = int64(10_000_000_000) // 18 decimals
	lamportsPerSat = int64(10)             // 9 decimals
)

// waitAmounts converts the amounts of a deposit made from Bitcoin, in satoshis, straight to the
// unit of the destination (not through DFM, which would round an amount below 100 sat down to 0),
// sums them per receiver and refuses an amount of 0. mul multiplies, div divides; Cardano's DFM
// is 100 sat and only multiples of it are sent, so the division is exact.
func waitAmounts(sats []*receiverAmount, mul, div int64) ([]*receiverAmount, error) {
	converted := convertReceiversAmounts(sats, func(v *big.Int) *big.Int {
		out := new(big.Int).Mul(v, big.NewInt(mul))

		return out.Div(out, big.NewInt(div))
	})

	return mergeReceivers(converted)
}

// waitFromBitcoinSource waits on the destination of a deposit made from Bitcoin.
func (p *sendSkylineTxParams) waitFromBitcoinSource(ctx context.Context) (bool, error) {
	switch {
	case p.chainIDConverter.IsCardanoChainID(p.chainIDDst) && p.ogmiosURLDst != "":
		receivers, err := waitAmounts(p.receiversParsed, 1, common.SatsPerDfm)
		if err != nil {
			return false, err
		}

		return true, waitForCardanoSkylineTx(
			ctx, cardanowallet.NewTxProviderOgmios(p.ogmiosURLDst), p.tokenFullNameDst, receivers)
	case p.chainIDConverter.IsEVMChainID(p.chainIDDst) && p.rpcURL != "":
		receivers, err := waitAmounts(p.receiversParsed, weiPerSat, 1)
		if err != nil {
			return false, err
		}

		txHelper, err := getTxHelper(p.rpcURL)
		if err != nil {
			return false, err
		}

		return true, waitForEvmSkylineTx(ctx, txHelper.GetClient(), p.tokenContractAddrDst, receivers)
	case p.chainIDConverter.IsSolanaChainID(p.chainIDDst) && p.solanaURL != "":
		receivers, err := waitAmounts(p.receiversParsed, lamportsPerSat, 1)
		if err != nil {
			return false, err
		}

		return true, waitForSolanaSkylineTx(ctx, p.solanaURL, p.tokenFullNameDst, receivers)
	default:
		return false, nil
	}
}

// waitForBitcoinSkylineTx waits until every receiver has received its amount (satoshis) on
// Bitcoin: the confirmed balance of the address, as the provider reports it, grows by that much
// over its value when the wait started (waitForTx does that through common.WaitForAmount).
func waitForBitcoinSkylineTx(
	ctx context.Context, prov btcprovider.ITxProvider, receivers []*receiverAmount,
) error {
	receivers, err := mergeReceivers(receivers)
	if err != nil {
		return err
	}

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
