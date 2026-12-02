package eth

import (
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/ethereum/go-ethereum/accounts/abi"
	goethcommon "github.com/ethereum/go-ethereum/common"
)

const (
	abiTypeUint256 = "uint256"
	abiTypeUint64  = "uint64"
	abiTypeAddress = "address"
)

var (
	receiversAbi = abi.ArgumentMarshaling{
		Name:         "receivers",
		Type:         "tuple[]",
		InternalType: "struct IGatewayStructs.ReceiverDeposit[]",
		Components: []abi.ArgumentMarshaling{
			{Name: "receiver", Type: abiTypeAddress},
			{Name: "amount", Type: abiTypeUint256},
		},
	}

	validatorsChainDataAbi = abi.ArgumentMarshaling{
		Name:         "validatorsChainData",
		Type:         "tuple[]",
		InternalType: "struct IGatewayStructs.ValidatorChainData[]",
		Components: []abi.ArgumentMarshaling{
			{Name: "key", Type: "uint256[4]"},
		},
	}

	// destinationAbi binds a signed batch to one chain and one Gateway (AD-1196)
	destinationAbi = []abi.ArgumentMarshaling{
		{Name: "chainId", Type: abiTypeUint256},
		{Name: "gateway", Type: abiTypeAddress},
	}

	assetTransferTxAbiFields = []abi.ArgumentMarshaling{
		{Name: "batchId", Type: abiTypeUint64},
		{Name: "ttlExpired", Type: abiTypeUint64},
		{Name: "feeAmount", Type: abiTypeUint256},
		receiversAbi,
	}

	validatorSetChangeTxAbiFields = []abi.ArgumentMarshaling{
		{Name: "batchId", Type: abiTypeUint64},
		{Name: "validatorsSetNumber", Type: abiTypeUint256},
		{Name: "ttl", Type: abiTypeUint256},
		validatorsChainDataAbi,
	}

	// the *Legacy layouts are the payloads used before the destination binding (chainId, gateway)
	assetTransferTxAbiLegacy, _ = abi.NewType("tuple", "", assetTransferTxAbiFields)
	assetTransferTxAbi, _       = abi.NewType("tuple", "", append(
		append([]abi.ArgumentMarshaling{}, assetTransferTxAbiFields...), destinationAbi...))

	validatorSetChangeTxAbiLegacy, _ = abi.NewType("tuple", "", validatorSetChangeTxAbiFields)
	validatorSetChangeTxAbi, _       = abi.NewType("tuple", "", append(
		append([]abi.ArgumentMarshaling{}, validatorSetChangeTxAbiFields...), destinationAbi...))
)

type EVMSmartContractTransactionReceiver struct {
	Address goethcommon.Address `json:"addr" abi:"receiver"`
	Amount  *big.Int            `json:"amount" abi:"amount"`
}

type EVMSmartContractTransaction struct {
	BatchNonceID uint64                                `json:"batchNonceId" abi:"batchId"`
	TTL          uint64                                `json:"ttl" abi:"ttlExpired"`
	FeeAmount    *big.Int                              `json:"feeAmount" abi:"feeAmount"`
	Receivers    []EVMSmartContractTransactionReceiver `json:"receivers" abi:"receivers"`
	ChainID      *big.Int                              `json:"chainId" abi:"chainId"`
	Gateway      goethcommon.Address                   `json:"gateway" abi:"gateway"`
}

// evmSmartContractTransactionLegacy is the payload without destination fields (old batches and events)
type evmSmartContractTransactionLegacy struct {
	BatchNonceID uint64                                `abi:"batchId"`
	TTL          uint64                                `abi:"ttlExpired"`
	FeeAmount    *big.Int                              `abi:"feeAmount"`
	Receivers    []EVMSmartContractTransactionReceiver `abi:"receivers"`
}

// NewEVMSmartContractTransaction decodes the new payload and falls back to the legacy one
// (without chainId and gateway), leaving ChainID nil in that case.
func NewEVMSmartContractTransaction(bytes []byte) (*EVMSmartContractTransaction, error) {
	if tx, ok := unpackCanonical[EVMSmartContractTransaction](assetTransferTxAbi, bytes); ok {
		return tx, nil
	}

	dt, err := abi.Arguments{{Type: assetTransferTxAbiLegacy}}.Unpack(bytes)
	if err != nil {
		return nil, err
	}

	legacy, _ := abi.ConvertType(dt[0], new(evmSmartContractTransactionLegacy)).(*evmSmartContractTransactionLegacy)

	return &EVMSmartContractTransaction{
		BatchNonceID: legacy.BatchNonceID,
		TTL:          legacy.TTL,
		FeeAmount:    legacy.FeeAmount,
		Receivers:    legacy.Receivers,
	}, nil
}

func (evmsctx *EVMSmartContractTransaction) Pack() ([]byte, error) {
	if evmsctx.ChainID == nil {
		return nil, errors.New("evm smart contract transaction: chainId is not set")
	}

	return abi.Arguments{{Type: assetTransferTxAbi}}.Pack(evmsctx)
}

func (evmsctx EVMSmartContractTransaction) String() string {
	var sb strings.Builder

	sb.WriteString("id = ")
	sb.WriteString(fmt.Sprintf("%d\n", evmsctx.BatchNonceID))
	sb.WriteString("ttl = ")
	sb.WriteString(fmt.Sprintf("%d\n", evmsctx.TTL))
	sb.WriteString("fee = ")
	sb.WriteString(fmt.Sprintf("%s\n", evmsctx.FeeAmount))
	sb.WriteString("receivers = ")

	for i, v := range evmsctx.Receivers {
		if i > 0 {
			sb.WriteString(", ")
		}

		sb.WriteRune('(')
		sb.WriteString(v.Address.String())
		sb.WriteRune(',')
		sb.WriteString(v.Amount.String())
		sb.WriteRune(')')
	}

	writeDestination(&sb, evmsctx.ChainID, evmsctx.Gateway)

	return sb.String()
}

type EVMValidatorChainData struct {
	Key [4]*big.Int `json:"key" abi:"key"`
}

type EVMValidatorSetChangeTx struct {
	BatchNonceID        uint64               `json:"batchNonceId" abi:"batchId"`
	ValidatorsSetNumber *big.Int             `json:"validatorsSetNumber" abi:"validatorsSetNumber"`
	TTL                 *big.Int             `json:"ttl" abi:"ttl"`
	ValidatorsChainData []ValidatorChainData `json:"validatorsChainData" abi:"validatorsChainData"`
	ChainID             *big.Int             `json:"chainId" abi:"chainId"`
	Gateway             goethcommon.Address  `json:"gateway" abi:"gateway"`
}

// evmValidatorSetChangeTxLegacy is the payload without destination fields (old batches and events)
type evmValidatorSetChangeTxLegacy struct {
	BatchNonceID        uint64               `abi:"batchId"`
	ValidatorsSetNumber *big.Int             `abi:"validatorsSetNumber"`
	TTL                 *big.Int             `abi:"ttl"`
	ValidatorsChainData []ValidatorChainData `abi:"validatorsChainData"`
}

// NewEVMValidatorSetChangeTransaction decodes the new payload and falls back to the legacy one
// (without chainId and gateway), leaving ChainID nil in that case.
func NewEVMValidatorSetChangeTransaction(bytes []byte) (*EVMValidatorSetChangeTx, error) {
	if tx, ok := unpackCanonical[EVMValidatorSetChangeTx](validatorSetChangeTxAbi, bytes); ok {
		return tx, nil
	}

	dt, err := abi.Arguments{{Type: validatorSetChangeTxAbiLegacy}}.Unpack(bytes)
	if err != nil {
		return nil, err
	}

	legacy, _ := abi.ConvertType(dt[0], new(evmValidatorSetChangeTxLegacy)).(*evmValidatorSetChangeTxLegacy)

	return &EVMValidatorSetChangeTx{
		BatchNonceID:        legacy.BatchNonceID,
		ValidatorsSetNumber: legacy.ValidatorsSetNumber,
		TTL:                 legacy.TTL,
		ValidatorsChainData: legacy.ValidatorsChainData,
	}, nil
}

func (t *EVMValidatorSetChangeTx) Pack() ([]byte, error) {
	if t.ChainID == nil {
		return nil, errors.New("evm validator set change transaction: chainId is not set")
	}

	return abi.Arguments{{Type: validatorSetChangeTxAbi}}.Pack(t)
}

func (t EVMValidatorSetChangeTx) String() string {
	var sb strings.Builder

	sb.WriteString("id = ")
	sb.WriteString(fmt.Sprintf("%d\n", t.BatchNonceID))
	sb.WriteString("ttl = ")
	sb.WriteString(fmt.Sprintf("%d\n", t.TTL))
	sb.WriteString("validator set number = ")
	sb.WriteString(fmt.Sprintf("%s\n", t.ValidatorsSetNumber))
	sb.WriteString("validator chain data = ")
	sb.WriteString(
		fmt.Sprintf("%s\n", GetChainValidatorsDataInfoString(common.ChainIDStrNexus, t.ValidatorsChainData)))

	writeDestination(&sb, t.ChainID, t.Gateway)

	return sb.String()
}

// unpackCanonical decodes bytes with the destination-bound layout. Legacy bytes may decode as the
// new layout with garbage destination fields, so the result is only accepted when it re-encodes to
// exactly the same bytes (the Gateway contracts apply the same check).
func unpackCanonical[T any](abiType abi.Type, bytes []byte) (*T, bool) {
	dt, err := abi.Arguments{{Type: abiType}}.Unpack(bytes)
	if err != nil {
		return nil, false
	}

	tx, ok := abi.ConvertType(dt[0], new(T)).(*T)
	if !ok {
		return nil, false
	}

	repacked, err := abi.Arguments{{Type: abiType}}.Pack(tx)
	if err != nil || string(repacked) != string(bytes) {
		return nil, false
	}

	return tx, true
}

func writeDestination(sb *strings.Builder, chainID *big.Int, gateway goethcommon.Address) {
	sb.WriteString("\nchainId = ")
	sb.WriteString(fmt.Sprintf("%v\n", chainID))
	sb.WriteString("gateway = ")
	sb.WriteString(gateway.String())
}
