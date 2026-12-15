package batcher

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"sort"

	"github.com/Ethernal-Tech/apex-bridge/batcher/core"
	cardano "github.com/Ethernal-Tech/apex-bridge/cardano"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/Ethernal-Tech/apex-bridge/testenv"
	"github.com/Ethernal-Tech/apex-bridge/validatorobserver"
	eventTrackerStore "github.com/Ethernal-Tech/blockchain-event-tracker/store"
	"github.com/Ethernal-Tech/bn256"
	"github.com/Ethernal-Tech/cardano-infrastructure/secrets"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/hashicorp/go-hclog"
)

var (
	_ core.ChainOperations = (*EVMChainOperations)(nil)
)

const (
	ExecutedOnEVMChainStatus = 2
)

const deadbeef = "0xdeadbeef"

type EVMChainOperations struct {
	config       *cardano.BatcherEVMChainConfig
	privateKey   *bn256.PrivateKey
	db           eventTrackerStore.EventTrackerStore
	ttlFormatter testenv.TTLFormatterFunc
	gasLimiter   eth.GasLimitHolder
	logger       hclog.Logger
	bridgeSC     eth.IBridgeSmartContract

	gateway    ethcommon.Address
	evmChainID *big.Int
}

func NewEVMChainOperations(
	jsonConfig json.RawMessage,
	secretsManager secrets.SecretsManager,
	db eventTrackerStore.EventTrackerStore,
	chainID string,
	logger hclog.Logger,
	bridgeSC eth.IBridgeSmartContract,
) (*EVMChainOperations, error) {
	config, err := cardano.NewBatcherEVMChainConfig(jsonConfig)
	if err != nil {
		return nil, err
	}

	if !ethcommon.IsHexAddress(config.GatewayAddress) ||
		ethcommon.HexToAddress(config.GatewayAddress) == (ethcommon.Address{}) {
		return nil, errors.New("invalid gatewayAddress: must be a non-zero hex address")
	}

	if config.EVMChainID == 0 {
		return nil, errors.New("invalid evmChainId: must be the numeric EVM chain id of the chain")
	}

	privateKey, err := eth.GetBatcherEVMPrivateKey(secretsManager, chainID)
	if err != nil {
		return nil, err
	}

	return &EVMChainOperations{
		config:       config,
		privateKey:   privateKey,
		db:           db,
		ttlFormatter: testenv.GetTTLFormatter(config.TestMode),
		gasLimiter:   eth.NewGasLimitHolder(submitBatchMinGasLimit, submitBatchMaxGasLimit, submitBatchStepsGasLimit),
		logger:       logger,
		bridgeSC:     bridgeSC,

		gateway:    ethcommon.HexToAddress(config.GatewayAddress),
		evmChainID: new(big.Int).SetUint64(config.EVMChainID),
	}, nil
}

// CreateValidatorSetChangeTx implements core.ChainOperations.
func (cco *EVMChainOperations) CreateValidatorSetChangeTx(
	ctx context.Context,
	chainID string,
	nextBatchID uint64,
	bridgeSmartContract eth.IBridgeSmartContract,
	validatorsKeys validatorobserver.ValidatorsPerChain,
) (*core.GeneratedBatchTxData, error) {
	// get previous batch status & type
	status, btype, err := cco.bridgeSC.GetBatchStatusAndType(ctx, chainID, nextBatchID-1)
	if err != nil {
		return nil, err
	}

	if btype != uint8(ValidatorSet) {
		// vsc tx not sent yet to evm chain, send it. It is not possible to get here otherwise.
		return cco.createVSCTxFn(ctx, nextBatchID, validatorsKeys[chainID].Keys)
	}

	// vsc tx sent, check status and act accordingly
	switch status {
	case ExecutedOnEVMChainStatus:
		// vsc tx executed on evm chain, send final
		txRaw := []byte(deadbeef)

		txsHashBytes, err := common.Keccak256(txRaw)
		if err != nil {
			return nil, err
		}

		txHash := hex.EncodeToString(txsHashBytes)

		return &core.GeneratedBatchTxData{
			BatchType: uint8(ValidatorSetFinal),
			TxRaw:     txRaw,
			TxHash:    txHash,
		}, nil
	default:
		// vsc tx failed on evm chain, resend
		return cco.createVSCTxFn(ctx, nextBatchID, validatorsKeys[chainID].Keys)
	}
}

// GenerateBatchTransaction implements core.ChainOperations.
func (cco *EVMChainOperations) GenerateBatchTransaction(
	ctx context.Context,
	bridgeSmartContract eth.IBridgeSmartContract,
	chainID string,
	confirmedTransactions []eth.ConfirmedTransaction,
	batchNonceID uint64,
) (*core.GeneratedBatchTxData, error) {
	lastProcessedBlock, err := cco.db.GetLastProcessedBlock()
	if err != nil {
		return nil, err
	}

	blockRounded, err := getNumberWithRoundingThreshold(
		lastProcessedBlock, cco.config.BlockRoundingThreshold, cco.config.NoBatchPeriodPercent)
	if err != nil {
		return nil, err
	}

	txs := newEVMSmartContractTransaction(
		batchNonceID,
		cco.ttlFormatter(blockRounded+cco.config.TTLBlockNumberInc, batchNonceID),
		confirmedTransactions,
		common.DfmToWei(new(big.Int).SetUint64(cco.config.MinFeeForBridging)))

	txs.ChainID = new(big.Int).Set(cco.evmChainID)
	txs.Gateway = cco.gateway

	txsBytes, err := txs.Pack()
	if err != nil {
		return nil, err
	}

	txsHashBytes, err := common.Keccak256(txsBytes)
	if err != nil {
		return nil, err
	}

	txHash := hex.EncodeToString(txsHashBytes)

	cco.logger.Debug("Batch transaction data has been generated",
		"id", batchNonceID, "tx", txs, "hash", txHash,
		"lastBlock", lastProcessedBlock,
		"rounding", cco.config.BlockRoundingThreshold,
		"noBatchPercent", cco.config.NoBatchPeriodPercent)

	return &core.GeneratedBatchTxData{
		TxRaw:  txsBytes,
		TxHash: txHash,
	}, nil
}

// SignBatchTransaction implements core.ChainOperations.
func (cco *EVMChainOperations) SignBatchTransaction(
	generatedBatchData *core.GeneratedBatchTxData) ([]byte, []byte, error) {
	txsHashBytes, err := common.DecodeHex(generatedBatchData.TxHash)
	if err != nil {
		return nil, nil, err
	}

	signature, err := cco.privateKey.Sign(txsHashBytes, eth.BN256Domain)
	if err != nil {
		return nil, nil, err
	}

	signatureBytes, err := signature.Marshal()
	if err != nil {
		return nil, nil, err
	}

	if cco.logger.IsDebug() {
		cco.logger.Debug("Signature has been created",
			"signature", hex.EncodeToString(signatureBytes),
			"public", hex.EncodeToString(cco.privateKey.PublicKey().Marshal()))
	}

	return signatureBytes, nil, nil
}

func (cco *EVMChainOperations) IsSynchronized(
	ctx context.Context, bridgeSmartContract eth.IBridgeSmartContract, chainID string,
) (bool, error) {
	lastObservedBlockBridge, err := bridgeSmartContract.GetLastObservedBlock(ctx, chainID)
	if err != nil {
		return false, err
	}

	latestBlock, err := cco.db.GetLastProcessedBlock()
	if err != nil {
		return false, err
	}

	return latestBlock >= lastObservedBlockBridge.BlockSlot.Uint64(), nil
}

func (cco *EVMChainOperations) Submit(
	ctx context.Context, bridgeSmartContract eth.IBridgeSmartContract, batch eth.SignedBatch,
) error {
	err := bridgeSmartContract.SubmitSignedBatchEVM(ctx, batch, cco.gasLimiter.GetGasLimit())

	cco.gasLimiter.Update(err)

	return err
}

func newEVMSmartContractTransaction(
	batchNonceID uint64,
	ttl uint64,
	confirmedTransactions []eth.ConfirmedTransaction,
	minFeeForBridging *big.Int,
) eth.EVMSmartContractTransaction {
	// Keyed by the parsed address, so the same address spelled differently (letter case, 0x prefix) is merged
	// into one receiver. Two entries with the same address would sort in map iteration order, and validators
	// would sign different batches.
	sourceAddrTxMap := map[ethcommon.Address]eth.EVMSmartContractTransactionReceiver{}
	feeAmount := big.NewInt(0)

	updateAmount := func(
		mp map[ethcommon.Address]eth.EVMSmartContractTransactionReceiver, addrStr string, amount *big.Int,
	) {
		addr := common.HexToAddress(addrStr)

		val, exists := mp[addr]
		if !exists {
			val.Amount = amount
			val.Address = addr
		} else {
			val.Amount.Add(val.Amount, amount)
		}

		mp[addr] = val
	}

	for _, tx := range confirmedTransactions {
		for _, recv := range tx.Receivers {
			amount := common.DfmToWei(recv.Amount)
			// In case a transaction is of type refund, batcher should transfer minFeeForBridging
			// to fee payer address, and the rest is transferred to the user.
			// if else would be nicer but linter does not think the same way
			if tx.TransactionType == uint8(common.RefundConfirmedTxType) {
				feeAmount.Add(feeAmount, minFeeForBridging)
				updateAmount(sourceAddrTxMap, recv.DestinationAddress, amount.Sub(amount, minFeeForBridging))

				continue
			}

			if recv.DestinationAddress == common.EthZeroAddr {
				feeAmount.Add(feeAmount, amount)

				continue
			}

			updateAmount(sourceAddrTxMap, recv.DestinationAddress, amount)
		}
	}

	receivers := make([]eth.EVMSmartContractTransactionReceiver, 0, len(sourceAddrTxMap))

	for _, v := range sourceAddrTxMap {
		receivers = append(receivers, v)
	}

	// every batcher should have same order
	sort.Slice(receivers, func(i, j int) bool {
		return receivers[i].Address.Cmp(receivers[j].Address) < 0
	})

	return eth.EVMSmartContractTransaction{
		BatchNonceID: batchNonceID,
		TTL:          ttl,
		FeeAmount:    feeAmount,
		Receivers:    receivers,
	}
}

func (cco *EVMChainOperations) GenerateMultisigAddress(
	validators *validatorobserver.ValidatorsPerChain, chainID string) error {
	return nil
}

func (cco *EVMChainOperations) createVSCTxFn(
	ctx context.Context,
	batchID uint64,
	validatorsChainData []eth.ValidatorChainData,
) (*core.GeneratedBatchTxData, error) {
	lastProcessedBlock, err := cco.db.GetLastProcessedBlock()
	if err != nil {
		return nil, err
	}

	blockRounded, err := getNumberWithRoundingThreshold(
		lastProcessedBlock, cco.config.BlockRoundingThreshold, cco.config.NoBatchPeriodPercent)
	if err != nil {
		return nil, err
	}

	currentValidatorSetNumber, err := cco.bridgeSC.GetCurrentValidatorSetID(ctx)
	if err != nil {
		return nil, err
	}

	validatorSetNumber := big.NewInt(0).Add(currentValidatorSetNumber, big.NewInt(1))
	ttl := new(big.Int).SetUint64(cco.ttlFormatter(blockRounded+cco.config.TTLBlockNumberInc, batchID))

	keys := append([]eth.ValidatorChainData(nil), validatorsChainData...)

	tx := eth.EVMValidatorSetChangeTx{
		BatchNonceID:        batchID,
		ValidatorsSetNumber: validatorSetNumber,
		TTL:                 ttl,
		ValidatorsChainData: keys,
		ChainID:             new(big.Int).Set(cco.evmChainID),
		Gateway:             cco.gateway,
	}

	txsBytes, err := tx.Pack()
	if err != nil {
		return nil, err
	}

	txsHashBytes, err := common.Keccak256(txsBytes)
	if err != nil {
		return nil, err
	}

	txHash := hex.EncodeToString(txsHashBytes)

	cco.logger.Debug("VSC transaction data has been generated",
		"id", batchID, "tx", tx, "hash", txHash,
		"lastBlock", lastProcessedBlock,
		"rounding", cco.config.BlockRoundingThreshold,
		"noBatchPercent", cco.config.NoBatchPeriodPercent)

	return &core.GeneratedBatchTxData{
		BatchType: uint8(ValidatorSet),
		TxRaw:     txsBytes,
		TxHash:    hex.EncodeToString(txsHashBytes),
	}, nil
}
