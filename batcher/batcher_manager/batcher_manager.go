package batchermanager

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/Ethernal-Tech/apex-bridge/batcher/batcher"
	"github.com/Ethernal-Tech/apex-bridge/batcher/core"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	eventTrackerStore "github.com/Ethernal-Tech/blockchain-event-tracker/store"
	"github.com/Ethernal-Tech/cardano-infrastructure/indexer"
	"github.com/Ethernal-Tech/cardano-infrastructure/secrets"
	solanaTrackerStore "github.com/Ethernal-Tech/solana-infrastructure/tracker/store"
	"github.com/hashicorp/go-hclog"
)

type BatchManagerImpl struct {
	ctx      context.Context
	config   *core.BatcherManagerConfiguration
	batchers []core.Batcher
	wg       sync.WaitGroup
}

var _ core.BatcherManager = (*BatchManagerImpl)(nil)

func NewBatcherManager(
	ctx context.Context,
	config *core.BatcherManagerConfiguration,
	secretsManager secrets.SecretsManager,
	bridgeSmartContract eth.IBridgeSmartContract,
	cardanoIndexerDbs map[string]indexer.Database,
	ethIndexerDbs map[string]eventTrackerStore.EventTrackerStore,
	solanaIndexerDbs map[string]solanaTrackerStore.StorageHandler,
	bitcoinIndexerDbs map[string]batcher.BitcoinIndexerStore,
	bridgingRequestStateUpdater common.BridgingRequestStateUpdater,
	bridgingAddressesManager common.BridgingAddressesManager,
	bridgingAddressesCoordinator common.BridgingAddressesCoordinator,
	logger hclog.Logger,
) (*BatchManagerImpl, error) {
	var (
		err      error
		batchers = make([]core.Batcher, 0, len(config.Chains))
	)

	for _, chainConfig := range config.Chains {
		chainLogger := logger.Named(strings.ToUpper(chainConfig.ChainID))

		var operations core.ChainOperations

		switch strings.ToLower(chainConfig.ChainType) {
		case common.ChainTypeCardanoStr:
			operations, err = getCardanoOperations(GetCardanoOpsParams{
				Config:                       chainConfig,
				ChainIDConverter:             config.ChainIDConverter,
				CardanoIndexerDBs:            cardanoIndexerDbs,
				SecretsManager:               secretsManager,
				BridgingAddressesManager:     bridgingAddressesManager,
				BridgingAddressesCoordinator: bridgingAddressesCoordinator,
				Logger:                       logger,
			})
			if err != nil {
				return nil, err
			}
		case common.ChainTypeEVMStr:
			operations, err = getEthOperations(chainConfig, ethIndexerDbs, secretsManager, logger)
			if err != nil {
				return nil, err
			}
		case common.ChainTypeSolanaStr:
			operations, err = getSolanaOperations(GetSolanaOpsParams{
				Config:          chainConfig,
				SolanaIndexerDB: solanaIndexerDbs,
				SecretsManager:  secretsManager,
				Logger:          logger,
			})
			if err != nil {
				return nil, err
			}
		case common.ChainTypeBitcoinStr:
			operations, err = getBitcoinOperations(GetBitcoinOpsParams{
				Config:              chainConfig,
				ChainIDConverter:    config.ChainIDConverter,
				BitcoinIndexerDBs:   bitcoinIndexerDbs,
				SecretsManager:      secretsManager,
				BridgeSmartContract: bridgeSmartContract,
				Logger:              chainLogger,
			})
			if err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("unknown chain type: %s", chainConfig.ChainType)
		}

		batcher := batcher.NewBatcher(
			&core.BatcherConfiguration{
				Chain:            chainConfig,
				ChainIDConverter: config.ChainIDConverter,
				PullTimeMilis:    config.PullTimeMilis,
			},
			operations,
			bridgeSmartContract,
			bridgingRequestStateUpdater,
			bridgingAddressesManager,
			bridgingAddressesCoordinator,
			chainLogger)

		batchers = append(batchers, batcher)
	}

	return &BatchManagerImpl{
		ctx:      ctx,
		config:   config,
		batchers: batchers,
	}, nil
}

func (bm *BatchManagerImpl) Start() {
	for _, b := range bm.batchers {
		bm.wg.Add(1)

		go func() {
			defer bm.wg.Done()

			b.Start(bm.ctx)
		}()
	}
}

// Wait implements core.BatcherManager.
func (bm *BatchManagerImpl) Wait() {
	bm.wg.Wait()
}

type GetCardanoOpsParams struct {
	Config                       core.ChainConfig
	ChainIDConverter             *common.ChainIDConverter
	CardanoIndexerDBs            map[string]indexer.Database
	SecretsManager               secrets.SecretsManager
	BridgingAddressesManager     common.BridgingAddressesManager
	BridgingAddressesCoordinator common.BridgingAddressesCoordinator
	Logger                       hclog.Logger
}

type GetSolanaOpsParams struct {
	Config             core.ChainConfig
	ChainIDConverter   *common.ChainIDConverter
	SolanaIndexerDB    map[string]solanaTrackerStore.StorageHandler
	SecretsManager     secrets.SecretsManager
	TxProviderEndpoint string
	Logger             hclog.Logger
}

type GetBitcoinOpsParams struct {
	Config              core.ChainConfig
	ChainIDConverter    *common.ChainIDConverter
	BitcoinIndexerDBs   map[string]batcher.BitcoinIndexerStore
	SecretsManager      secrets.SecretsManager
	BridgeSmartContract eth.IBridgeSmartContract
	Logger              hclog.Logger
}

func getCardanoOperations(params GetCardanoOpsParams) (core.ChainOperations, error) {
	chainID := params.Config.ChainID

	db, exists := params.CardanoIndexerDBs[chainID]
	if !exists {
		return nil, fmt.Errorf("database not exists for chain: %s", chainID)
	}

	operations, err := batcher.NewCardanoChainOperations(
		params.Config.ChainSpecific,
		params.ChainIDConverter,
		db,
		params.SecretsManager,
		chainID,
		params.BridgingAddressesManager,
		params.BridgingAddressesCoordinator,
		params.Logger,
	)
	if err != nil {
		return nil, err
	}

	return operations, nil
}

func getEthOperations(
	config core.ChainConfig, ethIndexerDbs map[string]eventTrackerStore.EventTrackerStore,
	secretsManager secrets.SecretsManager, logger hclog.Logger,
) (core.ChainOperations, error) {
	db, exists := ethIndexerDbs[config.ChainID]
	if !exists {
		return nil, fmt.Errorf("database not exists for chain: %s", config.ChainID)
	}

	operations, err := batcher.NewEVMChainOperations(
		config.ChainSpecific, secretsManager, db, config.ChainID, logger)
	if err != nil {
		return nil, err
	}

	return operations, nil
}

func getSolanaOperations(params GetSolanaOpsParams) (core.ChainOperations, error) {
	chainID := params.Config.ChainID

	db, exists := params.SolanaIndexerDB[chainID]
	if !exists {
		return nil, fmt.Errorf("database not exists for chain: %s", chainID)
	}

	operations, err := batcher.NewSolanaChainOperations(
		params.Config.ChainSpecific,
		params.ChainIDConverter,
		db,
		params.SecretsManager,
		params.Config.ChainID,
		params.Logger,
	)
	if err != nil {
		return nil, err
	}

	return operations, nil
}

func getBitcoinOperations(params GetBitcoinOpsParams) (core.ChainOperations, error) {
	chainID := params.Config.ChainID

	db, exists := params.BitcoinIndexerDBs[chainID]
	if !exists {
		return nil, fmt.Errorf("database not exists for chain: %s", chainID)
	}

	operations, err := batcher.NewBitcoinChainOperations(
		params.Config.ChainSpecific,
		params.ChainIDConverter,
		db,
		params.SecretsManager,
		chainID,
		params.BridgeSmartContract,
		params.Logger,
	)
	if err != nil {
		return nil, err
	}

	return operations, nil
}
