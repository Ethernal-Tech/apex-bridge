package relayer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/Ethernal-Tech/apex-bridge/relayer/core"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/Ethernal-Tech/cardano-infrastructure/secrets"
	secretsHelper "github.com/Ethernal-Tech/cardano-infrastructure/secrets/helper"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

// btcFixture is a batch of 4 validators (k = 3) with two bridging and two fee inputs, and cancel_b.
type btcFixture struct {
	batch   *btcwallet.Batch
	record  []byte
	wallets []*btcwallet.Wallet
	// signatures are randomized (BIP340 aux_rand), so a validator signs once per fixture
	cache map[int][2][]byte
	mu    sync.Mutex
}

func newBtcFixture(t *testing.T) *btcFixture {
	t.Helper()

	const validators = 4

	wallets := make([]*btcwallet.Wallet, validators)
	payment := make([]btcwallet.XOnlyPubKey, validators)
	fee := make([]btcwallet.XOnlyPubKey, validators)

	for i := range wallets {
		m := sha256.Sum256([]byte(fmt.Sprintf("relayer-test/%d/payment", i)))
		f := sha256.Sum256([]byte(fmt.Sprintf("relayer-test/%d/fee", i)))

		w, err := btcwallet.NewWallet(m[:], f[:])
		require.NoError(t, err)

		wallets[i], payment[i], fee[i] = w, w.MultiSig.PublicKey(), w.Fee.PublicKey()
	}

	bridge, err := btcwallet.NewBridgeMultiATaprootScript(payment)
	require.NoError(t, err)

	feeScript, err := btcwallet.NewBridgeMultiATaprootScript(fee)
	require.NoError(t, err)
	require.Equal(t, 3, bridge.K())

	batch := &btcwallet.Batch{Tx: wire.NewMsgTx(btcwallet.BatchTxVersion), Bridge: bridge, Fee: feeScript}

	for i, group := range []btcwallet.InputGroup{
		btcwallet.GroupBridging, btcwallet.GroupFee, btcwallet.GroupBridging, btcwallet.GroupFee,
	} {
		hash := chainhash.Hash(sha256.Sum256([]byte(fmt.Sprintf("relayer-test/utxo/%d", i))))
		in := wire.NewTxIn(wire.NewOutPoint(&hash, uint32(i)), nil, nil)
		in.Sequence = 0xfffffffd

		batch.Tx.AddTxIn(in)
		batch.Amounts = append(batch.Amounts, 100_000+int64(i)*1_000)
		batch.Groups = append(batch.Groups, group)
	}

	batch.Tx.AddTxOut(wire.NewTxOut(50_000, btcwallet.P2TRPkScript(bridge.OutputKey())))
	batch.Tx.AddTxOut(wire.NewTxOut(0, []byte{txscript.OP_RETURN, 0x02, 'h', 'i'}))
	batch.Tx.LockTime = 880_000

	batch.Cancel = wire.NewMsgTx(btcwallet.BatchTxVersion)

	for _, i := range []int{1, 3} {
		in := wire.NewTxIn(&batch.Tx.TxIn[i].PreviousOutPoint, nil, nil)
		in.Sequence = 0xfffffffd

		batch.Cancel.AddTxIn(in)
	}

	batch.Cancel.AddTxOut(wire.NewTxOut(40_000, btcwallet.P2TRPkScript(feeScript.OutputKey())))
	batch.Cancel.LockTime = 880_006

	record, err := btcwallet.EncodeBatch(batch)
	require.NoError(t, err)

	decoded, err := btcwallet.DecodeBatch(record)
	require.NoError(t, err)

	return &btcFixture{batch: decoded, record: record, wallets: wallets, cache: map[int][2][]byte{}}
}

// witness returns the encoded payment and fee witness of validator i.
func (f *btcFixture) witness(t *testing.T, i int) (payment, fee []byte) {
	t.Helper()

	f.mu.Lock()
	defer f.mu.Unlock()

	if c, ok := f.cache[i]; ok {
		return c[0], c[1]
	}

	p, fw, err := btcwallet.CreateTxWitness(f.batch, f.wallets[i])
	require.NoError(t, err)

	payment, err = p.Encode()
	require.NoError(t, err)

	fee, err = fw.Encode()
	require.NoError(t, err)

	f.cache[i] = [2][]byte{payment, fee}

	return payment, fee
}

// confirmed builds a ConfirmedBatch whose payment witnesses come from paymentBy and fee
// witnesses from feeBy, in the given order.
func (f *btcFixture) confirmed(t *testing.T, paymentBy, feeBy []int) *eth.ConfirmedBatch {
	t.Helper()

	cb := &eth.ConfirmedBatch{ID: 7, RawTransaction: f.record, Bitmap: big.NewInt(0)}

	for _, i := range paymentBy {
		p, _ := f.witness(t, i)
		cb.Signatures = append(cb.Signatures, p)
	}

	for _, i := range feeBy {
		_, fe := f.witness(t, i)
		cb.FeeSignatures = append(cb.FeeSignatures, fe)
	}

	// the contract fills both arrays per vote; a vote with an empty fee witness is possible
	for len(cb.Signatures) < len(cb.FeeSignatures) {
		cb.Signatures = append(cb.Signatures, nil)
	}

	for len(cb.FeeSignatures) < len(cb.Signatures) {
		cb.FeeSignatures = append(cb.FeeSignatures, nil)
	}

	return cb
}

type fakeBtcProvider struct {
	provider.ITxProvider

	tip       int64
	tipErr    error
	broadcast func(tx *wire.MsgTx) error
	sent      []*wire.MsgTx
	utxos     []provider.Utxo
	// status is what GetTxStatus answers (not found by default)
	status    provider.TxStatus
	statusErr error
}

func (p *fakeBtcProvider) GetTxStatus(context.Context, chainhash.Hash) (provider.TxStatus, error) {
	return p.status, p.statusErr
}

func (p *fakeBtcProvider) GetTip(context.Context) (provider.Tip, error) {
	return provider.Tip{Height: p.tip}, p.tipErr
}

func (p *fakeBtcProvider) Broadcast(_ context.Context, tx *wire.MsgTx) (chainhash.Hash, error) {
	p.sent = append(p.sent, tx)

	if p.broadcast != nil {
		if err := p.broadcast(tx); err != nil {
			return chainhash.Hash{}, err
		}
	}

	return tx.TxHash(), nil
}

func (p *fakeBtcProvider) GetUtxos(context.Context, string) ([]provider.Utxo, error) {
	return p.utxos, nil
}

func newTestBtcOps(t *testing.T, primary *fakeBtcProvider, fallbacks ...provider.ITxProvider) (
	*BitcoinChainOperations, *bytes.Buffer,
) {
	t.Helper()

	store, err := NewBitcoinSubmissionStore(filepath.Join(t.TempDir(), "relayer.db"), "btc")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	logs := &bytes.Buffer{}

	return &BitcoinChainOperations{
		chainID:        "btc",
		provider:       primary,
		fallbacks:      fallbacks,
		relayerAddress: "bcrt1-test",
		store:          store,
		assemble:       btcwallet.AssembleTxWitnessesWithReport,
		logger:         hclog.New(&hclog.LoggerOptions{Output: logs, Level: hclog.Trace}),
		balanceTTL:     time.Minute,
		now:            time.Now,
	}, logs
}

func requireFullySigned(t *testing.T, f *btcFixture, tx *wire.MsgTx, inputs int) {
	t.Helper()

	require.Len(t, tx.TxIn, inputs)
	require.Equal(t, f.batch.TxHash(), tx.TxHash(), "the txid is the batch hash")

	for _, in := range tx.TxIn {
		sigs := 0

		for _, item := range in.Witness[:4] {
			if len(item) == btcwallet.SignatureSize {
				sigs++
			}
		}

		require.Equal(t, 3, sigs, "exactly k signatures per input")
		require.Len(t, in.Witness, 6, "n stack items, the leaf and the control block")
	}
}

func TestBitcoinSendTxAssemblesSignaturesAndFeeSignatures(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	node := &fakeBtcProvider{tip: 880_123}
	ops, _ := newTestBtcOps(t, node)

	// different validators supply the payment and the fee witnesses
	require.NoError(t, ops.SendTx(context.Background(), nil, f.confirmed(t, []int{0, 1, 2}, []int{1, 2, 3})))

	require.Len(t, node.sent, 1)
	requireFullySigned(t, f, node.sent[0], 4)

	sub, err := ops.store.Get()
	require.NoError(t, err)
	require.Equal(t, uint64(7), sub.BatchID)
	require.Equal(t, f.batch.TxHash().String(), sub.TxID)
	require.Equal(t, int64(880_123), sub.HSubmit)
	require.False(t, sub.Conflict)
	require.True(t, sub.Accepted)

	var stored, cancel wire.MsgTx

	require.NoError(t, stored.Deserialize(bytes.NewReader(sub.RawTx)))
	require.Equal(t, node.sent[0].TxHash(), stored.TxHash())
	require.True(t, stored.HasWitness())

	// cancel_b comes from the fee witnesses and is stored for the stuck-tx routine
	require.NoError(t, cancel.Deserialize(bytes.NewReader(sub.CancelRawTx)))
	require.Equal(t, f.batch.Cancel.TxHash(), cancel.TxHash())
	require.Len(t, cancel.TxIn, 2)

	for _, in := range cancel.TxIn {
		require.Len(t, in.Witness, 6)
	}
}

func TestBitcoinSendTxIsIndependentOfVoteOrder(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)

	// The bitmap says validators 0, 1 and 2 voted, in this order. The votes arrived in another
	// order and the arrays are not aligned with the bitmap (SignedBatches pushes in arrival order).
	raws := make([][]byte, 0, 4)

	for _, order := range [][]int{{0, 1, 2}, {2, 0, 1}, {1, 2, 0}, {2, 1, 0}} {
		cb := f.confirmed(t, order, order)
		cb.Bitmap = big.NewInt(0b0111)

		node := &fakeBtcProvider{tip: 1}
		ops, _ := newTestBtcOps(t, node)

		require.NoError(t, ops.SendTx(context.Background(), nil, cb))
		requireFullySigned(t, f, node.sent[0], 4)

		sub, err := ops.store.Get()
		require.NoError(t, err)

		raws = append(raws, sub.RawTx)
	}

	for _, raw := range raws[1:] {
		require.Equal(t, raws[0], raw, "the same quorum gives the same transaction in any order")
	}

	// a quorum whose members are not the bitmap's (validator 3 voted, 0 did not) still assembles
	node := &fakeBtcProvider{tip: 1}
	ops, _ := newTestBtcOps(t, node)

	cb := f.confirmed(t, []int{3, 2, 1}, []int{1, 3, 2})
	cb.Bitmap = big.NewInt(0b0111)

	require.NoError(t, ops.SendTx(context.Background(), nil, cb))
	requireFullySigned(t, f, node.sent[0], 4)
}

func TestBitcoinSendTxFiltersGarbage(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)

	// the validator at script position 0 is the one the assembly prefers, so its damaged
	// signature must be skipped and replaced by the 4th validator's
	first := 0

	for i, w := range f.wallets {
		if f.batch.Bridge.KeyIndex(w.MultiSig.PublicKey()) == 0 {
			first = i
		}
	}

	damagedPayment, _, err := btcwallet.CreateTxWitness(f.batch, f.wallets[first])
	require.NoError(t, err)

	damagedPayment.Signatures[0].Signature[20] ^= 1

	damaged, err := damagedPayment.Encode()
	require.NoError(t, err)

	cb := f.confirmed(t, []int{0, 1, 2, 3}, []int{0, 1, 2})
	// replace the first validator's payment witness by the damaged one, add a blob that is no witness
	cb.Signatures[first] = damaged
	cb.Signatures = append(cb.Signatures, []byte("not a witness"))
	cb.FeeSignatures = append(cb.FeeSignatures, nil)

	node := &fakeBtcProvider{tip: 1}
	ops, logs := newTestBtcOps(t, node)

	require.NoError(t, ops.SendTx(context.Background(), nil, cb))
	requireFullySigned(t, f, node.sent[0], 4)
	require.Contains(t, logs.String(), "undecodable witnesses dropped")
	require.Contains(t, logs.String(), "witness entries skipped")
}

func TestBitcoinSendTxInsufficientSignatures(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)

	for name, cb := range map[string]*eth.ConfirmedBatch{
		"payment short": f.confirmed(t, []int{0, 1}, []int{0, 1, 2}),
		// k-of-n is checked per input group: the fee inputs have only 2 signatures
		"fee short":   f.confirmed(t, []int{0, 1, 2}, []int{0, 1}),
		"no witness":  f.confirmed(t, nil, nil),
		"one key x 3": f.confirmed(t, []int{0, 0, 0}, []int{0, 0, 0}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			node := &fakeBtcProvider{tip: 1}
			ops, _ := newTestBtcOps(t, node)

			err := ops.SendTx(context.Background(), nil, cb)
			require.ErrorIs(t, err, btcwallet.ErrNotEnoughSignatures)
			require.Empty(t, node.sent, "nothing is broadcast")

			sub, getErr := ops.store.Get()
			require.NoError(t, getErr)
			require.Nil(t, sub)
		})
	}
}

func TestBitcoinSendTxRejectsMismatchedArrays(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	cb := f.confirmed(t, []int{0, 1, 2}, []int{0, 1, 2})
	cb.FeeSignatures = cb.FeeSignatures[:2]

	node := &fakeBtcProvider{tip: 1}
	ops, _ := newTestBtcOps(t, node)

	require.ErrorContains(t, ops.SendTx(context.Background(), nil, cb), "wrong number of signatures")
	require.Empty(t, node.sent)
}

func TestBitcoinSendTxRejectsBadRecord(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	cb := f.confirmed(t, []int{0, 1, 2}, []int{0, 1, 2})
	cb.RawTransaction = cb.RawTransaction[:len(cb.RawTransaction)-3]

	node := &fakeBtcProvider{tip: 1}
	ops, _ := newTestBtcOps(t, node)

	require.ErrorIs(t, ops.SendTx(context.Background(), nil, cb), btcwallet.ErrInvalidBatch)
	require.Empty(t, node.sent)
}

func TestBitcoinSendTxChecksTxIDOfAssembledTx(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	node := &fakeBtcProvider{tip: 1}
	ops, _ := newTestBtcOps(t, node)

	// an assembly that returns another transaction than the batch's
	ops.assemble = func(
		b *btcwallet.Batch, w []*btcwallet.BitcoinKeyWitness,
	) (*wire.MsgTx, *btcwallet.AssembleReport, error) {
		tx, report, err := btcwallet.AssembleTxWitnessesWithReport(b, w)
		if err == nil {
			tx.TxOut[0].Value++
		}

		return tx, report, err
	}

	err := ops.SendTx(context.Background(), nil, f.confirmed(t, []int{0, 1, 2}, []int{0, 1, 2}))
	require.ErrorContains(t, err, "not the batch transaction")
	require.Empty(t, node.sent)
}

func TestBitcoinSendTxAlreadyKnownIsSuccess(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)

	for name, sentinel := range map[string]error{
		"already known":    fmt.Errorf("sendrawtransaction: rpc error -26: txn-already-known: %w", provider.ErrAlreadyKnown),
		"already in chain": fmt.Errorf("sendrawtransaction: rpc error -27: %w", provider.ErrAlreadyInChain),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			node := &fakeBtcProvider{tip: 5, broadcast: func(*wire.MsgTx) error { return sentinel }}
			ops, _ := newTestBtcOps(t, node)

			require.NoError(t, ops.SendTx(context.Background(), nil, f.confirmed(t, []int{0, 1, 2}, []int{0, 1, 2})))

			sub, err := ops.store.Get()
			require.NoError(t, err)
			require.NotNil(t, sub)
			require.False(t, sub.Conflict)
			require.True(t, sub.Accepted)
			require.Equal(t, int64(5), sub.HSubmit)
		})
	}
}

var errMissingInputs = fmt.Errorf("sendrawtransaction: bad-txns-inputs-missingorspent: %w", provider.ErrMissingInputs)

func sendBtc(t *testing.T, ops *BitcoinChainOperations, f *btcFixture) error {
	t.Helper()

	return ops.SendTx(context.Background(), nil, f.confirmed(t, []int{0, 1, 2}, []int{0, 1, 2}))
}

// AD-1274: "inputs missing or spent" must not end the batch. A false conflict (lagging node, lying
// fallback) would otherwise mark a batch that is not on the network as submitted.
func TestBitcoinSendTxMissingInputsIsAnError(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	timeout := func(*wire.MsgTx) error { return errors.New("timeout") }
	missing := func(*wire.MsgTx) error { return errMissingInputs }

	for name, tc := range map[string]struct {
		primary, fallback func(*wire.MsgTx) error
		conflict          bool
	}{
		"primary missing, no fallback":      {primary: missing, conflict: true},
		"primary timeout, fallback missing": {primary: timeout, fallback: missing, conflict: true},
		"primary missing, fallback errors":  {primary: missing, fallback: timeout, conflict: true},
		"all missing":                       {primary: missing, fallback: missing, conflict: true},
		"all time out":                      {primary: timeout, fallback: timeout},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			primary := &fakeBtcProvider{tip: 5, broadcast: tc.primary}

			var fallbacks []provider.ITxProvider
			if tc.fallback != nil {
				fallbacks = append(fallbacks, &fakeBtcProvider{tip: 5, broadcast: tc.fallback})
			}

			ops, logs := newTestBtcOps(t, primary, fallbacks...)

			err := sendBtc(t, ops, f)
			require.Error(t, err, "the batch must not count as submitted")

			sub, getErr := ops.store.Get()
			require.NoError(t, getErr)
			require.NotNil(t, sub, "the record is kept for the stuck-tx routine")
			require.False(t, sub.Accepted)
			require.Equal(t, tc.conflict, sub.Conflict)
			require.NotEmpty(t, sub.RawTx)
			require.NotEmpty(t, sub.CancelRawTx)
			require.Zero(t, sub.HSubmit, "a record that is not accepted has no H_submit")
			require.Equal(t, int64(5), sub.AttemptHeight)

			if tc.conflict {
				require.ErrorContains(t, err, "conflict")
				require.Contains(t, logs.String(), "[ERROR]")
				require.Contains(t, logs.String(), "conflicts with another tx")
			}
		})
	}
}

func TestBitcoinSendTxMissingInputsThenFallbackAccepts(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	primary := &fakeBtcProvider{tip: 5, broadcast: func(*wire.MsgTx) error { return errMissingInputs },
		status: provider.TxStatus{State: provider.TxStateMempool}}
	fallback := &fakeBtcProvider{}
	ops, logs := newTestBtcOps(t, primary, fallback)

	require.NoError(t, sendBtc(t, ops, f))
	require.Len(t, fallback.sent, 1)
	require.Contains(t, logs.String(), "tx accepted")

	sub, err := ops.store.Get()
	require.NoError(t, err)
	require.True(t, sub.Accepted)
}

func TestBitcoinSendTxBroadcastFailureIsAnError(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	node := &fakeBtcProvider{tip: 5, broadcast: func(*wire.MsgTx) error { return errors.New("connection refused") }}
	ops, _ := newTestBtcOps(t, node)

	require.ErrorContains(t, sendBtc(t, ops, f), "connection refused")

	sub, err := ops.store.Get()
	require.NoError(t, err)
	require.NotNil(t, sub)
	require.False(t, sub.Accepted, "a batch that no node took is not marked accepted")
}

// AD-1274: H_submit is the height at the FIRST ACCEPTANCE, not at the first attempt.
func TestBitcoinSendTxHSubmitIsTheFirstAcceptanceHeight(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	node := &fakeBtcProvider{tip: 100, broadcast: func(*wire.MsgTx) error { return errors.New("timeout") }}
	ops, _ := newTestBtcOps(t, node)

	require.Error(t, sendBtc(t, ops, f))

	sub, err := ops.store.Get()
	require.NoError(t, err)
	require.Zero(t, sub.HSubmit)
	require.Equal(t, int64(100), sub.AttemptHeight)

	node.tip, node.broadcast = 150, nil

	require.NoError(t, sendBtc(t, ops, f))

	sub, err = ops.store.Get()
	require.NoError(t, err)
	require.Equal(t, int64(150), sub.HSubmit)
	require.True(t, sub.Accepted)

	// later polls never move it
	node.tip = 170

	require.NoError(t, sendBtc(t, ops, f))

	sub, err = ops.store.Get()
	require.NoError(t, err)
	require.Equal(t, int64(150), sub.HSubmit)
}

// AD-1274: H_submit is the tip read after the acceptance, not the one read before the attempt.
func TestBitcoinSendTxHSubmitIsReadAfterAcceptance(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	node := &fakeBtcProvider{tip: 200}
	node.broadcast = func(*wire.MsgTx) error {
		node.tip = 205 // a block arrives while the node takes the tx

		return nil
	}

	ops, _ := newTestBtcOps(t, node)

	require.NoError(t, sendBtc(t, ops, f))

	sub, err := ops.store.Get()
	require.NoError(t, err)
	require.Equal(t, int64(205), sub.HSubmit)
	require.Equal(t, int64(200), sub.AttemptHeight)
}

// AD-1274: heights come from the primary node only. A fallback's tip is never used.
func TestBitcoinSendTxHSubmitIgnoresFallbackHeight(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	down := func(*wire.MsgTx) error { return errors.New("connection refused") }

	// the node cannot tell its tip, a fallback accepts and the node knows the tx
	primary := &fakeBtcProvider{tipErr: errors.New("no tip"), broadcast: down,
		status: provider.TxStatus{State: provider.TxStateMempool}}
	fallback := &fakeBtcProvider{tip: 999}
	ops, _ := newTestBtcOps(t, primary, fallback)

	require.NoError(t, sendBtc(t, ops, f))

	sub, err := ops.store.Get()
	require.NoError(t, err)
	require.True(t, sub.Accepted)
	require.Equal(t, 1, sub.AcceptedBy)
	require.Zero(t, sub.HSubmit, "unknown: the stuck-tx routine fills it from its own node")
	require.Zero(t, sub.AttemptHeight)
}

// AD-1274: a fallback's acceptance counts only when the node itself knows the tx.
func TestBitcoinSendTxFallbackAcceptanceNeedsTheNode(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	down := func(*wire.MsgTx) error { return errors.New("connection refused") }

	for name, tc := range map[string]struct {
		status  provider.TxStatus
		err     error
		fbErr   error
		wantErr bool
	}{
		"node has it in the mempool":  {status: provider.TxStatus{State: provider.TxStateMempool}},
		"node has it mined":           {status: provider.TxStatus{State: provider.TxStateConfirmed}},
		"node does not know it":       {wantErr: true},
		"node status fails":           {err: errors.New("down"), wantErr: true},
		"fallback says already known": {fbErr: provider.ErrAlreadyKnown, wantErr: true},
		"fallback already in chain, node knows": {fbErr: provider.ErrAlreadyInChain,
			status: provider.TxStatus{State: provider.TxStateConfirmed}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			primary := &fakeBtcProvider{tip: 40, broadcast: down, status: tc.status, statusErr: tc.err}
			fallback := &fakeBtcProvider{tip: 40, broadcast: func(*wire.MsgTx) error { return tc.fbErr }}
			ops, _ := newTestBtcOps(t, primary, fallback)

			err := sendBtc(t, ops, f)
			sub, getErr := ops.store.Get()
			require.NoError(t, getErr)

			if tc.wantErr {
				require.Error(t, err, "the batch must not count as submitted")
				require.ErrorContains(t, err, "fallback broadcaster 1")
				require.False(t, sub.Accepted)
				require.Zero(t, sub.HSubmit)

				return
			}

			require.NoError(t, err)
			require.True(t, sub.Accepted)
			require.Equal(t, 1, sub.AcceptedBy)
			require.Equal(t, int64(40), sub.HSubmit)
		})
	}

	// the node's own acceptance needs no check
	primary := &fakeBtcProvider{tip: 3, statusErr: errors.New("never asked")}
	ops, _ := newTestBtcOps(t, primary)

	require.NoError(t, sendBtc(t, ops, f))

	sub, err := ops.store.Get()
	require.NoError(t, err)
	require.Equal(t, 0, sub.AcceptedBy)
}

// AD-1274: an acceptance proves that the inputs exist, so it clears an earlier Conflict.
func TestBitcoinSendTxAcceptanceClearsConflict(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	node := &fakeBtcProvider{tip: 10, broadcast: func(*wire.MsgTx) error { return errMissingInputs }}
	ops, _ := newTestBtcOps(t, node)

	require.Error(t, sendBtc(t, ops, f))

	sub, err := ops.store.Get()
	require.NoError(t, err)
	require.True(t, sub.Conflict)

	node.broadcast = nil

	require.NoError(t, sendBtc(t, ops, f))

	sub, err = ops.store.Get()
	require.NoError(t, err)
	require.True(t, sub.Accepted)
	require.False(t, sub.Conflict)
}

// AD-1274: the Error log (and the metric) happen once per batch tx, later polls log a Warn.
func TestBitcoinSendTxConflictIsReportedOncePerBatch(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	node := &fakeBtcProvider{tip: 10, broadcast: func(*wire.MsgTx) error { return errMissingInputs }}
	ops, logs := newTestBtcOps(t, node)

	for range 3 {
		require.Error(t, sendBtc(t, ops, f))
	}

	require.Equal(t, 1, strings.Count(logs.String(), "[ERROR]"))
	require.Equal(t, 2, strings.Count(logs.String(), "inputs still missing or spent"))
}

// AD-1274: after Close, SendTx is a clean error and does not touch the closed store.
func TestBitcoinSendTxAfterClose(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	node := &fakeBtcProvider{tip: 10}
	ops, _ := newTestBtcOps(t, node)

	require.NoError(t, ops.Close())
	require.NoError(t, ops.Close(), "closing twice is fine")
	require.ErrorIs(t, sendBtc(t, ops, f), errBitcoinRelayerClosed)
	require.Empty(t, node.sent)
}

// AD-1274: no node answers the tip, the broadcast still goes out and H_submit stays unknown (0).
func TestBitcoinSendTxNoTipAnywhere(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	node := &fakeBtcProvider{tipErr: errors.New("no tip")}
	ops, _ := newTestBtcOps(t, node)

	require.NoError(t, sendBtc(t, ops, f))
	require.Len(t, node.sent, 1)

	sub, err := ops.store.Get()
	require.NoError(t, err)
	require.Zero(t, sub.HSubmit)
}

// AD-1274: the record is written before the broadcast, with the first H_submit.
func TestBitcoinSendTxStoresRecordBeforeBroadcast(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)

	var ops *BitcoinChainOperations

	node := &fakeBtcProvider{tip: 77}
	node.broadcast = func(*wire.MsgTx) error {
		sub, err := ops.store.Get()
		require.NoError(t, err)
		require.NotNil(t, sub, "the pending record exists when the node is called")
		require.Equal(t, int64(77), sub.AttemptHeight)
		require.Zero(t, sub.HSubmit)
		require.False(t, sub.Accepted)

		return nil
	}

	ops, _ = newTestBtcOps(t, node)

	require.NoError(t, sendBtc(t, ops, f))
	require.Len(t, node.sent, 1)
}

// AD-1274: a retry after a crash (or an already-in-chain answer) keeps the stored H_submit.
func TestBitcoinSendTxAlreadyInChainKeepsStoredHSubmit(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	node := &fakeBtcProvider{tip: 100}
	ops, _ := newTestBtcOps(t, node)

	cb := f.confirmed(t, []int{0, 1, 2}, []int{0, 1, 2})
	require.NoError(t, ops.SendTx(context.Background(), nil, cb))

	node.tip = 103
	node.broadcast = func(*wire.MsgTx) error { return provider.ErrAlreadyInChain }

	require.NoError(t, ops.SendTx(context.Background(), nil, cb))

	sub, err := ops.store.Get()
	require.NoError(t, err)
	require.Equal(t, int64(100), sub.HSubmit)
}

func TestBitcoinRejectionReason(t *testing.T) {
	t.Parallel()

	for msg, want := range map[string]string{
		"sendrawtransaction: rpc error -26: txn-mempool-conflict":    "mempool conflict",
		"sendrawtransaction: rpc error -26: mempool min fee not met": "fee too low",
		"sendrawtransaction: rpc error -26: min relay fee not met":   "fee too low",
		"sendrawtransaction: rpc error -26: insufficient fee":        "fee too low",
		"sendrawtransaction: rpc error -26":                          "unknown",
		"sendrawtransaction: rpc error -26: feed bad-txns-nonfinal":  "unknown",
	} {
		require.Contains(t, rejectionReason(errors.New(msg)), want, msg)
	}

	require.Contains(t, rejectionReason(fmt.Errorf("%w: non-standard", provider.ErrRejected)), "policy")
}

// AD-1274: a mempool conflict is retried (an error), and its reason is in the log.
func TestBitcoinSendTxMempoolConflictIsRetriedAndNamed(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	node := &fakeBtcProvider{tip: 5, broadcast: func(*wire.MsgTx) error {
		return errors.New("sendrawtransaction: rpc error -26: txn-mempool-conflict")
	}}
	ops, logs := newTestBtcOps(t, node)

	require.Error(t, sendBtc(t, ops, f))
	require.Contains(t, logs.String(), "mempool conflict")

	sub, err := ops.store.Get()
	require.NoError(t, err)
	require.False(t, sub.Conflict, "a mempool conflict is not the missing-inputs conflict")
}

func TestBitcoinSendTxUsesFallbackBroadcasters(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)

	t.Run("primary fails, fallback takes it", func(t *testing.T) {
		t.Parallel()

		primary := &fakeBtcProvider{tip: 5, broadcast: func(*wire.MsgTx) error { return errors.New("timeout") },
			status: provider.TxStatus{State: provider.TxStateMempool}}
		fb1 := &fakeBtcProvider{broadcast: func(*wire.MsgTx) error { return errors.New("502") }}
		fb2 := &fakeBtcProvider{}
		ops, _ := newTestBtcOps(t, primary, fb1, fb2)

		require.NoError(t, ops.SendTx(context.Background(), nil, f.confirmed(t, []int{0, 1, 2}, []int{0, 1, 2})))
		require.Len(t, primary.sent, 1)
		require.Len(t, fb1.sent, 1)
		require.Len(t, fb2.sent, 1)
		require.Equal(t, primary.sent[0].TxHash(), fb2.sent[0].TxHash())

		sub, err := ops.store.Get()
		require.NoError(t, err)
		require.False(t, sub.Conflict)
	})

	t.Run("primary accepts, fallbacks are not used", func(t *testing.T) {
		t.Parallel()

		primary := &fakeBtcProvider{tip: 5}
		fb := &fakeBtcProvider{}
		ops, _ := newTestBtcOps(t, primary, fb)

		require.NoError(t, ops.SendTx(context.Background(), nil, f.confirmed(t, []int{0, 1, 2}, []int{0, 1, 2})))
		require.Empty(t, fb.sent)
	})

	t.Run("all fail", func(t *testing.T) {
		t.Parallel()

		fail := func(*wire.MsgTx) error { return errors.New("down") }
		ops, _ := newTestBtcOps(t, &fakeBtcProvider{tip: 5, broadcast: fail}, &fakeBtcProvider{broadcast: fail})

		require.Error(t, ops.SendTx(context.Background(), nil, f.confirmed(t, []int{0, 1, 2}, []int{0, 1, 2})))
	})
}

func TestBitcoinSendTxRetryKeepsFirstHSubmit(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	node := &fakeBtcProvider{tip: 100}
	ops, _ := newTestBtcOps(t, node)
	cb := f.confirmed(t, []int{0, 1, 2}, []int{0, 1, 2})

	require.NoError(t, ops.SendTx(context.Background(), nil, cb))

	node.tip = 104

	require.NoError(t, ops.SendTx(context.Background(), nil, cb))

	sub, err := ops.store.Get()
	require.NoError(t, err)
	require.Equal(t, int64(100), sub.HSubmit, "a retry of the same batch keeps its H_submit")

	// a different batch gets its own
	other := f.confirmed(t, []int{0, 1, 2}, []int{0, 1, 2})
	other.ID = 8

	f2 := newBtcFixture(t)
	f2.batch.Tx.LockTime++
	f2.batch.Cancel.LockTime++

	record, err := btcwallet.EncodeBatch(f2.batch)
	require.NoError(t, err)

	f2.record = record
	other = f2.confirmed(t, []int{0, 1, 2}, []int{0, 1, 2})
	other.ID = 8

	node.tip = 110

	require.NoError(t, ops.SendTx(context.Background(), nil, other))

	sub, err = ops.store.Get()
	require.NoError(t, err)
	require.Equal(t, uint64(8), sub.BatchID)
	require.Equal(t, int64(110), sub.HSubmit)
}

func TestBitcoinSendTxWithoutCancel(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	f.batch.Cancel = nil

	record, err := btcwallet.EncodeBatch(f.batch)
	require.NoError(t, err)

	f.record = record

	node := &fakeBtcProvider{tip: 1}
	ops, _ := newTestBtcOps(t, node)

	require.NoError(t, ops.SendTx(context.Background(), nil, f.confirmed(t, []int{0, 1, 2}, []int{0, 1, 2})))

	sub, err := ops.store.Get()
	require.NoError(t, err)
	require.Empty(t, sub.CancelRawTx)
}

func TestBitcoinRelayerBalance(t *testing.T) {
	t.Parallel()

	node := &fakeBtcProvider{utxos: []provider.Utxo{{Value: 1_500}, {Value: 2_500}, {Value: 1}}}
	ops, _ := newTestBtcOps(t, node)

	balance, err := ops.GetRelayerBalance(context.Background())
	require.NoError(t, err)

	wei, err := common.SatsToWei(big.NewInt(4_001))
	require.NoError(t, err)
	require.Equal(t, wei, balance)
	require.Equal(t, "bcrt1-test", ops.GetRelayerAddress())

	// AD-1274: cached for the TTL, scantxoutset is slow
	node.utxos = nil

	cached, err := ops.GetRelayerBalance(context.Background())
	require.NoError(t, err)
	require.Equal(t, wei, cached)

	ops.now = func() time.Time { return time.Now().UTC().Add(2 * time.Minute) }

	fresh, err := ops.GetRelayerBalance(context.Background())
	require.NoError(t, err)
	require.Zero(t, fresh.Sign())
}

func TestBitcoinSubmissionStorePersists(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "s.db")

	store, err := NewBitcoinSubmissionStore(path, "btc")
	require.NoError(t, err)

	got, err := store.Get()
	require.NoError(t, err)
	require.Nil(t, got)

	want := &BitcoinSubmission{BatchID: 3, TxID: "aa", Accepted: true, HSubmit: 9, RawTx: []byte{1}, CancelRawTx: []byte{2}}
	require.NoError(t, store.Put(want))
	require.NoError(t, store.Close())

	store, err = NewBitcoinSubmissionStore(path, "btc")
	require.NoError(t, err)

	defer store.Close()

	got, err = store.Get()
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func setupBitcoinRelayerConfig(t *testing.T, nodeURL string, fallbacks ...bitcointx.NodeRPC) core.ChainConfig {
	t.Helper()

	dir := t.TempDir()

	mngr, err := secretsHelper.CreateSecretsManager(&secrets.SecretsManagerConfig{
		Type: secrets.Local,
		Path: filepath.Join(dir, "stp"),
	})
	require.NoError(t, err)

	_, err = bitcointx.GenerateAndStoreRelayerBitcoinKey(mngr, "btc", false)
	require.NoError(t, err)

	cfg := bitcointx.BitcoinChainConfig{
		Network:              "regtest",
		NodeRPC:              bitcointx.NodeRPC{URL: nodeURL, User: "SECRETUSER", Password: "SECRETPASS"},
		FallbackBroadcasters: fallbacks,
		MinFeeForBridging:    big.NewInt(10_000_000_000_000),
		FeeRate:              bitcointx.FeeRate{MaxFeeRateSatPerKvB: 500_000},
		StuckTx:              bitcointx.StuckTx{MaxBoostFeeRateSatPerKvB: 500_000, MaxBoostFeeSats: 100_000},
	}
	cfg.ApplyDefaults()

	raw, err := json.Marshal(cfg)
	require.NoError(t, err)

	return core.ChainConfig{
		ChainID:        "btc",
		ChainType:      "Bitcoin",
		DbsPath:        filepath.Join(dir, "dbs"),
		ChainSpecific:  raw,
		RelayerDataDir: filepath.Join(dir, "stp"),
	}
}

// AD-1274: nodeRpc.allowInsecureHttp reaches the node client of the configured node and of every
// fallback broadcaster; without it the library refuses credentials over plain http to a host that
// is not loopback. The client makes no request when it is built.
func TestBitcoinNodeAllowInsecureHTTPPassedThrough(t *testing.T) {
	t.Parallel()

	private := bitcointx.NodeRPC{URL: "http://10.0.0.5:8332", User: "u", Password: "p", AllowInsecureHTTP: true}

	_, err := newBitcoindProvider(private, "regtest", hclog.NewNullLogger())
	require.NoError(t, err)

	refused := private
	refused.AllowInsecureHTTP = false
	_, err = newBitcoindProvider(refused, "regtest", hclog.NewNullLogger())
	require.ErrorIs(t, err, provider.ErrInvalidConfig)

	// the node and a fallback, both on the private network, through the chain config
	chainConfig := setupBitcoinRelayerConfig(t, "http://127.0.0.1:1")

	var cfg bitcointx.BitcoinChainConfig
	require.NoError(t, json.Unmarshal(chainConfig.ChainSpecific, &cfg))

	cfg.NodeRPC = private
	fallback := private
	fallback.URL = "http://10.0.0.6:8332"
	cfg.FallbackBroadcasters = []bitcointx.NodeRPC{fallback}

	chainConfig.ChainSpecific, err = json.Marshal(cfg)
	require.NoError(t, err)

	ops, err := NewBitcoinChainOperations(chainConfig, hclog.NewNullLogger())
	require.NoError(t, err)
	require.NoError(t, ops.Close())
}

func TestGetChainSpecificOperationsBitcoin(t *testing.T) {
	t.Parallel()

	chainConfig := setupBitcoinRelayerConfig(t, "http://127.0.0.1:1/SECRETPATH")

	ops, err := GetChainSpecificOperations(chainConfig, eth.Chain{}, common.ReactorMode, hclog.NewNullLogger())
	require.NoError(t, err)

	btcOps, ok := ops.(*BitcoinChainOperations)
	require.True(t, ok)

	defer btcOps.store.Close()

	var reporter core.BalanceReporter = btcOps

	require.Contains(t, reporter.GetRelayerAddress(), "bcrt1p")
}

// rpcServer answers every JSON-RPC call by a handler of the method; the id of the request is
// echoed as a node does.
func rpcServer(t *testing.T, handle func(method string) (result any, rpcErr map[string]any, status int)) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}

		_ = json.NewDecoder(r.Body).Decode(&req)

		result, rpcErr, status := handle(req.Method)

		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"result": result, "error": rpcErr, "id": req.ID})
	}))
	t.Cleanup(srv.Close)

	return srv
}

// AD-1274: nothing of the endpoint (path key, user, password) of the node or of a fallback may
// reach an error or a log line, on the tip path and on both broadcast Warn paths.
func TestBitcoinNodeErrorsDoNotLeakTheEndpoint(t *testing.T) {
	t.Parallel()

	secrets := []string{"SECRETPATH", "SECRETUSER", "SECRETPASS", "FBPATH", "FBUSER", "FBPASS"}
	// a node only knows (and echoes) its own credentials
	echo, fbEcho := strings.Join(secrets[:3], " "), strings.Join(secrets[3:], " ")

	primary := rpcServer(t, func(method string) (any, map[string]any, int) {
		if method == "getbestblockhash" {
			return strings.Repeat("ab", 32), nil, http.StatusOK // the tip call is answered
		}

		return nil, map[string]any{"code": -26, "message": "rejected " + echo}, http.StatusInternalServerError
	})
	fallback := rpcServer(t, func(string) (any, map[string]any, int) {
		return nil, map[string]any{"code": -26, "message": "rejected " + fbEcho}, http.StatusInternalServerError
	})

	chainConfig := setupBitcoinRelayerConfig(t, primary.URL+"/SECRETPATH",
		bitcointx.NodeRPC{URL: fallback.URL + "/FBPATH", User: "FBUSER", Password: "FBPASS"})

	logs := &bytes.Buffer{}

	ops, err := NewBitcoinChainOperations(chainConfig, hclog.New(&hclog.LoggerOptions{Output: logs, Level: hclog.Trace}))
	require.NoError(t, err)

	defer ops.Close()

	err = sendBtc(t, ops, newBtcFixture(t))
	require.Error(t, err)
	require.Contains(t, logs.String(), "broadcast failed")

	for _, secret := range secrets {
		require.NotContains(t, err.Error(), secret)
		require.NotContains(t, logs.String(), secret)
	}
}

// AD-1274: the real RPC error of a node that does not know the inputs is mapped by the provider
// to a conflict, and the relayer does not treat it as success.
func TestBitcoinMissingInputsRPCErrorThroughProvider(t *testing.T) {
	t.Parallel()

	node := rpcServer(t, func(method string) (any, map[string]any, int) {
		if method == "sendrawtransaction" {
			return nil, map[string]any{"code": -25, "message": "bad-txns-inputs-missingorspent"},
				http.StatusInternalServerError
		}

		return nil, map[string]any{"code": -1, "message": "no"}, http.StatusInternalServerError
	})

	chainConfig := setupBitcoinRelayerConfig(t, node.URL)

	ops, err := NewBitcoinChainOperations(chainConfig, hclog.NewNullLogger())
	require.NoError(t, err)

	defer ops.Close()

	err = sendBtc(t, ops, newBtcFixture(t))
	require.ErrorIs(t, err, provider.ErrMissingInputs)
	require.ErrorContains(t, err, "conflict")

	sub, err := ops.store.Get()
	require.NoError(t, err)
	require.True(t, sub.Conflict)
	require.False(t, sub.Accepted)
}

// AD-1274: a new batch replaces the record of the previous one, with its own H_submit.
func TestBitcoinSubmissionStoreReplacesDifferentBatch(t *testing.T) {
	t.Parallel()

	store, err := NewBitcoinSubmissionStore(filepath.Join(t.TempDir(), "s.db"), "btc")
	require.NoError(t, err)

	defer store.Close()

	require.NoError(t, store.Put(&BitcoinSubmission{BatchID: 1, TxID: "aa", Accepted: true, HSubmit: 10}))
	require.NoError(t, store.Put(&BitcoinSubmission{BatchID: 2, TxID: "bb", Accepted: true, HSubmit: 20}))

	got, err := store.Get()
	require.NoError(t, err)
	require.Equal(t, uint64(2), got.BatchID)
	require.Equal(t, int64(20), got.HSubmit)

	// the same batch under another txid (re-signed) is a new submission too
	require.NoError(t, store.Put(&BitcoinSubmission{BatchID: 2, TxID: "cc", Accepted: true, HSubmit: 30}))

	got, err = store.Get()
	require.NoError(t, err)
	require.Equal(t, int64(30), got.HSubmit)
}

// AD-1274: a database file that another process holds is an error, not a hang.
func TestBitcoinSubmissionStoreLockedFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "s.db")

	first, err := NewBitcoinSubmissionStore(path, "btc")
	require.NoError(t, err)

	defer first.Close()

	start := time.Now().UTC()
	_, err = NewBitcoinSubmissionStore(path, "btc")
	require.ErrorContains(t, err, "could not open bitcoin relayer db")
	require.Less(t, time.Now().UTC().Sub(start), 10*time.Second)

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestNewBitcoinChainOperationsRequiresDbsPath(t *testing.T) {
	t.Parallel()

	chainConfig := setupBitcoinRelayerConfig(t, "http://127.0.0.1:1")
	chainConfig.DbsPath = ""

	_, err := NewBitcoinChainOperations(chainConfig, hclog.NewNullLogger())
	require.ErrorContains(t, err, "dbsPath")
}

func TestBitcoinChainOperationsClose(t *testing.T) {
	t.Parallel()

	ops, _ := newTestBtcOps(t, &fakeBtcProvider{})

	require.NoError(t, ops.Close())

	_, err := ops.store.Get()
	require.Error(t, err, "the store is closed")
}

// AD-1274: a later attempt never loses the acceptance or the first H_submit of the same tx.
func TestBitcoinSubmissionStoreKeepsAcceptance(t *testing.T) {
	t.Parallel()

	store, err := NewBitcoinSubmissionStore(filepath.Join(t.TempDir(), "s.db"), "btc")
	require.NoError(t, err)

	defer store.Close()

	// a height taken before the acceptance is dropped
	pending := &BitcoinSubmission{BatchID: 1, TxID: "aa", HSubmit: 5, AttemptHeight: 5, Conflict: true}
	require.NoError(t, store.Put(pending))
	require.Zero(t, pending.HSubmit)
	require.False(t, pending.Accepted)

	require.NoError(t, store.Put(&BitcoinSubmission{BatchID: 1, TxID: "aa", Accepted: true, AcceptedBy: 0,
		HSubmit: 10, Conflict: true}))

	later := &BitcoinSubmission{BatchID: 1, TxID: "aa", AttemptHeight: 14, Conflict: true}
	require.NoError(t, store.Put(later))
	require.True(t, later.Accepted, "the merged record is written back")

	got, err := store.Get()
	require.NoError(t, err)
	require.True(t, got.Accepted)
	require.Equal(t, int64(10), got.HSubmit)
	require.Equal(t, int64(14), got.AttemptHeight)
	require.False(t, got.Conflict)

	// a second acceptance does not move the first height
	require.NoError(t, store.Put(&BitcoinSubmission{BatchID: 1, TxID: "aa", Accepted: true, AcceptedBy: 2, HSubmit: 20}))

	got, err = store.Get()
	require.NoError(t, err)
	require.Equal(t, int64(10), got.HSubmit)
	require.Equal(t, 0, got.AcceptedBy)
}

// AD-1274: an all-timeout poll must not forget a conflict: one Error log in total.
func TestBitcoinSendTxConflictSurvivesAnAllTimeoutPoll(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	node := &fakeBtcProvider{tip: 10, broadcast: func(*wire.MsgTx) error { return errMissingInputs }}
	ops, logs := newTestBtcOps(t, node)

	require.Error(t, sendBtc(t, ops, f))

	node.broadcast = func(*wire.MsgTx) error { return errors.New("timeout") }

	require.Error(t, sendBtc(t, ops, f))

	sub, err := ops.store.Get()
	require.NoError(t, err)
	require.True(t, sub.Conflict, "the timeout poll keeps the conflict")

	node.broadcast = func(*wire.MsgTx) error { return errMissingInputs }

	require.Error(t, sendBtc(t, ops, f))
	require.Equal(t, 1, strings.Count(logs.String(), "[ERROR]"))
}

// AD-1274: an unverifiable fallback does not stop the next fallback from being tried.
func TestBitcoinSendTxTriesAllFallbacksBeforeFailing(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	down := func(*wire.MsgTx) error { return errors.New("connection refused") }
	primary := &fakeBtcProvider{tip: 8, broadcast: down}
	fb1 := &fakeBtcProvider{}
	fb2 := &fakeBtcProvider{}
	ops, _ := newTestBtcOps(t, primary, fb1, fb2)

	// the node does not know the tx on the first check and does on the second
	checks := 0
	ops.provider = &statusSeqProvider{fakeBtcProvider: primary, answer: func() provider.TxStatus {
		checks++
		if checks == 1 {
			return provider.TxStatus{}
		}

		return provider.TxStatus{State: provider.TxStateMempool}
	}}

	require.NoError(t, sendBtc(t, ops, f))
	require.Len(t, fb1.sent, 1)
	require.Len(t, fb2.sent, 1)

	sub, err := ops.store.Get()
	require.NoError(t, err)
	require.True(t, sub.Accepted)
	require.Equal(t, 2, sub.AcceptedBy)

	// every fallback unverifiable: an error naming the fallbacks
	ops2, _ := newTestBtcOps(t, &fakeBtcProvider{tip: 8, broadcast: down}, &fakeBtcProvider{}, &fakeBtcProvider{})

	err = sendBtc(t, ops2, f)
	require.ErrorContains(t, err, "fallback broadcaster 1")
	require.ErrorContains(t, err, "fallback broadcaster 2")
}

type statusSeqProvider struct {
	*fakeBtcProvider

	answer func() provider.TxStatus
}

func (p *statusSeqProvider) GetTxStatus(context.Context, chainhash.Hash) (provider.TxStatus, error) {
	return p.answer(), nil
}
