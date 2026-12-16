package relayermanager

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	ethtxhelper "github.com/Ethernal-Tech/apex-bridge/eth/txhelper"
	"github.com/Ethernal-Tech/apex-bridge/relayer/core"
	databaseaccess "github.com/Ethernal-Tech/apex-bridge/relayer/database_access"
	"github.com/Ethernal-Tech/apex-bridge/relayer/relayer"
	"github.com/Ethernal-Tech/apex-bridge/telemetry"
	"github.com/hashicorp/go-hclog"
)

const (
	telemetryCloseTimeout = 5 * time.Second
	// workersStopTimeout bounds how long Stop waits for the relayers and the telemetry worker to
	// return before it closes the resources they use
	workersStopTimeout = 30 * time.Second
)

// telemetryService is the part of telemetry.Telemetry the manager uses.
type telemetryService interface {
	Start() error
	Close(ctx context.Context) error
	IsEnabled() bool
}

var _ telemetryService = (*telemetry.Telemetry)(nil)

type RelayerManagerImpl struct {
	config          *core.RelayerManagerConfiguration
	cardanoRelayers []core.Relayer
	operations      map[string]core.ChainOperations
	// dbs are the relayer databases, closed with the operations by Stop or a failed Start
	dbs             []core.Database
	telemetry       telemetryService
	telemetryWorker *TelemetryWorker
	cancelCtx       context.CancelFunc
	// workers are the relayer and telemetry worker goroutines Start launched
	workers sync.WaitGroup
	// releaseOnce closes the telemetry, the operations and the databases once, whether a failed
	// Start, Stop or both get there
	releaseOnce sync.Once
	logger      hclog.Logger
}

var _ core.RelayerManager = (*RelayerManagerImpl)(nil)

func NewRelayerManager(
	ctx context.Context,
	config *core.RelayerManagerConfiguration,
	logger hclog.Logger,
) (*RelayerManagerImpl, error) {
	var (
		allRegisteredChains []eth.Chain
		relayers            []core.Relayer
		txHelper            = eth.NewEthHelperWrapper(
			logger.Named("bridge_smart_contract"),
			ethtxhelper.WithNodeURL(config.Bridge.NodeURL),
			ethtxhelper.WithInitClientAndChainIDFn(context.Background()),
			ethtxhelper.WithDynamicTx(config.Bridge.DynamicTx))
		bridgeSmartContract = eth.NewBridgeSmartContract(
			config.Bridge.SmartContractAddress, txHelper, config.ChainIDConverter)
	)

	err := common.RetryForever(ctx, 2*time.Second, func(ctxInner context.Context) (err error) {
		allRegisteredChains, err = bridgeSmartContract.GetAllRegisteredChains(ctxInner)
		if err != nil {
			logger.Error("Failed to GetAllRegisteredChains while creating Relayers. Retrying...", "err", err)
		}

		return err
	})
	if err != nil {
		return nil, fmt.Errorf("error while RetryForever of GetAllRegisteredChains. err: %w", err)
	}

	var (
		operations map[string]core.ChainOperations
		dbs        []core.Database
	)

	relayers, operations, dbs, config.Chains, err = getRelayersAndConfigurations(
		bridgeSmartContract, allRegisteredChains, config, logger)
	if err != nil {
		return nil, err
	}

	if logger.IsDebug() {
		for chainID := range config.Chains {
			data, err := bridgeSmartContract.GetValidatorsChainData(ctx, chainID)

			logger.Debug("Validators data per chain", "chain", chainID,
				"data", eth.GetChainValidatorsDataInfoString(chainID, data, config.ChainIDConverter), "err", err)
		}
	}

	return &RelayerManagerImpl{
		config:          config,
		cardanoRelayers: relayers,
		operations:      operations,
		dbs:             dbs,
		telemetry:       telemetry.NewTelemetry(config.Telemetry, logger.Named("telemetry")),
		telemetryWorker: NewTelemetryWorker(
			operations, config.Telemetry.PullTime, logger.Named("telemetry_worker")),
		logger: logger,
	}, nil
}

func (rm *RelayerManagerImpl) Start() error {
	ctx, cancelCtx := context.WithCancel(context.Background())
	rm.cancelCtx = cancelCtx

	// telemetry starts before any relayer: the caller does not call Stop after a failed Start, so
	// a failure here must leave nothing running and release the chain operations (the Bitcoin
	// submission store) and the relayer databases
	if rm.telemetry.IsEnabled() {
		if err := rm.telemetry.Start(); err != nil {
			cancelCtx()
			rm.release()

			return fmt.Errorf("failed to start telemetry. err: %w", err)
		}
	}

	for _, r := range rm.cardanoRelayers {
		rm.goWorker(func() { r.Start(ctx) })
	}

	for _, ops := range rm.operations {
		if runner, ok := ops.(core.Runner); ok {
			rm.goWorker(func() { runner.Run(ctx) })
		}
	}

	if rm.telemetry.IsEnabled() {
		rm.goWorker(func() { rm.telemetryWorker.Start(ctx) })
	}

	return nil
}

// Stop cancels the relayers and the telemetry worker, waits for them to return, and then closes
// the telemetry, the chain operations and the relayer databases (once, also after a failed Start).
func (rm *RelayerManagerImpl) Stop() error {
	rm.cancelCtx()

	done := make(chan struct{})

	go func() {
		rm.workers.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(workersStopTimeout):
		rm.logger.Error("relayers did not stop in time, closing their resources anyway",
			"timeout", workersStopTimeout)
	}

	rm.release()

	return nil
}

func (rm *RelayerManagerImpl) goWorker(fn func()) {
	rm.workers.Add(1)

	go func() {
		defer rm.workers.Done()

		fn()
	}()
}

// release closes the telemetry, the chain operations (the Bitcoin submission store) and the
// relayer databases, at most once.
func (rm *RelayerManagerImpl) release() {
	rm.releaseOnce.Do(func() {
		closeChainResources(rm.operations, rm.dbs, rm.logger)
		rm.closeTelemetry()
	})
}

func (rm *RelayerManagerImpl) closeTelemetry() {
	if !rm.telemetry.IsEnabled() {
		return
	}

	ctx, cancelCtx := context.WithTimeout(context.Background(), telemetryCloseTimeout)
	defer cancelCtx()

	if err := rm.telemetry.Close(ctx); err != nil {
		rm.logger.Error("failed to close telemetry", "err", err)
	}
}

func LoadConfig(path string) (*core.RelayerManagerConfiguration, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var appConfig core.RelayerManagerConfiguration

	err = json.NewDecoder(f).Decode(&appConfig)
	if err != nil {
		return nil, err
	}

	return &appConfig, nil
}

func getRelayersAndConfigurations(
	bridgeSmartContract eth.IBridgeSmartContract,
	allRegisteredChains []eth.Chain,
	config *core.RelayerManagerConfiguration,
	logger hclog.Logger,
) ([]core.Relayer, map[string]core.ChainOperations, []core.Database, map[string]core.ChainConfig, error) {
	logger.Debug("done GetAllRegisteredChains", "allRegisteredChains", allRegisteredChains)

	relayers := make([]core.Relayer, 0, len(allRegisteredChains))
	allOperations := make(map[string]core.ChainOperations, len(allRegisteredChains))
	newChainsConfigs := make(map[string]core.ChainConfig, len(allRegisteredChains))
	// the relayer databases opened so far, closed with the operations when a later chain fails or
	// Start fails
	dbs := make([]core.Database, 0, len(allRegisteredChains))

	for _, chainData := range allRegisteredChains {
		chainID := config.ChainIDConverter.ToChainIDStr(chainData.Id)

		chainConfig, exists := config.Chains[chainID]
		if !exists {
			logger.Warn("No configuration for registered chain", "chainID", chainID, "chainType", chainData.ChainType)

			continue
		}

		chainConfig.ChainID = chainID
		newChainsConfigs[chainID] = chainConfig

		operations, err := relayer.GetChainSpecificOperations(chainConfig, chainData, config.RunMode, logger)
		if err != nil {
			closeChainResources(allOperations, dbs, logger)

			return nil, nil, nil, nil, err
		}

		allOperations[chainID] = operations

		db, err := databaseaccess.NewDatabase(
			filepath.Join(chainConfig.DbsPath, chainConfig.ChainID+".db"))
		if err != nil {
			closeChainResources(allOperations, dbs, logger)

			return nil, nil, nil, nil, err
		}

		dbs = append(dbs, db)

		relayers = append(relayers, relayer.NewRelayer(
			&core.RelayerConfiguration{
				Bridge:        config.Bridge,
				Chain:         chainConfig,
				PullTimeMilis: config.PullTimeMilis,
			},
			bridgeSmartContract,
			operations,
			db,
			logger.Named(strings.ToUpper(chainConfig.ChainID)),
		))
	}

	return relayers, allOperations, dbs, newChainsConfigs, nil
}

// closeChainResources releases what getRelayersAndConfigurations created before it failed: the
// chain operations and the relayer databases. Without it the bbolt files stay locked and an
// in-process retry cannot open them.
func closeChainResources(operations map[string]core.ChainOperations, dbs []core.Database, logger hclog.Logger) {
	closeOperations(operations, logger)

	for _, db := range dbs {
		if err := db.Close(); err != nil {
			logger.Error("failed to close relayer database", "err", err)
		}
	}
}

// closeOperations closes the chain operations that hold resources (io.Closer, the Bitcoin
// submission store).
func closeOperations(operations map[string]core.ChainOperations, logger hclog.Logger) {
	for chainID, ops := range operations {
		if closer, ok := ops.(io.Closer); ok {
			if err := closer.Close(); err != nil {
				logger.Error("failed to close chain operations", "chain", chainID, "err", err)
			}
		}
	}
}
