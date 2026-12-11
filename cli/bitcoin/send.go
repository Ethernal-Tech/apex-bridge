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
	"github.com/btcsuite/btcd/wire/v2"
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

// DefaultMaxFeeRateSatPerVB is the highest Bitcoin fee rate a CLI transaction may pay unless
// --btc-max-fee-rate says otherwise.
const DefaultMaxFeeRateSatPerVB = 500.0

// maxFeePercent is the share of the sent amount the network fee may take unless --force is given.
const maxFeePercent = 10

// SendOptions are the fee settings of a transaction the CLI broadcasts.
type SendOptions struct {
	// FeeRate is the Bitcoin fee rate in sat/vB, zero to take the node's estimate.
	FeeRate provider.FeeRate
	// MaxFeeRate is the highest rate the transaction may use, estimated or given; zero means
	// DefaultMaxFeeRateSatPerVB.
	MaxFeeRate provider.FeeRate
	// Force allows a network fee above maxFeePercent of the sent amount.
	Force bool
	// Log is told the fee before the broadcast; may be nil.
	Log func(string)
}

func (o SendOptions) maxFeeRate() provider.FeeRate {
	if o.MaxFeeRate == 0 {
		return provider.FeeRate(DefaultMaxFeeRateSatPerVB)
	}

	return o.MaxFeeRate
}

// DepositRequest is a SKY note deposit to the bridging address.
type DepositRequest struct {
	BridgeAddr   string
	DstChainID   uint8
	Receiver     btcsendtx.Receiver
	Amount       uint64
	BridgingFee  uint64
	OperationFee uint64
	// Fund makes the note a fund (hot wallet increment) instead of a bridging request. A fund
	// note carries no fees.
	Fund bool
	SendOptions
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
// and broadcasts it. The transaction is checked against the oracle's rules and against the
// request before it is signed (see checkDeposit).
func SendDeposit(
	ctx context.Context, p provider.ITxProvider, signer *Signer, req DepositRequest,
) (*SendResult, error) {
	if req.Amount == 0 || req.Amount > math.MaxInt64-req.BridgingFee-req.OperationFee ||
		req.BridgingFee > maxFee || req.OperationFee > maxFee {
		return nil, errors.New("amount or fees out of range")
	}

	if req.Fund && (req.BridgingFee != 0 || req.OperationFee != 0) {
		return nil, errors.New("a fund note carries no fees")
	}

	dto := btcsendtx.BridgingTxDto{
		Network:          signer.Network(),
		SenderAddr:       signer.Address(),
		SenderTaprootKey: signer.TaprootKey(),
		BridgeAddr:       req.BridgeAddr,
		DstChainID:       req.DstChainID,
		Receiver:         req.Receiver,
		Amount:           req.Amount,
		BridgingFee:      req.BridgingFee,
		OperationFee:     req.OperationFee,
		FeeRate:          req.FeeRate,
		MaxFeeRate:       req.maxFeeRate(),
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

	if err := checkFee(tx, int64(req.Amount), req.SendOptions); err != nil { //nolint:gosec // checked above
		return nil, err
	}

	txid, err := signer.SignAndBroadcast(ctx, p, tx)
	if err != nil {
		return nil, err
	}

	return &SendResult{TxID: txid.String(), Value: value, Fee: tx.Fee, SenderAddr: signer.Address()}, nil
}

// checkFee tells the fee and refuses one above maxFeePercent of the sent amount, unless forced.
func checkFee(tx *btcsendtx.Tx, sent int64, opts SendOptions) error {
	if opts.Log != nil {
		opts.Log(fmt.Sprintf("network fee %d sat at %.2f sat/vB (%d vB estimated)", tx.Fee, float64(tx.FeeRate), tx.VSize))
	}

	if !opts.Force && tx.Fee*100 > sent*maxFeePercent {
		return fmt.Errorf("the network fee %d sat is more than %d%% of the %d sat sent; "+
			"a small test deposit near the minimum usually needs --force, otherwise wait for lower fees",
			tx.Fee, maxFeePercent, sent)
	}

	return nil
}

// auditOutputs checks the whole transaction, not only the outputs the oracle looks at: the
// outputs are exactly wantOutputs, in order, plus at most one change output to the signer, and
// what the inputs hold minus what the outputs pay is the fee the library reported. So no value
// goes anywhere the request does not name and the fee is what it says.
func auditOutputs(tx *btcsendtx.Tx, signer *Signer, wantOutputs []*wire.TxOut) error {
	unsigned := tx.Packet.UnsignedTx
	outs := unsigned.TxOut

	if len(outs) != len(wantOutputs) && len(outs) != len(wantOutputs)+1 {
		return fmt.Errorf("the transaction has %d outputs, expected %d or %d (with change)",
			len(outs), len(wantOutputs), len(wantOutputs)+1)
	}

	for i, want := range wantOutputs {
		if outs[i].Value != want.Value || !bytes.Equal(outs[i].PkScript, want.PkScript) {
			return fmt.Errorf("output %d is not what was asked for", i)
		}
	}

	if len(outs) > len(wantOutputs) && !bytes.Equal(outs[len(outs)-1].PkScript, signer.Script()) {
		return errors.New("the change output does not go to the sender")
	}

	if len(tx.Packet.Inputs) != len(unsigned.TxIn) {
		return errors.New("malformed PSBT")
	}

	var in, out int64

	for i := range unsigned.TxIn {
		utxo := tx.Packet.Inputs[i].WitnessUtxo
		if utxo == nil {
			return fmt.Errorf("input %d has no witness UTXO", i)
		}

		in += utxo.Value
	}

	for _, o := range outs {
		out += o.Value
	}

	if in-out != tx.Fee {
		return fmt.Errorf("the inputs hold %d sat and the outputs pay %d sat: a fee of %d sat, not the reported %d sat",
			in, out, in-out, tx.Fee)
	}

	return nil
}

// checkDeposit parses the unsigned transaction the way the oracle does and compares every part of
// it with the request: the note (type, destination, receiver, both fees), the value of the
// bridge output and the rest of the outputs (see auditOutputs). It returns V.
func checkDeposit(tx *btcsendtx.Tx, signer *Signer, req DepositRequest) (int64, error) {
	bridgeScript, err := btcwallet.PkScriptFromAddress(req.BridgeAddr, signer.Network())
	if err != nil {
		return 0, fmt.Errorf("bridge address: %w", err)
	}

	if len(tx.Packet.Inputs) == 0 || tx.Packet.Inputs[0].WitnessUtxo == nil {
		return 0, errors.New("the first input has no witness UTXO")
	}

	// the refund goes to the script of the first input, as the PSBT says it
	firstPrevout := tx.Packet.Inputs[0].WitnessUtxo.PkScript

	deposit, err := btcsendtx.ParseDeposit(tx.Packet.UnsignedTx, [][]byte{bridgeScript}, firstPrevout)
	if err != nil {
		return 0, fmt.Errorf("the deposit would not be accepted by the oracle: %w", err)
	}

	wantType := btcsendtx.TypeBridge
	if req.Fund {
		wantType = btcsendtx.TypeFund
	}

	note := deposit.Note
	// the amount is bounded by SendDeposit and the fees by ValidateFees
	want := int64(req.Amount + req.BridgingFee + req.OperationFee) //nolint:gosec

	switch {
	case note.Type != wantType:
		return 0, fmt.Errorf("deposit note has type %s, expected %s", note.Type, wantType)
	case note.DestChainID != req.DstChainID:
		return 0, fmt.Errorf("deposit note goes to chain %d, expected %d", note.DestChainID, req.DstChainID)
	case note.Receiver.Encoding != req.Receiver.Encoding || !bytes.Equal(note.Receiver.Bytes, req.Receiver.Bytes):
		return 0, errors.New("deposit note has another receiver than asked")
	case note.BridgingFee != req.BridgingFee:
		return 0, fmt.Errorf("deposit note has bridging fee %d, expected %d", note.BridgingFee, req.BridgingFee)
	case note.OperationFee != req.OperationFee:
		return 0, fmt.Errorf("deposit note has operation fee %d, expected %d", note.OperationFee, req.OperationFee)
	case deposit.Value != want || deposit.BridgedAmount != int64(req.Amount): //nolint:gosec
		return 0, fmt.Errorf("deposit pays %d sat to the bridge, expected %d", deposit.Value, want)
	case deposit.RefundScript == nil:
		return 0, errors.New("the first input cannot receive a refund (not a standard script)")
	case !bytes.Equal(deposit.RefundScript, signer.Script()):
		return 0, errors.New("the first input is not the sender")
	}

	noteScript := tx.Packet.UnsignedTx.TxOut[deposit.NoteOutput].PkScript

	err = auditOutputs(tx, signer, []*wire.TxOut{
		wire.NewTxOut(want, bridgeScript), wire.NewTxOut(0, noteScript),
	})
	if err != nil {
		return 0, err
	}

	return deposit.Value, nil
}

// SendPlain pays amount sats to addr with no note, from the key. It is how the fee address is
// topped up: the oracle ignores a payment that has no output to the bridging address.
func SendPlain(
	ctx context.Context, p provider.ITxProvider, signer *Signer, addr string, amount uint64, opts SendOptions,
) (*SendResult, error) {
	if amount == 0 || amount > math.MaxInt64 {
		return nil, errors.New("amount out of range")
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
		FeeRate:          opts.FeeRate,
		MaxFeeRate:       opts.maxFeeRate(),
	})
	if err != nil {
		return nil, fmt.Errorf("build transfer: %w", err)
	}

	err = auditOutputs(tx, signer, []*wire.TxOut{wire.NewTxOut(int64(amount), script)})
	if err != nil {
		return nil, err
	}

	if err := checkFee(tx, int64(amount), opts); err != nil {
		return nil, err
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
