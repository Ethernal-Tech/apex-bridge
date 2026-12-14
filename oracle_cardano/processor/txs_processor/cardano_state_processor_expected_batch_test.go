package processor

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/Ethernal-Tech/apex-bridge/oracle_cardano/core"
	databaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_cardano/database_access"
	failedtxprocessors "github.com/Ethernal-Tech/apex-bridge/oracle_cardano/processor/tx_processors/failed"
	successtxprocessors "github.com/Ethernal-Tech/apex-bridge/oracle_cardano/processor/tx_processors/success"
	cCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	cDatabaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_common/database_access"
	"github.com/Ethernal-Tech/apex-bridge/validatorobserver"
	"github.com/Ethernal-Tech/cardano-infrastructure/indexer"
	indexerDb "github.com/Ethernal-Tech/cardano-infrastructure/indexer/db"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// expectedBatchTestDB records how expected txs are resolved and can fail GetProcessedTx.
type expectedBatchTestDB struct {
	core.Database

	processedTxErr error

	mu                sync.Mutex
	expectedProcessed []indexer.Hash
	expectedInvalid   []indexer.Hash
}

func (db *expectedBatchTestDB) GetProcessedTx(entityID cCore.DBTxID) (*core.ProcessedCardanoTx, error) {
	if db.processedTxErr != nil {
		return nil, db.processedTxErr
	}

	return db.Database.GetProcessedTx(entityID)
}

func (db *expectedBatchTestDB) UpdateTxs(data *core.CardanoUpdateTxsData) error {
	db.mu.Lock()
	for _, tx := range data.ExpectedProcessed {
		db.expectedProcessed = append(db.expectedProcessed, tx.Hash)
	}

	for _, tx := range data.ExpectedInvalid {
		db.expectedInvalid = append(db.expectedInvalid, tx.Hash)
	}
	db.mu.Unlock()

	return db.Database.UpdateTxs(data)
}

func (db *expectedBatchTestDB) resolvedExpected() (processed, invalid []indexer.Hash) {
	db.mu.Lock()
	defer db.mu.Unlock()

	return db.expectedProcessed, db.expectedInvalid
}

// TestCardanoStateProcessorExpectedBatch checks that a batch tx seen on chain never gets a failed claim,
// which would put its transactions back and pay them out again. It uses the real batch processors.
func TestCardanoStateProcessorExpectedBatch(t *testing.T) {
	const (
		dbFilePath       = "temp_test_oracle_expected_batch.db"
		primeDBFilePath  = "temp_test_prime_expected_batch.db"
		vectorDBFilePath = "temp_test_vector_expected_batch.db"

		chainID         = common.ChainIDStrPrime
		bridgingAddress = "addr_bridging"
		feeAddress      = "addr_fee"
		otherAddress    = "addr_other"
		batchNonceID    = uint64(7)
		ttl             = uint64(2)
		batchSlot       = uint64(1)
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

	newBatchMetadata := func(t *testing.T, isFeeOnlyTx uint8) []byte {
		t.Helper()

		metadata, err := common.MarshalMetadata(common.MetadataEncodingTypeCbor, common.BatchExecutedMetadata{
			BridgingTxType: common.BridgingTxTypeBatchExecution,
			BatchNonceID:   batchNonceID,
			IsFeeOnlyTx:    isFeeOnlyTx,
		})
		require.NoError(t, err)

		return metadata
	}

	batchMetadata := newBatchMetadata(t, 0)
	feeOnlyBatchMetadata := newBatchMetadata(t, 1)

	batchTxAt := func(
		slot uint64, hash indexer.Hash, metadata []byte, inputAddresses ...string,
	) *indexer.Tx {
		inputs := make([]*indexer.TxInputOutput, len(inputAddresses))
		for i, address := range inputAddresses {
			inputs[i] = &indexer.TxInputOutput{
				Input:  indexer.TxInput{Hash: indexer.Hash{1}, Index: uint32(i)},
				Output: indexer.TxOutput{Address: address, Amount: 10_000_000},
			}
		}

		return &indexer.Tx{
			Hash:      hash,
			BlockSlot: slot,
			BlockHash: batchBlockHash,
			Metadata:  metadata,
			Inputs:    inputs,
		}
	}

	batchTx := func(hash indexer.Hash, inputAddresses ...string) *indexer.Tx {
		return batchTxAt(batchSlot, hash, batchMetadata, inputAddresses...)
	}

	type envOptions struct {
		validatorSetPending bool
		processedTxErr      error
	}

	type testEnv struct {
		oracleDB        *expectedBatchTestDB
		primeDB         indexer.Database
		submittedClaims []*cCore.BridgeClaims
		run             func(t *testing.T, newTxs []*indexer.Tx)
	}

	newEnv := func(t *testing.T, opts envOptions) *testEnv {
		t.Helper()
		t.Cleanup(dbCleanup)

		appConfig := &cCore.AppConfig{
			CardanoChains: map[string]*cCore.CardanoChainConfig{
				common.ChainIDStrPrime: {
					BridgingAddresses: cCore.BridgingAddresses{
						BridgingAddress: bridgingAddress,
						FeeAddress:      feeAddress,
					},
				},
				common.ChainIDStrVector: {},
			},
			BridgingSettings: cCore.BridgingSettings{MaxBridgingClaimsToGroup: 10},
			RetryUnprocessedSettings: cCore.RetryUnprocessedSettings{
				BaseTimeout: time.Second * 60,
				MaxTimeout:  time.Second * 60,
			},
		}
		appConfig.FillOut()

		boltDB, err := cDatabaseaccess.NewDatabase(dbFilePath, appConfig)
		require.NoError(t, err)

		bboltDB := &databaseaccess.BBoltDatabase{}
		bboltDB.Init(boltDB, appConfig,
			cCore.NewTypeRegisterWithChains(appConfig, reflect.TypeOf(core.CardanoTx{}), nil))

		oracleDB := &expectedBatchTestDB{Database: bboltDB, processedTxErr: opts.processedTxErr}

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
		bridgeDataFetcher.On("GetBatchTransactions", mock.Anything, batchNonceID).Return([]eth.TxDataInfo{}, error(nil))

		validatorSetObserver := &validatorobserver.ValidatorSetObserverMock{}
		validatorSetObserver.On("IsValidatorSetPending").Return(opts.validatorSetPending, error(nil))
		validatorSetObserver.On("GetValidatorSet", mock.Anything).Return([]eth.ValidatorChainData{})
		validatorSetObserver.On("GetValidatorSetReader").Return(make(chan *validatorobserver.ValidatorsPerChain))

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
				validatorSetObserver,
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

	addExpectedBatchWithMetadata := func(t *testing.T, env *testEnv, hash indexer.Hash, metadata []byte) {
		t.Helper()

		require.NoError(t, env.oracleDB.AddExpectedTxs([]*core.BridgeExpectedCardanoTx{
			{ChainID: chainID, Hash: hash, TTL: ttl, Metadata: metadata},
		}))
	}

	addExpectedBatch := func(t *testing.T, env *testEnv, hash indexer.Hash) {
		t.Helper()

		addExpectedBatchWithMetadata(t, env, hash, batchMetadata)
	}

	addConfirmedBlocksFrom := func(t *testing.T, env *testEnv, slot uint64) {
		t.Helper()

		require.NoError(t, env.primeDB.OpenTx().AddConfirmedBlock(
			&indexer.CardanoBlock{Slot: slot, Hash: batchBlockHash}).Execute())
		require.NoError(t, env.primeDB.OpenTx().AddConfirmedBlock(
			&indexer.CardanoBlock{Slot: expirySlot, Hash: indexer.Hash{6}}).Execute())
	}

	addConfirmedBlocks := func(t *testing.T, env *testEnv) {
		t.Helper()

		addConfirmedBlocksFrom(t, env, batchSlot)
	}

	countClaims := func(env *testEnv) (bec []cCore.BatchExecutedClaim, befc int) {
		for _, claims := range env.submittedClaims {
			bec = append(bec, claims.BatchExecutedClaims...)
			befc += len(claims.BatchExecutionFailedClaims)
		}

		return bec, befc
	}

	requireBatchExecuted := func(t *testing.T, env *testEnv) {
		t.Helper()

		bec, befc := countClaims(env)
		require.Len(t, bec, 1)
		require.Equal(t, batchNonceID, bec[0].BatchNonceId)
		require.Equal(t, [32]byte(batchHash), bec[0].ObservedTransactionHash)
		require.Zero(t, befc)

		expectedTxs, err := env.oracleDB.GetAllExpectedTxs(chainID, 0)
		require.NoError(t, err)
		require.Empty(t, expectedTxs)

		processed, invalid := env.oracleDB.resolvedExpected()
		require.Equal(t, []indexer.Hash{batchHash}, processed)
		require.Empty(t, invalid)
	}

	requireProcessedTx := func(t *testing.T, env *testEnv, hash indexer.Hash, isInvalid bool) {
		t.Helper()

		processedTx, err := env.oracleDB.GetProcessedTx(cCore.DBTxID{ChainID: chainID, DBKey: hash[:]})
		require.NoError(t, err)
		require.NotNil(t, processedTx)
		require.Equal(t, isInvalid, processedTx.IsInvalid)
	}

	for _, tc := range []struct {
		name           string
		opts           envOptions
		metadata       []byte
		inputAddresses []string
	}{
		{
			name:           "valid batch",
			metadata:       batchMetadata,
			inputAddresses: []string{bridgingAddress, feeAddress},
		},
		{
			name:           "batch with an unexpected input",
			metadata:       batchMetadata,
			inputAddresses: []string{bridgingAddress, feeAddress, otherAddress},
		},
		{
			name:           "batch without the fee input",
			metadata:       batchMetadata,
			inputAddresses: []string{bridgingAddress},
		},
		{
			name:           "valid fee only batch",
			metadata:       feeOnlyBatchMetadata,
			inputAddresses: []string{feeAddress},
		},
		{
			name:           "fee only batch with the bridging input",
			metadata:       feeOnlyBatchMetadata,
			inputAddresses: []string{bridgingAddress, feeAddress},
		},
		{
			name:           "batch without the fee input while the validator set is pending",
			opts:           envOptions{validatorSetPending: true},
			metadata:       batchMetadata,
			inputAddresses: []string{bridgingAddress},
		},
	} {
		t.Run("expected "+tc.name+" gets a batch executed claim", func(t *testing.T) {
			env := newEnv(t, tc.opts)
			addExpectedBatchWithMetadata(t, env, batchHash, tc.metadata)
			addConfirmedBlocks(t, env)

			env.run(t, []*indexer.Tx{batchTxAt(batchSlot, batchHash, tc.metadata, tc.inputAddresses...)})

			requireBatchExecuted(t, env)
			requireProcessedTx(t, env, batchHash, false)
		})
	}

	t.Run("batch with another hash is rejected and the expected batch fails", func(t *testing.T) {
		env := newEnv(t, envOptions{})
		addExpectedBatch(t, env, batchHash)
		addConfirmedBlocks(t, env)

		env.run(t, []*indexer.Tx{batchTx(otherBatchHash, bridgingAddress, feeAddress, otherAddress)})

		requireProcessedTx(t, env, otherBatchHash, true)

		// the expected batch was not seen on chain, so it expires and gets the failed claim as before
		bec, befc := countClaims(env)
		require.Empty(t, bec)
		require.Equal(t, 1, befc)
	})

	t.Run("expired batch rejected earlier gets a batch executed claim", func(t *testing.T) {
		env := newEnv(t, envOptions{})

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

		requireBatchExecuted(t, env)
	})

	t.Run("expired batch never seen on chain gets the failed claim", func(t *testing.T) {
		env := newEnv(t, envOptions{})
		addExpectedBatch(t, env, batchHash)
		addConfirmedBlocks(t, env)

		env.run(t, nil)

		bec, befc := countClaims(env)
		require.Empty(t, bec)
		require.Equal(t, 1, befc)

		expectedTxs, err := env.oracleDB.GetAllExpectedTxs(chainID, 0)
		require.NoError(t, err)
		require.Empty(t, expectedTxs)

		processed, _ := env.oracleDB.resolvedExpected()
		require.Equal(t, []indexer.Hash{batchHash}, processed)
	})

	t.Run("expired batch stays expected when its processed tx can not be read", func(t *testing.T) {
		env := newEnv(t, envOptions{processedTxErr: errors.New("db read failed")})
		addExpectedBatch(t, env, batchHash)
		addConfirmedBlocks(t, env)

		env.run(t, nil)

		bec, befc := countClaims(env)
		require.Empty(t, bec)
		require.Zero(t, befc)

		expectedTxs, err := env.oracleDB.GetAllExpectedTxs(chainID, 0)
		require.NoError(t, err)
		require.Len(t, expectedTxs, 1)
		require.Equal(t, batchHash, expectedTxs[0].Hash)

		processed, invalid := env.oracleDB.resolvedExpected()
		require.Empty(t, processed)
		require.Empty(t, invalid)
	})

	t.Run("batch at or below the last observed slot is processed without validation or claims", func(t *testing.T) {
		// the test processor reports slot 0 as the last observed block
		const oldSlot = uint64(0)

		env := newEnv(t, envOptions{})
		addExpectedBatch(t, env, batchHash)
		addConfirmedBlocksFrom(t, env, oldSlot)

		env.run(t, []*indexer.Tx{batchTxAt(oldSlot, batchHash, batchMetadata, otherAddress)})

		bec, befc := countClaims(env)
		require.Empty(t, bec)
		require.Zero(t, befc)

		requireProcessedTx(t, env, batchHash, false)

		processed, invalid := env.oracleDB.resolvedExpected()
		require.Equal(t, []indexer.Hash{batchHash}, processed)
		require.Empty(t, invalid)
	})

	t.Run("expected batch with metadata that can not be decoded gets no claim", func(t *testing.T) {
		env := newEnv(t, envOptions{})
		addExpectedBatchWithMetadata(t, env, batchHash, []byte{0xff})
		addConfirmedBlocks(t, env)

		env.run(t, []*indexer.Tx{batchTx(batchHash, bridgingAddress)})

		// neither claim is safe, so the batch stays in progress until it is resolved manually
		bec, befc := countClaims(env)
		require.Empty(t, bec)
		require.Zero(t, befc)

		requireProcessedTx(t, env, batchHash, true)

		processed, invalid := env.oracleDB.resolvedExpected()
		require.Empty(t, processed)
		require.Equal(t, []indexer.Hash{batchHash}, invalid)
	})
}
