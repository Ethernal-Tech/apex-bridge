//go:build integration

package validatorcomponents

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	apiCore "github.com/Ethernal-Tech/apex-bridge/api/core"
	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	bam "github.com/Ethernal-Tech/apex-bridge/bridging_addresses_manager"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	btcchain "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/chain"
	btcCore "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	btcdb "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/database_access"
	successtxprocessors "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/processor/tx_processors/success"
	btctxprocessor "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/processor/txs_processor"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	oracleCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	oracleCommonDA "github.com/Ethernal-Tech/apex-bridge/oracle_common/database_access"
	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/api/controllers"
	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/api/model/response"
	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/core"
	databaseaccess "github.com/Ethernal-Tech/apex-bridge/validatorcomponents/database_access"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/testutil/regtest"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/txscript/v2"
	goEthCommon "github.com/ethereum/go-ethereum/common"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-metrics"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// TestIntegrationBitcoinWiring is the smoke test of the Bitcoin wiring of the validator components,
// against a regtest bitcoind (BITCOIND_BINARY, or BITCOIN_REGTEST_RPC_URL for a running node). It
// builds the Bitcoin parts the way NewValidatorComponents does (the indexer databases, the bridging
// addresses of the manager derived from the on-chain validator keys, the oracle's type registration,
// the chain observer), syncs regtest through a real deposit, and checks what the API and the
// telemetry serve. The Blade node the full NewValidatorComponents needs is not part of it.
func TestIntegrationBitcoinWiring(t *testing.T) {
	node := regtest.Start(t)

	// the validators of the bridge and the addresses the manager derives from their keys
	validators := make([]eth.ValidatorChainData, 4)

	for i := range validators {
		w, err := btcwallet.GenerateWallet()
		require.NoError(t, err)

		validators[i] = eth.ValidatorChainData{Key: [4]*big.Int{
			new(big.Int).SetBytes(w.MultiSig.PublicKey().Bytes()),
			new(big.Int).SetBytes(w.Fee.PublicKey().Bytes()),
			big.NewInt(0), big.NewInt(0),
		}}
	}

	conv := testutil.NewTestChainIDConverter()

	sc := &eth.BridgeSmartContractMock{}
	sc.On("GetAllRegisteredChains", mock.Anything).Return([]eth.Chain{
		{Id: common.ChainIDIntBitcoin, ChainType: common.ChainTypeBitcoin},
	}, nil)
	sc.On("GetValidatorsChainData", mock.Anything, common.ChainIDStrBitcoin).Return(validators, nil)

	bitcoinChains := map[string]*oracleCore.BitcoinChainConfig{common.ChainIDStrBitcoin: {}}
	manager, err := bam.NewBridgingAdressesManager(t.Context(), nil, bitcoinChains, conv, sc, hclog.NewNullLogger())
	require.NoError(t, err)

	scripts, err := bitcointx.DeriveBridgeScripts(validators)
	require.NoError(t, err)

	bridgeAddr, feeAddr, err := scripts.Addresses(btccommon.NetworkRegtest)
	require.NoError(t, err)

	// the oracle config: the test one with the manager's addresses and this node
	oracleConfig := testutil.NewTestAppConfig(t, testutil.NewTestAddresses(t))
	oracleConfig.ChainIDConverter = conv
	oracleConfig.BridgingAddressesManager = manager

	chainCfg := oracleConfig.BitcoinChains[common.ChainIDStrBitcoin]
	chainCfg.ConfirmationBlockCount = 2
	chainCfg.RestartSyncerPullCheck = time.Minute
	chainCfg.NodeRPC.URL = node.RPCURL
	chainCfg.NodeRPC.User = node.RPCUser
	chainCfg.NodeRPC.Password = node.RPCPassword
	chainCfg.FeeRate.MaxFeeRateSatPerKvB = 1_000_000

	dir := t.TempDir()

	dbs, err := openBitcoinIndexerDbs(dir, oracleConfig.BitcoinChains)
	require.NoError(t, err)

	boltDB, err := oracleCommonDA.NewDatabase(filepath.Join(dir, "oracle.db"), oracleConfig)
	require.NoError(t, err)

	register := common.NewTypeRegister()
	register.SetType(common.ChainIDStrBitcoin, reflect.TypeOf(btcCore.BitcoinTx{}))

	oracleDB := &btcdb.BBoltDatabase{}
	oracleDB.Init(boltDB, oracleConfig, register)

	logger := hclog.NewNullLogger()
	processors := btctxprocessor.NewTxProcessorsCollection([]btcCore.BitcoinTxSuccessProcessor{
		successtxprocessors.NewBitcoinBatchExecutedProcessor(logger),
		successtxprocessors.NewBitcoinHotWalletIncrementProcessor(logger),
		successtxprocessors.NewBitcoinBridgingRequestedProcessor(
			successtxprocessors.NewRefundDisabledProcessor(), logger, nil),
	})
	receiver := btctxprocessor.NewBtcTxsReceiver(oracleConfig, oracleDB, processors,
		&common.BridgingRequestStateUpdaterMock{ReturnNil: true}, nil, dbs[common.ChainIDStrBitcoin], logger)

	observer, err := btcchain.NewBitcoinChainObserver(t.Context(), chainCfg, []string{bridgeAddr, feeAddr}, []string{bridgeAddr},
		receiver, dbs[common.ChainIDStrBitcoin], logger, logger)
	require.NoError(t, err)
	require.NoError(t, observer.Start())

	// the Dispose order of the validator components: the observer first, the databases after
	t.Cleanup(func() {
		require.NoError(t, observer.Dispose())
		require.NoError(t, dbs.close())
		require.NoError(t, boltDB.Close())
	})

	// fund the fee address and make a real deposit to the bridging address
	node.Send(t, feeAddr, 200_000)

	const paid = 102_100

	noteScript, err := sendtx.NoteScript(&sendtx.Note{
		Type: sendtx.TypeBridge, DestChainID: common.ChainIDIntNexus,
		Receiver: sendtx.Receiver{
			Encoding: sendtx.EncodingEVM, Bytes: goEthCommon.HexToAddress(testutil.TestEthAddr).Bytes(),
		},
		BridgingFee: 1500, OperationFee: 600,
	})
	require.NoError(t, err)

	pushes, err := txscript.PushedData(noteScript)
	require.NoError(t, err)

	const coinSats = 1_000_000

	type coin struct {
		TxID string `json:"txid"`
		Vout uint32 `json:"vout"`
	}

	newCoin := func() coin {
		t.Helper()

		addr := node.NewAddress(t)
		fundTxID := node.Fund(t, addr, coinSats)

		var unspent []coin

		node.WalletCall(t, "listunspent", &unspent, 1, 9_999_999, []string{addr})
		require.Len(t, unspent, 1)
		require.Equal(t, fundTxID, unspent[0].TxID)

		return unspent[0]
	}

	// send spends the coin: bridged goes to the bridging address with the note (nothing when it is 0) and
	// the rest, less the fee, to the wallet
	send := func(from coin, bridged, fee int64) string {
		t.Helper()

		outputs := []map[string]any{{node.NewAddress(t): regtest.FormatBTC(coinSats - bridged - fee)}}
		if bridged > 0 {
			outputs = append(outputs, map[string]any{bridgeAddr: regtest.FormatBTC(bridged)},
				map[string]any{"data": hex.EncodeToString(pushes[0])})
		}

		var rawHex string

		node.WalletCall(t, "createrawtransaction", &rawHex,
			[]map[string]any{{"txid": from.TxID, "vout": from.Vout}}, outputs)

		var signed struct {
			Hex      string `json:"hex"`
			Complete bool   `json:"complete"`
		}

		node.WalletCall(t, "signrawtransactionwithwallet", &signed, rawHex)
		require.True(t, signed.Complete)

		var txid string

		node.Call(t, "sendrawtransaction", &txid, signed.Hex)

		return txid
	}

	depositTxID := send(newCoin(), paid, 97_900)

	node.Mine(t, 4)

	// the indexer syncs regtest and the oracle classifies the deposit
	store := dbs[common.ChainIDStrBitcoin]

	require.Eventually(t, func() bool {
		point, err := store.GetLatestConfirmedPoint()
		if err != nil || point == nil {
			return false
		}

		txs, err := oracleDB.GetAllUnprocessedTxs(common.ChainIDStrBitcoin, 0)

		return point.Height == node.BlockCount(t)-1 && err == nil && len(txs) == 1
	}, 60*time.Second, 200*time.Millisecond, "the indexer did not sync the deposit")

	// the API controllers over the same objects, served over HTTP
	appConfig := &core.AppConfig{
		ChainIDConverter: conv,
		BitcoinChains:    oracleConfig.BitcoinChains,
		BridgingSettings: oracleConfig.BridgingSettings,
	}
	appConfig.BridgingSettings.MaxAmountAllowedToBridge = big.NewInt(1)
	appConfig.BridgingSettings.MaxTokenAmountAllowedToBridge = big.NewInt(1)

	vcDB, err := databaseaccess.NewDatabase(filepath.Join(dir, "vc.db"))
	require.NoError(t, err)

	t.Cleanup(func() { _ = vcDB.Close() })

	states := NewBridgingRequestStateManager(vcDB, logger)

	trackersCtx, stopTrackers := context.WithCancel(t.Context())

	chainsAPI, trackers, err := bitcoinChainsForAPI(trackersCtx, dir, oracleConfig, dbs, logger)
	require.NoError(t, err)

	var running sync.WaitGroup

	for _, tracker := range trackers {
		running.Go(func() { tracker.Run(trackersCtx) })
	}

	t.Cleanup(func() {
		stopTrackers()
		running.Wait()
		require.NoError(t, trackers.close())
	})

	mux := http.NewServeMux()

	register2 := func(prefix string, endpoints ...*apiCore.APIEndpoint) {
		for _, e := range endpoints {
			mux.HandleFunc("/"+prefix+"/"+e.Path, e.Handler)
		}
	}

	oracleState := controllers.NewOracleStateController(
		appConfig, states, nil, nil, nil, chainsAPI, nil, logger)
	register2(oracleState.GetPathPrefix(), oracleState.GetEndpoints()...)

	settings := controllers.NewSettingsController(appConfig, logger)
	register2(settings.GetPathPrefix(), settings.GetEndpoints()...)

	addresses := controllers.NewBridgingAddressController(
		nil, manager, *conv, oracleConfig, logger)
	register2(addresses.GetPathPrefix(), addresses.GetEndpoints()...)

	requestStates := controllers.NewBridgingRequestStateController(states, conv, logger)
	register2(requestStates.GetPathPrefix(), requestStates.GetEndpoints()...)

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	getJSON := func(path string, out any) int {
		resp, err := http.Get(srv.URL + path) //nolint:noctx
		require.NoError(t, err)

		defer resp.Body.Close()

		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)

		if resp.StatusCode == http.StatusOK && out != nil {
			require.NoError(t, json.Unmarshal(body, out), string(body))
		}

		return resp.StatusCode
	}

	var addrResp response.BridgingAddressResponse

	require.Equal(t, http.StatusOK, getJSON(
		"/BridgingAddress/GetAddressToBridgeTo?chainId=bitcoin&containsNativeTokens=false", &addrResp))
	require.Equal(t, bridgeAddr, addrResp.Address, "the API serves the bech32m bridge address the batcher derives")
	require.Contains(t, addrResp.Address, "bcrt1p")

	var all response.AllBridgingAddressesResponse

	require.Equal(t, http.StatusOK, getJSON("/BridgingAddress/GetAllAddresses?chainId=bitcoin", &all))
	require.Equal(t, []string{bridgeAddr}, all.Addresses)

	var settingsResp response.SettingsResponse

	require.Equal(t, http.StatusOK, getJSON("/Settings/Get", &settingsResp))
	require.Equal(t, uint(2), settingsResp.BitcoinConfirmationBlockCount[common.ChainIDStrBitcoin])
	require.Equal(t, uint64(330), settingsResp.MinUtxoChainValue[common.ChainIDStrBitcoin])
	require.NotEmpty(t, settingsResp.MinChainFeeForBridging[common.ChainIDStrBitcoin])

	// a confirmed deposit is not failed; so is a txid nobody has seen
	var failed response.HasTxFailedResponse

	require.Equal(t, http.StatusOK, getJSON(
		"/OracleState/GetHasTxFailed?chainId=bitcoin&ttl=1&txHash="+depositTxID, &failed))
	require.False(t, failed.Failed)

	unseen := "00000000000000000000000000000000000000000000000000000000000000aa"

	status := getJSON("/OracleState/GetHasTxFailed?chainId=bitcoin&ttl=1&txHash="+unseen, &failed)
	require.Equal(t, http.StatusOK, status)
	require.False(t, failed.Failed)

	// AD-1310: a deposit whose coin is spent elsewhere has failed, once that is confirmed; one replaced by
	// a deposit with the same note has not, and the API tells the txid of the replacement
	hasFailed := func(txid string) (resp response.HasTxFailedResponse) {
		t.Helper()
		require.Equal(t, http.StatusOK, getJSON("/OracleState/GetHasTxFailed?chainId=bitcoin&ttl=1&txHash="+txid, &resp))

		return resp
	}

	lostCoin, replacedCoin := newCoin(), newCoin()
	lost, replaced := send(lostCoin, paid, 1_000), send(replacedCoin, paid, 1_000)

	require.Equal(t, response.HasTxFailedResponse{}, hasFailed(lost))
	require.Equal(t, response.HasTxFailedResponse{}, hasFailed(replaced))

	send(lostCoin, 0, 20_000)
	replacement := send(replacedCoin, 2*paid, 20_000)

	// the conflicts are in the mempool only, then one block deep: not confirmed at a depth of 2
	require.Equal(t, response.HasTxFailedResponse{}, hasFailed(lost))
	node.Mine(t, 1)
	require.Equal(t, response.HasTxFailedResponse{}, hasFailed(lost))
	node.Mine(t, 1)

	require.Eventually(t, func() bool { return hasFailed(lost).Failed }, 60*time.Second, 500*time.Millisecond)
	require.Equal(t, response.HasTxFailedResponse{ReplacedBy: replacement}, hasFailed(replaced))
	require.Equal(t, response.HasTxFailedResponse{}, hasFailed(replacement))

	require.Equal(t, http.StatusBadRequest, getJSON(
		"/OracleState/GetHasTxFailed?chainId=bitcoin&ttl=1&txHash=abcd", nil))

	// the telemetry reads the same databases
	sink := metrics.NewInmemSink(time.Minute, 5*time.Minute)
	mcfg := metrics.DefaultConfig("t")
	mcfg.EnableHostname = false
	mcfg.EnableRuntimeMetrics = false

	_, err = metrics.NewGlobal(mcfg, sink)
	require.NoError(t, err)

	rates, failedRates := bitcoinBaseRates(oracleConfig.BitcoinChains, dbs)
	require.Empty(t, failedRates)

	worker := NewTelemetryWorker(nil, nil, nil, nil, dbs.forTelemetry(), rates, oracleConfig,
		time.Second, logger)
	worker.executeBitcoin(context.Background())

	gauges := map[string]float32{}

	for _, interval := range sink.Data() {
		interval.RLock()

		for k, v := range interval.Gauges {
			gauges[k] = v.Value
		}

		interval.RUnlock()
	}

	confirmed, err := store.GetLatestConfirmedPoint()
	require.NoError(t, err)
	require.Equal(t, float32(confirmed.Height), gauges["t.indexers.bitcoin_confirmed_height.bitcoin"])
	require.GreaterOrEqual(t, gauges["t.indexers.bitcoin_head_height.bitcoin"],
		gauges["t.indexers.bitcoin_confirmed_height.bitcoin"])
	// the first deposit and the replacement
	require.Equal(t, float32(2), gauges["t.batcher.bitcoin_bridge_utxo_count.bitcoin"])
	require.Equal(t, float32(3*paid), gauges["t.batcher.hotwallet_bitcoinBridging_low.bitcoin"])
	require.Equal(t, float32(200_000), gauges["t.batcher.hotwallet_fee_low.bitcoin"])
	t.Logf("gauges: %v", gauges)
}
