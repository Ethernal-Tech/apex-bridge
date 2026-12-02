package eth

import (
	"encoding/hex"
	"math/big"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/stretchr/testify/require"
)

func TestEVMSmartContractTransaction(t *testing.T) {
	obj := &EVMSmartContractTransaction{
		BatchNonceID: 100,
		TTL:          uint64(8398923),
		FeeAmount:    big.NewInt(1),
		ChainID:      big.NewInt(9070),
		Gateway:      common.HexToAddress("0x2222222222222222222222222222222222222222"),
		Receivers: []EVMSmartContractTransactionReceiver{
			{
				Address: common.HexToAddress("0xFF00FF"),
				Amount:  new(big.Int).SetUint64(100),
			},
			{
				Address: common.HexToAddress("0xFF0011"),
				Amount:  new(big.Int).SetUint64(3),
			},
			{
				Address: common.HexToAddress("0xFF0022"),
				Amount:  new(big.Int).SetUint64(531),
			},
		},
	}

	bytes, err := obj.Pack()
	require.NoError(t, err)

	newObj, err := NewEVMSmartContractTransaction(bytes)
	require.NoError(t, err)
	require.Equal(t, obj, newObj)
}

func TestEVMValidatorSetChangeTransaction(t *testing.T) {
	obj := testVSCTx()

	bytes, err := obj.Pack()
	require.NoError(t, err)

	newObj, err := NewEVMValidatorSetChangeTransaction(bytes)
	require.NoError(t, err)
	require.Equal(t, obj, newObj)
}

func testVSCTx() *EVMValidatorSetChangeTx {
	return &EVMValidatorSetChangeTx{
		ValidatorsSetNumber: big.NewInt(100),
		TTL:                 big.NewInt(1_000_000),
		ChainID:             big.NewInt(9070),
		Gateway:             common.HexToAddress("0x2222222222222222222222222222222222222222"),
		ValidatorsChainData: []ValidatorChainData{
			{
				Key: [4]*big.Int{
					big.NewInt(1),
					big.NewInt(2),
					big.NewInt(3),
					big.NewInt(4),
				},
			},
			{
				Key: [4]*big.Int{
					big.NewInt(5),
					big.NewInt(6),
					big.NewInt(7),
					big.NewInt(8),
				},
			},
		},
	}
}

func goldenTx() *EVMSmartContractTransaction {
	return &EVMSmartContractTransaction{
		BatchNonceID: 7,
		TTL:          1234,
		FeeAmount:    big.NewInt(99),
		Receivers: []EVMSmartContractTransactionReceiver{
			{
				Address: common.HexToAddress("0x1111111111111111111111111111111111111111"),
				Amount:  big.NewInt(5),
			},
		},
		ChainID: big.NewInt(9070),
		Gateway: common.HexToAddress("0x2222222222222222222222222222222222222222"),
	}
}

// the batch carries its destination (chainId, gateway); this vector is pinned in
// apex-evm-gateway test/DestinationCheck.test.ts too, so Go and Solidity encode it identically.
func TestEVMSmartContractTransaction_GoldenVector(t *testing.T) {
	bytes, err := goldenTx().Pack()
	require.NoError(t, err)
	require.Len(t, bytes, 320)

	hash, err := common.Keccak256(bytes)
	require.NoError(t, err)
	require.Equal(t, "70d52691431296fc3d40fb2eae9340366cfa5ffc5981b2b7099366cb773af8f8", hex.EncodeToString(hash))
}

func TestEVMSmartContractTransaction_LegacyDecode(t *testing.T) {
	obj := goldenTx()

	// legacy payload: the same fields without chainId and gateway
	bytes, err := abi.Arguments{{Type: assetTransferTxAbiLegacy}}.Pack(evmSmartContractTransactionLegacy{
		BatchNonceID: obj.BatchNonceID,
		TTL:          obj.TTL,
		FeeAmount:    obj.FeeAmount,
		Receivers:    obj.Receivers,
	})
	require.NoError(t, err)

	newObj, err := NewEVMSmartContractTransaction(bytes)
	require.NoError(t, err)
	require.Equal(t, obj.BatchNonceID, newObj.BatchNonceID)
	require.Equal(t, obj.TTL, newObj.TTL)
	require.Equal(t, obj.FeeAmount, newObj.FeeAmount)
	require.Equal(t, obj.Receivers, newObj.Receivers)
	require.Nil(t, newObj.ChainID)
}

func TestEVMValidatorSetChangeTransaction_LegacyDecode(t *testing.T) {
	obj := testVSCTx()

	bytes, err := abi.Arguments{{Type: validatorSetChangeTxAbiLegacy}}.Pack(evmValidatorSetChangeTxLegacy{
		BatchNonceID:        obj.BatchNonceID,
		ValidatorsSetNumber: obj.ValidatorsSetNumber,
		TTL:                 obj.TTL,
		ValidatorsChainData: obj.ValidatorsChainData,
	})
	require.NoError(t, err)

	newObj, err := NewEVMValidatorSetChangeTransaction(bytes)
	require.NoError(t, err)
	require.Equal(t, obj.BatchNonceID, newObj.BatchNonceID)
	require.Equal(t, obj.ValidatorsSetNumber, newObj.ValidatorsSetNumber)
	require.Equal(t, obj.TTL, newObj.TTL)
	require.Equal(t, obj.ValidatorsChainData, newObj.ValidatorsChainData)
	require.Nil(t, newObj.ChainID)
}

func TestEVMPayloads_PackRequiresChainID(t *testing.T) {
	tx := goldenTx()
	tx.ChainID = nil

	_, err := tx.Pack()
	require.ErrorContains(t, err, "chainId")

	vsc := testVSCTx()
	vsc.ChainID = nil

	_, err = vsc.Pack()
	require.ErrorContains(t, err, "chainId")
}

func TestEVMPayloads_Garbage(t *testing.T) {
	_, err := NewEVMSmartContractTransaction([]byte{1, 2, 3, 4, 5, 6, 7})
	require.Error(t, err)

	_, err = NewEVMValidatorSetChangeTransaction([]byte{1, 2, 3, 4, 5, 6, 7})
	require.Error(t, err)
}
