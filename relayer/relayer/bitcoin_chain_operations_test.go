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
	"path/filepath"
	"sync"
	"testing"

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
		})
	}
}

func TestBitcoinSendTxMissingInputsIsLoggedConflict(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	node := &fakeBtcProvider{tip: 5, broadcast: func(*wire.MsgTx) error {
		return fmt.Errorf("sendrawtransaction: bad-txns-inputs-missingorspent: %w", provider.ErrMissingInputs)
	}}
	ops, logs := newTestBtcOps(t, node)

	require.NoError(t, ops.SendTx(context.Background(), nil, f.confirmed(t, []int{0, 1, 2}, []int{0, 1, 2})))
	require.Contains(t, logs.String(), "conflicts with another tx")

	sub, err := ops.store.Get()
	require.NoError(t, err)
	require.True(t, sub.Conflict)
}

func TestBitcoinSendTxBroadcastFailureIsAnError(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)
	node := &fakeBtcProvider{tip: 5, broadcast: func(*wire.MsgTx) error { return errors.New("connection refused") }}
	ops, _ := newTestBtcOps(t, node)

	require.ErrorContains(t, ops.SendTx(context.Background(), nil, f.confirmed(t, []int{0, 1, 2}, []int{0, 1, 2})),
		"connection refused")

	sub, err := ops.store.Get()
	require.NoError(t, err)
	require.Nil(t, sub, "a batch that was not submitted is not recorded")

	node.tipErr = errors.New("node down")

	require.ErrorContains(t, ops.SendTx(context.Background(), nil, f.confirmed(t, []int{0, 1, 2}, []int{0, 1, 2})),
		"failed to get tip")
}

func TestBitcoinSendTxUsesFallbackBroadcasters(t *testing.T) {
	t.Parallel()

	f := newBtcFixture(t)

	t.Run("primary fails, fallback takes it", func(t *testing.T) {
		t.Parallel()

		primary := &fakeBtcProvider{tip: 5, broadcast: func(*wire.MsgTx) error { return errors.New("timeout") }}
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
}

func TestBitcoinSubmissionStorePersists(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "s.db")

	store, err := NewBitcoinSubmissionStore(path, "btc")
	require.NoError(t, err)

	got, err := store.Get()
	require.NoError(t, err)
	require.Nil(t, got)

	want := &BitcoinSubmission{BatchID: 3, TxID: "aa", HSubmit: 9, RawTx: []byte{1}, CancelRawTx: []byte{2}}
	require.NoError(t, store.Put(want))
	require.NoError(t, store.Close())

	store, err = NewBitcoinSubmissionStore(path, "btc")
	require.NoError(t, err)

	defer store.Close()

	got, err = store.Get()
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func setupBitcoinRelayerConfig(t *testing.T, nodeURL string) core.ChainConfig {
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
		Network:           "regtest",
		NodeRPC:           bitcointx.NodeRPC{URL: nodeURL, User: "SECRETUSER", Password: "SECRETPASS"},
		MinFeeForBridging: big.NewInt(10_000_000_000_000),
		FeeRate:           bitcointx.FeeRate{MaxFeeRateSatPerKvB: 500_000},
		StuckTx:           bitcointx.StuckTx{MaxBoostFeeRateSatPerKvB: 500_000, MaxBoostFeeSats: 100_000},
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

func TestBitcoinNodeErrorsDoNotLeakTheEndpoint(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "SECRETPATH SECRETUSER SECRETPASS", http.StatusBadRequest)
	}))
	defer srv.Close()

	chainConfig := setupBitcoinRelayerConfig(t, srv.URL+"/SECRETPATH")

	logs := &bytes.Buffer{}

	ops, err := NewBitcoinChainOperations(chainConfig, hclog.New(&hclog.LoggerOptions{Output: logs, Level: hclog.Trace}))
	require.NoError(t, err)

	defer ops.store.Close()

	f := newBtcFixture(t)

	err = ops.SendTx(context.Background(), nil, f.confirmed(t, []int{0, 1, 2}, []int{0, 1, 2}))
	require.Error(t, err)

	for _, secret := range []string{"SECRETPATH", "SECRETUSER", "SECRETPASS"} {
		require.NotContains(t, err.Error(), secret)
		require.NotContains(t, logs.String(), secret)
	}
}
