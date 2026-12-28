package batcher

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/batcher/core"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	solanatx "github.com/Ethernal-Tech/apex-bridge/solana"
	"github.com/Ethernal-Tech/cardano-infrastructure/secrets"
	"github.com/Ethernal-Tech/solana-infrastructure/sendtx"
	solanaTrackerStore "github.com/Ethernal-Tech/solana-infrastructure/tracker/store"
	"github.com/Ethernal-Tech/solana-infrastructure/wallet"
	"github.com/gagliardetto/solana-go"
	"github.com/hashicorp/go-hclog"
)

var (
	_ core.ChainOperations = (*SolanaChainOperations)(nil)
)

type SolanaChainOperations struct {
	config           *solanatx.SolanaChainConfig
	privateKey       solana.PrivateKey
	db               solanaTrackerStore.StorageHandler
	gasLimiter       eth.GasLimitHolder
	secretsManager   secrets.SecretsManager
	chainIDConverter *common.ChainIDConverter
	logger           hclog.Logger
}

func NewSolanaChainOperations(
	jsonConfig json.RawMessage,
	chainIDConverter *common.ChainIDConverter,
	db solanaTrackerStore.StorageHandler,
	secretsManager secrets.SecretsManager,
	destChainID string,
	logger hclog.Logger,
) (*SolanaChainOperations, error) {
	solanaConfig, err := solanatx.NewSolanaChainConfig(jsonConfig)
	if err != nil {
		return nil, err
	}

	solanaPrivateKey, err := solanatx.LoadBatcherSolanaPrivateKey(secretsManager, destChainID)
	if err != nil {
		return nil, err
	}

	return &SolanaChainOperations{
		config:           solanaConfig,
		privateKey:       *solanaPrivateKey,
		chainIDConverter: chainIDConverter,
		db:               db,
		gasLimiter: eth.NewGasLimitHolder(submitBatchMinGasLimit,
			submitBatchMaxGasLimit, submitBatchStepsGasLimit),
		secretsManager: secretsManager,
		logger:         logger,
	}, nil
}

func (sco *SolanaChainOperations) GenerateBatchTransaction(
	ctx context.Context, destinationChain string, confirmedTransactions []eth.ConfirmedTransaction, batchNonceID uint64,
) (*core.GeneratedBatchTxData, error) {
	receivers, feeAmount, err := sco.newSolanaReceivers(
		sco.config,
		confirmedTransactions,
		sco.config.MinFeeForBridging,
	)
	if err != nil {
		return nil, err
	}

	// get the slot number and try to fetch the block hash for that slot
	slotNumber, err := sco.getSlotNumber()
	if err != nil {
		return nil, err
	}

	block, err := sco.getBlockBySlot(slotNumber)
	if err != nil {
		return nil, err
	}

	sco.logger.Debug("block chosen for batch", "blockHash", block.BlockHash, "blockSlot", block.BlockSlot,
		"slot", slotNumber)

	payload := sendtx.SolanaPayload{
		Blockhash:  [32]byte(block.BlockHash),
		Receivers:  receivers,
		FeeAmount:  feeAmount.Uint64(),
		BatchID:    batchNonceID,
		ExpirySlot: block.BlockSlot + sco.config.BatchTTL(),
	}

	payloadBytes, err := payload.Marshal()
	if err != nil {
		return nil, err
	}

	hash := sha256.Sum256(payloadBytes)
	payloadHash := hex.EncodeToString(hash[:])

	sco.logger.Debug("Batch payload data has been generated",
		"id", batchNonceID, "payload", payload, "hash", payloadHash,
		"slot", slotNumber)

	return &core.GeneratedBatchTxData{
		TxRaw:  payloadBytes,
		TxHash: payloadHash,
	}, nil
}

func (sco *SolanaChainOperations) SignBatchTransaction(
	generatedBatchData *core.GeneratedBatchTxData) (*core.BatchSignatures, error) {
	signature, err := sco.privateKey.Sign(generatedBatchData.TxRaw)
	if err != nil {
		return nil, err
	}

	signatureBytes := signature[:]

	if sco.logger.IsDebug() {
		sco.logger.Debug("Signature has been created",
			"signature", signature.String(),
			"public", sco.privateKey.PublicKey().String())
	}

	return &core.BatchSignatures{
		Multisig: signatureBytes,
	}, nil
}

func (sco *SolanaChainOperations) IsSynchronized(
	ctx context.Context, bridgeSmartContract eth.IBridgeSmartContract, chainID string,
) (bool, error) {
	lastObservedBlockBridge, err := bridgeSmartContract.GetLastObservedBlock(ctx, chainID)
	if err != nil {
		return false, err
	}

	lastOracleBlockPoint, err := sco.db.GetLatestBlockPoint()
	if err != nil {
		return false, err
	}

	// We use block number to check if the batcher is synchronized
	return lastOracleBlockPoint != nil &&
		lastOracleBlockPoint.BlockNumber >= lastObservedBlockBridge.BlockSlot.Uint64(), nil
}

func (sco *SolanaChainOperations) Submit(
	ctx context.Context, bridgeSmartContract eth.IBridgeSmartContract, batch eth.SignedBatch) error {
	err := bridgeSmartContract.SubmitSignedBatchSolana(ctx, batch, sco.gasLimiter.GetGasLimit())

	sco.gasLimiter.Update(err)

	return err
}

func (sco *SolanaChainOperations) getBlockBySlot(slot uint64) (solanaTrackerStore.BlockPoint, error) {
	shouldWaitError := func(slot uint64, err error) bool {
		return strings.Contains(err.Error(), fmt.Sprintf("slot %d has not been processed yet", slot))
	}

	for {
		block, err := sco.db.GetBlockBySlot(slot)
		if err != nil {
			if shouldWaitError(slot, err) {
				time.Sleep(400 * time.Millisecond)

				sco.logger.Debug("retrying to get block", "slot", slot)

				continue
			}

			return solanaTrackerStore.BlockPoint{}, err
		}

		return block, nil
	}
}

func (sco *SolanaChainOperations) getSlotNumber() (uint64, error) {
	latestBlockPoint, err := sco.db.GetLatestBlockPoint()
	if err != nil {
		return 0, err
	}

	newSlot, err := getNumberWithRoundingThresholdRoundDown(
		latestBlockPoint.BlockSlot, sco.config.SlotRoundingThreshold, sco.config.NoBatchPeriodPercent)
	if err != nil {
		return 0, err
	}

	sco.logger.Debug("calculate slotNumber with rounding", "slot", latestBlockPoint.BlockSlot, "newSlot", newSlot)

	return newSlot, nil
}

func (sco *SolanaChainOperations) newSolanaReceivers(
	config *solanatx.SolanaChainConfig,
	confirmedTransactions []eth.ConfirmedTransaction,
	minFeeForBridging *big.Int,
) ([]sendtx.PayloadReceiver, *big.Int, error) {
	sourceAddrTxMap := map[string][]sendtx.PayloadReceiver{}
	feeAmount := big.NewInt(0)

	updateAmount := func(
		mp map[string][]sendtx.PayloadReceiver,
		addr solana.PublicKey,
		tokenID uint16,
		amount *big.Int,
	) error {
		var newEntry sendtx.PayloadReceiver

		val, exists := mp[addr.String()]

		if !exists || len(val) == 0 {
			newEntry.Address = [32]byte(addr)
			newEntry.TokenAmount = wallet.TokenAmount{
				Amount:  amount.Uint64(),
				TokenID: tokenID,
			}

			val = append(val, newEntry)
		} else {
			// check if there is a same token id first
			found := false

			for i, entry := range val {
				if entry.TokenAmount.TokenID == tokenID {
					val[i].TokenAmount.Amount += amount.Uint64()

					found = true

					break
				}
			}

			if !found {
				newEntry.Address = addr
				newEntry.TokenAmount = wallet.TokenAmount{
					Amount:  amount.Uint64(),
					TokenID: tokenID,
				}

				val = append(val, newEntry)
			}
		}

		mp[addr.String()] = val

		return nil
	}

	for _, tx := range confirmedTransactions {
		for _, recv := range tx.Receivers {
			amount := common.WeiToLamport(recv.Amount)
			tokenAmount := common.WeiToLamport(recv.AmountWrapped)

			if recv.DestinationAddress == common.EthZeroAddr {
				feeAmount.Add(feeAmount, amount)

				continue
			}

			if amount.Cmp(big.NewInt(0)) == 1 {
				addressBytes, err := solana.PublicKeyFromBase58(recv.DestinationAddress)
				if err != nil {
					return nil, nil, fmt.Errorf("invalid solana receiver address %q: %w", recv.DestinationAddress, err)
				}

				if tx.TransactionType == uint8(common.RefundConfirmedTxType) {
					feeAmount.Add(feeAmount, minFeeForBridging)
				}

				amount.Sub(amount, minFeeForBridging)

				if amount.Cmp(big.NewInt(0)) >= 1 {
					err := updateAmount(sourceAddrTxMap, addressBytes, recv.TokenId, amount)
					if err != nil {
						return nil, nil, err
					}
				}
			}

			if tokenAmount.Cmp(big.NewInt(0)) == 1 {
				var realTokenID = recv.TokenId

				// when defunding, sc doesn't know the correct tokenId of the wrapped token on this chain
				// also for backward compatibility during the process of syncing -
				// rebuilding confirmedTx.Receivers from confirmedTx.receivers
				if recv.TokenId == 0 {
					wrappedTokenID, err := config.GetWrappedTokenID()
					if err != nil {
						return nil, nil, err
					}

					realTokenID = wrappedTokenID
				}

				addressBytes, err := solana.PublicKeyFromBase58(recv.DestinationAddress)
				if err != nil {
					return nil, nil, fmt.Errorf("invalid solana receiver address %q: %w", recv.DestinationAddress, err)
				}

				err = updateAmount(sourceAddrTxMap, addressBytes, realTokenID, tokenAmount)
				if err != nil {
					return nil, nil, err
				}
			}
		}
	}

	receivers := make([]sendtx.PayloadReceiver, 0, len(sourceAddrTxMap))

	for _, v := range sourceAddrTxMap {
		receivers = append(receivers, v...)
	}

	// every batcher should have same order
	sort.SliceStable(receivers, func(i, j int) bool {
		if cmp := bytes.Compare(receivers[i].Address[:], receivers[j].Address[:]); cmp != 0 {
			return cmp < 0
		}

		return receivers[i].TokenAmount.TokenID < receivers[j].TokenAmount.TokenID
	})

	return receivers, feeAmount, nil
}
