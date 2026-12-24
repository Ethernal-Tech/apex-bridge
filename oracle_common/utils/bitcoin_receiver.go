package utils

import (
	"errors"
	"fmt"
	"math/big"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/address/v2"
)

// BitcoinReceiverRule admits the receivers of one bridging request toward a Bitcoin chain. It
// holds the arguments the Bitcoin batcher passes to bitcointx.ValidateBitcoinReceiver, so the
// oracle refuses (and the source chain refunds) every receiver the batcher would refuse: the
// batcher cannot skip a confirmed transaction, so one receiver it rejects stops every Bitcoin
// payout.
//
// The arguments:
//   - the network of the chain (BitcoinChainConfig.ParsedNetwork, as the batcher);
//   - isRefund false: a bridging request is never a refund on Bitcoin;
//   - MinFeeForBridging of the chain (wei), as the batcher;
//   - the reserved scripts: every bridging address of the chain and its fee address. The batcher
//     reserves the current bridging and fee script; reserving all known bridging addresses refuses
//     a superset, which never lets through a receiver the batcher refuses.
//
// A rule is built per request: ValidateReceiver counts the payouts and their satoshis, and
// ValidatePayouts then checks the request as a whole.
type BitcoinReceiverRule struct {
	config            *core.BitcoinChainConfig
	network           btccommon.Network
	minFeeForBridging *big.Int
	currencyID        uint16
	rune              *bitcointx.RuneToken
	reserved          [][]byte

	payouts    int
	payoutSats *big.Int
}

// NewBitcoinReceiverRule builds the rule of a Bitcoin destination chain for one request. It fails,
// and so the request is refunded, when the chain has no bridging address, or no fee address in
// the exact spelling the batcher compares a fee receiver with: a weaker rule would admit receivers
// the batcher refuses.
//
// It also requires a positive MinFeeForBridging and a per transfer cap
// (MaxAmountAllowedToBridgeSats). Neither changes what ValidateBitcoinReceiver decides for a
// bridging request (MinFeeForBridging matters only to refunds): they are deliberate sanity checks
// of the chain config, which the Bitcoin oracle and batcher refuse to run without as well.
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

	if config.MaxAmountAllowedToBridgeSats == 0 {
		return nil, fmt.Errorf("bitcoin chain %s has no maximum amount allowed to bridge", config.ChainID)
	}

	currencyID, err := config.GetCurrencyID()
	if err != nil {
		return nil, err
	}

	runeToken, err := config.GetRuneToken()
	if err != nil {
		return nil, fmt.Errorf("bitcoin chain %s: %w", config.ChainID, err)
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

	reservedAddrs := make([]string, 0, len(bridgingAddrs)+1)
	reservedAddrs = append(reservedAddrs, bridgingAddrs...)
	reservedAddrs = append(reservedAddrs, feeAddr)

	reserved := make([][]byte, 0, len(reservedAddrs))

	for _, addr := range reservedAddrs {
		script, err := btcwallet.PkScriptFromAddress(addr, network)
		if err != nil {
			return nil, fmt.Errorf("bitcoin chain %s: bridging or fee address: %w", config.ChainID, err)
		}

		reserved = append(reserved, script)
	}

	return &BitcoinReceiverRule{
		config:            config,
		network:           network,
		minFeeForBridging: config.MinFeeForBridging,
		currencyID:        currencyID,
		rune:              runeToken,
		reserved:          reserved,
		payoutSats:        big.NewInt(0),
	}, nil
}

// IsRunePair tells that a pair pays the bridged rune of the chain.
func (r *BitcoinReceiverRule) IsRunePair(tokenPair *common.TokenPair) bool {
	return r.rune != nil && tokenPair.DestinationTokenID == r.rune.TokenID
}

// ValidateRuneTokenPair admits only AP3X toward the rune: the source token is the currency of the source
// chain, and the Bitcoin chain maps the rune back to it (the reverse pair).
func (r *BitcoinReceiverRule) ValidateRuneTokenPair(
	tokenPair *common.TokenPair, srcChainID string, srcCurrencyID uint16,
) error {
	if !r.IsRunePair(tokenPair) {
		return fmt.Errorf("destination token %d is not the rune of bitcoin chain %s",
			tokenPair.DestinationTokenID, r.config.ChainID)
	}

	if tokenPair.SourceTokenID != srcCurrencyID {
		return fmt.Errorf("only the currency of chain %s can be bridged to the rune of bitcoin chain %s, not token %d",
			srcChainID, r.config.ChainID, tokenPair.SourceTokenID)
	}

	for _, reverse := range r.config.DestinationChains[srcChainID] {
		if reverse.SourceTokenID == r.rune.TokenID && reverse.DestinationTokenID == tokenPair.SourceTokenID {
			return nil
		}
	}

	return fmt.Errorf("the rune of bitcoin chain %s cannot be bridged back to token %d of chain %s",
		r.config.ChainID, tokenPair.SourceTokenID, srcChainID)
}

// ValidateRuneReceiver applies bitcointx.ValidateRuneReceiver to a receiver of amountWei of the rune. An
// admitted receiver counts as a payout of the postage.
func (r *BitcoinReceiverRule) ValidateRuneReceiver(addr string, amountWei *big.Int) error {
	if _, _, err := bitcointx.ValidateRuneReceiver(addr, amountWei, r.network, r.reserved...); err != nil {
		return err
	}

	r.payouts++
	r.payoutSats.Add(r.payoutSats, big.NewInt(txbuilder.RunePostage))

	return nil
}

// ValidateTokenPair admits only wrapped BTC toward BTC: the destination token is the Bitcoin
// currency, the source token is not the currency of the source chain, and the Bitcoin chain maps
// its currency back to the source token (the reverse pair), so a misconfigured pair that would
// pay BTC for another token is refused.
func (r *BitcoinReceiverRule) ValidateTokenPair(
	tokenPair *common.TokenPair, srcChainID string, srcCurrencyID uint16,
) error {
	if tokenPair.DestinationTokenID != r.currencyID {
		return fmt.Errorf("bitcoin chain %s pays BTC only: destination token %d is not its currency %d",
			r.config.ChainID, tokenPair.DestinationTokenID, r.currencyID)
	}

	if tokenPair.SourceTokenID == srcCurrencyID {
		return fmt.Errorf("the currency of the source chain (token %d) cannot be bridged to bitcoin chain %s",
			srcCurrencyID, r.config.ChainID)
	}

	for _, reverse := range r.config.DestinationChains[srcChainID] {
		if reverse.SourceTokenID == r.currencyID && reverse.DestinationTokenID == tokenPair.SourceTokenID {
			return nil
		}
	}

	return fmt.Errorf("token %d of chain %s is not the wrapped BTC of bitcoin chain %s",
		tokenPair.SourceTokenID, srcChainID, r.config.ChainID)
}

// ValidateReceiver applies bitcointx.ValidateBitcoinReceiver to a receiver of amountWei: a valid
// address of the network, a whole number of satoshis (a sub-satoshi remainder is refused, never
// dropped), a standard script, at or above its dust limit, and none of the reserved scripts. An
// admitted receiver counts as a payout of the request.
func (r *BitcoinReceiverRule) ValidateReceiver(addr string, amountWei *big.Int) error {
	valid, err := bitcointx.ValidateBitcoinReceiver(
		addr, amountWei, false, r.network, r.minFeeForBridging, r.reserved...)
	if err != nil {
		return err
	}

	r.payouts++
	r.payoutSats.Add(r.payoutSats, big.NewInt(valid.PayoutSats))

	return nil
}

// ValidatePayouts checks the request as a whole once its receivers passed ValidateReceiver:
//   - it pays at least one receiver. A request whose receivers are all fee address aliases (or
//     that has none) would leave the batcher with a confirmed transaction that pays nobody, and
//     its round fails with "the confirmed transactions pay no receiver";
//   - the satoshis it pays are at most MaxAmountAllowedToBridgeSats of the chain, the per transfer
//     cap the Bitcoin oracle applies to deposits (validateCap).
func (r *BitcoinReceiverRule) ValidatePayouts() error {
	if r.payouts == 0 {
		return fmt.Errorf("the request pays no receiver on bitcoin chain %s", r.config.ChainID)
	}

	if !r.payoutSats.IsUint64() || r.payoutSats.Uint64() > r.config.MaxAmountAllowedToBridgeSats {
		return fmt.Errorf("payout of %v sat is greater than the maximum allowed: %d sat",
			r.payoutSats, r.config.MaxAmountAllowedToBridgeSats)
	}

	return nil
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
