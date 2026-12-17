package validatorcomponents

import (
	"context"
	"math/big"
	"path/filepath"
	"slices"
	"testing"
	"time"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	bam "github.com/Ethernal-Tech/apex-bridge/bridging_addresses_manager"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	oracleCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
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

	chains, err := bitcoinChainsForAPI(cfg, dbs)
	require.NoError(t, err)
	require.Len(t, chains, 1)
	require.Equal(t, [][]byte{scripts.Bridge.PkScript()}, chains["bitcoin"].BridgeScripts)
	require.NotNil(t, chains["bitcoin"].DB)
	require.Nil(t, chains["bitcoin"].Conflicts, "no conflict source in production yet: not seen is pending")

	cfg.BridgingAddressesManager = func() common.BridgingAddressesManager {
		m := &bam.BridgingAddressesManagerMock{}
		m.On("GetAllPaymentAddresses", uint8(13)).Return([]string{"not-an-address"})

		return m
	}()

	_, err = bitcoinChainsForAPI(cfg, dbs)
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

// AD-1278: the Bitcoin telemetry reports heights, the UTXO count, the balances and the base rate. It
// sets the process-wide metrics sink, so it does not run in parallel.
func TestTelemetryWorkerBitcoin(t *testing.T) {
	sink := metrics.NewInmemSink(time.Minute, 5*time.Minute)

	cfg := metrics.DefaultConfig("t")
	cfg.EnableHostname = false
	cfg.EnableRuntimeMetrics = false

	_, err := metrics.NewGlobal(cfg, sink)
	require.NoError(t, err)

	manager := &bam.BridgingAddressesManagerMock{}
	manager.On("GetAllPaymentAddresses", uint8(13)).Return([]string{"bridge"})
	manager.On("GetFeeMultisigAddress", uint8(13)).Return("fee")

	conv := (&common.ChainIDsConfigFile{ChainIDConfig: []common.ChainIDConfig{
		{ChainID: "bitcoin", ChainIDNum: 13, ChainType: common.ChainTypeBitcoinStr, BitcoinNetwork: "regtest"},
	}}).ToChainIDConverter()

	store := &fakeBtcStore{
		confirmed: &indexer.BlockPoint{Height: 120},
		tip:       &indexer.BlockPoint{Height: 123},
		utxos: map[string][]*indexer.UTXO{
			"bridge": {{Value: 1_000}, {Value: 2_000}, {Value: 3_000}},
			"fee":    {{Value: 500}},
		},
	}

	w := NewTelemetryWorker(nil, nil, nil, nil,
		map[string]BitcoinTelemetryStore{"bitcoin": store},
		map[string]BitcoinBaseRateFn{"bitcoin": func(context.Context) (int64, bool, error) { return 2_500, true, nil }},
		&oracleCore.AppConfig{ChainIDConverter: conv, BridgingAddressesManager: manager},
		time.Second, hclog.NewNullLogger())

	w.executeBitcoin(context.Background())

	gauges := map[string]float32{}

	for _, interval := range sink.Data() {
		interval.RLock()

		for k, v := range interval.Gauges {
			gauges[k] = v.Value
		}

		interval.RUnlock()
	}

	require.Equal(t, float32(120), gauges["t.indexers.bitcoin_confirmed_height.bitcoin"])
	require.Equal(t, float32(123), gauges["t.indexers.bitcoin_head_height.bitcoin"])
	require.Equal(t, float32(3), gauges["t.batcher.bitcoin_bridge_utxo_count.bitcoin"])
	require.Equal(t, float32(6_000), gauges["t.batcher.hotwallet_bitcoinBridging_low.bitcoin"])
	require.Equal(t, float32(500), gauges["t.batcher.hotwallet_fee_low.bitcoin"])
	require.Equal(t, float32(2_500), gauges["t.batcher.bitcoin_base_rate_sat_per_kvb.bitcoin"])

	t.Run("no confirmed block yet reports nothing and does not panic", func(t *testing.T) {
		empty := NewTelemetryWorker(nil, nil, nil, nil,
			map[string]BitcoinTelemetryStore{"bitcoin": &fakeBtcStore{}}, nil,
			&oracleCore.AppConfig{ChainIDConverter: conv, BridgingAddressesManager: manager},
			time.Second, hclog.NewNullLogger())

		empty.executeBitcoin(context.Background())
	})
}
