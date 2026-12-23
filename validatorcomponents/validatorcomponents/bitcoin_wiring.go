package validatorcomponents

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"

	"github.com/Ethernal-Tech/apex-bridge/batcher/batcher"
	batcherCore "github.com/Ethernal-Tech/apex-bridge/batcher/core"
	"github.com/Ethernal-Tech/apex-bridge/common"
	bitcoinOracleCore "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	bitcoinOracle "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/oracle"
	btcutils "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/utils"
	oracleCommonCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/api/controllers"
	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/bitcoindeposits"
	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/core"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	indexerbbolt "github.com/Ethernal-Tech/bitcoin-infrastructure/indexer/db/bbolt"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/hashicorp/go-hclog"
)

// bitcoinComponents is the Bitcoin part of the validator components.
type bitcoinComponents struct {
	dbs bitcoinIndexerDbs
	// oracle is nil when no Bitcoin chain is left
	oracle *bitcoinOracle.OracleImpl
	// oracleDbs and batcherDbs are views of the same database objects: the oracle writes what the batcher
	// reads
	oracleDbs  map[string]indexer.Database
	batcherDbs map[string]batcher.BitcoinIndexerStore
	// dropped are the Bitcoin chains left out because they have no bridging or fee address
	dropped []string
}

// newBitcoinOracleFn builds the Bitcoin oracle over the databases it is given.
type newBitcoinOracleFn func(dbs map[string]indexer.Database) (*bitcoinOracle.OracleImpl, error)

// buildBitcoinComponents prepares the Bitcoin chains of the config: a chain the addresses manager has no
// address for (its registration could not be derived) is dropped with an error log, from the oracle
// config and the batcher config, so the other chains still start and the oracles refund every request
// toward it; the indexer databases of the rest are opened, the tx type is registered and the oracle is
// built over them by newOracle. The caller closes the databases.
func buildBitcoinComponents(
	dbsPath string,
	appConfig *core.AppConfig,
	oracleConfig *oracleCommonCore.AppConfig,
	batcherConfig *batcherCore.BatcherManagerConfiguration,
	typeRegister common.TypeRegister,
	newOracle newBitcoinOracleFn,
	logger hclog.Logger,
) (*bitcoinComponents, error) {
	result := &bitcoinComponents{}

	for chainID := range oracleConfig.BitcoinChains {
		if len(oracleConfig.GetBridgingMultisigAddresses(chainID)) > 0 && oracleConfig.GetFeeMultisigAddress(chainID) != "" {
			continue
		}

		logger.Error("The bitcoin chain has no bridging address, it is left out and requests toward it are refunded",
			"chainID", chainID)

		// one place owns the whole drop: the oracle, the app (relayer imitator) and the batcher configs.
		// A request toward the chain then finds no destination config (GetChainConfigResult is empty), is
		// invalid and refunded, see oracle_cardano/.../bridging_requested_processor_skyline.go
		delete(oracleConfig.BitcoinChains, chainID)
		delete(appConfig.BitcoinChains, chainID)
		result.dropped = append(result.dropped, chainID)

		batcherConfig.Chains = slices.DeleteFunc(batcherConfig.Chains, func(c batcherCore.ChainConfig) bool {
			return c.ChainID == chainID
		})
	}

	dbs, err := openBitcoinIndexerDbs(dbsPath, oracleConfig.BitcoinChains)
	if err != nil {
		return nil, err
	}

	result.dbs = dbs
	result.oracleDbs = dbs.forOracle()
	result.batcherDbs = dbs.forBatcher()

	oracleCommonCore.RegisterBitcoinChains(typeRegister, oracleConfig, reflect.TypeOf(bitcoinOracleCore.BitcoinTx{}))

	if len(oracleConfig.BitcoinChains) == 0 {
		return result, nil
	}

	result.oracle, err = newOracle(result.oracleDbs)
	if err != nil {
		_ = dbs.close()

		return nil, fmt.Errorf("failed to create oracle_bitcoin. err %w", err)
	}

	return result, nil
}

// bitcoinIndexerDbs are the open indexer databases of the Bitcoin chains, by chain id. bbolt locks
// its file, so the oracle (which writes it), the batcher, the API and the telemetry worker all share
// these objects; the validator components close them last.
type bitcoinIndexerDbs map[string]*indexerbbolt.BBoltDatabase

// openBitcoinIndexerDbs opens the indexer database of every Bitcoin chain of the config at
// dbsPath/<chainID>.db, the place the other chains' indexer databases are. On an error the ones
// already opened are closed.
func openBitcoinIndexerDbs(
	dbsPath string, chains map[string]*oracleCommonCore.BitcoinChainConfig,
) (bitcoinIndexerDbs, error) {
	dbs := make(bitcoinIndexerDbs, len(chains))

	for _, chain := range chains {
		db, err := indexerbbolt.NewDatabase(filepath.Join(dbsPath, chain.ChainID+".db"))
		if err != nil {
			_ = dbs.close()

			return nil, fmt.Errorf("failed to open oracle indexer db for `%s`: %w", chain.ChainID, err)
		}

		dbs[chain.ChainID] = db
	}

	return dbs, nil
}

func (d bitcoinIndexerDbs) close() error {
	errs := make([]error, 0)

	for chainID, db := range d {
		if err := db.Close(); err != nil {
			errs = append(errs, fmt.Errorf("failed to close bitcoin indexer db of %s. err %w", chainID, err))
		}
	}

	return errors.Join(errs...)
}

// forOracle is the view the Bitcoin oracle takes: the full database.
func (d bitcoinIndexerDbs) forOracle() map[string]indexer.Database {
	result := make(map[string]indexer.Database, len(d))
	for chainID, db := range d {
		result[chainID] = db
	}

	return result
}

// forBatcher is the view the Bitcoin batcher takes: the confirmed view and the fee statistics.
func (d bitcoinIndexerDbs) forBatcher() map[string]batcher.BitcoinIndexerStore {
	result := make(map[string]batcher.BitcoinIndexerStore, len(d))
	for chainID, db := range d {
		result[chainID] = db
	}

	return result
}

func (d bitcoinIndexerDbs) forTelemetry() map[string]BitcoinTelemetryStore {
	result := make(map[string]BitcoinTelemetryStore, len(d))
	for chainID, db := range d {
		result[chainID] = db
	}

	return result
}

// bitcoinDepositTrackers are the conflict sources of the API, by chain id. Each has a database of its
// own, closed after the API and the trackers have stopped.
type bitcoinDepositTrackers map[string]*bitcoindeposits.Tracker

func (d bitcoinDepositTrackers) close() error {
	errs := make([]error, 0)

	for chainID, tracker := range d {
		if err := tracker.Close(); err != nil {
			errs = append(errs, fmt.Errorf("failed to close bitcoin deposits db of %s. err %w", chainID, err))
		}
	}

	return errors.Join(errs...)
}

// bitcoinChainsForAPI is what the API reads of every Bitcoin chain: its indexer's confirmed view, the
// scripts of its bridging addresses, and the tracker of unconfirmed deposits, which the caller runs and
// closes.
func bitcoinChainsForAPI(
	ctx context.Context, dbsPath string, config *oracleCommonCore.AppConfig, dbs bitcoinIndexerDbs, logger hclog.Logger,
) (_ map[string]*controllers.BitcoinChainAPI, _ bitcoinDepositTrackers, err error) {
	result := make(map[string]*controllers.BitcoinChainAPI, len(dbs))
	trackers := make(bitcoinDepositTrackers, len(dbs))

	defer func() {
		if err != nil {
			_ = trackers.close()
		}
	}()

	for chainID, chainConfig := range config.BitcoinChains {
		network, err := btcutils.Network(chainConfig)
		if err != nil {
			return nil, nil, err
		}

		scripts, err := btcutils.PkScripts(network, config.GetBridgingMultisigAddresses(chainID)...)
		if err != nil {
			return nil, nil, fmt.Errorf("bridging addresses of chain %s: %w", chainID, err)
		}

		client, err := provider.NewBitcoindClient(chainConfig.NodeRPC.ProviderConfig(network))
		if err != nil {
			return nil, nil, fmt.Errorf("bitcoin node client of chain %s: %w", chainID, err)
		}

		tracker, err := bitcoindeposits.NewTracker(
			ctx, filepath.Join(dbsPath, chainID+"_deposits.db"), client, dbs[chainID], scripts,
			logger.Named("deposits_"+chainID))
		if err != nil {
			return nil, nil, fmt.Errorf("chain %s: %w", chainID, err)
		}

		trackers[chainID] = tracker
		result[chainID] = &controllers.BitcoinChainAPI{DB: dbs[chainID], BridgeScripts: scripts, Conflicts: tracker}
	}

	return result, trackers, nil
}

// bitcoinBaseRates builds, for every Bitcoin chain, the function the telemetry worker reads the base
// fee rate of the batcher with: the same fee source (the indexer's fee statistics checked against the
// node) and settings the batcher builds. A chain whose source cannot be built has no base rate
// metric; that is logged by the caller and does not stop the validator.
func bitcoinBaseRates(
	chains map[string]*oracleCommonCore.BitcoinChainConfig, dbs bitcoinIndexerDbs,
) (map[string]BitcoinBaseRateFn, map[string]error) {
	rates := make(map[string]BitcoinBaseRateFn, len(chains))
	failed := map[string]error{}

	for chainID, chainConfig := range chains {
		fn, err := newBitcoinBaseRate(chainConfig, dbs[chainID])
		if err != nil {
			failed[chainID] = err

			continue
		}

		rates[chainID] = fn
	}

	return rates, failed
}

func newBitcoinBaseRate(
	chainConfig *oracleCommonCore.BitcoinChainConfig, db BitcoinTelemetryStore,
) (BitcoinBaseRateFn, error) {
	cfg := &chainConfig.BitcoinChainConfig

	network, err := cfg.ParsedNetwork()
	if err != nil {
		return nil, err
	}

	nodeCfg := cfg.NodeRPC.ProviderConfig(network)
	nodeCfg.MaxFeeRate = provider.FeeRate(float64(cfg.FeeRate.MaxFeeRateSatPerKvB) / 1000) //nolint:mnd

	client, err := provider.NewBitcoindClient(nodeCfg)
	if err != nil {
		return nil, fmt.Errorf("bitcoin node client: %w", err)
	}

	source, err := indexer.NewFeeRateSource(db, client, indexer.FeeRateConfig{
		HeightRoundingThreshold: cfg.FeeRate.HeightRoundingThreshold,
		TipOffset:               cfg.FeeRate.TipOffset,
		NoBatchPeriodPercent:    cfg.FeeRate.NoBatchPeriodPercent,
		Window:                  cfg.FeeRate.Window,
		MaxTipLag:               cfg.FeeRate.MaxTipLag,
		MinFeeRate:              indexer.FeeRateSatPerKvB(cfg.FeeRate.MinFeeRateSatPerKvB),
		MaxFeeRate:              indexer.FeeRateSatPerKvB(cfg.FeeRate.MaxFeeRateSatPerKvB),
	})
	if err != nil {
		return nil, fmt.Errorf("fee rate source: %w", err)
	}

	return func(ctx context.Context) (int64, bool, error) {
		ref, err := source.Reference(ctx)
		if err != nil {
			if errors.Is(err, indexer.ErrNonActiveFeePeriod) {
				// no batch is made near the rounding boundary, so there is no rate to report
				return 0, false, nil
			}

			return 0, false, err
		}

		return int64(ref.BaseRate), true, nil
	}, nil
}
