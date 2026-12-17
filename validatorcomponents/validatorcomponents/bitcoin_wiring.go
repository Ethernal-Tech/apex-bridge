package validatorcomponents

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/Ethernal-Tech/apex-bridge/batcher/batcher"
	btcutils "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/utils"
	oracleCommonCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/api/controllers"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	indexerbbolt "github.com/Ethernal-Tech/bitcoin-infrastructure/indexer/db/bbolt"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
)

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

// bitcoinChainsForAPI is what the API reads of every Bitcoin chain: its indexer's confirmed view and
// the scripts of its bridging addresses. No conflict source is given (see
// controllers.BitcoinChainAPI.Conflicts).
func bitcoinChainsForAPI(
	config *oracleCommonCore.AppConfig, dbs bitcoinIndexerDbs,
) (map[string]*controllers.BitcoinChainAPI, error) {
	result := make(map[string]*controllers.BitcoinChainAPI, len(dbs))

	for chainID, chainConfig := range config.BitcoinChains {
		network, err := btcutils.Network(chainConfig)
		if err != nil {
			return nil, err
		}

		scripts, err := btcutils.PkScripts(network, config.GetBridgingMultisigAddresses(chainID)...)
		if err != nil {
			return nil, fmt.Errorf("bridging addresses of chain %s: %w", chainID, err)
		}

		result[chainID] = &controllers.BitcoinChainAPI{DB: dbs[chainID], BridgeScripts: scripts}
	}

	return result, nil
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

	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		URL:        cfg.NodeRPC.URL,
		User:       cfg.NodeRPC.User,
		Password:   cfg.NodeRPC.Password,
		CookieFile: cfg.NodeRPC.CookieFile,
		Network:    network,
		MaxFeeRate: provider.FeeRate(float64(cfg.FeeRate.MaxFeeRateSatPerKvB) / 1000), //nolint:mnd
	})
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
