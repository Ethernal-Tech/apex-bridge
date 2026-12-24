package processor

import (
	"math/big"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	"github.com/Ethernal-Tech/apex-bridge/telemetry"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/runes"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	cardanowallet "github.com/Ethernal-Tech/cardano-infrastructure/wallet"
	"github.com/stretchr/testify/require"
)

// AD-1280: the oracle credits what the indexer says arrived, never what the runestone claims.
func TestReceiverRunes(t *testing.T) {
	const fee = uint64(testutil.TestMinFeeSats)

	taproot, taprootScript := testutil.P2TR(t, 5)
	foreign := []runes.RuneID{{Block: 200, Tx: 1}}

	primeAddr, err := cardanowallet.NewCardanoAddressFromString(testutil.TestCardanoAddr)
	require.NoError(t, err)

	note := func(typ sendtx.NoteType, bridgingFee uint64) *sendtx.Note {
		return &sendtx.Note{
			Type: typ, DestChainID: common.ChainIDIntPrime, BridgingFee: bridgingFee,
			OperationFee: uint64(testutil.TestMinOperationSats),
			Receiver:     sendtx.Receiver{Encoding: sendtx.EncodingCardano, Bytes: primeAddr.GetBytes()},
		}
	}
	request := note(sendtx.TypeBridge, fee)
	postageAndFees := txbuilder.RunePostage + int64(request.BridgingFee+request.OperationFee)
	leastRefund := txbuilder.RunePostage + testutil.TestMinFeeSats

	at := func(vout uint32, amount uint64) *indexer.TxRunes {
		return &indexer.TxRunes{Outputs: []indexer.RuneOutput{{Vout: vout, Amount: runes.NewUint128(amount)}}}
	}

	const (
		bridged  = common.BridgingTxTypeBridgingRequest
		refunded = common.TxTypeRefundRequest
		ignored  = common.BridgingTxType("")
	)

	for _, tc := range []struct {
		name  string
		paid  int64
		note  *sendtx.Note
		runes *indexer.TxRunes
		// segwit makes the only input P2WPKH; otherwise a P2WPKH input is followed by a taproot one
		segwit    bool
		want      common.BridgingTxType
		wantRunes int64
		alert     string
	}{
		{name: "deposit", paid: postageAndFees, note: request, runes: at(0, 700), want: bridged, wantRunes: 700},
		{name: "deposit without a taproot input", paid: postageAndFees, note: request, runes: at(0, 700), segwit: true,
			want: bridged, wantRunes: 700, alert: telemetry.BitcoinAlertNonRefundableDeposit},
		// the edict claimed more than the inputs held, or the runestone was a cenotaph: nothing arrived, so
		// the postage is a bitcoin request below the minimum, which the processor refuses
		{name: "nothing arrived", paid: postageAndFees, note: request, want: bridged},
		{name: "burned by a cenotaph", paid: postageAndFees, note: request,
			runes: &indexer.TxRunes{Burned: runes.NewUint128(700)}, want: bridged},
		{name: "runes at the output of the user", paid: postageAndFees, note: request, runes: at(2, 700), want: bridged},

		{name: "bitcoin and runes in one request", paid: 100_000, note: request, runes: at(0, 700),
			want: refunded, wantRunes: 700},
		{name: "fund with runes", paid: 100_000, note: note(sendtx.TypeFund, 0), runes: at(0, 700), want: refunded, wantRunes: 700},
		{name: "no note, the fee and the postage", paid: leastRefund, runes: at(0, 1), want: refunded, wantRunes: 1},
		{name: "no note, one satoshi less", paid: leastRefund - 1, runes: at(0, 6_000_000), want: ignored,
			alert: telemetry.BitcoinAlertIgnoredPayment},
		{name: "no note, only the postage", paid: txbuilder.RunePostage, runes: at(0, 6_000_000), want: ignored,
			alert: telemetry.BitcoinAlertIgnoredPayment},
		{name: "no note, an output of 0 satoshis", paid: 0, runes: at(0, 6_000_000), want: ignored,
			alert: telemetry.BitcoinAlertIgnoredPayment},
		{name: "0 satoshis, runes at the output of the user", paid: 0, runes: at(2, 6_000_000), want: ignored},
		{name: "no note, no taproot input", paid: leastRefund, runes: at(0, 6_000_000), segwit: true, want: ignored,
			alert: telemetry.BitcoinAlertIgnoredPayment},
		{name: "another rune", paid: 100_000, note: request, runes: &indexer.TxRunes{ForeignRunes: foreign},
			want: refunded, alert: telemetry.BitcoinAlertForeignRunes},
		{name: "another rune, not enough bitcoin", paid: 546, runes: &indexer.TxRunes{ForeignRunes: foreign},
			want: ignored, alert: telemetry.BitcoinAlertForeignRunes},
		{name: "another rune with the bridged one", paid: postageAndFees, note: request,
			runes: &indexer.TxRunes{Outputs: at(0, 700).Outputs, ForeignRunes: foreign},
			want:  refunded, wantRunes: 700, alert: telemetry.BitcoinAlertForeignRunes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReceiverFixture(t)
			testutil.AddRune(f.cfg)

			tx := f.deposit(1, tc.paid, tc.note)
			tx.Runes = tc.runes

			for len(tx.Outputs) < 3 {
				tx.Outputs = append(tx.Outputs, indexer.TxOutput{Value: 1_000, PkScript: f.userPk})
			}

			if !tc.segwit {
				tx.Inputs = append(tx.Inputs, testutil.UserInput(2, taproot, taprootScript, 330))
			}

			require.Len(t, f.feed(tx), 1)

			if tc.alert != "" {
				require.Positive(t, f.alerts[tc.alert], "alerts: %v", f.alerts)
			}

			stored := f.unprocessed()
			if tc.want == ignored {
				require.Empty(t, stored)

				return
			}

			require.Len(t, stored, 1)
			require.Equal(t, tc.want, mustType(t, stored[0].Metadata))
			require.Equal(t, testutil.SatsWei(tc.paid), stored[0].Value)

			if tc.wantRunes == 0 {
				require.Nil(t, stored[0].Runes)
			} else {
				require.Equal(t, testutil.SatsWei(tc.wantRunes), stored[0].Runes)
			}

			md, err := core.UnmarshalBtcMetadata[core.BridgingRequestBtcMetadata](stored[0].Metadata)
			require.NoError(t, err)

			switch {
			case tc.wantRunes == 0:
				require.Equal(t, f.user, md.SenderAddr)
			case tc.segwit:
				require.Empty(t, md.SenderAddr)
			default:
				require.Equal(t, taproot, md.SenderAddr)
			}

			if tc.want == bridged && tc.wantRunes > 0 {
				require.Equal(t, []core.BridgingRequestBtcMetadataTransaction{{
					Address: testutil.TestCardanoAddr, Amount: big.NewInt(0).Set(stored[0].Runes), TokenID: testutil.TestRuneTokenID,
				}}, md.Transactions)
				require.Equal(t, testutil.SatsWei(int64(fee)), md.BridgingFee)
			}
		})
	}
}
