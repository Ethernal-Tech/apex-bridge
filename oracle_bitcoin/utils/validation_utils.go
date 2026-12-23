package utils

import (
	"fmt"
	"math/big"

	"github.com/Ethernal-Tech/apex-bridge/common"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
)

// Network returns the Bitcoin network of a chain.
func Network(config *oCore.BitcoinChainConfig) (btccommon.Network, error) {
	network, err := btccommon.ParseNetwork(config.Network)
	if err != nil {
		return "", fmt.Errorf("chain %s: %w", config.ChainID, err)
	}

	return network, nil
}

// PkScripts returns the scripts of addresses on the network of the chain. An address that does
// not decode is an error: silently dropping one would make the oracle miss deposits.
func PkScripts(network btccommon.Network, addrs ...string) ([][]byte, error) {
	scripts := make([][]byte, 0, len(addrs))

	for _, addr := range addrs {
		if addr == "" {
			continue
		}

		script, err := wallet.PkScriptFromAddress(addr, network)
		if err != nil {
			return nil, err
		}

		scripts = append(scripts, script)
	}

	return scripts, nil
}

// MinFeeForBridgingSats is the minimum bridging fee of the chain in satoshis.
func MinFeeForBridgingSats(config *oCore.BitcoinChainConfig) (*big.Int, error) {
	if config.MinFeeForBridging == nil {
		return nil, fmt.Errorf("chain %s has no minimum bridging fee", config.ChainID)
	}

	return common.WeiToSats(config.MinFeeForBridging)
}

// MinHotWalletIncrementSats is the least value of a fund deposit in satoshis: the configured one,
// or the minimum bridging fee when it is not set.
func MinHotWalletIncrementSats(config *oCore.BitcoinChainConfig) (*big.Int, error) {
	if config.MinHotWalletIncrementSats > 0 {
		return new(big.Int).SetUint64(config.MinHotWalletIncrementSats), nil
	}

	return MinFeeForBridgingSats(config)
}

// ValidateRuneRefundTarget checks that a deposit of valueWei bitcoin and runesWei of the rune can be refunded
// to addr.
func ValidateRuneRefundTarget(
	config *oCore.BitcoinChainConfig, appConfig *oCore.AppConfig, addr string, valueWei, runesWei *big.Int,
) error {
	network, err := Network(config)
	if err != nil {
		return err
	}

	reserved, err := PkScripts(network, append(append([]string(nil),
		appConfig.GetBridgingMultisigAddresses(config.ChainID)...), appConfig.GetFeeMultisigAddress(config.ChainID))...)
	if err != nil {
		return err
	}

	_, err = config.ValidateRuneRefund(addr, valueWei, runesWei, network, reserved...)

	return err
}

// ValidateRefundTarget checks that a refund of valueWei, less the minimum bridging fee, can be
// paid to addr: the address is valid on the network, its script is of a standard class and the
// refunded amount is above the dust limit of that class.
func ValidateRefundTarget(config *oCore.BitcoinChainConfig, addr string, valueWei *big.Int) error {
	network, err := Network(config)
	if err != nil {
		return err
	}

	if !common.IsValidBitcoinAddress(addr, network) {
		return fmt.Errorf("invalid refund address: %q", addr)
	}

	script, err := wallet.PkScriptFromAddress(addr, network)
	if err != nil {
		return fmt.Errorf("invalid refund address: %w", err)
	}

	minFee, err := MinFeeForBridgingSats(config)
	if err != nil {
		return err
	}

	value, err := common.WeiToSats(valueWei)
	if err != nil {
		return fmt.Errorf("invalid tx value: %w", err)
	}

	refund := new(big.Int).Sub(value, minFee)
	if refund.Sign() <= 0 || !refund.IsInt64() {
		return fmt.Errorf("tx value %v sat is not above the minimum bridging fee %v sat", value, minFee)
	}

	return txbuilder.ValidateOutput(script, refund.Int64())
}
