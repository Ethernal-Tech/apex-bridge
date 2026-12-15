package clibitcoin

import (
	"bytes"
	"context"
	"math"
	"testing"

	btcsendtx "github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// bridgeAddress is a taproot multisig address as the batcher derives it.
func bridgeAddress(t *testing.T, s *Signer) (addr string, script []byte) {
	t.Helper()

	data := validatorData(t, 4)
	addrs, err := ResolveBridgeAddresses(context.Background(),
		&fakeReader{validators: data, registered: true, chain: RegisteredChain{ChainType: 3}},
		testConverter(t), "bitcoin")
	require.NoError(t, err)

	script, err = btcwallet.PkScriptFromAddress(addrs.Bridge, s.Network())
	require.NoError(t, err)

	return addrs.Bridge, script
}

func TestValidateDepositAmount(t *testing.T) {
	t.Parallel()

	require.Error(t, ValidateDepositAmount(0, false))
	require.NoError(t, ValidateDepositAmount(12_345, false))
	require.Error(t, ValidateDepositAmount(math.MaxInt64+1, false))

	// Cardano has 6 decimals: only multiples of 100 sat can be paid out
	require.NoError(t, ValidateDepositAmount(12_300, true))
	require.ErrorContains(t, ValidateDepositAmount(12_345, true), "multiple of 100")
}

func TestValidateFees(t *testing.T) {
	t.Parallel()

	require.NoError(t, ValidateFees(MinBridgingFeeSats, 0))
	require.ErrorContains(t, ValidateFees(MinBridgingFeeSats-1, 0), "below the minimum")
	require.Error(t, ValidateFees(uint64(btcsendtx.MaxFee)+1, 0))
	require.Error(t, ValidateFees(MinBridgingFeeSats, uint64(btcsendtx.MaxFee)+1))
}

func TestReceiverFor(t *testing.T) {
	t.Parallel()

	conv := testConverter(t)

	r, err := ReceiverFor(conv, "nexus", "0x00000000000000000000000000000000000000aa")
	require.NoError(t, err)
	require.Equal(t, btcsendtx.EncodingEVM, r.Encoding)
	require.Len(t, r.Bytes, 20)

	_, err = ReceiverFor(conv, "nexus", "not an address")
	require.Error(t, err)

	_, err = ReceiverFor(conv, "bitcoin", "bcrt1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4")
	require.ErrorContains(t, err, "cannot be bridged")
}

func TestCheckAddressIsTaproot(t *testing.T) {
	t.Parallel()

	s := newTestSigner(t, AddressTypeP2WPKH)
	tr, _ := bridgeAddress(t, s)

	require.NoError(t, CheckAddressIsTaproot(s, "addr", tr))
	require.ErrorContains(t, CheckAddressIsTaproot(s, "addr", s.Address()), "taproot")
	require.Error(t, CheckAddressIsTaproot(s, "addr", "bc1p0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vqzk5jj0")) // mainnet
}

// A deposit made by the CLI is accepted by the oracle's parser: exactly one bridge output and one
// note, V = amount + bridging fee + operation fee, the first input is the sender, and it is a
// valid signed transaction.
func TestSendDepositIsWhatTheOracleAccepts(t *testing.T) {
	t.Parallel()

	for _, typ := range []AddressType{AddressTypeP2WPKH, AddressTypeP2TR} {
		t.Run(string(typ), func(t *testing.T) {
			t.Parallel()

			s := newTestSigner(t, typ)
			bridgeAddr, bridgeScript := bridgeAddress(t, s)
			prov := newFakeProvider()
			prov.fund(s.Address(), s.Script(), 500_000)

			receiver := btcsendtx.Receiver{Encoding: btcsendtx.EncodingEVM, Bytes: bytes.Repeat([]byte{0xaa}, 20)}

			res, err := SendDeposit(context.Background(), prov, s, DepositRequest{
				BridgeAddr: bridgeAddr, DstChainID: 3, Receiver: receiver,
				Amount: 100_000, BridgingFee: 1_000, OperationFee: 500,
			})
			require.NoError(t, err)
			require.Len(t, prov.broadcast, 1)
			require.EqualValues(t, 101_500, res.Value)
			require.Equal(t, prov.broadcast[0].TxHash().String(), res.TxID)

			tx := prov.broadcast[0]

			deposit, err := btcsendtx.ParseDeposit(tx, [][]byte{bridgeScript}, s.Script())
			require.NoError(t, err)
			require.Equal(t, btcsendtx.TypeBridge, deposit.Note.Type)
			require.EqualValues(t, 3, deposit.Note.DestChainID)
			require.Equal(t, receiver, deposit.Note.Receiver)
			require.EqualValues(t, 1_000, deposit.Note.BridgingFee)
			require.EqualValues(t, 500, deposit.Note.OperationFee)
			require.EqualValues(t, 101_500, deposit.Value)
			require.EqualValues(t, 100_000, deposit.BridgedAmount)
			require.Equal(t, s.Script(), deposit.RefundScript)

			// the signature is valid
			prevOuts := map[wire.OutPoint]*wire.TxOut{}

			for _, in := range tx.TxIn {
				for _, u := range prov.utxos[s.Address()] {
					if u.OutPoint == in.PreviousOutPoint {
						prevOuts[in.PreviousOutPoint] = wire.NewTxOut(u.Value, s.Script())
					}
				}
			}

			verifyScripts(t, tx, prevOuts)
		})
	}
}

func TestSendDepositFundNote(t *testing.T) {
	t.Parallel()

	s := newTestSigner(t, AddressTypeP2WPKH)
	bridgeAddr, bridgeScript := bridgeAddress(t, s)
	prov := newFakeProvider()
	prov.fund(s.Address(), s.Script(), 500_000)

	res, err := sendFund(context.Background(), prov, s, &BridgeAddresses{ChainID: "bitcoin", Bridge: bridgeAddr}, 13, 50_000, SendOptions{})
	require.NoError(t, err)
	require.Contains(t, res.GetOutput(), "hot wallet increment")

	deposit, err := btcsendtx.ParseDeposit(prov.broadcast[0], [][]byte{bridgeScript}, s.Script())
	require.NoError(t, err)
	require.Equal(t, btcsendtx.TypeFund, deposit.Note.Type)
	require.EqualValues(t, 50_000, deposit.Value)
}

func TestSendDepositFailsWithoutFunds(t *testing.T) {
	t.Parallel()

	s := newTestSigner(t, AddressTypeP2WPKH)
	bridgeAddr, _ := bridgeAddress(t, s)
	prov := newFakeProvider()
	prov.fund(s.Address(), s.Script(), 5_000)

	_, err := SendDeposit(context.Background(), prov, s, DepositRequest{
		BridgeAddr: bridgeAddr, DstChainID: 3,
		Receiver: btcsendtx.Receiver{Encoding: btcsendtx.EncodingEVM, Bytes: make([]byte, 20)},
		Amount:   100_000, BridgingFee: 1_000,
	})
	require.Error(t, err)
	require.Empty(t, prov.broadcast, "nothing is broadcast when the deposit cannot be built")
}

// Guard: a deposit whose bridge output differs from what was asked is never signed.
func TestCheckDepositRejectsWrongValue(t *testing.T) {
	t.Parallel()

	s := newTestSigner(t, AddressTypeP2WPKH)
	bridgeAddr, _ := bridgeAddress(t, s)
	prov := newFakeProvider()
	prov.fund(s.Address(), s.Script(), 500_000)

	req := DepositRequest{
		BridgeAddr: bridgeAddr, DstChainID: 3,
		Receiver: btcsendtx.Receiver{Encoding: btcsendtx.EncodingEVM, Bytes: make([]byte, 20)},
		Amount:   100_000, BridgingFee: 1_000, OperationFee: 500,
	}

	tx, err := btcsendtx.CreateBridgingTx(context.Background(), prov, btcsendtx.BridgingTxDto{
		Network: s.Network(), SenderAddr: s.Address(), BridgeAddr: bridgeAddr, DstChainID: 3,
		Receiver: req.Receiver, Amount: req.Amount, BridgingFee: req.BridgingFee, OperationFee: req.OperationFee,
	})
	require.NoError(t, err)

	v, err := checkDeposit(tx, s, req)
	require.NoError(t, err)
	require.EqualValues(t, 101_500, v)

	// the transaction pays one satoshi more to the bridge than asked
	tx.Packet.UnsignedTx.TxOut[btcsendtx.BridgeOutputIndex].Value++

	_, err = checkDeposit(tx, s, req)
	require.ErrorContains(t, err, "expected 101500")

	// the note is the wrong type
	req.Fund = true
	tx.Packet.UnsignedTx.TxOut[btcsendtx.BridgeOutputIndex].Value--

	_, err = checkDeposit(tx, s, req)
	require.ErrorContains(t, err, "type bridge, expected fund")
}

func TestSendPlainHasNoNoteAndNoBridgeOutput(t *testing.T) {
	t.Parallel()

	s := newTestSigner(t, AddressTypeP2WPKH)
	feeAddr, feeScript := bridgeAddress(t, s)
	prov := newFakeProvider()
	prov.fund(s.Address(), s.Script(), 500_000)

	res, err := SendPlain(context.Background(), prov, s, feeAddr, 40_000, SendOptions{})
	require.NoError(t, err)
	require.EqualValues(t, 40_000, res.Value)

	tx := prov.broadcast[0]
	for _, out := range tx.TxOut {
		require.False(t, btcsendtx.IsNoteCandidate(out.PkScript), "a top-up carries no SKY note")
	}

	require.Equal(t, feeScript, tx.TxOut[0].PkScript)
	require.EqualValues(t, 40_000, tx.TxOut[0].Value)

	// dust is refused before anything is built
	_, err = SendPlain(context.Background(), prov, s, feeAddr, 100, SendOptions{})
	require.ErrorContains(t, err, "receiver output")
	require.Len(t, prov.broadcast, 1)
}

func TestBalanceSatsCountsConfirmedOnly(t *testing.T) {
	t.Parallel()

	s := newTestSigner(t, AddressTypeP2WPKH)
	prov := newFakeProvider()
	prov.fund(s.Address(), s.Script(), 1_000)
	prov.fund(s.Address(), s.Script(), 2_000)
	prov.utxos[s.Address()][1].Confirmed = false

	got, err := BalanceSats(context.Background(), prov, s.Address())
	require.NoError(t, err)
	require.EqualValues(t, 1_000, got)
}
