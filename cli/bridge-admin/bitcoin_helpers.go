package clibridgeadmin

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	clibitcoin "github.com/Ethernal-Tech/apex-bridge/cli/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
)

// bitcoinNetwork returns the network of a bitcoin chain of the chain IDs config.
func bitcoinNetwork(converter *common.ChainIDConverter, chainID string) (btccommon.Network, error) {
	network, ok := converter.BitcoinNetworks[chainID]
	if !ok {
		return "", fmt.Errorf("no bitcoin network for chain %q in the chain IDs config", chainID)
	}

	return network, nil
}

// validateBitcoinDefund checks a defund of a bitcoin chain. Amounts are in wei on Blade, and what
// Bitcoin pays out is whole satoshis above the dust limit of the receiver, so a smaller unit or a
// dust amount would be lost or never paid. Bitcoin holds no wrapped token and no other token.
func validateBitcoinDefund(
	converter *common.ChainIDConverter, chainID string, currencyWei, wrappedWei *big.Int, tokenID uint16, addr string,
) error {
	network, err := bitcoinNetwork(converter, chainID)
	if err != nil {
		return err
	}

	if tokenID != 0 || wrappedWei.Sign() != 0 {
		return errors.New("a bitcoin chain has only its currency: use no --" + tokIDFlag + " and --" +
			nativeTokenAmountFlag + " 0")
	}

	sats, err := common.WeiToSats(currencyWei)
	if err != nil {
		return fmt.Errorf("--%s must be a whole number of satoshis (a multiple of 10^10 wei): %w", amountFlag, err)
	}

	script, err := btcwallet.PkScriptFromAddress(addr, network)
	if err != nil {
		return fmt.Errorf("invalid --%s: %w", addressFlag, err)
	}

	if !sats.IsInt64() {
		return fmt.Errorf("--%s too large", amountFlag)
	}

	if err := txbuilder.ValidateOutput(script, sats.Int64()); err != nil {
		return fmt.Errorf("--%s: %w", amountFlag, err)
	}

	return nil
}

// validateBitcoinTokenQuantity checks the amount of update-chain-token-quantity for a bitcoin
// chain: whole satoshis, and no wrapped token.
func validateBitcoinTokenQuantity(amountWei *big.Int, isWrapped bool) error {
	if isWrapped {
		return errors.New("a bitcoin chain has no wrapped token: --" + isWrappedTokenFlag + " is not allowed")
	}

	if _, err := common.WeiToSats(new(big.Int).Abs(amountWei)); err != nil {
		return fmt.Errorf("--%s must be a whole number of satoshis (a multiple of 10^10 wei): %w", amountFlag, err)
	}

	return nil
}

// validateBitcoinAdditionalFlags checks the addresses given to set-additional-data: both are
// taproot addresses of the network of the chain, and they differ.
func validateBitcoinAdditionalFlags(
	converter *common.ChainIDConverter, chainID, bridging, fee string,
) error {
	network, err := bitcoinNetwork(converter, chainID)
	if err != nil {
		return err
	}

	for _, a := range []struct{ flag, addr string }{{bridgingAddrFlag, bridging}, {feeAddrFlag, fee}} {
		flag := a.flag

		script, err := btcwallet.PkScriptFromAddress(a.addr, network)
		if err != nil {
			return fmt.Errorf("invalid --%s: %w", flag, err)
		}

		if txbuilder.ClassifyScript(script) != txbuilder.ClassP2TR {
			return fmt.Errorf("--%s must be a taproot address", flag)
		}
	}

	if bridging == fee {
		return errors.New("the bridging address and the fee address must differ")
	}

	return nil
}

// checkBitcoinAdditionalData compares the addresses that are about to be stored with the ones
// derived from the validator keys on Blade. Storing another address would send the bridge's
// funds to a place the validators do not control.
func checkBitcoinAdditionalData(
	ctx context.Context, reader clibitcoin.ChainReader, converter *common.ChainIDConverter,
	chainID, bridging, fee string,
) error {
	derived, err := clibitcoin.ResolveBridgeAddresses(ctx, reader, converter, chainID)
	if err != nil {
		return err
	}

	var errs []error

	if bridging != derived.Bridge {
		errs = append(errs, fmt.Errorf("--%s %s is not the address the validator keys give: %s",
			bridgingAddrFlag, bridging, derived.Bridge))
	}

	if fee != derived.Fee {
		errs = append(errs, fmt.Errorf("--%s %s is not the address the validator keys give: %s",
			feeAddrFlag, fee, derived.Fee))
	}

	return errors.Join(errs...)
}

// printBitcoinChainData prints the keys the validators registered for a bitcoin chain and the
// addresses derived from them next to the ones stored on Blade, for get-validators-data.
func printBitcoinChainData(
	chainID string, validators []ValidatorChainData, network btccommon.Network,
	registeredBridge, registeredFee string, outputter common.OutputFormatter,
) error {
	for _, v := range validators {
		payment, fee := keyHex(v.Key[0]), keyHex(v.Key[1])

		_, _ = outputter.Write([]byte(fmt.Sprintf("PaymentKey=%s, FeeKey=%s", payment, fee)))
		outputter.WriteOutput()
	}

	scripts, err := bitcointx.DeriveBridgeScripts(validators)
	if err != nil {
		return fmt.Errorf("derive the addresses of chain %s: %w", chainID, err)
	}

	bridge, fee, err := scripts.Addresses(network)
	if err != nil {
		return err
	}

	_, _ = outputter.Write([]byte(fmt.Sprintf("Addresses on %s chain (retrieved from validator data): \n", chainID)))
	_, _ = outputter.Write([]byte(fmt.Sprintf("Multisig Address = %s\nFee Payer Address = %s\n", bridge, fee)))
	_, _ = outputter.Write([]byte(fmt.Sprintf("Addresses on %s chain (retrieved from registered chains): \n", chainID)))
	_, _ = outputter.Write([]byte(fmt.Sprintf(
		"Multisig Address = %s\nFee Payer Address = %s\n", registeredBridge, registeredFee)))
	outputter.WriteOutput()

	return nil
}

func keyHex(v *big.Int) string {
	if v == nil || v.Sign() < 0 || v.BitLen() > 8*btcwallet.XOnlyPubKeySize {
		return "<invalid>"
	}

	return hex.EncodeToString(v.FillBytes(make([]byte, btcwallet.XOnlyPubKeySize)))
}
