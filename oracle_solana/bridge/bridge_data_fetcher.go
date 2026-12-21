package bridge

import (
	"context"
	"crypto/sha256"
	"fmt"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_solana/core"
	sendtx "github.com/Ethernal-Tech/solana-infrastructure/sendtx"
	solanaTxsStore "github.com/Ethernal-Tech/solana-infrastructure/tracker/store"
	bin "github.com/gagliardetto/binary"
	"github.com/gagliardetto/solana-go"
	"github.com/hashicorp/go-hclog"
)

const (
	MaxRetries = 5
)

type SolanaBridgeDataFetcherImpl struct {
	ctx        context.Context
	bridgeSC   eth.IOracleBridgeSmartContract
	logger     hclog.Logger
	indexerDbs map[string]solanaTxsStore.StorageHandler
	appConfig  *oCore.AppConfig
}

var _ core.SolanaBridgeDataFetcher = (*SolanaBridgeDataFetcherImpl)(nil)

func NewSolanaBridgeDataFetcher(
	ctx context.Context,
	bridgeSC eth.IOracleBridgeSmartContract,
	indexerDbs map[string]solanaTxsStore.StorageHandler,
	logger hclog.Logger,
	appConfig *oCore.AppConfig,
) *SolanaBridgeDataFetcherImpl {
	return &SolanaBridgeDataFetcherImpl{
		ctx:        ctx,
		bridgeSC:   bridgeSC,
		indexerDbs: indexerDbs,
		logger:     logger,
		appConfig:  appConfig,
	}
}

func (df *SolanaBridgeDataFetcherImpl) FetchExpectedTx(chainID string) (*core.BridgeExpectedSolanaTx, error) {
	for retries := 1; retries <= MaxRetries; retries++ {
		lastBatchRawTx, err := df.bridgeSC.GetRawTransactionFromLastBatch(df.ctx, chainID)
		if err == nil {
			if len(lastBatchRawTx) == 0 {
				return nil, nil
			}

			payload, hasExpirySlot, err := unmarshalLastBatchPayload(lastBatchRawTx)
			if err != nil {
				return nil, err
			}

			expectedTxMetadata := core.BatchExecutedSolMetadata{
				BridgingTxType: common.BridgingTxTypeBatchExecution,
				BatchNonceID:   payload.BatchID,
			}

			txMetadata, err := core.MarshalSolMetadata(expectedTxMetadata)
			if err != nil {
				return nil, fmt.Errorf("failed to marshal metadata. err: %w", err)
			}

			// 2. TTL
			indexerDB := df.indexerDbs[chainID]
			if indexerDB == nil {
				return nil, fmt.Errorf("indexer db not found for chainID: %s", chainID)
			}

			if len(payload.Blockhash) != 32 || payload.Blockhash == [32]byte{} {
				return nil, fmt.Errorf("failed to convert blockhash to solana.Hash: empty blockhash")
			}

			blockhash := solana.HashFromBytes(payload.Blockhash[:])

			blockNumber, err := indexerDB.GetBlockNumberByBlockhash(blockhash)
			if err != nil {
				return nil, fmt.Errorf("failed to get block by hash. err: %w", err)
			}

			// The tracker stores 0 when the RPC returned a block without a height. A TTL built from it
			// expires at once, so the oracle would claim the batch failed while Solana can still execute it.
			if blockNumber == 0 {
				return nil, fmt.Errorf("block height for blockhash %s is unknown", blockhash)
			}

			// The TTL below is safe only if the batch expires BatchTTL slots after the blockhash's block,
			// so a signed expiry slot from another batch TTL config is rejected instead of trusted.
			batchTTL := df.appConfig.SolanaChains[chainID].BatchTTL()
			if hasExpirySlot {
				if err := checkExpirySlot(indexerDB, payload, batchTTL); err != nil {
					return nil, err
				}
			}

			hash := sha256.Sum256(lastBatchRawTx)

			expectedTx := &core.BridgeExpectedSolanaTx{
				ChainID:  chainID,
				Hash:     hash,
				TTL:      blockNumber + batchTTL,
				Metadata: txMetadata,
				Priority: 0,
			}

			df.logger.Debug("FetchExpectedTx", "for chainID", chainID, "expectedTx", expectedTx)

			return expectedTx, nil
		} else {
			df.logger.Error("Failed to GetExpectedTx from Bridge SC", "err", err)
		}

		select {
		case <-df.ctx.Done():
			return nil, df.ctx.Err()
		case <-time.After(time.Millisecond * 500):
		}
	}

	return nil, fmt.Errorf("failed to FetchExpectedTx from Bridge SC")
}

func (df *SolanaBridgeDataFetcherImpl) GetBatchTransactions(chainID string, batchID uint64) ([]eth.TxDataInfo, error) {
	_, txs, err := df.bridgeSC.GetBatchStatusAndTransactions(df.ctx, chainID, batchID)
	if err != nil {
		df.logger.Error("Failed to retrieve batch transactions", "chainID", chainID, "batchID", batchID, "err", err)

		return nil, err
	}

	df.logger.Info("Batch transactions retrieved", "chainID", chainID, "batchID", batchID, "txs", len(txs))

	return txs, nil
}

// legacySolanaPayload is the payload layout batches were signed in before ExpirySlot was added.
// After an upgrade the last batch on the bridge contract stays in this layout until the batcher
// creates the next batch. Without a fallback the oracle would fail on it every tick and, if that
// batch was still pending, never add its expected tx, so it would never be declared failed.
// Remove it once every network has created a batch in the current layout.
type legacySolanaPayload struct {
	Blockhash [32]byte
	Receivers []sendtx.PayloadReceiver
	FeeAmount uint64
	BatchID   uint64
}

// unmarshalLastBatchPayload decodes the current payload layout and falls back to the legacy one.
// The returned bool reports whether the payload carries an expiry slot.
func unmarshalLastBatchPayload(raw []byte) (sendtx.SolanaPayload, bool, error) {
	var payload sendtx.SolanaPayload

	err := payload.Unmarshal(raw)
	if err == nil {
		return payload, true, nil
	}

	var legacy legacySolanaPayload

	dec := bin.NewBinDecoder(raw)

	legacyErr := dec.Decode(&legacy)
	if legacyErr == nil && dec.Remaining() != 0 {
		legacyErr = fmt.Errorf("%d trailing bytes", dec.Remaining())
	}

	if legacyErr != nil {
		return sendtx.SolanaPayload{}, false, fmt.Errorf(
			"failed to unmarshal payload: %w (legacy layout: %w)", err, legacyErr)
	}

	return sendtx.SolanaPayload{
		Blockhash: legacy.Blockhash,
		Receivers: legacy.Receivers,
		FeeAmount: legacy.FeeAmount,
		BatchID:   legacy.BatchID,
	}, false, nil
}

// checkExpirySlot checks that the batch expires batchTTL slots after the slot of its blockhash's block.
func checkExpirySlot(indexerDB solanaTxsStore.StorageHandler, payload sendtx.SolanaPayload, batchTTL uint64) error {
	if payload.ExpirySlot < batchTTL {
		return fmt.Errorf("expiry slot %d is lower than the batch TTL %d", payload.ExpirySlot, batchTTL)
	}

	block, err := indexerDB.GetBlockBySlot(payload.ExpirySlot - batchTTL)
	if err != nil {
		return fmt.Errorf("failed to get block for expiry slot %d. err: %w", payload.ExpirySlot, err)
	}

	if block.BlockSlot != payload.ExpirySlot-batchTTL || block.BlockHash != solana.Hash(payload.Blockhash) {
		return fmt.Errorf("expiry slot %d is not %d slots after the block of blockhash %s",
			payload.ExpirySlot, batchTTL, solana.Hash(payload.Blockhash))
	}

	return nil
}
