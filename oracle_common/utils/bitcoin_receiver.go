package utils

import (
	"errors"
	"fmt"
	"math/big"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/address/v2"
)

// BitcoinReceiverRule admits the receivers of a bridging request toward a Bitcoin chain. It holds
// the arguments the Bitcoin batcher passes to bitcointx.ValidateBitcoinReceiver, so the oracle
// refuses (and the source chain refunds) every receiver the batcher would refuse: the batcher
// cannot skip a confirmed transaction, so one receiver it rejects stops every Bitcoin payout.
//
// The arguments:
//   - the network of the chain (BitcoinChainConfig.ParsedNetwork, as the batcher);
//   - isRefund false: a bridging request is never a refund on Bitcoin;
//   - MinFeeForBridging of the chain (wei), as the batcher;
//   - the reserved scripts: every bridging address of the chain and its fee address. The batcher
//     reserves the current bridging and fee script; reserving all known bridging addresses refuses
//     a superset, which never lets through a receiver the batcher refuses.
type BitcoinReceiverRule struct {
	chainID           string
	network           btccommon.Network
	minFeeForBridging *big.Int
	currencyID        uint16
	reserved          [][]byte
}

// NewBitcoinReceiverRule builds the rule of a Bitcoin destination chain. It fails, and so the
// request is refunded, when the chain has no bridging address, or no fee address in the exact
// spelling the batcher compares a fee receiver with: a weaker rule would admit receivers the
// batcher refuses.
func NewBitcoinReceiverRule(config *core.BitcoinChainConfig, appConfig *core.AppConfig) (*BitcoinReceiverRule, error) {
	if config == nil {
		return nil, errors.New("no bitcoin chain config")
	}

	network, err := config.ParsedNetwork()
	if err != nil {
		return nil, fmt.Errorf("bitcoin chain %s: %w", config.ChainID, err)
	}

	if config.MinFeeForBridging == nil || config.MinFeeForBridging.Sign() <= 0 {
		return nil, fmt.Errorf("bitcoin chain %s has no minimum bridging fee", config.ChainID)
	}

	currencyID, err := config.GetCurrencyID()
	if err != nil {
		return nil, err
	}

	bridgingAddrs := appConfig.GetBridgingMultisigAddresses(config.ChainID)
	if len(bridgingAddrs) == 0 {
		return nil, fmt.Errorf("bitcoin chain %s has no bridging address", config.ChainID)
	}

	feeAddr := appConfig.GetFeeMultisigAddress(config.ChainID)
	if !isCanonicalBitcoinAddress(feeAddr, network) {
		return nil, fmt.Errorf("bitcoin chain %s: fee address %q is not a canonical address of %s",
			config.ChainID, feeAddr, network)
	}

	reserved := make([][]byte, 0, len(bridgingAddrs)+1)

	for _, addr := range append(append([]string(nil), bridgingAddrs...), feeAddr) {
		script, err := btcwallet.PkScriptFromAddress(addr, network)
		if err != nil {
			return nil, fmt.Errorf("bitcoin chain %s: bridging or fee address: %w", config.ChainID, err)
		}

		reserved = append(reserved, script)
	}

	return &BitcoinReceiverRule{
		chainID:           config.ChainID,
		network:           network,
		minFeeForBridging: config.MinFeeForBridging,
		currencyID:        currencyID,
		reserved:          reserved,
	}, nil
}

// ValidateTokenPair admits only the Bitcoin currency (BTC) toward Bitcoin, and never the currency
// of the source chain: a request delivers BTC for wrapped BTC.
func (r *BitcoinReceiverRule) ValidateTokenPair(tokenPair *common.TokenPair, srcCurrencyID uint16) error {
	if tokenPair.DestinationTokenID != r.currencyID {
		return fmt.Errorf("bitcoin chain %s pays BTC only: destination token %d is not its currency %d",
			r.chainID, tokenPair.DestinationTokenID, r.currencyID)
	}

	if tokenPair.SourceTokenID == srcCurrencyID {
		return fmt.Errorf("the currency of the source chain (token %d) cannot be bridged to bitcoin chain %s",
			srcCurrencyID, r.chainID)
	}

	return nil
}

// ValidateReceiver applies bitcointx.ValidateBitcoinReceiver to a receiver of amountWei: a valid
// address of the network, a whole number of satoshis (a sub-satoshi remainder is refused, never
// dropped), a standard script, at or above its dust limit, and none of the reserved scripts.
func (r *BitcoinReceiverRule) ValidateReceiver(addr string, amountWei *big.Int) error {
	_, err := bitcointx.ValidateBitcoinReceiver(addr, amountWei, false, r.network, r.minFeeForBridging, r.reserved...)

	return err
}

// isCanonicalBitcoinAddress reports whether addr is a payout address of the network spelled
// exactly as it encodes (lower case bech32), the string the batcher compares a fee receiver with.
func isCanonicalBitcoinAddress(addr string, network btccommon.Network) bool {
	if !common.IsValidBitcoinAddress(addr, network) {
		return false
	}

	params, err := network.Params()
	if err != nil {
		return false
	}

	decoded, err := address.DecodeAddress(addr, params)

	return err == nil && decoded.EncodeAddress() == addr
}
