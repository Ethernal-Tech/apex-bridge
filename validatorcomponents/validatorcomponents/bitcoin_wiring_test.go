package validatorcomponents

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	batcherCore "github.com/Ethernal-Tech/apex-bridge/batcher/core"
	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	bam "github.com/Ethernal-Tech/apex-bridge/bridging_addresses_manager"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	bitcoinOracle "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/oracle"
	oracleCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	relayerDb "github.com/Ethernal-Tech/apex-bridge/relayer/database_access"
	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/core"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-metrics"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func bitcoinConfigs(chainIDs ...string) map[string]*oracleCore.BitcoinChainConfig {
	result := map[string]*oracleCore.BitcoinChainConfig{}

	for _, id := range chainIDs {
		cfg := testBitcoinChainConfig("regtest")
		cfg.ChainID = id
		result[id] = cfg
	}

	return result
}

// AD-1278: the Bitcoin indexer databases are opened at <dbsPath>/<chainID>.db, are handed to the oracle,
// the batcher and the telemetry as views of the same objects, and are closed once.
func TestBitcoinIndexerDbs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	chains := bitcoinConfigs("bitcoin", "bitcoin2")

	dbs, err := openBitcoinIndexerDbs(dir, chains)
	require.NoError(t, err)

	for id := range chains {
		require.FileExists(t, filepath.Join(dir, id+".db"))
	}

	require.Len(t, dbs.forOracle(), 2)
	require.Len(t, dbs.forBatcher(), 2)
	require.Len(t, dbs.forTelemetry(), 2)
	require.Same(t, dbs["bitcoin"], dbs.forOracle()["bitcoin"], "the oracle writes the database the batcher reads")
	require.Same(t, dbs["bitcoin"], dbs.forBatcher()["bitcoin"])

	require.NoError(t, dbs.close())

	t.Run("a path that cannot be opened closes what was opened", func(t *testing.T) {
		t.Parallel()

		_, err := openBitcoinIndexerDbs(filepath.Join(dir, "missing", "dir"), bitcoinConfigs("bitcoin"))
		require.ErrorContains(t, err, "failed to open oracle indexer db for `bitcoin`")
	})

	t.Run("no chain, no database", func(t *testing.T) {
		t.Parallel()

		empty, err := openBitcoinIndexerDbs(t.TempDir(), nil)
		require.NoError(t, err)
		require.Empty(t, empty)
		require.NoError(t, empty.close())
	})
}

func TestBitcoinChainsForAPI(t *testing.T) {
	t.Parallel()

	wallet, err := btcwallet.GenerateWallet()
	require.NoError(t, err)

	scripts, err := bitcointx.DeriveBridgeScripts([]eth.ValidatorChainData{{Key: [4]*big.Int{
		new(big.Int).SetBytes(wallet.MultiSig.PublicKey().Bytes()),
		new(big.Int).SetBytes(wallet.Fee.PublicKey().Bytes()),
		big.NewInt(0), big.NewInt(0),
	}}})
	require.NoError(t, err)

	bridgeAddr, feeAddr, err := scripts.Addresses(btccommon.NetworkRegtest)
	require.NoError(t, err)

	conv := (&common.ChainIDsConfigFile{ChainIDConfig: []common.ChainIDConfig{
		{ChainID: "bitcoin", ChainIDNum: 13, ChainType: common.ChainTypeBitcoinStr, BitcoinNetwork: "regtest"},
	}}).ToChainIDConverter()

	manager := &bam.BridgingAddressesManagerMock{}
	manager.On("GetAllPaymentAddresses", uint8(13)).Return([]string{bridgeAddr})
	manager.On("GetFeeMultisigAddress", uint8(13)).Return(feeAddr)

	cfg := &oracleCore.AppConfig{
		ChainIDConverter:         conv,
		BridgingAddressesManager: manager,
		BitcoinChains:            bitcoinConfigs("bitcoin"),
	}

	dbs, err := openBitcoinIndexerDbs(t.TempDir(), cfg.BitcoinChains)
	require.NoError(t, err)

	t.Cleanup(func() { require.NoError(t, dbs.close()) })

	var logs bytes.Buffer

	chains, err := bitcoinChainsForAPI(cfg, dbs, hclog.New(&hclog.LoggerOptions{Output: &logs, Level: hclog.Info}))
	require.NoError(t, err)
	require.Len(t, chains, 1)
	require.Equal(t, 1, strings.Count(logs.String(), "No conflict source for the bitcoin chain"),
		"logged once per chain at startup")
	require.Equal(t, [][]byte{scripts.Bridge.PkScript()}, chains["bitcoin"].BridgeScripts)
	require.NotNil(t, chains["bitcoin"].DB)
	require.Nil(t, chains["bitcoin"].Conflicts, "no conflict source in production yet: not seen is pending")

	cfg.BridgingAddressesManager = func() common.BridgingAddressesManager {
		m := &bam.BridgingAddressesManagerMock{}
		m.On("GetAllPaymentAddresses", uint8(13)).Return([]string{"not-an-address"})

		return m
	}()

	_, err = bitcoinChainsForAPI(cfg, dbs, hclog.NewNullLogger())
	require.ErrorContains(t, err, "bridging addresses of chain bitcoin")
}

// AD-1278: the relayer imitator follows every destination chain, the Solana and the Bitcoin ones too.
func TestRelayerImitatorChainIDs(t *testing.T) {
	t.Parallel()

	ri, err := NewRelayerImitator(&core.AppConfig{
		CardanoChains: map[string]*oracleCore.CardanoChainConfig{"prime": {}, "vector": {}},
		EthChains:     map[string]*oracleCore.EthChainConfig{"nexus": {}},
		SolanaChains:  map[string]*oracleCore.SolanaChainConfig{"solana": {}},
		BitcoinChains: bitcoinConfigs("bitcoin"),
	}, nil, nil, nil, hclog.NewNullLogger())
	require.NoError(t, err)

	ids := ri.chainIDs()
	slices.Sort(ids)
	require.Equal(t, []string{"bitcoin", "nexus", "prime", "solana", "vector"}, ids)
}

func TestFixChainsInConfigBitcoin(t *testing.T) {
	t.Parallel()

	conv := (&common.ChainIDsConfigFile{ChainIDConfig: []common.ChainIDConfig{
		{ChainID: "bitcoin", ChainIDNum: 13, ChainType: common.ChainTypeBitcoinStr, BitcoinNetwork: "regtest"},
		{ChainID: "bitcoin2", ChainIDNum: 14, ChainType: common.ChainTypeBitcoinStr, BitcoinNetwork: "regtest"},
	}}).ToChainIDConverter()

	newConfig := func(btc map[string]*oracleCore.BitcoinChainConfig) *core.AppConfig {
		return &core.AppConfig{ChainIDConverter: conv, BitcoinChains: btc}
	}

	t.Run("only the registered and configured chain stays, filled in", func(t *testing.T) {
		t.Parallel()

		sc := &eth.BridgeSmartContractMock{}
		sc.On("GetAllRegisteredChains", mock.Anything).Return([]eth.Chain{
			{Id: 13, ChainType: common.ChainTypeBitcoin},
			{Id: 14, ChainType: common.ChainTypeBitcoin}, // registered, not configured
		}, nil)

		cfg := newConfig(map[string]*oracleCore.BitcoinChainConfig{
			"bitcoin": testBitcoinChainConfig("regtest"),
			"ghost":   testBitcoinChainConfig("regtest"), // configured, not registered
		})

		require.NoError(t, fixChainsInConfig(context.Background(), cfg, sc, hclog.NewNullLogger()))
		require.Len(t, cfg.BitcoinChains, 1)
		require.Equal(t, "bitcoin", cfg.BitcoinChains["bitcoin"].ChainID)
		require.NotZero(t, cfg.BitcoinChains["bitcoin"].ConfirmationBlockCount, "defaults are applied")
		require.Empty(t, cfg.CardanoChains)
	})

	t.Run("a network that differs from the chain ids config is refused", func(t *testing.T) {
		t.Parallel()

		sc := &eth.BridgeSmartContractMock{}
		sc.On("GetAllRegisteredChains", mock.Anything).Return([]eth.Chain{{Id: 13, ChainType: common.ChainTypeBitcoin}}, nil)

		cfg := newConfig(map[string]*oracleCore.BitcoinChainConfig{"bitcoin": testBitcoinChainConfig("testnet4")})

		require.ErrorContains(t,
			fixChainsInConfig(context.Background(), cfg, sc, hclog.NewNullLogger()), "differs")
	})
}

type fakeBtcStore struct {
	indexer.StorageHandler
	indexer.FeeStatsStorage
	confirmed *indexer.BlockPoint
	tip       *indexer.BlockPoint
	utxos     map[string][]*indexer.UTXO
}

func (f *fakeBtcStore) GetLatestConfirmedPoint() (*indexer.BlockPoint, error) {
	return f.confirmed, nil
}
func (f *fakeBtcStore) GetFeeTip() (*indexer.BlockPoint, error) { return f.tip, nil }
func (f *fakeBtcStore) GetUTXOsByAddress(addr string, _ int64) ([]*indexer.UTXO, error) {
	return f.utxos[addr], nil
}

func resetMetrics(t *testing.T) *metrics.InmemSink {
	t.Helper()

	sink := metrics.NewInmemSink(time.Minute, 5*time.Minute)

	cfg := metrics.DefaultConfig("t")
	cfg.EnableHostname = false
	cfg.EnableRuntimeMetrics = false

	_, err := metrics.NewGlobal(cfg, sink)
	require.NoError(t, err)

	return sink
}

func gaugesOf(sink *metrics.InmemSink) map[string]float32 {
	gauges := map[string]float32{}

	for _, interval := range sink.Data() {
		interval.RLock()

		for k, v := range interval.Gauges {
			gauges[k] = v.Value
		}

		interval.RUnlock()
	}

	return gauges
}

type failingBtcStore struct{ fakeBtcStore }

func (f *failingBtcStore) GetLatestConfirmedPoint() (*indexer.BlockPoint, error) {
	return nil, errors.New("db error")
}

// countingStore counts the UTXO reads
type countingStore struct {
	fakeBtcStore
	reads int
}

func (c *countingStore) GetUTXOsByAddress(addr string, h int64) ([]*indexer.UTXO, error) {
	c.reads++

	return c.fakeBtcStore.GetUTXOsByAddress(addr, h)
}

func btcTelemetryFixtures(t *testing.T) (*oracleCore.AppConfig, *fakeBtcStore) {
	t.Helper()

	manager := &bam.BridgingAddressesManagerMock{}
	for _, id := range []uint8{13, 14} {
		manager.On("GetAllPaymentAddresses", id).Return([]string{"bridge"})
		manager.On("GetFeeMultisigAddress", id).Return("fee")
	}

	conv := (&common.ChainIDsConfigFile{ChainIDConfig: []common.ChainIDConfig{
		{ChainID: "bitcoin", ChainIDNum: 13, ChainType: common.ChainTypeBitcoinStr, BitcoinNetwork: "regtest"},
		{ChainID: "bitcoin2", ChainIDNum: 14, ChainType: common.ChainTypeBitcoinStr, BitcoinNetwork: "regtest"},
	}}).ToChainIDConverter()

	store := &fakeBtcStore{
		confirmed: &indexer.BlockPoint{Height: 120},
		tip:       &indexer.BlockPoint{Height: 123},
		utxos: map[string][]*indexer.UTXO{
			"bridge": {{Value: 1_000}, {Value: 2_000}, {Value: 3_000}},
			"fee":    {{Value: 500}},
		},
	}

	return &oracleCore.AppConfig{ChainIDConverter: conv, BridgingAddressesManager: manager}, store
}

// AD-1278: the Bitcoin telemetry reports heights, the UTXO count, the balances and the base rate. It
// sets the process-wide metrics sink, so these tests do not run in parallel.
func TestTelemetryWorkerBitcoin(t *testing.T) {
	sink := resetMetrics(t)
	cfg, store := btcTelemetryFixtures(t)

	w := NewTelemetryWorker(nil, nil, nil, nil,
		map[string]BitcoinTelemetryStore{"bitcoin": store},
		map[string]BitcoinBaseRateFn{"bitcoin": func(context.Context) (int64, bool, error) { return 2_500, true, nil }},
		cfg, time.Second, hclog.NewNullLogger())

	w.executeBitcoin(context.Background())

	gauges := gaugesOf(sink)

	require.Equal(t, float32(120), gauges["t.indexers.bitcoin_confirmed_height.bitcoin"])
	require.Equal(t, float32(123), gauges["t.indexers.bitcoin_head_height.bitcoin"])
	require.Equal(t, float32(3), gauges["t.batcher.bitcoin_bridge_utxo_count.bitcoin"])
	require.Equal(t, float32(6_000), gauges["t.batcher.hotwallet_bitcoinBridging_low.bitcoin"])
	require.Equal(t, float32(500), gauges["t.batcher.hotwallet_fee_low.bitcoin"])
	require.Equal(t, float32(2_500), gauges["t.batcher.bitcoin_base_rate_sat_per_kvb.bitcoin"])
}

func TestTelemetryWorkerBitcoinNoConfirmedBlock(t *testing.T) {
	sink := resetMetrics(t)
	cfg, _ := btcTelemetryFixtures(t)

	w := NewTelemetryWorker(nil, nil, nil, nil,
		map[string]BitcoinTelemetryStore{"bitcoin": &fakeBtcStore{}}, nil, cfg, time.Second, hclog.NewNullLogger())

	w.executeBitcoin(context.Background())

	for k := range gaugesOf(sink) {
		require.NotContains(t, k, "bitcoin", "nothing is reported before the first confirmed block")
	}
}

// AD-1278: a chain whose store fails, or whose rate source fails or hangs, does not stop the metrics of
// the other chains, and the hanging call ends at its timeout.
func TestTelemetryWorkerBitcoinFailuresAreIsolated(t *testing.T) {
	sink := resetMetrics(t)
	cfg, good := btcTelemetryFixtures(t)

	w := NewTelemetryWorker(nil, nil, nil, nil,
		map[string]BitcoinTelemetryStore{"bitcoin": &failingBtcStore{}, "bitcoin2": good},
		map[string]BitcoinBaseRateFn{
			"bitcoin": func(context.Context) (int64, bool, error) { return 1, true, nil },
			"bitcoin2": func(ctx context.Context) (int64, bool, error) {
				<-ctx.Done() // a node that never answers

				return 0, false, ctx.Err()
			},
		},
		cfg, time.Second, hclog.NewNullLogger())
	w.bitcoinRateTimeout = 50 * time.Millisecond

	done := make(chan struct{})

	go func() {
		defer close(done)

		w.executeBitcoin(t.Context())
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the Bitcoin telemetry hangs on a node that does not answer")
	}

	gauges := gaugesOf(sink)
	require.Equal(t, float32(120), gauges["t.indexers.bitcoin_confirmed_height.bitcoin2"],
		"the healthy chain is reported although the other fails and the rate call hangs")
	require.Equal(t, float32(6_000), gauges["t.batcher.hotwallet_bitcoinBridging_low.bitcoin2"])
	require.NotContains(t, gauges, "t.indexers.bitcoin_confirmed_height.bitcoin")
	require.NotContains(t, gauges, "t.batcher.bitcoin_base_rate_sat_per_kvb.bitcoin2")
}

func TestTelemetryWorkerBitcoinReadsUtxosOnlyWhenTheHeightChanges(t *testing.T) {
	resetMetrics(t)
	cfg, base := btcTelemetryFixtures(t)
	store := &countingStore{fakeBtcStore: *base}

	w := NewTelemetryWorker(nil, nil, nil, nil,
		map[string]BitcoinTelemetryStore{"bitcoin": store}, nil, cfg, time.Second, hclog.NewNullLogger())

	w.executeBitcoin(t.Context())

	first := store.reads
	require.Positive(t, first)

	w.executeBitcoin(t.Context())
	require.Equal(t, first, store.reads, "same confirmed height, no new read")

	store.confirmed = &indexer.BlockPoint{Height: 121}

	w.executeBitcoin(t.Context())
	require.Equal(t, 2*first, store.reads)

	// a reorg to another block at the same height
	store.confirmed = &indexer.BlockPoint{Height: 121, Hash: indexer.Hash{1}}

	w.executeBitcoin(t.Context())
	require.Equal(t, 3*first, store.reads, "same height, other hash: read again")
}

// AD-1278: a batch whose destination is a Solana chain moves its requests to SubmittedToDestination.
func TestRelayerImitatorSolanaDestination(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	hash := []byte{7}
	stateKeys := []common.BridgingRequestStateKey{
		common.NewBridgingRequestStateKey(common.ChainIDStrPrime, hash, false),
	}

	brsUpdater := &common.BridgingRequestStateUpdaterMock{}
	brsUpdater.On("SubmittedToDestination", stateKeys, common.ChainIDStrSolana).Return(nil)

	bsc := &eth.BridgeSmartContractMock{}
	bsc.On("GetConfirmedBatch", ctx, common.ChainIDStrSolana).Return(&eth.ConfirmedBatch{ID: 2}, nil)
	bsc.On("GetBatchStatusAndTransactions", ctx, common.ChainIDStrSolana, uint64(2)).Return(uint8(0),
		[]eth.TxDataInfo{{ObservedTransactionHash: hash, SourceChainId: common.ChainIDIntPrime}}, nil)

	db := &relayerDb.DBMock{}
	db.On("GetLastSubmittedBatchID", common.ChainIDStrSolana).Return(nil, nil)
	db.On("AddLastSubmittedBatchID", common.ChainIDStrSolana, big.NewInt(2)).Return(nil)

	appConfig := &core.AppConfig{
		ChainIDConverter: common.NewTestChainIDConverter(),
		SolanaChains:     map[string]*oracleCore.SolanaChainConfig{common.ChainIDStrSolana: {}},
	}

	ri, err := NewRelayerImitator(appConfig, brsUpdater, bsc, db, hclog.NewNullLogger())
	require.NoError(t, err)
	require.Contains(t, ri.chainIDs(), common.ChainIDStrSolana)

	require.NoError(t, ri.execute(ctx, common.ChainIDStrSolana))
	brsUpdater.AssertCalled(t, "SubmittedToDestination", stateKeys, common.ChainIDStrSolana)
}

// AD-1278: the Bitcoin oracle and the batcher get views of the very same database objects, and a chain
// with no bridging address is dropped with an error log without stopping the others.
func TestBuildBitcoinComponents(t *testing.T) {
	t.Parallel()

	conv := (&common.ChainIDsConfigFile{ChainIDConfig: []common.ChainIDConfig{
		{ChainID: "bitcoin", ChainIDNum: 13, ChainType: common.ChainTypeBitcoinStr, BitcoinNetwork: "regtest"},
		{ChainID: "bitcoin2", ChainIDNum: 14, ChainType: common.ChainTypeBitcoinStr, BitcoinNetwork: "regtest"},
	}}).ToChainIDConverter()

	manager := &bam.BridgingAddressesManagerMock{}
	manager.On("GetAllPaymentAddresses", uint8(13)).Return([]string{"bridge"})
	manager.On("GetFeeMultisigAddress", uint8(13)).Return("fee")
	manager.On("GetAllPaymentAddresses", uint8(14)).Return([]string(nil)) // its registration was bad
	manager.On("GetFeeMultisigAddress", uint8(14)).Return("")

	oracleConfig := &oracleCore.AppConfig{
		ChainIDConverter: conv, BridgingAddressesManager: manager, BitcoinChains: bitcoinConfigs("bitcoin", "bitcoin2"),
	}
	batcherConfig := &batcherCore.BatcherManagerConfiguration{Chains: []batcherCore.ChainConfig{
		{ChainID: "prime", ChainType: common.ChainTypeCardanoStr},
		{ChainID: "bitcoin", ChainType: common.ChainTypeBitcoinStr},
		{ChainID: "bitcoin2", ChainType: common.ChainTypeBitcoinStr},
	}}

	var (
		oracleSeen map[string]indexer.Database
		out        bytes.Buffer
	)

	logger := hclog.New(&hclog.LoggerOptions{Output: &out, Level: hclog.Debug})
	register := common.NewTypeRegister()

	appConfig := &core.AppConfig{BitcoinChains: bitcoinConfigs("bitcoin", "bitcoin2")}

	btc, err := buildBitcoinComponents(t.TempDir(), appConfig, oracleConfig, batcherConfig, register,
		func(dbs map[string]indexer.Database) (*bitcoinOracle.OracleImpl, error) {
			oracleSeen = dbs

			return &bitcoinOracle.OracleImpl{}, nil
		}, logger)
	require.NoError(t, err)

	t.Cleanup(func() { require.NoError(t, btc.dbs.close()) })

	require.Equal(t, []string{"bitcoin2"}, btc.dropped)
	require.Contains(t, out.String(), "[ERROR]")
	require.Len(t, oracleConfig.BitcoinChains, 1)
	require.Len(t, appConfig.BitcoinChains, 1, "the app config is pruned by the same function")
	require.Contains(t, appConfig.BitcoinChains, "bitcoin")
	require.Len(t, batcherConfig.Chains, 2)
	require.NotNil(t, btc.oracle)

	require.Len(t, btc.batcherDbs, 1)
	require.Len(t, oracleSeen, 1)

	for chainID, db := range btc.batcherDbs {
		require.Same(t, btc.dbs[chainID], db)
		require.Same(t, oracleSeen[chainID], btc.oracleDbs[chainID])
		require.Same(t, btc.dbs[chainID], oracleSeen[chainID], "the oracle writes the database the batcher reads")
	}

	t.Run("no chain left builds no oracle", func(t *testing.T) {
		t.Parallel()

		empty := &oracleCore.AppConfig{ChainIDConverter: conv, BridgingAddressesManager: manager}
		got, err := buildBitcoinComponents(t.TempDir(), &core.AppConfig{}, empty, &batcherCore.BatcherManagerConfiguration{}, register,
			func(map[string]indexer.Database) (*bitcoinOracle.OracleImpl, error) {
				require.FailNow(t, "no oracle expected")

				return nil, nil
			}, hclog.NewNullLogger())
		require.NoError(t, err)
		require.Nil(t, got.oracle)
	})

	t.Run("an oracle that fails to build closes the databases", func(t *testing.T) {
		t.Parallel()

		cfg := &oracleCore.AppConfig{
			ChainIDConverter: conv, BridgingAddressesManager: manager, BitcoinChains: bitcoinConfigs("bitcoin"),
		}
		dir := t.TempDir()

		_, err := buildBitcoinComponents(dir, &core.AppConfig{}, cfg, &batcherCore.BatcherManagerConfiguration{}, register,
			func(map[string]indexer.Database) (*bitcoinOracle.OracleImpl, error) {
				return nil, errors.New("boom")
			}, hclog.NewNullLogger())
		require.ErrorContains(t, err, "failed to create oracle_bitcoin")

		// the databases were closed: bbolt locks the file, so opening it again only works then
		reopened, err := openBitcoinIndexerDbs(dir, cfg.BitcoinChains)
		require.NoError(t, err)
		require.NoError(t, reopened.close())
	})
}

// AD-1278: a node on a private network over authenticated http works with the AllowInsecureHTTP opt-in
// in the base rate client the wiring builds, and is refused without it.
func TestNewBitcoinBaseRateInsecureHTTP(t *testing.T) {
	t.Parallel()

	cfg := testBitcoinChainConfig("regtest")
	cfg.NodeRPC = bitcointx.NodeRPC{URL: "http://10.1.2.3:8332", User: "u", Password: "p", AllowInsecureHTTP: true}
	cfg.ApplyDefaults()

	dir := t.TempDir()
	dbs, err := openBitcoinIndexerDbs(dir, map[string]*oracleCore.BitcoinChainConfig{"bitcoin": cfg})
	require.NoError(t, err)

	t.Cleanup(func() { require.NoError(t, dbs.close()) })

	fn, err := newBitcoinBaseRate(cfg, dbs["bitcoin"])
	require.NoError(t, err)
	require.NotNil(t, fn)

	cfg.NodeRPC.AllowInsecureHTTP = false
	_, err = newBitcoinBaseRate(cfg, dbs["bitcoin"])
	require.Error(t, err)
}
