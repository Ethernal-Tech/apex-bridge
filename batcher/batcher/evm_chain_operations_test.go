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
	eventTrackerStore "github.com/Ethernal-Tech/blockchain-event-tracker/store"
	"github.com/Ethernal-Tech/bn256"
	"github.com/Ethernal-Tech/cardano-infrastructure/secrets"
	secretsHelper "github.com/Ethernal-Tech/cardano-infrastructure/secrets/helper"
	"github.com/hashicorp/go-hclog"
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

	currencyID := uint16(1)
	wrappedCurrencyID := uint16(2)
	tokenID := uint16(3)

	batcherConfig := cardanotx.BatcherEVMChainConfig{
		GatewayAddress:         testGatewayAddr,
		EVMChainID:             testEVMChainID,
		TTLBlockNumberInc:      ttlBlockNumberInc,
		BlockRoundingThreshold: 6,
		NoBatchPeriodPercent:   0.1,
		Tokens: map[uint16]common.Token{
			currencyID: {
				ChainSpecific: "lovelace",
			},
			wrappedCurrencyID: {
				ChainSpecific:     "cc",
				IsWrappedCurrency: true,
			},
			tokenID: {
				ChainSpecific: "dd",
			},
		},
	}

	chainSpecificJSONRaw, err := batcherConfig.Serialize()
	require.NoError(t, err)

	dbMock := eventTrackerStore.NewTestTrackerStore(t)

	require.NoError(t, dbMock.InsertLastProcessedBlock(uint64(4)))

	t.Run("pass", func(t *testing.T) {
		confirmedTxs := []eth.ConfirmedTransaction{
			{
				SourceChainId: 2,
				Receivers: []eth.BridgeReceiver{
					{
						Amount:             common.DfmToWei(big.NewInt(100)),
						AmountWrapped:      common.DfmToWei(big.NewInt(0)),
						DestinationAddress: "0xff",
						TokenId:            0,
					},
					{
						Amount:             common.DfmToWei(big.NewInt(1000)),
						AmountWrapped:      common.DfmToWei(big.NewInt(0)),
						DestinationAddress: "0xaa",
						TokenId:            0,
					},
					{
						Amount:             common.DfmToWei(big.NewInt(0)),
						AmountWrapped:      common.DfmToWei(big.NewInt(1000)),
						DestinationAddress: "0xaa",
						TokenId:            0,
					},
					{
						Amount:             common.DfmToWei(big.NewInt(0)),
						AmountWrapped:      common.DfmToWei(big.NewInt(1000)),
						DestinationAddress: "0xaa",
						TokenId:            wrappedCurrencyID,
					},
					{
						Amount:             common.DfmToWei(big.NewInt(1000)),
						AmountWrapped:      common.DfmToWei(big.NewInt(1000)),
						DestinationAddress: "0xaa",
						TokenId:            tokenID,
					},
					{
						Amount:             common.DfmToWei(big.NewInt(10)),
						AmountWrapped:      common.DfmToWei(big.NewInt(0)),
						DestinationAddress: "cc",
						TokenId:            0,
					},
				},
			},
		}
		ops, err := NewEVMChainOperations(
			chainSpecificJSONRaw, secretsMngr, dbMock, chainID, hclog.NewNullLogger())
		require.NoError(t, err)

		dt, err := ops.GenerateBatchTransaction(ctx, chainID, confirmedTxs, batchNonceID)
		require.NoError(t, err)

		txs, err := newEVMSmartContractTransaction(&batcherConfig, batchNonceID, uint64(6)+ttlBlockNumberInc, confirmedTxs, big.NewInt(0))
		require.NoError(t, err)

		txs.ChainID = big.NewInt(9070)
		txs.Gateway = common.HexToAddress(testGatewayAddr)

		require.Equal(t, []eth.EVMSmartContractTransactionReceiver{
			{
				Address: common.HexToAddress("0xaa"),
				Amount:  common.DfmToWei(big.NewInt(2000)),
				TokenID: currencyID,
			},
			{
				Address: common.HexToAddress("0xaa"),
				Amount:  common.DfmToWei(big.NewInt(2000)),
				TokenID: wrappedCurrencyID,
			},
			{
				Address: common.HexToAddress("0xaa"),
				Amount:  common.DfmToWei(big.NewInt(1000)),
				TokenID: tokenID,
			},
			{
				Address: common.HexToAddress("0xcc"),
				Amount:  common.DfmToWei(big.NewInt(10)),
				TokenID: currencyID,
			},
			{
				Address: common.HexToAddress("0xff"),
				Amount:  common.DfmToWei(big.NewInt(100)),
				TokenID: currencyID,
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

		signatures, err := ops.SignBatchTransaction(&core.GeneratedBatchTxData{TxHash: hash})
		require.NoError(t, err)

		require.Equal(t, expected, hex.EncodeToString(signatures.Multisig))
	})
}

func TestEthChain_newEVMSmartContractTransaction(t *testing.T) {
	batchNonceID := uint64(213)
	ttl := uint64(39203902)
	feeAmount := new(big.Int).SetUint64(11)

	currencyID := uint16(1)
	wrappedCurrencyID := uint16(2)
	tokenID := uint16(3)

	batcherConfig := cardanotx.BatcherEVMChainConfig{
		TTLBlockNumberInc:      5,
		BlockRoundingThreshold: 6,
		NoBatchPeriodPercent:   0.1,
		Tokens: map[uint16]common.Token{
			currencyID: {
				ChainSpecific: "lovelace",
			},
			wrappedCurrencyID: {
				ChainSpecific:     "cc",
				IsWrappedCurrency: true,
			},
			tokenID: {
				ChainSpecific: "dd",
			},
		},
	}

	confirmedTxs := []eth.ConfirmedTransaction{
		{
			Receivers: []eth.BridgeReceiver{
				{
					Amount:             common.DfmToWei(big.NewInt(100)),
					AmountWrapped:      common.DfmToWei(big.NewInt(100)),
					DestinationAddress: "0xff",
					TokenId:            wrappedCurrencyID,
				},
				{
					Amount:             common.DfmToWei(big.NewInt(200)),
					AmountWrapped:      common.DfmToWei(big.NewInt(200)),
					DestinationAddress: "0xfa",
					TokenId:            tokenID,
				},
			},
		},
		{
			Receivers: []eth.BridgeReceiver{
				{
					Amount:             common.DfmToWei(big.NewInt(10)),
					AmountWrapped:      common.DfmToWei(big.NewInt(0)),
					DestinationAddress: "0xff",
					TokenId:            0,
				},
			},
		},
		{
			Receivers: []eth.BridgeReceiver{
				{
					Amount:             common.DfmToWei(big.NewInt(15)),
					AmountWrapped:      common.DfmToWei(big.NewInt(0)),
					DestinationAddress: "0xf0",
					TokenId:            0,
				},
				{
					Amount:             common.DfmToWei(big.NewInt(11)),
					AmountWrapped:      common.DfmToWei(big.NewInt(0)),
					DestinationAddress: "0xff",
					TokenId:            0,
				},
			},
		},
		{
			Receivers: []eth.BridgeReceiver{
				{
					Amount:             common.DfmToWei(big.NewInt(15)),
					AmountWrapped:      common.DfmToWei(big.NewInt(0)),
					DestinationAddress: "0xf0",
					TokenId:            0,
				},
				{
					Amount:             common.DfmToWei(feeAmount),
					AmountWrapped:      common.DfmToWei(big.NewInt(0)),
					DestinationAddress: common.EthZeroAddr,
					TokenId:            0,
				},
			},
		},
	}

	result, err := newEVMSmartContractTransaction(&batcherConfig, batchNonceID, ttl, confirmedTxs, big.NewInt(0))
	require.NoError(t, err)

	require.Equal(t, eth.EVMSmartContractTransaction{
		BatchNonceID: batchNonceID,
		TTL:          ttl,
		FeeAmount:    common.DfmToWei(feeAmount),
		Receivers: []eth.EVMSmartContractTransactionReceiver{
			{
				Address: common.HexToAddress("0xf0"),
				Amount:  common.DfmToWei(big.NewInt(30)),
				TokenID: currencyID,
			},
			{
				Address: common.HexToAddress("0xfa"),
				Amount:  common.DfmToWei(big.NewInt(200)),
				TokenID: currencyID,
			},
			{
				Address: common.HexToAddress("0xfa"),
				Amount:  common.DfmToWei(big.NewInt(200)),
				TokenID: tokenID,
			},
			{
				Address: common.HexToAddress("0xff"),
				Amount:  common.DfmToWei(big.NewInt(121)),
				TokenID: currencyID,
			},
			{
				Address: common.HexToAddress("0xff"),
				Amount:  common.DfmToWei(big.NewInt(100)),
				TokenID: wrappedCurrencyID,
			},
		},
	}, *result)
}

func TestEthChain_newEVMSmartContractTransaction_SameAddressDifferentSpelling(t *testing.T) {
	const (
		batchNonceID = uint64(7)
		ttl          = uint64(1000)
		currencyID   = uint16(1)
	)

	batcherConfig := cardanotx.BatcherEVMChainConfig{
		Tokens: map[uint16]common.Token{
			currencyID: {ChainSpecific: "lovelace"},
		},
	}

	// one address in checksum case, lower case and without the 0x prefix, with different amounts
	receiver := func(addr string, amount int64) eth.ConfirmedTransaction {
		return eth.ConfirmedTransaction{
			Receivers: []eth.BridgeReceiver{{
				Amount:             common.DfmToWei(big.NewInt(amount)),
				AmountWrapped:      big.NewInt(0),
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
				Amount:  common.DfmToWei(big.NewInt(5)),
				TokenID: currencyID,
			},
			{
				Address: common.HexToAddress("0xabcdef0123456789abcdef0123456789abcdef01"),
				Amount:  common.DfmToWei(big.NewInt(60)),
				TokenID: currencyID,
			},
		},
	}

	// map iteration order is random, so build the batch many times: every batcher must get the same one
	for range 50 {
		result, err := newEVMSmartContractTransaction(&batcherConfig, batchNonceID, ttl, confirmedTxs, big.NewInt(0))
		require.NoError(t, err)
		require.Equal(t, expected, *result)
	}
}

func TestEthChain_newEVMSmartContractTransactionRefund(t *testing.T) {
	batchNonceID := uint64(213)
	ttl := uint64(39203902)
	feeAmount := new(big.Int).SetUint64(11)
	minFeeForBridging := new(big.Int).SetUint64(10)

	currencyID := uint16(1)
	wrappedCurrencyID := uint16(2)
	tokenID := uint16(3)

	batcherConfig := cardanotx.BatcherEVMChainConfig{
		TTLBlockNumberInc:      5,
		BlockRoundingThreshold: 6,
		NoBatchPeriodPercent:   0.1,
		Tokens: map[uint16]common.Token{
			currencyID: {
				ChainSpecific: "lovelace",
			},
			wrappedCurrencyID: {
				ChainSpecific:     "cc",
				IsWrappedCurrency: true,
			},
			tokenID: {
				ChainSpecific: "dd",
			},
		},
	}

	confirmedTxs := []eth.ConfirmedTransaction{
		{
			TransactionType: uint8(common.RefundConfirmedTxType),
			Receivers: []eth.BridgeReceiver{
				{
					Amount:             common.DfmToWei(big.NewInt(100)),
					AmountWrapped:      common.DfmToWei(big.NewInt(100)),
					DestinationAddress: "0xff",
					TokenId:            0,
				},
				{
					Amount:             common.DfmToWei(big.NewInt(200)),
					AmountWrapped:      common.DfmToWei(big.NewInt(2)),
					DestinationAddress: "0xfa",
					TokenId:            wrappedCurrencyID,
				},
			},
		},
		{
			Receivers: []eth.BridgeReceiver{
				{
					Amount:             common.DfmToWei(big.NewInt(10)),
					AmountWrapped:      common.DfmToWei(big.NewInt(50)),
					DestinationAddress: "0xff",
					TokenId:            tokenID,
				},
			},
		},
		{
			TransactionType: uint8(common.RefundConfirmedTxType),
			Receivers: []eth.BridgeReceiver{
				{
					Amount:             common.DfmToWei(big.NewInt(15)),
					AmountWrapped:      common.DfmToWei(big.NewInt(15)),
					DestinationAddress: "0xf0",
					TokenId:            0,
				},
				{
					Amount:             common.DfmToWei(big.NewInt(11)),
					AmountWrapped:      common.DfmToWei(big.NewInt(11)),
					DestinationAddress: "0xff",
					TokenId:            wrappedCurrencyID,
				},
			},
		},
		{
			Receivers: []eth.BridgeReceiver{
				{
					Amount:             common.DfmToWei(big.NewInt(15)),
					AmountWrapped:      common.DfmToWei(big.NewInt(2)),
					DestinationAddress: "0xf0",
					TokenId:            0,
				},
				{
					Amount:             common.DfmToWei(feeAmount),
					AmountWrapped:      common.DfmToWei(big.NewInt(0)),
					DestinationAddress: common.EthZeroAddr,
					TokenId:            1,
				},
			},
		},
	}

	result, err := newEVMSmartContractTransaction(&batcherConfig, batchNonceID, ttl, confirmedTxs, minFeeForBridging)
	require.NoError(t, err)

	require.Equal(t, eth.EVMSmartContractTransaction{
		BatchNonceID: batchNonceID,
		TTL:          ttl,
		FeeAmount:    big.NewInt(0).Add(common.DfmToWei(feeAmount), big.NewInt(40)),
		Receivers: []eth.EVMSmartContractTransactionReceiver{
			{
				Address: common.HexToAddress("0xf0"),
				// 30 - 2 * minFeeForBridging due to refund tx
				Amount: big.NewInt(0).Sub(
					common.DfmToWei(big.NewInt(30)), minFeeForBridging),
				TokenID: currencyID,
			},
			{
				Address: common.HexToAddress("0xf0"),
				Amount:  common.DfmToWei(big.NewInt(17)),
				TokenID: wrappedCurrencyID,
			},
			{
				Address: common.HexToAddress("0xfa"),
				// 200 - 1 * minFeeForBridging due to refund tx
				Amount:  big.NewInt(0).Sub(common.DfmToWei(big.NewInt(200)), minFeeForBridging),
				TokenID: currencyID,
			},
			{
				Address: common.HexToAddress("0xfa"),
				Amount:  common.DfmToWei(big.NewInt(2)),
				TokenID: wrappedCurrencyID,
			},
			{
				Address: common.HexToAddress("0xff"),
				// 121 - 2 * minFeeForBridging due to refund txs
				Amount:  big.NewInt(0).Sub(common.DfmToWei(big.NewInt(121)), big.NewInt(0).Mul(minFeeForBridging, big.NewInt(2))),
				TokenID: currencyID,
			},
			{
				Address: common.HexToAddress("0xff"),
				Amount:  common.DfmToWei(big.NewInt(111)),
				TokenID: wrappedCurrencyID,
			},
			{
				Address: common.HexToAddress("0xff"),
				Amount:  common.DfmToWei(big.NewInt(50)),
				TokenID: tokenID,
			},
		},
	}, *result)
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

const (
	testGatewayAddr = "0x2222222222222222222222222222222222222222"
	testEVMChainID  = uint64(9070)
)

func newTestEVMOps(t *testing.T, gateway string, evmChainID uint64) (*EVMChainOperations, error) {
	t.Helper()

	chainID := "nexus"
	testDir := t.TempDir()

	secretsMngr, err := secretsHelper.CreateSecretsManager(&secrets.SecretsManagerConfig{
		Path: filepath.Join(testDir, "stp"),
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
		MinFeeForBridging:      big.NewInt(0),
		Tokens: map[uint16]common.Token{
			1: {ChainSpecific: "lovelace"},
		},
	}.Serialize()
	require.NoError(t, err)

	dbMock := eventTrackerStore.NewTestTrackerStore(t)
	require.NoError(t, dbMock.InsertLastProcessedBlock(uint64(4)))

	return NewEVMChainOperations(raw, secretsMngr, dbMock, chainID, hclog.NewNullLogger())
}

// every generated EVM batch carries the configured chain id and the Gateway address.
func TestEthChain_GenerateBatchTransaction_DestinationFields(t *testing.T) {
	ops, err := newTestEVMOps(t, testGatewayAddr, testEVMChainID)
	require.NoError(t, err)

	dt, err := ops.GenerateBatchTransaction(context.Background(), "nexus", nil, 3)
	require.NoError(t, err)

	tx, err := eth.NewEVMSmartContractTransaction(dt.TxRaw)
	require.NoError(t, err)
	require.Equal(t, new(big.Int).SetUint64(testEVMChainID), tx.ChainID)
	require.Equal(t, common.HexToAddress(testGatewayAddr), tx.Gateway)

	hash, err := common.Keccak256(dt.TxRaw)
	require.NoError(t, err)
	require.Equal(t, hex.EncodeToString(hash), dt.TxHash)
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

// Confirmed transactions hold internal 18-decimal amounts; a batch for a chain with fewer decimals
// must carry them in the chain's own units, and the refund fee from the config is in those units too.
func TestEthChain_newEVMSmartContractTransactionDecimals(t *testing.T) {
	const decimals = 6

	currencyID := uint16(1)
	tokenID := uint16(3)

	batcherConfig := cardanotx.BatcherEVMChainConfig{
		Decimals: decimals,
		Tokens: map[uint16]common.Token{
			currencyID: {ChainSpecific: "lovelace"},
			tokenID:    {ChainSpecific: "dd"},
		},
	}

	// 2 units refund fee in the chain's units
	minFeeForBridging := common.ChainAmountToInternal(big.NewInt(2), decimals)

	t.Run("amounts converted to chain units", func(t *testing.T) {
		confirmedTxs := []eth.ConfirmedTransaction{
			{
				Receivers: []eth.BridgeReceiver{
					{
						Amount:             common.DfmToWei(big.NewInt(1_000_000)),
						AmountWrapped:      common.DfmToWei(big.NewInt(30)),
						DestinationAddress: "0xff",
						TokenId:            tokenID,
					},
					{
						Amount:             common.DfmToWei(big.NewInt(5)),
						AmountWrapped:      big.NewInt(0),
						DestinationAddress: common.EthZeroAddr,
					},
				},
			},
			{
				TransactionType: uint8(common.RefundConfirmedTxType),
				Receivers: []eth.BridgeReceiver{
					{
						Amount:             common.DfmToWei(big.NewInt(10)),
						AmountWrapped:      big.NewInt(0),
						DestinationAddress: "0xfa",
					},
				},
			},
		}

		result, err := newEVMSmartContractTransaction(&batcherConfig, 1, 100, confirmedTxs, minFeeForBridging)
		require.NoError(t, err)

		// fee: 5 to the fee address + 2 refund fee
		require.Equal(t, big.NewInt(7), result.FeeAmount)
		require.Equal(t, []eth.EVMSmartContractTransactionReceiver{
			{Address: common.HexToAddress("0xfa"), Amount: big.NewInt(8), TokenID: currencyID},
			{Address: common.HexToAddress("0xff"), Amount: big.NewInt(1_000_000), TokenID: currencyID},
			{Address: common.HexToAddress("0xff"), Amount: big.NewInt(30), TokenID: tokenID},
		}, result.Receivers)
	})

	t.Run("amounts with more decimals are rounded down", func(t *testing.T) {
		confirmedTxs := []eth.ConfirmedTransaction{
			{
				Receivers: []eth.BridgeReceiver{
					{
						// 1.0000019 units
						Amount:             big.NewInt(1_000_001_900_000_000_000),
						AmountWrapped:      big.NewInt(0),
						DestinationAddress: "0xff",
					},
				},
			},
		}

		result, err := newEVMSmartContractTransaction(&batcherConfig, 1, 100, confirmedTxs, minFeeForBridging)
		require.NoError(t, err)
		require.Equal(t, []eth.EVMSmartContractTransactionReceiver{
			{Address: common.HexToAddress("0xff"), Amount: big.NewInt(1_000_001), TokenID: currencyID},
		}, result.Receivers)
	})
}
