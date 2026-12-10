package clibitcoin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	btcsendtx "github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	cardanowallet "github.com/Ethernal-Tech/cardano-infrastructure/wallet"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/gagliardetto/solana-go"

	"github.com/Ethernal-Tech/apex-bridge/common"
)

const (
	// MinBridgingFeeSats is the smallest bridging fee the CLI accepts. It is the default of
	// generate-configs bitcoin-chain (--btc-min-fee-for-bridging); the chain's own minimum is in
	// the chain config and can be higher, then the oracle refunds the deposit.
	MinBridgingFeeSats = uint64(1000)
	// MinHotWalletIncrementSats is the smallest fund deposit the CLI sends: the oracle's default
	// minimum, which is the minimum bridging fee when the chain sets none.
	MinHotWalletIncrementSats = MinBridgingFeeSats
)

// maxFee is the largest fee a note carries (32 bits).
const maxFee = uint64(btcsendtx.MaxFee)

// requirePositive rejects zero.
func requirePositive(flag string, v uint64) error {
	if v == 0 {
		return fmt.Errorf("--%s must be greater than 0", flag)
	}

	return nil
}

// ValidateFees checks the two fees of a note against the minimum and the size the note holds.
func ValidateFees(bridgingFee, operationFee uint64) error {
	if bridgingFee < MinBridgingFeeSats {
		return fmt.Errorf("bridging fee %d sat is below the minimum %d sat", bridgingFee, MinBridgingFeeSats)
	}

	if bridgingFee > maxFee || operationFee > maxFee {
		return fmt.Errorf("a fee is above the %d sat a note can carry", maxFee)
	}

	return nil
}

// ValidateDepositAmount checks the amount the receiver gets, in satoshis, for a destination.
// toCardano: the destination counts in 6 decimals, so only multiples of 100 sat can be paid out;
// the oracle would floor the amount and keep the remainder as fee, the CLI refuses it instead so
// that no value is given away silently.
func ValidateDepositAmount(amount uint64, toCardano bool) error {
	if err := requirePositive("amount", amount); err != nil {
		return err
	}

	if amount > math.MaxInt64 {
		return errors.New("amount too large")
	}

	if toCardano && amount%uint64(common.SatsPerDfm) != 0 {
		return fmt.Errorf("amount %d sat is not a multiple of %d sat: a Cardano destination has 6 decimals",
			amount, common.SatsPerDfm)
	}

	return nil
}

// ReceiverFor encodes the receiver address for the note, by the type of the destination chain.
func ReceiverFor(converter *common.ChainIDConverter, dstChain, addr string) (btcsendtx.Receiver, error) {
	switch {
	case converter.IsEVMChainID(dstChain):
		if !ethcommon.IsHexAddress(addr) {
			return btcsendtx.Receiver{}, fmt.Errorf("invalid EVM address %q", addr)
		}

		return btcsendtx.Receiver{Encoding: btcsendtx.EncodingEVM, Bytes: ethcommon.HexToAddress(addr).Bytes()}, nil
	case converter.IsSolanaChainID(dstChain):
		pub, err := solana.PublicKeyFromBase58(addr)
		if err != nil {
			return btcsendtx.Receiver{}, fmt.Errorf("invalid Solana address %q: %w", addr, err)
		}

		return btcsendtx.Receiver{Encoding: btcsendtx.EncodingSolana, Bytes: pub.Bytes()}, nil
	case converter.IsCardanoChainID(dstChain):
		cardanoAddr, err := cardanowallet.NewCardanoAddressFromString(addr)
		if err != nil {
			return btcsendtx.Receiver{}, fmt.Errorf("invalid Cardano address %q: %w", addr, err)
		}

		return btcsendtx.Receiver{Encoding: btcsendtx.EncodingCardano, Bytes: cardanoAddr.GetBytes()}, nil
	default:
		return btcsendtx.Receiver{}, fmt.Errorf("a deposit cannot be bridged to chain %q", dstChain)
	}
}

// CheckAddressIsTaproot checks that addr is a P2TR address of the network of the signer, the
// form of both bridge addresses.
func CheckAddressIsTaproot(signer *Signer, flag, addr string) error {
	script, err := btcwallet.PkScriptFromAddress(addr, signer.Network())
	if err != nil {
		return fmt.Errorf("invalid --%s: %w", flag, err)
	}

	if txbuilder.ClassifyScript(script) != txbuilder.ClassP2TR {
		return fmt.Errorf("--%s must be a taproot (bc1p / tb1p / bcrt1p) address", flag)
	}

	return nil
}

// DepositRequest is a SKY note deposit to the bridging address.
type DepositRequest struct {
	BridgeAddr   string
	DstChainID   uint8
	Receiver     btcsendtx.Receiver
	Amount       uint64
	BridgingFee  uint64
	OperationFee uint64
	// Fund makes the note a fund (hot wallet increment) instead of a bridging request.
	Fund bool
	// FeeRate is the Bitcoin fee rate in sat/vB, zero to take the node's estimate.
	FeeRate provider.FeeRate
}

// SendResult is what was broadcast.
type SendResult struct {
	TxID string
	// Value is V, what the bridge output pays (or the amount of a plain transfer).
	Value int64
	// Fee is the Bitcoin network fee.
	Fee int64
	// SenderAddr is where the funds came from and where the change went.
	SenderAddr string
}

// SendDeposit builds the deposit with bitcoin-infrastructure/sendtx, signs it with the local key
// and broadcasts it. The transaction is checked against the oracle's rules before it is signed:
// one bridge output, one note, and V = amount + bridging fee + operation fee.
func SendDeposit(
	ctx context.Context, p provider.ITxProvider, signer *Signer, req DepositRequest,
) (*SendResult, error) {
	dto := btcsendtx.BridgingTxDto{
		Network:            signer.Network(),
		SenderAddr:         signer.Address(),
		SenderTaprootKey:   signer.TaprootKey(),
		BridgeAddr:         req.BridgeAddr,
		DstChainID:         req.DstChainID,
		Receiver:           req.Receiver,
		Amount:             req.Amount,
		BridgingFee:        req.BridgingFee,
		OperationFee:       req.OperationFee,
		FeeRate:            req.FeeRate,
		SenderRedeemScript: nil,
	}

	build := btcsendtx.CreateBridgingTx
	if req.Fund {
		build = btcsendtx.CreateFundTx
	}

	tx, err := build(ctx, p, dto)
	if err != nil {
		return nil, fmt.Errorf("build deposit: %w", err)
	}

	value, err := checkDeposit(tx, signer, req)
	if err != nil {
		return nil, err
	}

	txid, err := signer.SignAndBroadcast(ctx, p, tx)
	if err != nil {
		return nil, err
	}

	return &SendResult{TxID: txid.String(), Value: value, Fee: tx.Fee, SenderAddr: signer.Address()}, nil
}

// checkDeposit parses the unsigned transaction the way the oracle does and compares it with the
// request. It returns V.
func checkDeposit(tx *btcsendtx.Tx, signer *Signer, req DepositRequest) (int64, error) {
	bridgeScript, err := btcwallet.PkScriptFromAddress(req.BridgeAddr, signer.Network())
	if err != nil {
		return 0, fmt.Errorf("bridge address: %w", err)
	}

	deposit, err := btcsendtx.ParseDeposit(tx.Packet.UnsignedTx, [][]byte{bridgeScript}, signer.Script())
	if err != nil {
		return 0, fmt.Errorf("the deposit would not be accepted by the oracle: %w", err)
	}

	wantType := btcsendtx.TypeBridge
	if req.Fund {
		wantType = btcsendtx.TypeFund
	}

	// the amount is bounded by ValidateDepositAmount and the fees by ValidateFees
	want := int64(req.Amount + req.BridgingFee + req.OperationFee) //nolint:gosec

	switch {
	case deposit.Note.Type != wantType:
		return 0, fmt.Errorf("deposit note has type %s, expected %s", deposit.Note.Type, wantType)
	case deposit.Value != want || deposit.BridgedAmount != int64(req.Amount): //nolint:gosec
		return 0, fmt.Errorf("deposit pays %d sat to the bridge, expected %d", deposit.Value, want)
	case deposit.RefundScript == nil:
		return 0, errors.New("the sender script cannot receive a refund")
	case !bytes.Equal(deposit.RefundScript, signer.Script()):
		return 0, errors.New("the first input is not the sender")
	}

	return deposit.Value, nil
}

// SendPlain pays amount sats to addr with no note, from the key. It is how the fee address is
// topped up: the oracle ignores a payment that has no output to the bridging address.
func SendPlain(
	ctx context.Context, p provider.ITxProvider, signer *Signer, addr string, amount uint64, feeRate provider.FeeRate,
) (*SendResult, error) {
	if amount > math.MaxInt64 {
		return nil, errors.New("amount too large")
	}

	script, err := btcwallet.PkScriptFromAddress(addr, signer.Network())
	if err != nil {
		return nil, fmt.Errorf("receiver: %w", err)
	}

	if err := txbuilder.ValidateOutput(script, int64(amount)); err != nil {
		return nil, fmt.Errorf("receiver output: %w", err)
	}

	tx, err := btcsendtx.CreateSendTx(ctx, p, btcsendtx.SendTxDto{
		Network:          signer.Network(),
		SenderAddr:       signer.Address(),
		SenderTaprootKey: signer.TaprootKey(),
		Receivers:        []btcsendtx.SendReceiver{{Addr: addr, Amount: amount}},
		FeeRate:          feeRate,
	})
	if err != nil {
		return nil, fmt.Errorf("build transfer: %w", err)
	}

	txid, err := signer.SignAndBroadcast(ctx, p, tx)
	if err != nil {
		return nil, err
	}

	return &SendResult{
		TxID: txid.String(), Value: int64(amount), Fee: tx.Fee, SenderAddr: signer.Address(),
	}, nil
}

// BalanceSats is the confirmed balance of addr in satoshis, the sum of its UTXOs.
func BalanceSats(ctx context.Context, p provider.ITxProvider, addr string) (uint64, error) {
	utxos, err := p.GetUtxos(ctx, addr)
	if err != nil {
		return 0, err
	}

	var sum uint64

	for _, u := range utxos {
		if u.Confirmed && u.Value > 0 {
			sum += uint64(u.Value)
		}
	}

	return sum, nil
}
