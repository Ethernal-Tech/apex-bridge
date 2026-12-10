//go:build integration

package relayer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"
	"path/filepath"
	"testing"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/eth"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/testutil/regtest"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

func fundBtcScript(
	t *testing.T, node *regtest.Node, script *btcwallet.MultiATaprootScript, sats int64,
) (wire.OutPoint, int64) {
	t.Helper()

	addr, err := script.Address(btccommon.NetworkRegtest)
	require.NoError(t, err)

	var txid string

	node.WalletCall(t, "sendtoaddress", &txid, addr, regtest.FormatBTC(sats))
	node.Mine(t, 1)

	var funding struct {
		Hex string `json:"hex"`
	}

	node.WalletCall(t, "gettransaction", &funding, txid)

	raw, err := hex.DecodeString(funding.Hex)
	require.NoError(t, err)

	var tx wire.MsgTx

	require.NoError(t, tx.Deserialize(bytes.NewReader(raw)))

	for i, out := range tx.TxOut {
		if bytes.Equal(out.PkScript, script.PkScript()) {
			hash := tx.TxHash()

			return *wire.NewOutPoint(&hash, uint32(i)), out.Value
		}
	}

	require.FailNow(t, "funding transaction has no output to the script")

	return wire.OutPoint{}, 0
}

type regtestBatch struct {
	decoded               *btcwallet.Batch
	record                []byte
	wallets               []*btcwallet.Wallet
	bridge                *btcwallet.MultiATaprootScript
	fee                   *btcwallet.MultiATaprootScript
	bridgeOut, feeOut     wire.OutPoint
	bridgeValue, feeValue int64
}

func newRegtestFixture(t *testing.T, node *regtest.Node) *regtestBatch {
	t.Helper()

	r := &regtestBatch{wallets: make([]*btcwallet.Wallet, 4)}
	payment := make([]btcwallet.XOnlyPubKey, 4)
	fee := make([]btcwallet.XOnlyPubKey, 4)

	for i := range r.wallets {
		m := sha256.Sum256([]byte(fmt.Sprintf("relayer-it/%d/payment", i)))
		f := sha256.Sum256([]byte(fmt.Sprintf("relayer-it/%d/fee", i)))

		w, err := btcwallet.NewWallet(m[:], f[:])
		require.NoError(t, err)

		r.wallets[i], payment[i], fee[i] = w, w.MultiSig.PublicKey(), w.Fee.PublicKey()
	}

	var err error

	r.bridge, err = btcwallet.NewBridgeMultiATaprootScript(payment)
	require.NoError(t, err)

	r.fee, err = btcwallet.NewBridgeMultiATaprootScript(fee)
	require.NoError(t, err)
	require.Equal(t, 3, r.bridge.K())

	node.Fund(t, node.NewAddress(t), 5_000_000)

	r.bridgeOut, r.bridgeValue = fundBtcScript(t, node, r.bridge, 300_000)
	r.feeOut, r.feeValue = fundBtcScript(t, node, r.fee, 100_000)

	return r
}

// build returns the record of a batch that pays sats to a fresh address of the node.
func (r *regtestBatch) build(t *testing.T, node *regtest.Node, sats int64) {
	t.Helper()

	receiver, err := btcwallet.PkScriptFromAddress(node.NewAddress(t), btccommon.NetworkRegtest)
	require.NoError(t, err)

	tx := wire.NewMsgTx(btcwallet.BatchTxVersion)

	for _, out := range []wire.OutPoint{r.bridgeOut, r.feeOut} {
		in := wire.NewTxIn(&out, nil, nil)
		in.Sequence = 0xfffffffd

		tx.AddTxIn(in)
	}

	tx.AddTxOut(wire.NewTxOut(sats, receiver))
	tx.AddTxOut(wire.NewTxOut(298_000-sats, r.bridge.PkScript()))
	tx.AddTxOut(wire.NewTxOut(97_000, r.fee.PkScript()))

	cancel := wire.NewMsgTx(btcwallet.BatchTxVersion)
	cancelIn := wire.NewTxIn(&r.feeOut, nil, nil)
	cancelIn.Sequence = 0xfffffffd

	cancel.AddTxIn(cancelIn)
	cancel.AddTxOut(wire.NewTxOut(98_000, r.fee.PkScript()))

	cancel.LockTime = uint32(node.BlockCount(t))

	batch := &btcwallet.Batch{
		Tx:      tx,
		Amounts: []int64{r.bridgeValue, r.feeValue},
		Groups:  []btcwallet.InputGroup{btcwallet.GroupBridging, btcwallet.GroupFee},
		Bridge:  r.bridge,
		Fee:     r.fee,
		Cancel:  cancel,
	}

	r.record, err = btcwallet.EncodeBatch(batch)
	require.NoError(t, err)

	r.decoded, err = btcwallet.DecodeBatch(r.record)
	require.NoError(t, err)
}

// confirmed returns the confirmed batch with the votes of the given validators, in that order.
func (r *regtestBatch) confirmed(t *testing.T, id uint64, voters ...int) *eth.ConfirmedBatch {
	t.Helper()

	cb := &eth.ConfirmedBatch{ID: id, RawTransaction: r.record, Bitmap: big.NewInt(0b0111)}

	for _, i := range voters {
		p, f, err := btcwallet.CreateTxWitness(r.decoded, r.wallets[i])
		require.NoError(t, err)

		rawP, err := p.Encode()
		require.NoError(t, err)

		rawF, err := f.Encode()
		require.NoError(t, err)

		cb.Signatures = append(cb.Signatures, rawP)
		cb.FeeSignatures = append(cb.FeeSignatures, rawF)
	}

	return cb
}

func newRegtestOps(t *testing.T, node *regtest.Node) (*BitcoinChainOperations, *provider.BitcoindClient) {
	t.Helper()

	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		URL:      node.RPCURL,
		User:     node.RPCUser,
		Password: node.RPCPassword,
		Network:  btccommon.NetworkRegtest,
	})
	require.NoError(t, err)

	store, err := NewBitcoinSubmissionStore(filepath.Join(t.TempDir(), "relayer.db"), "btc")
	require.NoError(t, err)

	t.Cleanup(func() { _ = store.Close() })

	return &BitcoinChainOperations{
		chainID:  "btc",
		provider: client,
		store:    store,
		assemble: btcwallet.AssembleTxWitnessesWithReport,
		logger:   hclog.NewNullLogger(),
		now:      time.Now,
	}, client
}

// TestIntegrationBitcoinRelayerConfirmsBatchSignedByThreeOfFour assembles a batch that 3 of 4
// validators signed (the votes in a different order than the key order), submits it through the
// relayer to a regtest node and checks that it is mined.
func TestIntegrationBitcoinRelayerConfirmsBatchSignedByThreeOfFour(t *testing.T) {
	node := regtest.Start(t)
	r := newRegtestFixture(t, node)
	r.build(t, node, 250_000)

	// validators 3, 0 and 2 voted, in that order; validator 1 did not
	cb := r.confirmed(t, 1, 3, 0, 2)
	ops, client := newRegtestOps(t, node)
	ctx := context.Background()

	require.NoError(t, ops.SendTx(ctx, nil, cb))
	// a second submission of the same tx is "already known", not an error
	require.NoError(t, ops.SendTx(ctx, nil, cb))

	sub, err := ops.store.Get()
	require.NoError(t, err)
	require.Equal(t, r.decoded.TxHash().String(), sub.TxID)
	require.Equal(t, node.BlockCount(t), sub.HSubmit)
	require.True(t, sub.Accepted)

	node.Mine(t, 1)

	status, err := client.GetTxStatus(ctx, r.decoded.TxHash())
	require.NoError(t, err)
	require.Equal(t, provider.TxStateConfirmed, status.State)

	// after it is mined, a further submission is "already in chain"
	require.NoError(t, ops.SendTx(ctx, nil, cb))
}

// AD-1274: when another transaction already spent the inputs of the batch, the real node's
// answer ("bad-txns-inputs-missingorspent", mapped by the provider) is an error, the batch is not
// marked submitted, and the conflict is stored.
func TestIntegrationBitcoinRelayerInputsSpentIsAnError(t *testing.T) {
	node := regtest.Start(t)
	r := newRegtestFixture(t, node)
	ctx := context.Background()
	ops, client := newRegtestOps(t, node)

	// a different batch spends the same inputs and is mined first
	r.build(t, node, 200_000)
	require.NoError(t, ops.SendTx(ctx, nil, r.confirmed(t, 1, 0, 1, 2)))
	node.Mine(t, 1)

	status, err := client.GetTxStatus(ctx, r.decoded.TxHash())
	require.NoError(t, err)
	require.Equal(t, provider.TxStateConfirmed, status.State)

	// the batch the relayer is asked to submit now pays another receiver from the same inputs
	r.build(t, node, 210_000)

	err = ops.SendTx(ctx, nil, r.confirmed(t, 2, 0, 1, 2))
	require.ErrorIs(t, err, provider.ErrMissingInputs)

	sub, err := ops.store.Get()
	require.NoError(t, err)
	require.Equal(t, uint64(2), sub.BatchID)
	require.True(t, sub.Conflict)
	require.False(t, sub.Accepted)
}
