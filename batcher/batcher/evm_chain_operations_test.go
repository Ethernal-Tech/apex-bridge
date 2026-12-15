package batcher

import (
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/batcher/core"
	cardanotx "github.com/Ethernal-Tech/apex-bridge/cardano"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/Ethernal-Tech/apex-bridge/testenv"
	"github.com/Ethernal-Tech/apex-bridge/validatorobserver"
	eventTrackerStore "github.com/Ethernal-Tech/blockchain-event-tracker/store"
	"github.com/Ethernal-Tech/bn256"
	"github.com/Ethernal-Tech/cardano-infrastructure/secrets"
	secretsHelper "github.com/Ethernal-Tech/cardano-infrastructure/secrets/helper"
	"github.com/Ethernal-Tech/ethgo"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestEthChain_GenerateBatchTransaction(t *testing.T) {
	chainID := common.ChainIDStrNexus
	ctx := context.Background()
	batchNonceID := uint64(7834)
	ttlBlockNumberInc := uint64(5)

	testDir, err := os.MkdirTemp("", "bat-chain-ops-tx")
	require.NoError(t, err)

	defer func() {
		os.RemoveAll(testDir)
		os.Remove(testDir)
	}()

	secretsMngr, err := secretsHelper.CreateSecretsManager(&secrets.SecretsManagerConfig{
		Path: filepath.Join(testDir, "stp"),
		Type: secrets.Local,
	})
	require.NoError(t, err)

	_, err = eth.CreateAndSaveBatcherEVMPrivateKey(secretsMngr, chainID, true)
	require.NoError(t, err)

	chainSpecificJSONRaw, err := (cardanotx.BatcherEVMChainConfig{
		GatewayAddress:         testGatewayAddr,
		EVMChainID:             testEVMChainID,
		TTLBlockNumberInc:      ttlBlockNumberInc,
		BlockRoundingThreshold: 6,
		NoBatchPeriodPercent:   0.1,
	}).Serialize()
	require.NoError(t, err)

	dbMock := eventTrackerStore.NewTestTrackerStore(t)

	require.NoError(t, dbMock.InsertLastProcessedBlock(uint64(4)))

	t.Run("pass", func(t *testing.T) {
		confirmedTxs := []eth.ConfirmedTransaction{
			{
				SourceChainId: 2,
				Receivers: []eth.BridgeReceiver{
					{
						Amount:             new(big.Int).SetUint64(100),
						DestinationAddress: "0xff",
					},
					{
						Amount:             new(big.Int).SetUint64(1000),
						DestinationAddress: "0xaa",
					},
					{
						Amount:             new(big.Int).SetUint64(10),
						DestinationAddress: "cc",
					},
				},
			},
		}
		ops, err := NewEVMChainOperations(
			chainSpecificJSONRaw, secretsMngr, dbMock, chainID, hclog.NewNullLogger(), nil)
		require.NoError(t, err)

		dt, err := ops.GenerateBatchTransaction(ctx, nil, chainID, confirmedTxs, batchNonceID)
		require.NoError(t, err)

		txs := newEVMSmartContractTransaction(batchNonceID, uint64(6)+ttlBlockNumberInc, confirmedTxs, big.NewInt(0))
		txs.ChainID = new(big.Int).SetUint64(testEVMChainID)
		txs.Gateway = common.HexToAddress(testGatewayAddr)

		require.Equal(t, []eth.EVMSmartContractTransactionReceiver{
			{
				Address: common.HexToAddress("0xaa"),
				Amount:  common.DfmToWei(new(big.Int).SetUint64(1000)),
			},
			{
				Address: common.HexToAddress("0xcc"),
				Amount:  common.DfmToWei(new(big.Int).SetUint64(10)),
			},
			{
				Address: common.HexToAddress("0xff"),
				Amount:  common.DfmToWei(new(big.Int).SetUint64(100)),
			},
		}, txs.Receivers)

		txsBytes, err := txs.Pack()
		require.NoError(t, err)

		hash, err := common.Keccak256(txsBytes)
		require.NoError(t, err)

		require.Equal(t, hex.EncodeToString(hash), dt.TxHash)
	})
}

func TestEthChain_SignBatchTransaction(t *testing.T) {
	hash := "7fc42dc2cecb683c88f5646d6afc6360e088ffebebb8232f2f59ccd30614b4b9"
	secret := new(big.Int).SetUint64(uint64(3824728647346735412))
	expected := "1291681c0d2c6f48e3fdef436a5638995ee90d4ac072279a1ea95519abb69cd10a97fb741dc9f3eeae3c7f68599f307b5eeb19071d4988e0a5f2cb5830ae7a26"

	t.Run("pass", func(t *testing.T) {
		ops := &EVMChainOperations{
			privateKey: bn256.NewPrivateKey(secret),
			logger:     hclog.NewNullLogger(),
		}

		bytes, _, err := ops.SignBatchTransaction(&core.GeneratedBatchTxData{TxHash: hash})
		require.NoError(t, err)

		require.Equal(t, expected, hex.EncodeToString(bytes))
	})
}

func TestEthChain_newEVMSmartContractTransaction(t *testing.T) {
	batchNonceID := uint64(213)
	ttl := uint64(39203902)
	feeAmount := new(big.Int).SetUint64(11)

	confirmedTxs := []eth.ConfirmedTransaction{
		{
			Receivers: []eth.BridgeReceiver{
				{
					Amount:             new(big.Int).SetUint64(100),
					DestinationAddress: "0xff",
				},
				{
					Amount:             new(big.Int).SetUint64(200),
					DestinationAddress: "0xfa",
				},
			},
		},
		{
			Receivers: []eth.BridgeReceiver{
				{
					Amount:             new(big.Int).SetUint64(10),
					DestinationAddress: "0xff",
				},
			},
		},
		{
			Receivers: []eth.BridgeReceiver{
				{
					Amount:             new(big.Int).SetUint64(15),
					DestinationAddress: "0xf0",
				},
				{
					Amount:             new(big.Int).SetUint64(11),
					DestinationAddress: "0xff",
				},
			},
		},
		{
			Receivers: []eth.BridgeReceiver{
				{
					Amount:             new(big.Int).SetUint64(15),
					DestinationAddress: "0xf0",
				},
				{
					Amount:             feeAmount,
					DestinationAddress: common.EthZeroAddr,
				},
			},
		},
	}

	result := newEVMSmartContractTransaction(batchNonceID, ttl, confirmedTxs, big.NewInt(0))
	require.Equal(t, eth.EVMSmartContractTransaction{
		BatchNonceID: batchNonceID,
		TTL:          ttl,
		FeeAmount:    common.DfmToWei(feeAmount),
		Receivers: []eth.EVMSmartContractTransactionReceiver{
			{
				Address: common.HexToAddress("0xf0"),
				Amount:  common.DfmToWei(new(big.Int).SetUint64(30)),
			},
			{
				Address: common.HexToAddress("0xfa"),
				Amount:  common.DfmToWei(new(big.Int).SetUint64(200)),
			},
			{
				Address: common.HexToAddress("0xff"),
				Amount:  common.DfmToWei(new(big.Int).SetUint64(121)),
			},
		},
	}, result)
}

func TestEthChain_newEVMSmartContractTransaction_SameAddressDifferentSpelling(t *testing.T) {
	const (
		batchNonceID = uint64(7)
		ttl          = uint64(1000)
	)

	// one address in checksum case, lower case and without the 0x prefix, with different amounts
	receiver := func(addr string, amount uint64) eth.ConfirmedTransaction {
		return eth.ConfirmedTransaction{
			Receivers: []eth.BridgeReceiver{{
				Amount:             new(big.Int).SetUint64(amount),
				DestinationAddress: addr,
			}},
		}
	}

	confirmedTxs := []eth.ConfirmedTransaction{
		receiver("0xAbCdEf0123456789aBcDeF0123456789AbCdEf01", 10),
		receiver("0xabcdef0123456789abcdef0123456789abcdef01", 20),
		receiver("abcdef0123456789abcdef0123456789abcdef01", 30),
		receiver("0x00000000000000000000000000000000000000ff", 5),
	}

	expected := eth.EVMSmartContractTransaction{
		BatchNonceID: batchNonceID,
		TTL:          ttl,
		FeeAmount:    big.NewInt(0),
		Receivers: []eth.EVMSmartContractTransactionReceiver{
			{
				Address: common.HexToAddress("0xff"),
				Amount:  common.DfmToWei(new(big.Int).SetUint64(5)),
			},
			{
				Address: common.HexToAddress("0xabcdef0123456789abcdef0123456789abcdef01"),
				Amount:  common.DfmToWei(new(big.Int).SetUint64(60)),
			},
		},
	}

	// map iteration order is random, so build the batch many times: every batcher must get the same one
	for range 50 {
		require.Equal(t, expected, newEVMSmartContractTransaction(batchNonceID, ttl, confirmedTxs, big.NewInt(0)))
	}
}

func TestEthChain_newEVMSmartContractTransactionRefund(t *testing.T) {
	batchNonceID := uint64(213)
	ttl := uint64(39203902)
	feeAmount := new(big.Int).SetUint64(11)
	minFeeForBridging := new(big.Int).SetUint64(10)

	confirmedTxs := []eth.ConfirmedTransaction{
		{
			TransactionType: uint8(common.RefundConfirmedTxType),
			Receivers: []eth.BridgeReceiver{
				{
					Amount:             new(big.Int).SetUint64(100),
					DestinationAddress: "0xff",
				},
				{
					Amount:             new(big.Int).SetUint64(200),
					DestinationAddress: "0xfa",
				},
			},
		},
		{
			Receivers: []eth.BridgeReceiver{
				{
					Amount:             new(big.Int).SetUint64(10),
					DestinationAddress: "0xff",
				},
			},
		},
		{
			TransactionType: uint8(common.RefundConfirmedTxType),
			Receivers: []eth.BridgeReceiver{
				{
					Amount:             new(big.Int).SetUint64(15),
					DestinationAddress: "0xf0",
				},
				{
					Amount:             new(big.Int).SetUint64(11),
					DestinationAddress: "0xff",
				},
			},
		},
		{
			Receivers: []eth.BridgeReceiver{
				{
					Amount:             new(big.Int).SetUint64(15),
					DestinationAddress: "0xf0",
				},
				{
					Amount:             feeAmount,
					DestinationAddress: common.EthZeroAddr,
				},
			},
		},
	}

	result := newEVMSmartContractTransaction(batchNonceID, ttl, confirmedTxs, minFeeForBridging)
	require.Equal(t, eth.EVMSmartContractTransaction{
		BatchNonceID: batchNonceID,
		TTL:          ttl,
		FeeAmount:    big.NewInt(0).Add(common.DfmToWei(feeAmount), big.NewInt(40)),
		Receivers: []eth.EVMSmartContractTransactionReceiver{
			{
				Address: common.HexToAddress("0xf0"),
				// 30 - 1 * minFeeForBridging due to refund tx
				Amount: big.NewInt(0).Sub(common.DfmToWei(new(big.Int).SetUint64(30)), minFeeForBridging),
			},
			{
				Address: common.HexToAddress("0xfa"),
				// 200 - 1 * minFeeForBridging due to refund tx
				Amount: big.NewInt(0).Sub(common.DfmToWei(new(big.Int).SetUint64(200)), minFeeForBridging),
			},
			{
				Address: common.HexToAddress("0xff"),
				// 121 - 2 * minFeeForBridging due to refund txs
				Amount: big.NewInt(0).Sub(common.DfmToWei(new(big.Int).SetUint64(121)), big.NewInt(0).Mul(minFeeForBridging, big.NewInt(2))),
			},
		},
	}, result)
}

func TestEthChain_IsSynchronized(t *testing.T) {
	chainID := "nexus"
	dbMock := eventTrackerStore.NewTestTrackerStore(t)
	bridgeSmartContractMock := &eth.BridgeSmartContractMock{}
	ctx := context.Background()
	scBlock := eth.CardanoBlock{BlockSlot: big.NewInt(15)}
	testErr := errors.New("test error 1")

	bridgeSmartContractMock.On("GetLastObservedBlock", ctx, chainID).Return(eth.CardanoBlock{}, testErr).Once()
	bridgeSmartContractMock.On("GetLastObservedBlock", ctx, chainID).Return(scBlock, nil).Times(6)

	cco := &EVMChainOperations{
		db:     dbMock,
		logger: hclog.NewNullLogger(),
	}

	// sc error
	_, err := cco.IsSynchronized(ctx, bridgeSmartContractMock, chainID)
	require.ErrorIs(t, err, testErr)

	for _, i := range []uint64{5, 10, 12, 15, 16, 18} {
		require.NoError(t, dbMock.InsertLastProcessedBlock(i))

		val, err := cco.IsSynchronized(ctx, bridgeSmartContractMock, chainID)
		require.NoError(t, err)
		require.Equal(t, i >= scBlock.BlockSlot.Uint64(), val)
	}
}

type eventTrackerStoreMock struct {
	mock.Mock
}

func (m *eventTrackerStoreMock) GetLastProcessedBlock() (uint64, error) {
	blockNumber, _ := m.Called()[0].(uint64)

	return blockNumber, nil
}

func (*eventTrackerStoreMock) InsertLastProcessedBlock(blockNumber uint64) error { return nil }

func (*eventTrackerStoreMock) InsertLogs(logs []*ethgo.Log) error { return nil }

func (*eventTrackerStoreMock) GetLogsByBlockNumber(blockNumber uint64) ([]*ethgo.Log, error) {
	return nil, nil
}

func (*eventTrackerStoreMock) GetLog(blockNumber, logIndex uint64) (*ethgo.Log, error) {
	return nil, nil
}

func (*eventTrackerStoreMock) GetAllLogs() ([]*ethgo.Log, error) { return nil, nil }

func Test_CreateValidatorSetChangeTxEVM(t *testing.T) {
	db := &eventTrackerStoreMock{}
	db.On("GetLastProcessedBlock", mock.Anything).Return(uint64(11))

	bsc := &eth.BridgeSmartContractMock{}

	bsc.On("GetCurrentValidatorSetID", mock.Anything).Return(big.NewInt(20))

	op := &EVMChainOperations{
		config: &cardanotx.BatcherEVMChainConfig{
			TTLBlockNumberInc:      1,
			BlockRoundingThreshold: 100,
			NoBatchPeriodPercent:   0.1,
		},
		db:           db,
		ttlFormatter: testenv.GetTTLFormatter(0),
		bridgeSC:     bsc,
		logger:       hclog.NewNullLogger(),
		gateway:      common.HexToAddress(testGatewayAddr),
		evmChainID:   new(big.Int).SetUint64(testEVMChainID),
	}

	// 1. We have just started the validator set change process, send vsc tx batch
	nextBatchID := uint64(20)
	bsc.On("GetBatchStatusAndType", mock.Anything, "nexus", nextBatchID-1).Return(mock.Anything, uint8(Normal), nil)
	batch, err := op.CreateValidatorSetChangeTx(
		context.TODO(), "nexus", nextBatchID, bsc, make(validatorobserver.ValidatorsPerChain, 0),
	)
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.EqualValues(t, ValidatorSet, batch.BatchType)

	// 2. vsc tx batch is sent and we should get a finalize batch/tx. However, the previous tx/batch
	// was executed unsuccessfully, so we get a validator set change batch/tx again (retry).
	nextBatchID++
	bsc.On("GetBatchStatusAndType", mock.Anything, "nexus", nextBatchID-1).Return(uint8(3), uint8(ValidatorSet), nil)
	batch, err = op.CreateValidatorSetChangeTx(
		context.TODO(), "nexus", nextBatchID, bsc, make(validatorobserver.ValidatorsPerChain, 0),
	)
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.EqualValues(t, ValidatorSet, batch.BatchType)

	// 3. Since vsc tx batch is sent after retry, we should get a finalize batch/tx.
	nextBatchID++
	bsc.On("GetBatchStatusAndType", mock.Anything, "nexus", nextBatchID-1).Return(uint8(2), uint8(ValidatorSet), nil)
	batch, err = op.CreateValidatorSetChangeTx(
		context.TODO(), "nexus", nextBatchID, bsc, make(validatorobserver.ValidatorsPerChain, 0),
	)
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.EqualValues(t, ValidatorSetFinal, batch.BatchType)

	// 4. We enter a new cycle of validator set change, so we expect to get a validator set change tx/batch.
	nextBatchID++
	bsc.On("GetBatchStatusAndType", mock.Anything, "nexus", nextBatchID-1).Return(mock.Anything, uint8(Normal), nil)
	batch, err = op.CreateValidatorSetChangeTx(
		context.TODO(), "nexus", nextBatchID, bsc, make(validatorobserver.ValidatorsPerChain, 0),
	)
	require.NoError(t, err)
	require.NotNil(t, batch)
	require.EqualValues(t, ValidatorSet, batch.BatchType)
}

const (
	testGatewayAddr = "0x2222222222222222222222222222222222222222"
	testEVMChainID  = uint64(9070)
)

func newTestEVMOps(t *testing.T, gateway string, evmChainID uint64) (*EVMChainOperations, error) {
	t.Helper()

	chainID := common.ChainIDStrNexus

	secretsMngr, err := secretsHelper.CreateSecretsManager(&secrets.SecretsManagerConfig{
		Path: filepath.Join(t.TempDir(), "stp"),
		Type: secrets.Local,
	})
	require.NoError(t, err)

	_, err = eth.CreateAndSaveBatcherEVMPrivateKey(secretsMngr, chainID, true)
	require.NoError(t, err)

	raw, err := cardanotx.BatcherEVMChainConfig{
		GatewayAddress:         gateway,
		EVMChainID:             evmChainID,
		TTLBlockNumberInc:      5,
		BlockRoundingThreshold: 6,
		NoBatchPeriodPercent:   0.1,
	}.Serialize()
	require.NoError(t, err)

	dbMock := eventTrackerStore.NewTestTrackerStore(t)
	require.NoError(t, dbMock.InsertLastProcessedBlock(uint64(4)))

	return NewEVMChainOperations(raw, secretsMngr, dbMock, chainID, hclog.NewNullLogger(), nil)
}

// every generated EVM batch carries the configured chain id and the Gateway address.
func TestEthChain_GenerateBatchTransaction_DestinationFields(t *testing.T) {
	ops, err := newTestEVMOps(t, testGatewayAddr, testEVMChainID)
	require.NoError(t, err)

	dt, err := ops.GenerateBatchTransaction(context.Background(), nil, common.ChainIDStrNexus, nil, 3)
	require.NoError(t, err)

	tx, err := eth.NewEVMSmartContractTransaction(dt.TxRaw)
	require.NoError(t, err)
	require.Equal(t, new(big.Int).SetUint64(testEVMChainID), tx.ChainID)
	require.Equal(t, common.HexToAddress(testGatewayAddr), tx.Gateway)

	hash, err := common.Keccak256(dt.TxRaw)
	require.NoError(t, err)
	require.Equal(t, hex.EncodeToString(hash), dt.TxHash)
}

// validator set change batches are bound to the same destination as normal batches.
func TestEthChain_CreateValidatorSetChangeTx_DestinationFields(t *testing.T) {
	db := &eventTrackerStoreMock{}
	db.On("GetLastProcessedBlock", mock.Anything).Return(uint64(11))

	bsc := &eth.BridgeSmartContractMock{}
	bsc.On("GetCurrentValidatorSetID", mock.Anything).Return(big.NewInt(20))
	bsc.On("GetBatchStatusAndType", mock.Anything, "nexus", uint64(19)).Return(mock.Anything, uint8(Normal), nil)

	op := &EVMChainOperations{
		config: &cardanotx.BatcherEVMChainConfig{
			TTLBlockNumberInc:      1,
			BlockRoundingThreshold: 100,
			NoBatchPeriodPercent:   0.1,
		},
		db:           db,
		ttlFormatter: testenv.GetTTLFormatter(0),
		bridgeSC:     bsc,
		logger:       hclog.NewNullLogger(),
		gateway:      common.HexToAddress(testGatewayAddr),
		evmChainID:   new(big.Int).SetUint64(testEVMChainID),
	}

	batch, err := op.CreateValidatorSetChangeTx(
		context.TODO(), "nexus", 20, bsc, make(validatorobserver.ValidatorsPerChain, 0),
	)
	require.NoError(t, err)
	require.EqualValues(t, ValidatorSet, batch.BatchType)

	tx, err := eth.NewEVMValidatorSetChangeTransaction(batch.TxRaw)
	require.NoError(t, err)
	require.Equal(t, new(big.Int).SetUint64(testEVMChainID), tx.ChainID)
	require.Equal(t, common.HexToAddress(testGatewayAddr), tx.Gateway)
}

func TestNewEVMChainOperations_RequiresGateway(t *testing.T) {
	for _, gw := range []string{"", "0xzz", "0x0000000000000000000000000000000000000000"} {
		_, err := newTestEVMOps(t, gw, testEVMChainID)
		require.ErrorContains(t, err, "gatewayAddress", gw)
	}
}

func TestNewEVMChainOperations_RequiresEVMChainID(t *testing.T) {
	_, err := newTestEVMOps(t, testGatewayAddr, 0)
	require.ErrorContains(t, err, "evmChainId")
}
