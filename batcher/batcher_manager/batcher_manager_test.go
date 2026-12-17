package batchermanager

import (
	"context"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/batcher/batcher"
	"github.com/Ethernal-Tech/apex-bridge/batcher/core"
	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	cardanotx "github.com/Ethernal-Tech/apex-bridge/cardano"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	btcoracle "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	eventTrackerStore "github.com/Ethernal-Tech/blockchain-event-tracker/store"
	"github.com/Ethernal-Tech/cardano-infrastructure/indexer"
	"github.com/Ethernal-Tech/cardano-infrastructure/secrets"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

func TestBatcherManagerCreation(t *testing.T) {
	testDir, err := os.MkdirTemp("", "cardano-prime")
	require.NoError(t, err)

	defer func() {
		os.RemoveAll(testDir)
		os.Remove(testDir)
	}()

	secretsPath := filepath.Join(testDir, "stp")

	secretsMngr, err := common.GetSecretsManager(secretsPath, "", true)
	require.NoError(t, err)

	err = secretsMngr.SetSecret(secrets.ValidatorKey, []byte("6a9d5cf2d80878afcd6c268fc4972f23eab59ac258435d8c9ac5790b5e15da6d"))
	require.NoError(t, err)

	_, err = cardanotx.GenerateWallet(secretsMngr, "prime", true, true)
	require.NoError(t, err)

	t.Run("creation fails - invalid operations", func(t *testing.T) {
		invalidConfig := &core.BatcherManagerConfiguration{
			Chains: []core.ChainConfig{
				{
					ChainID:       common.ChainIDStrPrime,
					ChainType:     "Cardano",
					ChainSpecific: json.RawMessage(""),
				},
			},
		}

		_, err := NewBatcherManager(context.Background(),
			invalidConfig, secretsMngr, &eth.BridgeSmartContractMock{},
			map[string]indexer.Database{
				common.ChainIDStrPrime: &indexer.DatabaseMock{},
			}, map[string]eventTrackerStore.EventTrackerStore{
				common.ChainIDStrVector: eventTrackerStore.NewTestTrackerStore(t),
			}, nil, nil, &common.BridgingRequestStateUpdaterMock{ReturnNil: true}, nil, nil, hclog.NewNullLogger())
		require.ErrorContains(t, err, "failed to unmarshal Cardano configuration")
	})

	t.Run("creation fails - database for chain not exists", func(t *testing.T) {
		invalidConfig := &core.BatcherManagerConfiguration{
			Chains: []core.ChainConfig{
				{
					ChainID:       common.ChainIDStrPrime,
					ChainType:     "Cardano",
					ChainSpecific: json.RawMessage(""),
				},
			},
		}

		_, err := NewBatcherManager(context.Background(),
			invalidConfig, secretsMngr, &eth.BridgeSmartContractMock{},
			map[string]indexer.Database{}, map[string]eventTrackerStore.EventTrackerStore{}, nil, nil,
			&common.BridgingRequestStateUpdaterMock{ReturnNil: true}, nil, nil, hclog.NewNullLogger())
		require.ErrorContains(t, err, "database not exists")
	})

	t.Run("pass", func(t *testing.T) {
		invalidConfig := &core.BatcherManagerConfiguration{
			Chains: []core.ChainConfig{
				{
					ChainID:       common.ChainIDStrPrime,
					ChainType:     "Cardano",
					ChainSpecific: json.RawMessage([]byte(`{ "testnetMagic": 2, "socketPath": "./" }`)),
				},
			},
		}

		_, err := NewBatcherManager(context.Background(),
			invalidConfig, secretsMngr, &eth.BridgeSmartContractMock{},
			map[string]indexer.Database{
				common.ChainIDStrPrime: &indexer.DatabaseMock{},
			}, map[string]eventTrackerStore.EventTrackerStore{
				common.ChainIDStrVector: eventTrackerStore.NewTestTrackerStore(t),
			}, nil, nil, &common.BridgingRequestStateUpdaterMock{ReturnNil: true}, nil, nil, hclog.NewNullLogger())
		require.NoError(t, err)
	})

	t.Run("creation fails - bitcoin database for chain not exists", func(t *testing.T) {
		cfg := &core.BatcherManagerConfiguration{
			Chains: []core.ChainConfig{
				{ChainID: common.ChainIDStrBitcoin, ChainType: "bitcoin", ChainSpecific: json.RawMessage("{}")},
			},
		}

		_, err := NewBatcherManager(context.Background(),
			cfg, secretsMngr, &eth.BridgeSmartContractMock{},
			map[string]indexer.Database{}, map[string]eventTrackerStore.EventTrackerStore{}, nil, nil,
			&common.BridgingRequestStateUpdaterMock{ReturnNil: true}, nil, nil, hclog.NewNullLogger())
		require.ErrorContains(t, err, "database not exists for chain: bitcoin")
	})

	t.Run("creation fails - invalid bitcoin config", func(t *testing.T) {
		cfg := &core.BatcherManagerConfiguration{
			Chains: []core.ChainConfig{
				{ChainID: common.ChainIDStrBitcoin, ChainType: "Bitcoin", ChainSpecific: json.RawMessage("{}")},
			},
		}

		_, err := NewBatcherManager(context.Background(),
			cfg, secretsMngr, &eth.BridgeSmartContractMock{},
			map[string]indexer.Database{}, map[string]eventTrackerStore.EventTrackerStore{}, nil,
			map[string]batcher.BitcoinIndexerStore{common.ChainIDStrBitcoin: nil},
			&common.BridgingRequestStateUpdaterMock{ReturnNil: true}, nil, nil, hclog.NewNullLogger())
		require.ErrorContains(t, err, "minFeeForBridging")
	})
}

// unusedStore is an indexer store that is only handed over: nothing reads it while the operations are built.
type unusedStore struct{ batcher.BitcoinIndexerStore }

type fakeSettledBatches struct{}

func (fakeSettledBatches) GetSettledBatch(string, uint64) (*btcoracle.SettledBatch, error) {
	return nil, nil
}

// AD-1306: the Bitcoin chain operations that NewBatcherManager builds get the oracle's settled batches when the
// option is given, and none (they wait) when it is not.
func TestBatcherManagerBitcoinSettledBatchLookup(t *testing.T) {
	secretsMngr, err := common.GetSecretsManager(filepath.Join(t.TempDir(), "stp"), "", true)
	require.NoError(t, err)

	_, err = bitcointx.GenerateAndStoreBatcherBitcoinWallet(secretsMngr, common.ChainIDStrBitcoin, false)
	require.NoError(t, err)

	minFee, err := common.SatsToWei(big.NewInt(1000))
	require.NoError(t, err)

	cfg := bitcointx.BitcoinChainConfig{
		Network:           "regtest",
		MinFeeForBridging: minFee,
		NodeRPC:           bitcointx.NodeRPC{URL: "http://127.0.0.1:18443"},
		FeeRate:           bitcointx.FeeRate{MaxFeeRateSatPerKvB: 1_000_000},
		StuckTx:           bitcointx.StuckTx{MaxBoostFeeRateSatPerKvB: 1_000_000, MaxBoostFeeSats: 100_000},
	}
	cfg.ApplyDefaults()

	raw, err := json.Marshal(cfg)
	require.NoError(t, err)

	chain := core.ChainConfig{ChainID: common.ChainIDStrBitcoin, ChainType: "Bitcoin", ChainSpecific: raw}
	managerCfg := &core.BatcherManagerConfiguration{Chains: []core.ChainConfig{chain}}
	dbs := map[string]batcher.BitcoinIndexerStore{common.ChainIDStrBitcoin: unusedStore{}}

	for name, lookup := range map[string]batcher.BitcoinSettledBatchLookup{
		"with the option": fakeSettledBatches{}, "without it": nil,
	} {
		t.Run(name, func(t *testing.T) {
			var opts []Option
			if lookup != nil {
				opts = append(opts, WithBitcoinSettledBatchLookup(lookup))
			}

			// the manager builds with the option and existing callers (no option) still compile and work
			_, err := NewBatcherManager(context.Background(), managerCfg, secretsMngr, &eth.BridgeSmartContractMock{},
				map[string]indexer.Database{}, map[string]eventTrackerStore.EventTrackerStore{}, nil, dbs,
				&common.BridgingRequestStateUpdaterMock{ReturnNil: true}, nil, nil, hclog.NewNullLogger(), opts...)
			require.NoError(t, err)

			// the very function it builds the Bitcoin operations with, from the option
			var settings options
			for _, opt := range opts {
				opt(&settings)
			}

			ops, err := getBitcoinOperations(GetBitcoinOpsParams{
				Config: chain, BitcoinIndexerDBs: dbs, SecretsManager: secretsMngr,
				BridgeSmartContract: &eth.BridgeSmartContractMock{}, SettledBatches: settings.bitcoinSettledBatches,
				Logger: hclog.NewNullLogger(),
			})
			require.NoError(t, err)

			btcOps, ok := ops.(*batcher.BitcoinChainOperations)
			require.True(t, ok)

			if lookup == nil {
				require.Nil(t, btcOps.SettledBatchLookup())
			} else {
				require.Equal(t, lookup, btcOps.SettledBatchLookup())
			}
		})
	}
}
