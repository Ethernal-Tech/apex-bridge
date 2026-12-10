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

// TestIntegrationBitcoinRelayerConfirmsBatchSignedByThreeOfFour assembles a batch that 3 of 4
// validators signed (the votes in a different order than the key order), submits it through the
// relayer to a regtest node and checks that it is mined.
func TestIntegrationBitcoinRelayerConfirmsBatchSignedByThreeOfFour(t *testing.T) {
	node := regtest.Start(t)

	wallets := make([]*btcwallet.Wallet, 4)
	payment := make([]btcwallet.XOnlyPubKey, 4)
	fee := make([]btcwallet.XOnlyPubKey, 4)

	for i := range wallets {
		m := sha256.Sum256([]byte(fmt.Sprintf("relayer-it/%d/payment", i)))
		f := sha256.Sum256([]byte(fmt.Sprintf("relayer-it/%d/fee", i)))

		w, err := btcwallet.NewWallet(m[:], f[:])
		require.NoError(t, err)

		wallets[i], payment[i], fee[i] = w, w.MultiSig.PublicKey(), w.Fee.PublicKey()
	}

	bridge, err := btcwallet.NewBridgeMultiATaprootScript(payment)
	require.NoError(t, err)

	feeScript, err := btcwallet.NewBridgeMultiATaprootScript(fee)
	require.NoError(t, err)
	require.Equal(t, 3, bridge.K())

	node.Fund(t, node.NewAddress(t), 5_000_000)

	bridgeOut, bridgeValue := fundBtcScript(t, node, bridge, 300_000)
	feeOut, feeValue := fundBtcScript(t, node, feeScript, 100_000)

	receiver, err := btcwallet.PkScriptFromAddress(node.NewAddress(t), btccommon.NetworkRegtest)
	require.NoError(t, err)

	tx := wire.NewMsgTx(btcwallet.BatchTxVersion)

	for _, out := range []wire.OutPoint{bridgeOut, feeOut} {
		in := wire.NewTxIn(&out, nil, nil)
		in.Sequence = 0xfffffffd

		tx.AddTxIn(in)
	}

	tx.AddTxOut(wire.NewTxOut(250_000, receiver))
	tx.AddTxOut(wire.NewTxOut(48_000, bridge.PkScript()))
	tx.AddTxOut(wire.NewTxOut(97_000, feeScript.PkScript()))

	cancel := wire.NewMsgTx(btcwallet.BatchTxVersion)
	cancelIn := wire.NewTxIn(&feeOut, nil, nil)
	cancelIn.Sequence = 0xfffffffd

	cancel.AddTxIn(cancelIn)
	cancel.AddTxOut(wire.NewTxOut(98_000, feeScript.PkScript()))

	cancel.LockTime = uint32(node.BlockCount(t))

	batch := &btcwallet.Batch{
		Tx:      tx,
		Amounts: []int64{bridgeValue, feeValue},
		Groups:  []btcwallet.InputGroup{btcwallet.GroupBridging, btcwallet.GroupFee},
		Bridge:  bridge,
		Fee:     feeScript,
		Cancel:  cancel,
	}

	record, err := btcwallet.EncodeBatch(batch)
	require.NoError(t, err)

	decoded, err := btcwallet.DecodeBatch(record)
	require.NoError(t, err)

	cb := &eth.ConfirmedBatch{ID: 1, RawTransaction: record, Bitmap: big.NewInt(0b0111)}

	// validators 3, 0 and 2 voted, in that order; validator 1 did not
	for _, i := range []int{3, 0, 2} {
		p, f, err := btcwallet.CreateTxWitness(decoded, wallets[i])
		require.NoError(t, err)

		rawP, err := p.Encode()
		require.NoError(t, err)

		rawF, err := f.Encode()
		require.NoError(t, err)

		cb.Signatures = append(cb.Signatures, rawP)
		cb.FeeSignatures = append(cb.FeeSignatures, rawF)
	}

	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		URL:      node.RPCURL,
		User:     node.RPCUser,
		Password: node.RPCPassword,
		Network:  btccommon.NetworkRegtest,
	})
	require.NoError(t, err)

	store, err := NewBitcoinSubmissionStore(filepath.Join(t.TempDir(), "relayer.db"), "btc")
	require.NoError(t, err)

	defer store.Close()

	ops := &BitcoinChainOperations{
		chainID:  "btc",
		provider: client,
		store:    store,
		assemble: btcwallet.AssembleTxWitnessesWithReport,
		logger:   hclog.NewNullLogger(),
	}

	ctx := context.Background()

	require.NoError(t, ops.SendTx(ctx, nil, cb))
	// a second submission of the same tx is "already known", not an error
	require.NoError(t, ops.SendTx(ctx, nil, cb))

	sub, err := store.Get()
	require.NoError(t, err)
	require.Equal(t, decoded.TxHash().String(), sub.TxID)
	require.Equal(t, node.BlockCount(t), sub.HSubmit)

	node.Mine(t, 1)

	status, err := client.GetTxStatus(ctx, decoded.TxHash())
	require.NoError(t, err)
	require.Equal(t, provider.TxStateConfirmed, status.State)

	// after it is mined, a further submission is "already in chain"
	require.NoError(t, ops.SendTx(ctx, nil, cb))
}
