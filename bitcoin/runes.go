package bitcointx

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/runes"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/txscript/v2"

	"github.com/Ethernal-Tech/apex-bridge/common"
)

// The bridged rune (btcAP3X) has 8 decimals, as bitcoin has, so one unit of it is 10^10 wei. The
// conversions of satoshis cannot be used: there are more units of the rune than there are satoshis.
var weiPerRuneUnit = big.NewInt(10_000_000_000)

// RuneToken is the rune of a Bitcoin chain in the direction config.
type RuneToken struct {
	TokenID uint16
	ID      runes.RuneID
}

// GetRuneToken returns the bridged rune of the chain, nil when it has none. The ChainSpecific of its token
// is the rune id, "block:tx".
func (config BitcoinChainConfig) GetRuneToken() (*RuneToken, error) {
	var result *RuneToken

	for id, token := range config.Tokens {
		if token.ChainSpecific == CurrencyTokenName {
			continue
		}

		runeID, err := ParseRuneToken(token)
		if err != nil {
			return nil, fmt.Errorf("token %d: %w", id, err)
		}

		if result != nil {
			return nil, fmt.Errorf("tokens %d and %d: only one rune can be bridged",
				min(id, result.TokenID), max(id, result.TokenID))
		}

		result = &RuneToken{TokenID: id, ID: runeID}
	}

	return result, nil
}

// ParseRuneToken returns the rune id of a token that is not the currency. The bridge holds the whole supply,
// so it locks and unlocks the rune, and the source and destination amounts are tracked as those of a wrapped
// currency.
func ParseRuneToken(token common.Token) (runes.RuneID, error) {
	id, err := runes.ParseRuneID(token.ChainSpecific)
	if err != nil {
		return runes.RuneID{}, fmt.Errorf("%q is neither the currency %q nor a rune id: %w",
			token.ChainSpecific, CurrencyTokenName, err)
	}

	if id.Block == 0 {
		return runes.RuneID{}, fmt.Errorf("rune id %s cannot be bridged", id)
	}

	if !token.LockUnlock || !token.IsWrappedCurrency {
		return runes.RuneID{}, fmt.Errorf("rune %s must have lockUnlock and isWrappedCurrency", id)
	}

	return id, nil
}

// RunesToWei converts units of the bridged rune to wei.
func RunesToWei(amount runes.Uint128) *big.Int {
	return new(big.Int).Mul(amount.Big(), weiPerRuneUnit)
}

// WeiToRunes converts wei to units of the bridged rune. A remainder is an error: nothing is dropped.
func WeiToRunes(wei *big.Int) (runes.Uint128, error) {
	if wei == nil || wei.Sign() < 0 {
		return runes.Uint128{}, errors.New("rune amount is missing or negative")
	}

	units, rest := new(big.Int).QuoRem(wei, weiPerRuneUnit, new(big.Int))
	if rest.Sign() != 0 {
		return runes.Uint128{}, fmt.Errorf("%v wei is not a whole number of rune units", wei)
	}

	if units.BitLen() > 128 {
		return runes.Uint128{}, fmt.Errorf("%v wei is out of the range of a rune amount", wei)
	}

	low := new(big.Int).And(units, new(big.Int).SetUint64(^uint64(0)))

	return runes.Uint128{Lo: low.Uint64(), Hi: new(big.Int).Rsh(units, 64).Uint64()}, nil
}

// ValidateRuneReceiver is the single rule for a payout of the bridged rune: the oracle applies it to a
// request and the batcher to a batch, as ValidateBitcoinReceiver for bitcoin. Only a P2TR address is
// accepted, because wallets spend the UTXOs of other addresses without looking for runes. The rune travels
// on an output of txbuilder.RunePostage satoshis.
func ValidateRuneReceiver(
	addr string, wei *big.Int, network btccommon.Network, reserved ...[]byte,
) (pkScript []byte, amount runes.Uint128, err error) {
	if !common.IsValidBitcoinAddress(addr, network) {
		return nil, runes.Uint128{}, fmt.Errorf("invalid bitcoin address %q for %s", addr, network)
	}

	if pkScript, err = btcwallet.PkScriptFromAddress(addr, network); err != nil {
		return nil, runes.Uint128{}, fmt.Errorf("address %q: %w", addr, err)
	}

	if !txscript.IsPayToTaproot(pkScript) {
		return nil, runes.Uint128{}, fmt.Errorf("receiver %q of runes is not a taproot address", addr)
	}

	for _, r := range reserved {
		if bytes.Equal(pkScript, r) {
			return nil, runes.Uint128{}, fmt.Errorf("receiver %q is the bridging or the fee address", addr)
		}
	}

	if amount, err = WeiToRunes(wei); err != nil {
		return nil, runes.Uint128{}, err
	}

	if amount.IsZero() {
		return nil, runes.Uint128{}, fmt.Errorf("receiver %q gets no runes", addr)
	}

	return pkScript, amount, nil
}

// RuneRefund is what a refund of a deposit with runes pays back.
type RuneRefund struct {
	PkScript []byte
	Runes    runes.Uint128
	// Sats is the bitcoin of the deposit that goes back besides the postage of the runes, 0 for none.
	Sats int64
}

// ValidateRuneRefund is the rule for the refund of a deposit that paid valueWei of bitcoin and runesWei of
// the rune, for the oracle and the batcher.
//
// Such a deposit may carry only the postage, so the minimum bridging fee of bitcoin cannot be required. When
// the satoshis above the postage cover that fee they pay it, and the runes go back in full. Otherwise the fee
// is RuneRefundFee, taken from the runes, and the satoshis stay in the bridge.
func (config BitcoinChainConfig) ValidateRuneRefund(
	addr string, valueWei, runesWei *big.Int, network btccommon.Network, reserved ...[]byte,
) (*RuneRefund, error) {
	pkScript, amount, err := ValidateRuneReceiver(addr, runesWei, network, reserved...)
	if err != nil {
		return nil, err
	}

	value, err := weiToInt64Sats(valueWei)
	if err != nil {
		return nil, err
	}

	minFee, err := weiToInt64Sats(config.MinFeeForBridging)
	if err != nil {
		return nil, fmt.Errorf("minimum bridging fee: %w", err)
	}

	if rest := value - txbuilder.RunePostage - minFee; rest >= 0 {
		refund := &RuneRefund{PkScript: pkScript, Runes: amount}
		if txbuilder.ValidateOutput(pkScript, rest) == nil {
			refund.Sats = rest
		}

		return refund, nil
	}

	fee, err := WeiToRunes(config.RuneRefundFee)
	if err != nil {
		return nil, fmt.Errorf("rune refund fee: %w", err)
	}

	rest, enough := amount.Sub(fee)
	if !enough || rest.IsZero() {
		return nil, fmt.Errorf("refund of %s units does not cover the fee of %s units", amount, fee)
	}

	return &RuneRefund{PkScript: pkScript, Runes: rest}, nil
}
