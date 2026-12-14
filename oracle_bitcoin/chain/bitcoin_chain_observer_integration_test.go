//go:build integration

package chain_test

import (
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/common"
	btcchain "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/chain"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	databaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/database_access"
	successtxprocessors "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/processor/tx_processors/success"
	btctxprocessor "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/processor/txs_processor"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	cDatabaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_common/database_access"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	indexerdb "github.com/Ethernal-Tech/bitcoin-infrastructure/indexer/db/bbolt"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/testutil/regtest"
	"github.com/btcsuite/btcd/txscript/v2"
	goEthCommon "github.com/ethereum/go-ethereum/common"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

// TestIntegrationDepositIsIndexedAndClassified runs the observer against a regtest bitcoind (set
// BITCOIND_BINARY, or BITCOIN_REGTEST_RPC_URL for a running node): a real deposit with a SKY
// note is confirmed, indexed and stored as a bridging request. AD-1271.
func TestIntegrationDepositIsIndexedAndClassified(t *testing.T) {
	node := regtest.Start(t)

	addrs := testutil.NewTestAddresses(t)
	cfg := testutil.NewTestAppConfig(t, addrs)
	chainCfg := cfg.BitcoinChains[common.ChainIDStrBitcoin]
	chainCfg.ConfirmationBlockCount = 2
	chainCfg.RestartSyncerPullCheck = time.Minute
	chainCfg.NodeRPC.URL = node.RPCURL
	chainCfg.NodeRPC.User = node.RPCUser
	chainCfg.NodeRPC.Password = node.RPCPassword

	dir := t.TempDir()

	boltDB, err := cDatabaseaccess.NewDatabase(filepath.Join(dir, "oracle.db"), cfg)
	require.NoError(t, err)

	t.Cleanup(func() { _ = boltDB.Close() })

	register := common.NewTypeRegister()
	register.SetType(common.ChainIDStrBitcoin, reflect.TypeOf(core.BitcoinTx{}))

	db := &databaseaccess.BBoltDatabase{}
	db.Init(boltDB, cfg, register)

	indexerDB, err := indexerdb.NewDatabase(filepath.Join(dir, "indexer.db"))
	require.NoError(t, err)

	t.Cleanup(func() { _ = indexerDB.Close() })

	logger := hclog.NewNullLogger()
	processors := btctxprocessor.NewTxProcessorsCollection([]core.BitcoinTxSuccessProcessor{
		successtxprocessors.NewBitcoinBatchExecutedProcessor(logger),
		successtxprocessors.NewBitcoinHotWalletIncrementProcessor(logger),
		successtxprocessors.NewBitcoinBridgingRequestedProcessor(
			successtxprocessors.NewRefundDisabledProcessor(), logger, nil),
	})
	receiver := btctxprocessor.NewBtcTxsReceiver(
		cfg, db, processors, &common.BridgingRequestStateUpdaterMock{ReturnNil: true}, nil, indexerDB, logger)

	observer, err := btcchain.NewBitcoinChainObserver(
		t.Context(), chainCfg, []string{addrs.Bridge, addrs.Fee}, receiver, indexerDB, logger, logger)
	require.NoError(t, err)
	require.NoError(t, observer.Start())

	t.Cleanup(func() { _ = observer.Dispose() })

	// the first sync pass reaches the node's tip (AD-1307)
	select {
	case <-observer.Synced():
	case <-time.After(30 * time.Second):
		require.FailNow(t, "the observer did not complete its first sync")
	}

	// the deposit: 100000 sats to bridge, 1500 bridging fee, 600 operation fee
	const paid = 102_100

	userAddr := node.NewAddress(t)
	fundTxID := node.Fund(t, userAddr, 1_000_000)

	var unspent []struct {
		TxID string `json:"txid"`
		Vout uint32 `json:"vout"`
	}

	node.WalletCall(t, "listunspent", &unspent, 1, 9_999_999, []string{userAddr})
	require.Len(t, unspent, 1)
	require.Equal(t, fundTxID, unspent[0].TxID)

	noteScript, err := sendtx.NoteScript(&sendtx.Note{
		Type:        sendtx.TypeBridge,
		DestChainID: uint8(common.ChainIDIntNexus),
		Receiver: sendtx.Receiver{
			Encoding: sendtx.EncodingEVM, Bytes: goEthCommon.HexToAddress(testutil.TestEthAddr).Bytes(),
		},
		BridgingFee:  1500,
		OperationFee: 600,
	})
	require.NoError(t, err)

	pushes, err := txscript.PushedData(noteScript)
	require.NoError(t, err)
	require.Len(t, pushes, 1)

	outputs := []map[string]any{
		{addrs.Bridge: regtest.FormatBTC(paid)},
		{node.NewAddress(t): regtest.FormatBTC(800_000)},
		{"data": hex.EncodeToString(pushes[0])},
	}
	inputs := []map[string]any{{"txid": unspent[0].TxID, "vout": unspent[0].Vout}}

	var rawHex string

	node.WalletCall(t, "createrawtransaction", &rawHex, inputs, outputs)

	var signed struct {
		Hex      string `json:"hex"`
		Complete bool   `json:"complete"`
	}

	node.WalletCall(t, "signrawtransactionwithwallet", &signed, rawHex)
	require.True(t, signed.Complete)

	var depositTxID string

	node.Call(t, "sendrawtransaction", &depositTxID, signed.Hex)

	// the deposit is confirmed by the block that holds it and one more
	node.Mine(t, 3)

	require.Eventually(t, func() bool {
		txs, err := db.GetAllUnprocessedTxs(common.ChainIDStrBitcoin, 0)

		return err == nil && len(txs) == 1
	}, 30*time.Second, 200*time.Millisecond)

	txs, err := db.GetAllUnprocessedTxs(common.ChainIDStrBitcoin, 0)
	require.NoError(t, err)
	require.Equal(t, depositTxID, common.BitcoinTxHashBytesToString(txs[0].TxID[:]))
	require.Equal(t, testutil.SatsWei(paid), txs[0].Value)

	md, err := core.UnmarshalBtcMetadata[core.BridgingRequestBtcMetadata](txs[0].Metadata)
	require.NoError(t, err, fmt.Sprintf("metadata %s", txs[0].Metadata))
	require.Equal(t, common.BridgingTxTypeBridgingRequest, md.BridgingTxType)
	require.Equal(t, common.ChainIDStrNexus, md.DestinationChainID)
	require.Equal(t, userAddr, md.SenderAddr)
	require.Equal(t, testutil.TestEthAddr, md.Transactions[0].Address)
	require.Equal(t, testutil.SatsWei(paid-2100), md.Transactions[0].Amount)
}

// TestIntegrationDeepReorgIsFatalAgainAfterARestart replaces confirmed blocks on a regtest node. The
// indexer stops with a fatal error and the observer reports it to its hook. A new observer on the
// same indexer database (a restart) finds the deep reorg again during its first sync: it reports
// the fatal error again and never reports a clean sync, so its owner never starts processing.
// AD-1307.
func TestIntegrationDeepReorgIsFatalAgainAfterARestart(t *testing.T) {
	node := regtest.Start(t)

	addrs := testutil.NewTestAddresses(t)
	cfg := testutil.NewTestAppConfig(t, addrs)
	chainCfg := cfg.BitcoinChains[common.ChainIDStrBitcoin]
	chainCfg.ConfirmationBlockCount = 2
	chainCfg.RestartSyncerPullCheck = time.Hour
	chainCfg.NodeRPC.URL = node.RPCURL
	chainCfg.NodeRPC.User = node.RPCUser
	chainCfg.NodeRPC.Password = node.RPCPassword

	indexerDB, err := indexerdb.NewDatabase(filepath.Join(t.TempDir(), "indexer.db"))
	require.NoError(t, err)

	t.Cleanup(func() { _ = indexerDB.Close() })

	logger := hclog.NewNullLogger()
	receiver := &core.BitcoinTxsReceiverMock{
		NewUnprocessedTxsFn: func(_ string, txs []*indexer.Tx) ([]*indexer.Tx, error) { return txs, nil },
	}

	start := func() (*btcchain.BitcoinChainObserverImpl, chan error) {
		observer, err := btcchain.NewBitcoinChainObserver(
			t.Context(), chainCfg, []string{addrs.Bridge, addrs.Fee}, receiver, indexerDB, logger, logger)
		require.NoError(t, err)

		fatal := make(chan error, 2)

		observer.SetFatalErrorHook(func(_ string, err error) { fatal <- err })

		require.NoError(t, observer.Start())

		return observer, fatal
	}

	observer, fatal := start()

	select {
	case <-observer.Synced():
	case <-time.After(30 * time.Second):
		require.FailNow(t, "the observer did not complete its first sync")
	}

	node.Mine(t, 3)

	tip := node.BlockCount(t)

	// the indexer confirmed up to tip-1 (two confirmations)
	require.Eventually(t, func() bool {
		point, err := indexerDB.GetLatestConfirmedPoint()

		return err == nil && point != nil && point.Height == tip-1
	}, 30*time.Second, 200*time.Millisecond)

	// replace the last three blocks, two of them confirmed, by a longer branch
	var replaced string

	node.Call(t, "getblockhash", &replaced, tip-2)
	node.Call(t, "invalidateblock", nil, replaced)
	node.MineTo(t, node.NewAddress(t), 5)

	select {
	case err := <-fatal:
		require.True(t, errors.Is(err, indexer.ErrBlockIndexerFatal), err.Error())
	case <-time.After(30 * time.Second):
		require.FailNow(t, "the deep reorg did not reach the fatal error hook")
	}

	require.NoError(t, observer.Dispose())

	// the restart: the deep reorg is still there
	restarted, fatalAgain := start()

	t.Cleanup(func() { _ = restarted.Dispose() })

	select {
	case err := <-fatalAgain:
		require.True(t, errors.Is(err, indexer.ErrBlockIndexerFatal), err.Error())
	case <-time.After(30 * time.Second):
		require.FailNow(t, "the restarted observer did not find the deep reorg again")
	}

	select {
	case <-restarted.Synced():
		require.FailNow(t, "the restarted observer reported a clean sync over a deep reorg")
	default:
	}
}

// TestIntegrationRestartOnAnUnchangedChainSyncs restarts the observer on the same indexer database
// while the chain does not change: the restarted observer must report its first clean sync, or the
// oracle would never start processing after a restart. With two confirmations the restart replays
// the head block above the latest confirmed one (the RollForward of the tip); with one the tip is
// already stored and the syncer only finds it again (RetryMissing). AD-1307.
func TestIntegrationRestartOnAnUnchangedChainSyncs(t *testing.T) {
	for _, confirmations := range []uint{2, 1} {
		t.Run(fmt.Sprintf("%d confirmations", confirmations), func(t *testing.T) {
			node := regtest.Start(t)

			addrs := testutil.NewTestAddresses(t)
			cfg := testutil.NewTestAppConfig(t, addrs)
			chainCfg := cfg.BitcoinChains[common.ChainIDStrBitcoin]
			chainCfg.ConfirmationBlockCount = confirmations
			chainCfg.RestartSyncerPullCheck = time.Hour
			chainCfg.NodeRPC.URL = node.RPCURL
			chainCfg.NodeRPC.User = node.RPCUser
			chainCfg.NodeRPC.Password = node.RPCPassword

			indexerDB, err := indexerdb.NewDatabase(filepath.Join(t.TempDir(), "indexer.db"))
			require.NoError(t, err)

			t.Cleanup(func() { _ = indexerDB.Close() })

			logger := hclog.NewNullLogger()
			receiver := &core.BitcoinTxsReceiverMock{
				NewUnprocessedTxsFn: func(_ string, txs []*indexer.Tx) ([]*indexer.Tx, error) { return txs, nil },
			}

			// the first pass must report the sync: with two confirmations the RollForward of the
			// tip, with one RetryMissing. The next pass comes only after the poll interval.
			const firstPass = indexer.DefaultPollInterval - time.Second

			start := func() *btcchain.BitcoinChainObserverImpl {
				observer, err := btcchain.NewBitcoinChainObserver(
					t.Context(), chainCfg, []string{addrs.Bridge, addrs.Fee}, receiver, indexerDB, logger, logger)
				require.NoError(t, err)

				require.NoError(t, observer.Start())

				select {
				case <-observer.Synced():
				case <-time.After(firstPass):
					require.FailNow(t, "the observer did not complete its first sync in its first pass")
				}

				return observer
			}

			node.Mine(t, 3)

			first := start()
			tip := node.BlockCount(t)

			// the indexer stored everything that the confirmations allow
			require.Eventually(t, func() bool {
				point, err := indexerDB.GetLatestConfirmedPoint()

				return err == nil && point != nil && point.Height == tip-int64(confirmations)+1
			}, 30*time.Second, 200*time.Millisecond)

			require.NoError(t, first.Dispose())

			// the restart, on the unchanged chain
			restarted := start()

			require.NoError(t, restarted.Dispose())
			require.Equal(t, tip, node.BlockCount(t), "the chain did not change")
		})
	}
}
