//go:build integration

package batcher

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/batcher/core"
	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	indexerbbolt "github.com/Ethernal-Tech/bitcoin-infrastructure/indexer/db/bbolt"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/testutil/regtest"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/Ethernal-Tech/cardano-infrastructure/secrets"
	secretsHelper "github.com/Ethernal-Tech/cardano-infrastructure/secrets/helper"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Run with: BITCOIND_BINARY=/path/to/bitcoind go test -tags "testenv integration" -run Integration ./batcher/batcher/

type regtestAccept struct {
	Txid         string `json:"txid"`
	Allowed      bool   `json:"allowed"`
	VSize        int64  `json:"vsize"`
	RejectReason string `json:"reject-reason"`
	Fees         struct {
		Base json.Number `json:"base"`
	} `json:"fees"`
}

func testMempoolAccept(t *testing.T, node *regtest.Node, tx *wire.MsgTx) regtestAccept {
	t.Helper()

	var buf bytes.Buffer

	require.NoError(t, tx.Serialize(&buf))

	var res []regtestAccept

	node.Call(t, "testmempoolaccept", &res, []string{hex.EncodeToString(buf.Bytes())})
	require.Len(t, res, 1)

	return res[0]
}

func waitBtcIndexed(t *testing.T, node *regtest.Node, db *indexerbbolt.BBoltDatabase) {
	t.Helper()

	want := node.BlockCount(t)

	require.Eventually(t, func() bool {
		point, err := db.GetLatestConfirmedPoint()
		if err != nil || point == nil || point.Height != want {
			return false
		}

		tip, err := db.GetFeeTip()

		return err == nil && tip != nil && tip.Height == want
	}, 60*time.Second, 20*time.Millisecond, "the indexer never reached height %d", want)
}

// mineToActiveTip mines until the tip is at the offset 2 of a rounding window of 6 blocks and at
// least minTip, then waits for the indexer.
func mineToActiveTip(t *testing.T, node *regtest.Node, db *indexerbbolt.BBoltDatabase, minTip int64) {
	t.Helper()

	tip := node.BlockCount(t)
	target := max(tip, minTip)

	for target%6 != 2 {
		target++
	}

	if target > tip {
		node.Mine(t, int(target-tip))
	}

	waitBtcIndexed(t, node, db)
}

type regtestFixture struct {
	t        *testing.T
	node     *regtest.Node
	data     []eth.ValidatorChainData
	scripts  *bitcointx.BridgeScripts
	secrets  []secrets.SecretsManager
	db       *indexerbbolt.BBoltDatabase
	rawCfg   []byte
	bridgeAd string
	feeAd    string
}

// newRegtestFixture starts a node, funds the bridging address with one coin per value and the fee
// address with two, and runs the indexer of the validators (one database is enough: they only read it).
func newRegtestFixture(t *testing.T, maxInputs int, bridgeCoins []int64) *regtestFixture {
	t.Helper()

	node := regtest.StartLocal(t)
	f := &regtestFixture{t: t, node: node}

	// the bridge: 4 validators, 3-of-4
	for i := range 4 {
		w, err := btcwallet.GenerateWallet()
		require.NoError(t, err)

		mngr, err := secretsHelper.CreateSecretsManager(&secrets.SecretsManagerConfig{
			Path: filepath.Join(t.TempDir(), "secrets"), Type: secrets.Local,
		})
		require.NoError(t, err)
		require.NoError(t, btcwallet.StoreWallet(mngr, btcTestChainID, w), "validator %d", i)

		f.secrets = append(f.secrets, mngr)
		f.data = append(f.data, eth.ValidatorChainData{Key: [4]*big.Int{
			new(big.Int).SetBytes(w.MultiSig.PublicKey().Bytes()),
			new(big.Int).SetBytes(w.Fee.PublicKey().Bytes()),
			big.NewInt(0), big.NewInt(0),
		}})
	}

	var err error

	f.scripts, err = bitcointx.DeriveBridgeScripts(f.data)
	require.NoError(t, err)

	f.bridgeAd, f.feeAd, err = f.scripts.Addresses(btccommon.NetworkRegtest)
	require.NoError(t, err)

	// the funder needs mature coins first (this mines 101 blocks)
	node.Fund(t, node.NewAddress(t), 10_000)

	startHeight := node.BlockCount(t) + 1

	for _, v := range bridgeCoins {
		node.Send(t, f.bridgeAd, v)
	}

	for range 2 {
		node.Send(t, f.feeAd, 200_000)
	}

	node.Mine(t, 1)

	fundedAt := node.BlockCount(t)

	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		Network: btccommon.NetworkRegtest, URL: node.RPCURL, User: node.RPCUser, Password: node.RPCPassword,
		Retry: provider.RetryConfig{RetryCount: 2},
	})
	require.NoError(t, err)

	f.db, err = indexerbbolt.NewDatabase(filepath.Join(t.TempDir(), "indexer.db"))
	require.NoError(t, err)

	idx, err := indexer.NewBlockIndexer(indexer.BlockIndexerConfig{
		Network:                btccommon.NetworkRegtest,
		ConfirmationBlockCount: 1,
		AddressesOfInterest:    []string{f.bridgeAd, f.feeAd},
		StartHeight:            startHeight,
	}, f.db, nil, hclog.NewNullLogger())
	require.NoError(t, err)

	syncer := indexer.NewBlockSyncer(client, idx, indexer.BlockSyncerConfig{PollInterval: 20 * time.Millisecond},
		nil, hclog.NewNullLogger())
	require.NoError(t, syncer.Sync())
	t.Cleanup(func() {
		_ = syncer.Close()
		_ = f.db.Close()
	})

	// the tip at the offset 2 of its window, a few blocks above the funding
	mineToActiveTip(t, node, f.db, fundedAt+3)

	minFee, err := common.SatsToWei(big.NewInt(1000))
	require.NoError(t, err)

	cfg := bitcointx.BitcoinChainConfig{
		Network:                string(btccommon.NetworkRegtest),
		ConfirmationBlockCount: 1,
		MaxInputsPerBatch:      maxInputs,
		MinFeeForBridging:      minFee,
		NodeRPC:                bitcointx.NodeRPC{URL: node.RPCURL, User: node.RPCUser, Password: node.RPCPassword},
		FeeRate:                bitcointx.FeeRate{MaxFeeRateSatPerKvB: 1_000_000},
		StuckTx:                bitcointx.StuckTx{MaxBoostFeeRateSatPerKvB: 1_000_000, MaxBoostFeeSats: 100_000},
	}

	f.rawCfg, err = cfg.Serialize()
	require.NoError(t, err)

	return f
}

// round is what the validators do for one batch: the first three each build the record from the
// indexer's view (they must agree byte for byte), sign it, and the witnesses are assembled into b and
// cancel_b as the relayer does.
func (f *regtestFixture) round(
	last *eth.ConfirmedBatch, txs []eth.ConfirmedTransaction, id uint64,
) (*core.GeneratedBatchTxData, *btcwallet.Batch, *wire.MsgTx, *wire.MsgTx) {
	f.t.Helper()

	var (
		generated  *core.GeneratedBatchTxData
		witnesses  []*btcwallet.BitcoinKeyWitness
		firstBytes []byte
	)

	for i := range 3 {
		bridge := &eth.BridgeSmartContractMock{}
		bridge.On("GetValidatorsChainData", mock.Anything, btcTestChainID).Return(f.data, nil)

		if last == nil {
			last = &eth.ConfirmedBatch{}
		}

		bridge.On("GetConfirmedBatch", mock.Anything, btcTestChainID).Return(last, nil)

		ops, err := NewBitcoinChainOperations(f.rawCfg, nil, f.db, f.secrets[i], btcTestChainID, bridge,
			hclog.NewNullLogger())
		require.NoError(f.t, err)

		generated = mustGenerate(f.t, ops, txs, id)

		if firstBytes == nil {
			firstBytes = generated.TxRaw
		}

		require.Equal(f.t, firstBytes, generated.TxRaw, "validators agree byte for byte")

		sigs, err := ops.SignBatchTransaction(generated)
		require.NoError(f.t, err)

		for _, raw := range [][]byte{sigs.Multisig, sigs.Fee} {
			w, err := btcwallet.DecodeBitcoinKeyWitness(raw)
			require.NoError(f.t, err)

			witnesses = append(witnesses, w)
		}
	}

	batch, err := btcwallet.DecodeBatch(generated.TxRaw)
	require.NoError(f.t, err)

	signed, err := btcwallet.AssembleTxWitnesses(batch, witnesses)
	require.NoError(f.t, err)

	cancel, err := btcwallet.AssembleCancelWitnesses(batch, witnesses)
	require.NoError(f.t, err)

	return generated, batch, signed, cancel
}

// acceptBatch checks what the node says of b and of cancel_b: b is accepted with the vsize and the fee
// the batcher computed; cancel_b is not final before its lock time and accepted after it.
func (f *regtestFixture) acceptBatch(batch *btcwallet.Batch, signed, cancel *wire.MsgTx) {
	f.t.Helper()

	accept := testMempoolAccept(f.t, f.node, signed)
	require.True(f.t, accept.Allowed, "b: %s", accept.RejectReason)

	predictedVSize, _, err := batch.SignedVSize()
	require.NoError(f.t, err)
	require.EqualValues(f.t, predictedVSize, accept.VSize, "the vsize the fee was computed on is the real one")

	fee, _, err := txbuilder.Fees(batch)
	require.NoError(f.t, err)
	require.Equal(f.t, regtest.FormatBTC(fee), accept.Fees.Base.String())

	early := testMempoolAccept(f.t, f.node, cancel)
	require.False(f.t, early.Allowed)
	require.Contains(f.t, early.RejectReason, "non-final")

	f.node.Mine(f.t, int(cancel.LockTime)-int(f.node.BlockCount(f.t)))

	late := testMempoolAccept(f.t, f.node, cancel)
	require.True(f.t, late.Allowed, "cancel_b once its lock time is reached: %s", late.RejectReason)
}

// confirm broadcasts b, mines it, waits for the indexer and moves the tip to an active height.
func (f *regtestFixture) confirm(signed *wire.MsgTx, wantTxHash string) int64 {
	f.t.Helper()

	var sent string

	f.node.Call(f.t, "sendrawtransaction", &sent, hexOf(f.t, signed))
	require.Equal(f.t, wantTxHash, sent)

	f.node.Mine(f.t, 1)
	waitBtcIndexed(f.t, f.node, f.db)

	tx, err := f.db.GetTx(signed.TxHash())
	require.NoError(f.t, err, "the indexer saw b")

	mineToActiveTip(f.t, f.node, f.db, tx.Height+3)

	return tx.Height
}

// The batcher builds a batch from the UTXOs its indexer saw on a real node, and the node accepts the
// batch signed by a quorum of validators: b immediately, cancel_b once its lock time is reached.
// The next batch (built after b confirmed) spends the change of b and is accepted too.
func TestIntegrationBitcoinBatchAcceptedByNode(t *testing.T) {
	f := newRegtestFixture(t, 0, []int64{1_000_000, 1_000_000, 1_000_000, 1_000_000})

	receiverA, receiverB := f.node.NewAddress(t), f.node.NewAddress(t)
	txs := []eth.ConfirmedTransaction{
		btcTx(1, common.BridgingConfirmedTxType, btcRecv(receiverA, 300_000), btcRecv(common.EthZeroAddr, 2_000)),
		btcTx(2, common.BridgingConfirmedTxType, btcRecv(receiverB, 150_000)),
	}

	first, batch, signed, cancel := f.round(nil, txs, 1)
	f.acceptBatch(batch, signed, cancel)

	height := f.confirm(signed, first.TxHash)

	next, nextBatch, nextSigned, _ := f.round(&eth.ConfirmedBatch{ID: 1, RawTransaction: first.TxRaw}, txs[1:], 2)
	require.GreaterOrEqual(t, int64(nextBatch.Tx.LockTime), height, "H is not below the block of the previous batch")

	feeChange := wire.OutPoint{}

	for i, out := range batch.Tx.TxOut {
		if bytes.Equal(out.PkScript, f.scripts.Fee.PkScript()) {
			feeChange = wire.OutPoint{Hash: signed.TxHash(), Index: uint32(i)}
		}
	}

	require.True(t, spendsOutpoint(nextBatch, feeChange), "batch 2 spends the fee change of batch 1 (ADR-6)")

	spentByB := map[wire.OutPoint]bool{}
	for _, in := range batch.Tx.TxIn {
		spentByB[in.PreviousOutPoint] = true
	}

	for _, in := range nextBatch.Tx.TxIn {
		if in.PreviousOutPoint != feeChange {
			require.False(t, spentByB[in.PreviousOutPoint], "an input of the previous batch is spent again")
		}
	}

	accept := testMempoolAccept(t, f.node, nextSigned)
	require.True(t, accept.Allowed, "the second batch: %s", accept.RejectReason)
	require.Equal(t, next.TxHash, nextSigned.TxHash().String())
}

// AD-1306: the chain settles batch 1 with a version of it signed by the fee keys that pays other receivers
// (a foreign spend of F, the oracle fails the batch). The batcher recovers: batch 2 is built by every
// validator the same way, spends the oldest fee coin as of the settlement (not the fee change of the foreign
// tx), and the node accepts it.
func TestIntegrationBitcoinBatchAfterForeignSettlement(t *testing.T) {
	f := newRegtestFixture(t, 0, []int64{1_000_000, 1_000_000, 1_000_000, 1_000_000})

	recorded := []eth.ConfirmedTransaction{
		btcTx(1, common.BridgingConfirmedTxType, btcRecv(f.node.NewAddress(t), 300_000)),
	}
	other := []eth.ConfirmedTransaction{
		btcTx(7, common.BridgingConfirmedTxType, btcRecv(f.node.NewAddress(t), 250_000)),
	}
	next := []eth.ConfirmedTransaction{
		btcTx(2, common.BridgingConfirmedTxType, btcRecv(f.node.NewAddress(t), 150_000)),
	}

	// what Blade confirmed, and what the chain mines instead: the same required fee input F, other receivers
	first, _, _, _ := f.round(nil, recorded, 1) //nolint:dogsled
	foreign, _, foreignSigned, _ := f.round(nil, other, 1)
	require.NotEqual(t, first.TxHash, foreign.TxHash)

	height := f.confirm(foreignSigned, foreign.TxHash)

	// the coins of the fee address as of the settlement: the change of the foreign tx and the one it left
	utxos, err := f.db.GetUTXOsByAddress(f.feeAd, height)
	require.NoError(t, err)

	var left *wire.OutPoint

	for _, u := range utxos {
		if u.TxID != foreignSigned.TxHash() {
			left = &wire.OutPoint{Hash: u.TxID, Index: u.Vout}
		}
	}

	require.NotNil(t, left, "a fee coin the foreign tx did not spend")

	_, nextBatch, nextSigned, _ := f.round(&eth.ConfirmedBatch{ID: 1, RawTransaction: first.TxRaw}, next, 2)
	require.True(t, spendsOutpoint(nextBatch, *left), "batch 2 spends the oldest fee coin as of the settlement")

	change := f.feeChangeOf(foreignSigned)
	require.False(t, spendsOutpoint(nextBatch, change) && !spendsOutpoint(nextBatch, *left),
		"the fee change of a foreign spend is not F")

	accept := testMempoolAccept(t, f.node, nextSigned)
	require.True(t, accept.Allowed, "batch 2 after the foreign settlement: %s", accept.RejectReason)
}

func (f *regtestFixture) feeChangeOf(tx *wire.MsgTx) wire.OutPoint {
	f.t.Helper()

	for i, out := range tx.TxOut {
		if bytes.Equal(out.PkScript, f.scripts.Fee.PkScript()) {
			return wire.OutPoint{Hash: tx.TxHash(), Index: uint32(i)}
		}
	}

	require.FailNow(f.t, "no fee output")

	return wire.OutPoint{}
}

// A payout that needs more coins than one batch may spend is preceded by a consolidation batch: it
// merges the largest bridging coins into one, the node accepts it like any batch (b, and cancel_b after
// its lock time), and once it has confirmed the payout is built over the merged coin.
func TestIntegrationBitcoinConsolidationThenPayout(t *testing.T) {
	// at most two bridging inputs per batch; four coins of 500,000 sat
	f := newRegtestFixture(t, 2, []int64{500_000, 500_000, 500_000, 500_000})

	receiver := f.node.NewAddress(t)
	payout := []eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType, btcRecv(receiver, 1_200_000))}

	// three coins are needed: more than the cap, so batch 1 is a consolidation of the two largest
	first, batch, signed, cancel := f.round(nil, payout, 1)
	require.Equal(t, eth.BatchTypeConsolidation, first.BatchType)
	require.Equal(t, 2, countGroup(batch, btcwallet.GroupBridging))
	require.Equal(t, f.scripts.Bridge.PkScript(), batch.Tx.TxOut[0].PkScript, "one output: the merged coin")

	f.acceptBatch(batch, signed, cancel)
	f.confirm(signed, first.TxHash)

	// the payout of the same transactions now fits two inputs (the merged 1,000,000 and one of 500,000)
	next, nextBatch, nextSigned, _ := f.round(&eth.ConfirmedBatch{ID: 1, RawTransaction: first.TxRaw}, payout, 2)
	require.Equal(t, eth.BatchTypeNormal, next.BatchType)
	require.Equal(t, 2, countGroup(nextBatch, btcwallet.GroupBridging))

	merged := wire.OutPoint{Hash: signed.TxHash(), Index: 0}
	require.True(t, spendsOutpoint(nextBatch, merged), "the payout spends the merged coin")

	accept := testMempoolAccept(t, f.node, nextSigned)
	require.True(t, accept.Allowed, "the payout over the merged coin: %s", accept.RejectReason)
}

func hexOf(t *testing.T, tx *wire.MsgTx) string {
	t.Helper()

	var buf bytes.Buffer

	require.NoError(t, tx.Serialize(&buf))

	return hex.EncodeToString(buf.Bytes())
}

// AD-1305: coinbase outputs paid to the bridging address are not spent until they are mature. A spend
// under 100 confirmations is rejected by the node and would stall the batch and its cancel.
func TestIntegrationBitcoinImmatureCoinbaseIsNotSpent(t *testing.T) {
	f := newRegtestFixture(t, 0, []int64{300_000})

	// a block whose coinbase pays the bridging address: 50 BTC, immature for the next 100 blocks
	f.node.MineTo(t, f.bridgeAd, 1)

	coinbaseHeight := f.node.BlockCount(t)
	mineToActiveTip(t, f.node, f.db, coinbaseHeight+3)

	receiver := f.node.NewAddress(t)
	small := []eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType, btcRecv(receiver, 100_000))}
	big := []eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType, btcRecv(receiver, 1_000_000))}

	// the payout that the immature coin alone could fund cannot be built: that coin is not offered
	bridge := &eth.BridgeSmartContractMock{}
	bridge.On("GetValidatorsChainData", mock.Anything, btcTestChainID).Return(f.data, nil)
	bridge.On("GetConfirmedBatch", mock.Anything, btcTestChainID).Return(&eth.ConfirmedBatch{}, nil)

	ops, err := NewBitcoinChainOperations(f.rawCfg, nil, f.db, f.secrets[0], btcTestChainID, bridge, hclog.NewNullLogger())
	require.NoError(t, err)

	_, err = ops.GenerateBatchTransaction(context.Background(), btcTestChainID, big, 1)
	require.ErrorIs(t, err, txbuilder.ErrInsufficientFunds)

	// a payout of the regular coin is built, does not touch the coinbase coin, and the node accepts it
	_, batch, signed, _ := f.round(nil, small, 1)

	cbTx := f.coinbaseTxIDs(coinbaseHeight)
	for _, in := range batch.Tx.TxIn {
		require.NotContains(t, cbTx, in.PreviousOutPoint.Hash.String(), "an immature coinbase output is spent")
	}

	accept := testMempoolAccept(t, f.node, signed)
	require.True(t, accept.Allowed, "%s", accept.RejectReason)

	// once the coin is mature the same payout is built over it, and the node accepts that too
	mineToActiveTip(t, f.node, f.db, coinbaseHeight+104)

	_, batch, signed, _ = f.round(nil, big, 1)

	spent := false

	for _, in := range batch.Tx.TxIn {
		spent = spent || slices.Contains(cbTx, in.PreviousOutPoint.Hash.String())
	}

	require.True(t, spent, "the mature coinbase output is spent")

	accept = testMempoolAccept(t, f.node, signed)
	require.True(t, accept.Allowed, "mature coinbase spend: %s", accept.RejectReason)
}

// coinbaseTxIDs returns the txid of the coinbase transaction of the block at the height.
func (f *regtestFixture) coinbaseTxIDs(height int64) []string {
	f.t.Helper()

	var hash string

	f.node.Call(f.t, "getblockhash", &hash, height)

	var block struct {
		Tx []string `json:"tx"`
	}

	f.node.Call(f.t, "getblock", &block, hash, 1)
	require.NotEmpty(f.t, block.Tx)

	return block.Tx[:1]
}
