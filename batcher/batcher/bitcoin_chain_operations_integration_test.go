//go:build integration

package batcher

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"path/filepath"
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

// The batcher builds a batch from the UTXOs its indexer saw on a real node, and the node accepts the
// batch signed by a quorum of validators: b immediately, cancel_b once its lock time is reached.
// The next batch (built after b confirmed) spends the change of b and is accepted too.
func TestIntegrationBitcoinBatchAcceptedByNode(t *testing.T) {
	node := regtest.StartLocal(t)

	// the bridge: 4 validators, 3-of-4
	data := make([]eth.ValidatorChainData, 0, 4)
	wallets := make([]*btcwallet.Wallet, 0, 4)
	secretsMngrs := make([]secrets.SecretsManager, 0, 4)

	for i := range 4 {
		w, err := btcwallet.GenerateWallet()
		require.NoError(t, err)

		mngr, err := secretsHelper.CreateSecretsManager(&secrets.SecretsManagerConfig{
			Path: filepath.Join(t.TempDir(), "secrets"), Type: secrets.Local,
		})
		require.NoError(t, err)
		require.NoError(t, btcwallet.StoreWallet(mngr, btcTestChainID, w), "validator %d", i)

		wallets = append(wallets, w)
		secretsMngrs = append(secretsMngrs, mngr)
		data = append(data, eth.ValidatorChainData{Key: [4]*big.Int{
			new(big.Int).SetBytes(w.MultiSig.PublicKey().Bytes()),
			new(big.Int).SetBytes(w.Fee.PublicKey().Bytes()),
			big.NewInt(0), big.NewInt(0),
		}})
	}

	scripts, err := bitcointx.DeriveBridgeScripts(data)
	require.NoError(t, err)

	bridgeAddr, feeAddr, err := scripts.Addresses(btccommon.NetworkRegtest)
	require.NoError(t, err)

	// the funder needs mature coins first (this mines 101 blocks)
	node.Fund(t, node.NewAddress(t), 10_000)

	startHeight := node.BlockCount(t) + 1

	for range 4 {
		node.Send(t, bridgeAddr, 1_000_000)
	}

	for range 2 {
		node.Send(t, feeAddr, 200_000)
	}

	node.Mine(t, 1)

	fundedAt := node.BlockCount(t)

	// the indexer of the validators (one database is enough: they only read it)
	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		Network: btccommon.NetworkRegtest, URL: node.RPCURL, User: node.RPCUser, Password: node.RPCPassword,
		Retry: provider.RetryConfig{RetryCount: 2},
	})
	require.NoError(t, err)

	db, err := indexerbbolt.NewDatabase(filepath.Join(t.TempDir(), "indexer.db"))
	require.NoError(t, err)

	idx, err := indexer.NewBlockIndexer(indexer.BlockIndexerConfig{
		Network:                btccommon.NetworkRegtest,
		ConfirmationBlockCount: 1,
		AddressesOfInterest:    []string{bridgeAddr, feeAddr},
		StartHeight:            startHeight,
	}, db, nil, hclog.NewNullLogger())
	require.NoError(t, err)

	syncer := indexer.NewBlockSyncer(client, idx, indexer.BlockSyncerConfig{PollInterval: 20 * time.Millisecond},
		nil, hclog.NewNullLogger())
	require.NoError(t, syncer.Sync())
	t.Cleanup(func() {
		_ = syncer.Close()
		_ = db.Close()
	})

	// the tip at the offset 2 of its window, a few blocks above the funding
	mineToActiveTip(t, node, db, fundedAt+3)

	minFee, err := common.SatsToWei(big.NewInt(1000))
	require.NoError(t, err)

	cfg := bitcointx.BitcoinChainConfig{
		Network:                string(btccommon.NetworkRegtest),
		ConfirmationBlockCount: 1,
		MinFeeForBridging:      minFee,
		NodeRPC:                bitcointx.NodeRPC{URL: node.RPCURL, User: node.RPCUser, Password: node.RPCPassword},
		FeeRate:                bitcointx.FeeRate{MaxFeeRateSatPerKvB: 1_000_000},
		StuckTx:                bitcointx.StuckTx{MaxBoostFeeRateSatPerKvB: 1_000_000, MaxBoostFeeSats: 100_000},
	}

	rawCfg, err := cfg.Serialize()
	require.NoError(t, err)

	newOps := func(i int, last *eth.ConfirmedBatch) *BitcoinChainOperations {
		bridge := &eth.BridgeSmartContractMock{}
		bridge.On("GetValidatorsChainData", mock.Anything, btcTestChainID).Return(data, nil)

		if last == nil {
			last = &eth.ConfirmedBatch{}
		}

		bridge.On("GetConfirmedBatch", mock.Anything, btcTestChainID).Return(last, nil)

		ops, err := NewBitcoinChainOperations(rawCfg, nil, db, secretsMngrs[i], btcTestChainID, bridge, hclog.NewNullLogger())
		require.NoError(t, err)

		return ops
	}

	// signAndAssemble has a quorum of validators sign the record, as Blade collects them, and builds
	// the transactions the relayer would broadcast
	signAndAssemble := func(opsList []*BitcoinChainOperations, generated []byte, txid string,
	) (*btcwallet.Batch, *wire.MsgTx, *wire.MsgTx) {
		batch, err := btcwallet.DecodeBatch(generated)
		require.NoError(t, err)

		var witnesses []*btcwallet.BitcoinKeyWitness

		for _, ops := range opsList {
			sigs, err := ops.SignBatchTransaction(&core.GeneratedBatchTxData{TxRaw: generated, TxHash: txid})
			require.NoError(t, err)

			for _, raw := range [][]byte{sigs.Multisig, sigs.Fee} {
				w, err := btcwallet.DecodeBitcoinKeyWitness(raw)
				require.NoError(t, err)

				witnesses = append(witnesses, w)
			}
		}

		signed, err := btcwallet.AssembleTxWitnesses(batch, witnesses)
		require.NoError(t, err)

		cancel, err := btcwallet.AssembleCancelWitnesses(batch, witnesses)
		require.NoError(t, err)

		return batch, signed, cancel
	}

	receiverA, receiverB := node.NewAddress(t), node.NewAddress(t)
	txs := []eth.ConfirmedTransaction{
		btcTx(1, common.BridgingConfirmedTxType, btcRecv(receiverA, 300_000), btcRecv(common.EthZeroAddr, 2_000)),
		btcTx(2, common.BridgingConfirmedTxType, btcRecv(receiverB, 150_000)),
	}

	// ----- batch 1 -----
	opsList := []*BitcoinChainOperations{newOps(0, nil), newOps(1, nil), newOps(2, nil)}

	first := mustGenerate(t, opsList[0], txs, 1)
	require.Equal(t, first.TxRaw, mustGenerate(t, opsList[1], txs, 1).TxRaw, "validators agree byte for byte")

	batch, signed, cancel := signAndAssemble(opsList, first.TxRaw, first.TxHash)

	accept := testMempoolAccept(t, node, signed)
	require.True(t, accept.Allowed, "b: %s", accept.RejectReason)

	predictedVSize, _, err := batch.SignedVSize()
	require.NoError(t, err)
	require.EqualValues(t, predictedVSize, accept.VSize, "the vsize the fee was computed on is the real one")

	fee, _, err := txbuilder.Fees(batch)
	require.NoError(t, err)
	require.Equal(t, regtest.FormatBTC(fee), accept.Fees.Base.String())

	// cancel_b is not final yet: its lock time is H_b + CancelAfterBlocks
	early := testMempoolAccept(t, node, cancel)
	require.False(t, early.Allowed)
	require.Contains(t, early.RejectReason, "non-final")

	node.Mine(t, int(cancel.LockTime)-int(node.BlockCount(t)))

	late := testMempoolAccept(t, node, cancel)
	require.True(t, late.Allowed, "cancel_b once its lock time is reached: %s", late.RejectReason)

	// ----- b is broadcast and confirms; the next batch spends its change -----
	var sent string

	node.Call(t, "sendrawtransaction", &sent, hexOf(t, signed))
	require.Equal(t, first.TxHash, sent)

	node.Mine(t, 1)
	waitBtcIndexed(t, node, db)

	tx, err := db.GetTx(signed.TxHash())
	require.NoError(t, err, "the indexer saw b")

	mineToActiveTip(t, node, db, tx.Height+3)

	prev := &eth.ConfirmedBatch{ID: 1, RawTransaction: first.TxRaw}
	opsList = []*BitcoinChainOperations{newOps(0, prev), newOps(1, prev), newOps(2, prev)}

	next := mustGenerate(t, opsList[0], txs[1:], 2)
	require.Equal(t, next.TxRaw, mustGenerate(t, opsList[1], txs[1:], 2).TxRaw)

	nextBatch, nextSigned, _ := signAndAssemble(opsList, next.TxRaw, next.TxHash)
	require.GreaterOrEqual(t, int64(nextBatch.Tx.LockTime), tx.Height, "H is not below the block of the previous batch")

	spentByB := map[wire.OutPoint]bool{}
	for _, in := range batch.Tx.TxIn {
		spentByB[in.PreviousOutPoint] = true
	}

	for _, in := range nextBatch.Tx.TxIn {
		require.False(t, spentByB[in.PreviousOutPoint], "an input of the previous batch is spent again")
	}

	accept = testMempoolAccept(t, node, nextSigned)
	require.True(t, accept.Allowed, "the second batch: %s", accept.RejectReason)
}

func hexOf(t *testing.T, tx *wire.MsgTx) string {
	t.Helper()

	var buf bytes.Buffer

	require.NoError(t, tx.Serialize(&buf))

	return hex.EncodeToString(buf.Bytes())
}
