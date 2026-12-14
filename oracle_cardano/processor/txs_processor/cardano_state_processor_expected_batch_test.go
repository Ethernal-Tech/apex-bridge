package processor

import (
	"context"
	"reflect"
	"testing"
	"time"

	bridgingaddressmanager "github.com/Ethernal-Tech/apex-bridge/bridging_addresses_manager"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/Ethernal-Tech/apex-bridge/oracle_cardano/core"
	databaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_cardano/database_access"
	failedtxprocessors "github.com/Ethernal-Tech/apex-bridge/oracle_cardano/processor/tx_processors/failed"
	successtxprocessors "github.com/Ethernal-Tech/apex-bridge/oracle_cardano/processor/tx_processors/success"
	cCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	cDatabaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_common/database_access"
	"github.com/Ethernal-Tech/cardano-infrastructure/indexer"
	indexerDb "github.com/Ethernal-Tech/cardano-infrastructure/indexer/db"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

// TestCardanoStateProcessorExpectedBatch checks that a batch tx seen on chain never gets a failed claim,
// which would put its transactions back and pay them out again. It uses the real batch processors.
func TestCardanoStateProcessorExpectedBatch(t *testing.T) {
	const (
		dbFilePath       = "temp_test_oracle_expected_batch.db"
		primeDBFilePath  = "temp_test_prime_expected_batch.db"
		vectorDBFilePath = "temp_test_vector_expected_batch.db"

		chainID      = common.ChainIDStrPrime
		feeAddress   = "addr_fee"
		otherAddress = "addr_other"
		batchNonceID = uint64(7)
		ttl          = uint64(2)
		batchSlot    = uint64(1)
		// first confirmed block after ttl + TTLInsuranceOffset, it makes the expected batch expire
		expirySlot = uint64(6)

		processingWaitTimeMs = 300
	)

	batchHash := indexer.Hash(common.NewHashFromHexString("BA7C4A"))
	otherBatchHash := indexer.Hash(common.NewHashFromHexString("BA7C4B"))
	batchBlockHash := indexer.Hash(common.NewHashFromHexString("B10C01"))

	dbCleanup := func() {
		common.RemoveDirOrFilePathIfExists(dbFilePath)       //nolint:errcheck
		common.RemoveDirOrFilePathIfExists(primeDBFilePath)  //nolint:errcheck
		common.RemoveDirOrFilePathIfExists(vectorDBFilePath) //nolint:errcheck
	}

	t.Cleanup(dbCleanup)

	batchMetadata, err := common.MarshalMetadata(common.MetadataEncodingTypeCbor, common.BatchExecutedMetadata{
		BridgingTxType: common.BridgingTxTypeBatchExecution,
		BatchNonceID:   batchNonceID,
	})
	require.NoError(t, err)

	batchTx := func(hash indexer.Hash, inputAddress string) *indexer.Tx {
		return &indexer.Tx{
			Hash:      hash,
			BlockSlot: batchSlot,
			BlockHash: batchBlockHash,
			Metadata:  batchMetadata,
			Inputs: []*indexer.TxInputOutput{
				{
					Input:  indexer.TxInput{Hash: indexer.Hash{1}, Index: 0},
					Output: indexer.TxOutput{Address: inputAddress, Amount: 10_000_000},
				},
			},
		}
	}

	type testEnv struct {
		oracleDB        core.Database
		primeDB         indexer.Database
		submittedClaims []*cCore.BridgeClaims
		run             func(t *testing.T, newTxs []*indexer.Tx)
	}

	newEnv := func(t *testing.T) *testEnv {
		t.Helper()
		t.Cleanup(dbCleanup)

		bridgingAddressesManager := &bridgingaddressmanager.BridgingAddressesManagerMock{}
		bridgingAddressesManager.On("GetFeeMultisigAddress", common.ChainIDIntPrime).Return(feeAddress)

		appConfig := &cCore.AppConfig{
			CardanoChains: map[string]*cCore.CardanoChainConfig{
				common.ChainIDStrPrime:  {},
				common.ChainIDStrVector: {},
			},
			BridgingSettings: cCore.BridgingSettings{MaxBridgingClaimsToGroup: 10},
			RetryUnprocessedSettings: cCore.RetryUnprocessedSettings{
				BaseTimeout: time.Second * 60,
				MaxTimeout:  time.Second * 60,
			},
			ChainIDConverter:         common.NewTestChainIDConverter(),
			BridgingAddressesManager: bridgingAddressesManager,
		}
		appConfig.FillOut()

		boltDB, err := cDatabaseaccess.NewDatabase(dbFilePath, appConfig)
		require.NoError(t, err)

		oracleDB := &databaseaccess.BBoltDatabase{}
		oracleDB.Init(boltDB, appConfig,
			cCore.NewTypeRegisterWithChains(appConfig, reflect.TypeOf(core.CardanoTx{}), nil, nil))

		primeDB, err := indexerDb.NewDatabaseInit("", primeDBFilePath)
		require.NoError(t, err)

		vectorDB, err := indexerDb.NewDatabaseInit("", vectorDBFilePath)
		require.NoError(t, err)

		env := &testEnv{oracleDB: oracleDB, primeDB: primeDB}

		bridgeSubmitter := &core.BridgeSubmitterMock{}
		bridgeSubmitter.OnSubmitClaims = func(claims *cCore.BridgeClaims) (*types.Receipt, error) {
			env.submittedClaims = append(env.submittedClaims, claims)

			return &types.Receipt{}, nil
		}
		bridgeSubmitter.On("Dispose").Return(nil)

		bridgeDataFetcher := &core.CardanoBridgeDataFetcherMock{}
		bridgeDataFetcher.On("GetBatchTransactions", chainID, batchNonceID).Return([]eth.TxDataInfo{}, error(nil))

		env.run = func(t *testing.T, newTxs []*indexer.Tx) {
			t.Helper()

			ctx, cancelFunc := context.WithCancel(context.Background())
			proc, rec := newCardanoTxsProcessor(
				ctx, appConfig, oracleDB,
				[]core.CardanoTxSuccessProcessor{successtxprocessors.NewBatchExecutedProcessor(hclog.NewNullLogger())},
				[]core.CardanoTxFailedProcessor{failedtxprocessors.NewBatchExecutionFailedProcessor(hclog.NewNullLogger())},
				bridgeDataFetcher, bridgeSubmitter,
				map[string]indexer.Database{common.ChainIDStrPrime: primeDB, common.ChainIDStrVector: vectorDB},
				&common.BridgingRequestStateUpdaterMock{ReturnNil: true},
			)

			if len(newTxs) > 0 {
				require.NoError(t, rec.NewUnprocessedTxs(chainID, newTxs))
			}

			go func() {
				<-time.After(time.Millisecond * processingWaitTimeMs)
				cancelFunc()
			}()

			proc.TickTime = 1
			proc.Start()
		}

		return env
	}

	addExpectedBatch := func(t *testing.T, env *testEnv, hash indexer.Hash) {
		t.Helper()

		require.NoError(t, env.oracleDB.AddExpectedTxs([]*core.BridgeExpectedCardanoTx{
			{ChainID: chainID, Hash: hash, TTL: ttl, Metadata: batchMetadata},
		}))
	}

	addConfirmedBlocks := func(t *testing.T, env *testEnv) {
		t.Helper()

		require.NoError(t, env.primeDB.OpenTx().AddConfirmedBlock(
			&indexer.CardanoBlock{Slot: batchSlot, Hash: batchBlockHash}).Execute())
		require.NoError(t, env.primeDB.OpenTx().AddConfirmedBlock(
			&indexer.CardanoBlock{Slot: expirySlot, Hash: indexer.Hash{6}}).Execute())
	}

	countClaims := func(env *testEnv) (bec []cCore.BatchExecutedClaim, befc int) {
		for _, claims := range env.submittedClaims {
			bec = append(bec, claims.BatchExecutedClaims...)
			befc += len(claims.BatchExecutionFailedClaims)
		}

		return bec, befc
	}

	for _, tc := range []struct {
		name         string
		inputAddress string
	}{
		{name: "expected batch with the fee input gets a batch executed claim", inputAddress: feeAddress},
		{name: "expected batch without the fee input still gets a batch executed claim", inputAddress: otherAddress},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newEnv(t)
			addExpectedBatch(t, env, batchHash)
			addConfirmedBlocks(t, env)

			env.run(t, []*indexer.Tx{batchTx(batchHash, tc.inputAddress)})

			bec, befc := countClaims(env)
			require.Len(t, bec, 1)
			require.Equal(t, batchNonceID, bec[0].BatchNonceId)
			require.Equal(t, batchHash[:], bec[0].ObservedTransactionHash)
			require.Zero(t, befc)

			processedTx, err := env.oracleDB.GetProcessedTx(cCore.DBTxID{ChainID: chainID, DBKey: batchHash[:]})
			require.NoError(t, err)
			require.NotNil(t, processedTx)
			require.False(t, processedTx.IsInvalid)

			expectedTxs, err := env.oracleDB.GetAllExpectedTxs(chainID, 0)
			require.NoError(t, err)
			require.Empty(t, expectedTxs)
		})
	}

	t.Run("batch metadata tx without the fee input and another hash is rejected and the expected batch fails", func(t *testing.T) {
		env := newEnv(t)
		addExpectedBatch(t, env, batchHash)
		addConfirmedBlocks(t, env)

		env.run(t, []*indexer.Tx{batchTx(otherBatchHash, otherAddress)})

		processedTx, err := env.oracleDB.GetProcessedTx(cCore.DBTxID{ChainID: chainID, DBKey: otherBatchHash[:]})
		require.NoError(t, err)
		require.NotNil(t, processedTx)
		require.True(t, processedTx.IsInvalid)

		// the expected batch was not seen on chain, so it expires and gets the failed claim as before
		bec, befc := countClaims(env)
		require.Empty(t, bec)
		require.Equal(t, 1, befc)
	})

	t.Run("expired batch rejected earlier gets a batch executed claim", func(t *testing.T) {
		env := newEnv(t)

		// the batch tx was processed as invalid before the expected batch was known
		require.NoError(t, env.oracleDB.AddTxs([]*core.ProcessedCardanoTx{
			{
				OriginChainID: chainID,
				Hash:          batchHash,
				BlockSlot:     batchSlot,
				BlockHash:     batchBlockHash,
				IsInvalid:     true,
			},
		}, nil))

		addExpectedBatch(t, env, batchHash)
		addConfirmedBlocks(t, env)

		env.run(t, nil)

		bec, befc := countClaims(env)
		require.Len(t, bec, 1)
		require.Equal(t, batchNonceID, bec[0].BatchNonceId)
		require.Equal(t, batchHash[:], bec[0].ObservedTransactionHash)
		require.Zero(t, befc)

		expectedTxs, err := env.oracleDB.GetAllExpectedTxs(chainID, 0)
		require.NoError(t, err)
		require.Empty(t, expectedTxs)
	})

	t.Run("expired batch never seen on chain gets the failed claim", func(t *testing.T) {
		env := newEnv(t)
		addExpectedBatch(t, env, batchHash)
		addConfirmedBlocks(t, env)

		env.run(t, nil)

		bec, befc := countClaims(env)
		require.Empty(t, bec)
		require.Equal(t, 1, befc)

		expectedTxs, err := env.oracleDB.GetAllExpectedTxs(chainID, 0)
		require.NoError(t, err)
		require.Empty(t, expectedTxs)
	})
}
