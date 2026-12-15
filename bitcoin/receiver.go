package bitcointx

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"

	"github.com/Ethernal-Tech/apex-bridge/common"
)

// ValidatedReceiver is a receiver that passed ValidateBitcoinReceiver.
type ValidatedReceiver struct {
	// PkScript is the payout script, decoded from the address.
	PkScript []byte
	// PayoutSats is what the receiver is paid: the amount, less the minimum bridging fee of a
	// refund.
	PayoutSats int64
	// FeeSats is what moves to the fee address on top: the minimum bridging fee of a refund, 0
	// otherwise.
	FeeSats int64
}

// ValidateBitcoinReceiver is the single rule for a payout to a Bitcoin address. The batcher applies
// it to every receiver of a batch, and the oracle (AD-1272, bridging and refund request
// validation) MUST call the same function when it admits a request, with the same arguments, and cap
// the number of receivers per request, so that a batch the bridge accepted can always be built:
// the batcher fails the whole round on a receiver this rejects (Blade fixes the set of
// transactions, so the batcher cannot skip it), and txbuilder.ErrTooManyOutputs likewise stops
// every payout when too many receivers land in one batch.
//
// It checks, in this order:
//   - the address is valid on the network and encodes back to exactly the string given
//     (common.IsValidBitcoinAddress: e.g. a bech32m "v1" address with a 20-byte program is not);
//   - the amount is a whole number of satoshis;
//   - a refund pays more than minFeeForBridging (wei), which stays for the fee address;
//   - the script is standard (P2PKH, P2SH, P2WPKH, P2WSH, P2TR or a future witness version) and the
//     payout (after the refund fee) is at or above the dust limit of that script type;
//   - the script is none of reserved, the decoded scripts of the bridging and the fee address. They
//     are compared as scripts, not as strings, so that the other spelling of an address (bech32 is
//     case-insensitive) cannot pass.
//
// A refund has exactly one receiver, the first one: the oracle puts the currency there. A caller
// that sees a refund receiver at another index must refuse it.
func ValidateBitcoinReceiver(
	addr string, wei *big.Int, isRefund bool, network btccommon.Network, minFeeForBridging *big.Int,
	reserved ...[]byte,
) (*ValidatedReceiver, error) {
	if !common.IsValidBitcoinAddress(addr, network) {
		return nil, fmt.Errorf("invalid bitcoin address %q for %s", addr, network)
	}

	pkScript, err := btcwallet.PkScriptFromAddress(addr, network)
	if err != nil {
		return nil, fmt.Errorf("address %q: %w", addr, err)
	}

	for _, r := range reserved {
		if bytes.Equal(pkScript, r) {
			return nil, fmt.Errorf("receiver %q is the bridging or the fee address", addr)
		}
	}

	sats, err := weiToInt64Sats(wei)
	if err != nil {
		return nil, err
	}

	res := &ValidatedReceiver{PkScript: pkScript, PayoutSats: sats}

	if isRefund {
		fee, err := weiToInt64Sats(minFeeForBridging)
		if err != nil {
			return nil, fmt.Errorf("minimum bridging fee: %w", err)
		}

		if sats <= fee {
			return nil, fmt.Errorf("refund of %d sat does not cover the minimum fee of %d sat", sats, fee)
		}

		res.PayoutSats, res.FeeSats = sats-fee, fee
	}

	if err := txbuilder.ValidateOutput(pkScript, res.PayoutSats); err != nil {
		return nil, fmt.Errorf("receiver %q, payout of %d sat: %w", addr, res.PayoutSats, err)
	}

	return res, nil
}

func weiToInt64Sats(wei *big.Int) (int64, error) {
	if wei == nil {
		return 0, errors.New("no amount")
	}

	sats, err := common.WeiToSats(wei)
	if err != nil {
		return 0, err
	}

	return sats.Int64(), nil
}
