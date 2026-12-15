package relayermanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	cardanotx "github.com/Ethernal-Tech/apex-bridge/cardano"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/Ethernal-Tech/apex-bridge/relayer/core"
	databaseaccess "github.com/Ethernal-Tech/apex-bridge/relayer/database_access"
	"github.com/Ethernal-Tech/apex-bridge/relayer/relayer"
	"github.com/Ethernal-Tech/cardano-infrastructure/logger"
	"github.com/Ethernal-Tech/cardano-infrastructure/secrets"
	secretsHelper "github.com/Ethernal-Tech/cardano-infrastructure/secrets/helper"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"
)

func TestRelayerManagerConfig(t *testing.T) {
	jsonData := []byte(`{
		"blockFrostUrl": "http://hello.com",
		"testnetMagic": 2,
		"potentialFee": 300000
		}`)

	rawMessage := json.RawMessage(jsonData)

	testCases := []struct {
		name           string
		runMode        common.VCRunMode
		includeDataDir bool
	}{
		{"Skyline mode", common.SkylineMode, true},
		{"Reactor mode", common.ReactorMode, false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			testDir, _, cleanup := setupTestSecretsManager(t)
			defer cleanup()

			relayerDataDir := ""
			if tc.includeDataDir {
				relayerDataDir = testDir
			}

			expectedConfig := &core.RelayerManagerConfiguration{
				RunMode: tc.runMode,
				Chains: map[string]core.ChainConfig{
					common.ChainIDStrPrime: {
						ChainType:      "Cardano",
						ChainSpecific:  rawMessage,
						RelayerDataDir: relayerDataDir,
					},
					common.ChainIDStrVector: {
						ChainType:      "CardaNo",
						ChainSpecific:  rawMessage,
						RelayerDataDir: relayerDataDir,
					},
				},
				Bridge: core.BridgeConfig{
					NodeURL:              "dummyNode", // will be our node,
					SmartContractAddress: "0x3786783",
				},
				PullTimeMilis: 1000,
				Logger: logger.LoggerConfig{
					LogFilePath:   filepath.Join(testDir, "relayer_logs"),
					LogLevel:      hclog.Debug,
					JSONLogFormat: false,
					AppendFile:    true,
				},
			}

			configFilePath := filepath.Join(testDir, "config.json")

			bytes, err := json.Marshal(expectedConfig)
			require.NoError(t, err)

			require.NoError(t, os.WriteFile(configFilePath, bytes, 0770))

			loadedConfig, err := LoadConfig(configFilePath)
			require.NoError(t, err)

			assert.NotEmpty(t, loadedConfig.Chains)

			for chainID, chainConfig := range loadedConfig.Chains {
				chainConfig.ChainID = chainID
				expectedOp, err := relayer.GetChainSpecificOperations(chainConfig, eth.Chain{}, tc.runMode, hclog.NewNullLogger())
				require.NoError(t, err)

				loadedOp, err := relayer.GetChainSpecificOperations(chainConfig, eth.Chain{}, tc.runMode, hclog.NewNullLogger())
				require.NoError(t, err)

				assert.Equal(t, expectedOp, loadedOp)
			}

			assert.Equal(t, expectedConfig.RunMode, loadedConfig.RunMode)
			assert.Equal(t, expectedConfig.Bridge, loadedConfig.Bridge)
			assert.Equal(t, expectedConfig.PullTimeMilis, loadedConfig.PullTimeMilis)
			assert.Equal(t, expectedConfig.Logger, loadedConfig.Logger)
		})
	}
}

func Test_getRelayersAndConfigurations(t *testing.T) {
	testDir, secretsMngr, cleanup := setupTestSecretsManager(t)
	defer cleanup()

	_, err := eth.CreateAndSaveRelayerEVMPrivateKey(secretsMngr, common.ChainIDStrNexus, true)
	require.NoError(t, err)

	allRegisteredChains := []eth.Chain{
		{
			Id:        common.ChainIDIntPrime,
			ChainType: 0,
		},
		{
			Id:        common.ChainIDIntNexus,
			ChainType: 1,
		},
		{
			Id:        0x73,
			ChainType: 1,
		},
	}
	config := &core.RelayerManagerConfiguration{
		Chains: map[string]core.ChainConfig{
			common.ChainIDStrPrime: {
				ChainType: common.ChainTypeCardanoStr,
				DbsPath:   testDir,
				ChainSpecific: json.RawMessage([]byte(`{
					"blockFrostUrl": "http://hello.com"
				}`)),
				RelayerDataDir: testDir,
			},
			common.ChainIDStrVector: {
				ChainType:     common.ChainTypeCardanoStr,
				DbsPath:       testDir,
				ChainSpecific: json.RawMessage("{}"),
			},
			common.ChainIDStrNexus: {
				ChainType: common.ChainTypeEVMStr,
				DbsPath:   testDir,
				ChainSpecific: json.RawMessage([]byte(fmt.Sprintf(`{
					"dataDir": "%s"
				}`, testDir))),
			},
		},
		ChainIDConverter: common.NewTestChainIDConverter(),
	}

	relayers, operations, dbs, chainsConfigs, err := getRelayersAndConfigurations(
		&eth.BridgeSmartContractMock{}, allRegisteredChains, config, hclog.NewNullLogger())
	require.NoError(t, err, err)
	require.Len(t, relayers, 2)
	require.Len(t, operations, 2)
	require.Len(t, dbs, 2)
	require.Len(t, chainsConfigs, 2)
	require.True(t, chainsConfigs[common.ChainIDStrPrime].ChainID != "")
	require.True(t, chainsConfigs[common.ChainIDStrNexus].ChainID != "")

	// only the evm chain operations can report the relayer balance
	_, isReporter := operations[common.ChainIDStrPrime].(core.BalanceReporter)
	require.False(t, isReporter)

	nexusReporter, isReporter := operations[common.ChainIDStrNexus].(core.BalanceReporter)
	require.True(t, isReporter)
	require.True(t, ethcommon.IsHexAddress(nexusReporter.GetRelayerAddress()))
}

// AD-1274: when a chain fails to initialize, the operations and relayer databases of the chains
// before it are closed, so an in-process retry can open the Bitcoin submission store (and the
// relayer database) again instead of finding the bbolt files locked.
func Test_getRelayersAndConfigurations_ClosesResourcesOnFailure(t *testing.T) {
	t.Parallel()

	bitcoinChain := eth.Chain{Id: common.ChainIDIntBitcoin}
	failingChain := eth.Chain{Id: common.ChainIDIntPrime}

	for name, tc := range map[string]struct {
		chains []eth.Chain
		// prepare breaks something after the Bitcoin operations are created
		prepare      func(t *testing.T, config *core.RelayerManagerConfiguration, dbsPath string)
		relayerDBUse bool // the Bitcoin chain's relayer database was opened and must be reopenable
		errSub       string
	}{
		"a later chain fails": {
			chains: []eth.Chain{bitcoinChain, failingChain},
			prepare: func(_ *testing.T, config *core.RelayerManagerConfiguration, dbsPath string) {
				config.Chains[common.ChainIDStrPrime] = core.ChainConfig{ChainType: "unknown", DbsPath: dbsPath}
			},
			relayerDBUse: true,
			errSub:       "unknown chain type",
		},
		"the relayer database of the Bitcoin chain fails": {
			chains: []eth.Chain{bitcoinChain},
			prepare: func(t *testing.T, _ *core.RelayerManagerConfiguration, dbsPath string) {
				t.Helper()

				// a directory where the relayer database file should be: bbolt cannot open it
				require.NoError(t, os.MkdirAll(filepath.Join(dbsPath, common.ChainIDStrBitcoin+".db"), 0o750))
			},
			errSub: "could not open db",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			dbsPath := filepath.Join(dir, "dbs")
			config := &core.RelayerManagerConfiguration{
				Chains: map[string]core.ChainConfig{
					common.ChainIDStrBitcoin: bitcoinRelayerChainConfig(t, dir, dbsPath),
				},
				ChainIDConverter: common.NewTestChainIDConverter(),
			}
			config.ChainIDConverter.StrToInt[common.ChainIDStrBitcoin] = common.ChainIDIntBitcoin
			config.ChainIDConverter.IntToStr[common.ChainIDIntBitcoin] = common.ChainIDStrBitcoin

			tc.prepare(t, config, dbsPath)

			_, _, _, _, err := getRelayersAndConfigurations(
				&eth.BridgeSmartContractMock{}, tc.chains, config, hclog.NewNullLogger())
			require.ErrorContains(t, err, tc.errSub)

			// the store of the Bitcoin operations is free again (it opens with a 1 s lock timeout)
			store, err := relayer.NewBitcoinSubmissionStore(
				filepath.Join(dbsPath, common.ChainIDStrBitcoin+"_bitcoin_relayer.db"), common.ChainIDStrBitcoin)
			require.NoError(t, err, "the Bitcoin submission store is still locked")
			require.NoError(t, store.Close())

			if tc.relayerDBUse {
				db, err := bbolt.Open(filepath.Join(dbsPath, common.ChainIDStrBitcoin+".db"), 0o600,
					&bbolt.Options{Timeout: time.Second})
				require.NoError(t, err, "the relayer database is still locked")
				require.NoError(t, db.Close())
			}
		})
	}
}

// AD-1274: when telemetry fails to start, Start launches no relayer and releases the Bitcoin
// submission store and the relayer database; the CLI does not call Stop after a failed Start. A
// Stop after it closes nothing twice.
func TestRelayerManagerStart_TelemetryFailureRollsBack(t *testing.T) {
	t.Parallel()

	env := newManagerEnv(t)
	worker := &countingRelayer{}
	tel := &fakeTelemetry{startErr: errors.New("prometheus down")}
	rm := env.manager(worker, tel)

	require.ErrorContains(t, rm.Start(), "prometheus down")
	require.Equal(t, int32(1), tel.closed.Load(), "a partly started telemetry is closed")
	env.requireReleased(t)

	// with the fix the relayer is never launched, so the count stays 0 whatever the timing; the
	// window only gives a relayer goroutine launched before the failure time to show up
	require.Never(t, func() bool { return worker.started.Load() > 0 }, 200*time.Millisecond, 10*time.Millisecond,
		"a relayer runs after the failed Start")

	require.NoError(t, rm.Stop())
	require.Equal(t, int32(1), tel.closed.Load(), "telemetry closed twice")
	require.Equal(t, int32(1), env.db.closed.Load(), "relayer database closed twice")
}

// AD-1274: a normal Stop waits for the relayers to return and then closes the chain operations
// (the Bitcoin submission store) and the relayer databases, so both files can be opened again.
func TestRelayerManagerStop_ReleasesResources(t *testing.T) {
	t.Parallel()

	env := newManagerEnv(t)
	// the relayer finishes its last round only when the test lets it
	worker := &countingRelayer{hold: make(chan struct{})}
	tel := &fakeTelemetry{}
	rm := env.manager(worker, tel)

	require.NoError(t, rm.Start())
	require.Eventually(t, func() bool { return worker.started.Load() == 1 }, 5*time.Second, 5*time.Millisecond)

	stopped := make(chan error, 1)

	go func() { stopped <- rm.Stop() }()

	// the relayer is still in its round: Stop must not return (and close what it uses)
	require.Never(t, func() bool { return len(stopped) > 0 }, 200*time.Millisecond, 10*time.Millisecond,
		"Stop returned before the relayer")
	require.Equal(t, int32(0), env.db.closed.Load(), "the relayer database closed under a running relayer")

	close(worker.hold)

	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Stop did not return after the relayer did")
	}

	require.Equal(t, int32(1), worker.exited.Load())
	require.Equal(t, int32(1), tel.closed.Load())
	require.Equal(t, int32(1), env.db.closed.Load())
	env.requireReleased(t)
}

// managerEnv is a Bitcoin chain with real operations (and so a real submission store) and a real
// relayer database, for the Start and Stop tests.
type managerEnv struct {
	dbsPath    string
	operations map[string]core.ChainOperations
	db         *countingDB
}

func newManagerEnv(t *testing.T) *managerEnv {
	t.Helper()

	dir := t.TempDir()
	dbsPath := filepath.Join(dir, "dbs")
	chainConfig := bitcoinRelayerChainConfig(t, dir, dbsPath)
	chainConfig.ChainID = common.ChainIDStrBitcoin

	ops, err := relayer.GetChainSpecificOperations(chainConfig, eth.Chain{}, common.ReactorMode, hclog.NewNullLogger())
	require.NoError(t, err)

	db, err := databaseaccess.NewDatabase(filepath.Join(dbsPath, common.ChainIDStrBitcoin+".db"))
	require.NoError(t, err)

	return &managerEnv{
		dbsPath:    dbsPath,
		operations: map[string]core.ChainOperations{common.ChainIDStrBitcoin: ops},
		db:         &countingDB{Database: db},
	}
}

func (e *managerEnv) manager(worker core.Relayer, tel telemetryService) *RelayerManagerImpl {
	return &RelayerManagerImpl{
		cardanoRelayers: []core.Relayer{worker},
		operations:      e.operations,
		dbs:             []core.Database{e.db},
		telemetry:       tel,
		telemetryWorker: NewTelemetryWorker(e.operations, time.Hour, hclog.NewNullLogger()),
		logger:          hclog.NewNullLogger(),
	}
}

// requireReleased opens the submission store and the relayer database again; both open with a
// 1 s lock timeout, so they fail while the manager still holds them.
func (e *managerEnv) requireReleased(t *testing.T) {
	t.Helper()

	store, err := relayer.NewBitcoinSubmissionStore(
		filepath.Join(e.dbsPath, common.ChainIDStrBitcoin+"_bitcoin_relayer.db"), common.ChainIDStrBitcoin)
	require.NoError(t, err, "the Bitcoin submission store is still locked")
	require.NoError(t, store.Close())

	relayerDB, err := bbolt.Open(filepath.Join(e.dbsPath, common.ChainIDStrBitcoin+".db"), 0o600,
		&bbolt.Options{Timeout: time.Second})
	require.NoError(t, err, "the relayer database is still locked")
	require.NoError(t, relayerDB.Close())
}

// countingDB counts the Close calls of a relayer database.
type countingDB struct {
	core.Database
	closed atomic.Int32
}

func (d *countingDB) Close() error {
	d.closed.Add(1)

	return d.Database.Close()
}

// countingRelayer counts its starts and returns when its context ends and, when hold is set, after
// hold is closed (a round still running at cancellation).
type countingRelayer struct {
	started atomic.Int32
	exited  atomic.Int32
	hold    chan struct{}
}

func (r *countingRelayer) Start(ctx context.Context) {
	r.started.Add(1)
	<-ctx.Done()

	if r.hold != nil {
		<-r.hold
	}

	r.exited.Add(1)
}

type fakeTelemetry struct {
	startErr error
	closed   atomic.Int32
}

func (f *fakeTelemetry) Start() error { return f.startErr }

func (f *fakeTelemetry) Close(context.Context) error {
	f.closed.Add(1)

	return nil
}

func (f *fakeTelemetry) IsEnabled() bool { return true }

// bitcoinRelayerChainConfig is a Bitcoin relayer chain config with a stored relayer key. The node is
// not contacted while the operations are created.
func bitcoinRelayerChainConfig(t *testing.T, dir, dbsPath string) core.ChainConfig {
	t.Helper()

	dataDir := filepath.Join(dir, "stp")

	mngr, err := secretsHelper.CreateSecretsManager(&secrets.SecretsManagerConfig{Type: secrets.Local, Path: dataDir})
	require.NoError(t, err)

	_, err = bitcointx.GenerateAndStoreRelayerBitcoinKey(mngr, common.ChainIDStrBitcoin, false)
	require.NoError(t, err)

	cfg := bitcointx.BitcoinChainConfig{
		Network:           "regtest",
		NodeRPC:           bitcointx.NodeRPC{URL: "http://127.0.0.1:1", User: "u", Password: "p"},
		MinFeeForBridging: big.NewInt(10_000_000_000_000),
		FeeRate:           bitcointx.FeeRate{MaxFeeRateSatPerKvB: 500_000},
		StuckTx:           bitcointx.StuckTx{MaxBoostFeeRateSatPerKvB: 500_000, MaxBoostFeeSats: 100_000},
	}
	cfg.ApplyDefaults()

	raw, err := json.Marshal(cfg)
	require.NoError(t, err)

	return core.ChainConfig{
		ChainType:      common.ChainTypeBitcoinStr,
		DbsPath:        dbsPath,
		ChainSpecific:  raw,
		RelayerDataDir: dataDir,
	}
}

func setupTestSecretsManager(t *testing.T) (string, secrets.SecretsManager, func()) {
	t.Helper()

	testDir, err := os.MkdirTemp("", "rl-mngr-config")
	require.NoError(t, err)

	secretsMngr, err := secretsHelper.CreateSecretsManager(&secrets.SecretsManagerConfig{
		Path: testDir,
		Type: secrets.Local,
	})
	require.NoError(t, err)

	for _, chainID := range []string{common.ChainIDStrPrime, common.ChainIDStrVector} {
		_, err = cardanotx.GenerateWallet(secretsMngr, chainID, true, true)
		require.NoError(t, err)
	}

	cleanup := func() { os.RemoveAll(testDir) }

	return testDir, secretsMngr, cleanup
}
