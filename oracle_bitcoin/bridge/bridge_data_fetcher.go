package bridge

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"
)

const MaxRetries = 5

type BitcoinBridgeDataFetcherImpl struct {
	ctx      context.Context
	bridgeSC eth.IOracleBridgeSmartContract
	logger   hclog.Logger
}

var _ core.BitcoinBridgeDataFetcher = (*BitcoinBridgeDataFetcherImpl)(nil)

func NewBitcoinBridgeDataFetcher(
	ctx context.Context,
	bridgeSC eth.IOracleBridgeSmartContract,
	logger hclog.Logger,
) *BitcoinBridgeDataFetcherImpl {
	return &BitcoinBridgeDataFetcherImpl{
		ctx:      ctx,
		bridgeSC: bridgeSC,
		logger:   logger,
	}
}

// FetchExpectedTx decodes the last batch of the chain from the bridge contract. Its identity is the
// txid of the batch transaction, which does not cover the witnesses, so it is known before the
// batch is signed and broadcast. The batch id is read from the batch tag output (SKYB, batch id).
func (df *BitcoinBridgeDataFetcherImpl) FetchExpectedTx(chainID string) (*core.BridgeExpectedBitcoinTx, error) {
	for retries := 1; retries <= MaxRetries; retries++ {
		lastBatchRawTx, err := df.bridgeSC.GetRawTransactionFromLastBatch(df.ctx, chainID)
		if err == nil {
			if len(lastBatchRawTx) == 0 {
				return nil, nil
			}

			expectedTx, err := ExpectedTxFromBatchRecord(chainID, lastBatchRawTx)
			if err != nil {
				return nil, err
			}

			df.logger.Debug("FetchExpectedTx", "for chainID", chainID, "expectedTx", expectedTx)

			return expectedTx, nil
		}

		df.logger.Error("Failed to GetExpectedTx from Bridge SC", "err", err)

		select {
		case <-df.ctx.Done():
			return nil, df.ctx.Err()
		case <-time.After(time.Millisecond * 500):
		}
	}

	return nil, fmt.Errorf("failed to FetchExpectedTx from Bridge SC")
}

// LookupBatch tells what the bridge knows about batch batchID. The oracle API of the bridge gives the
// record of the last batch only, so Expected is set for the last batch and nil for an older one; a
// batch id above the last one is not reached yet.
//
// An older batch cannot be IN_PROGRESS: the contract does not let a later batch be confirmed before
// the earlier one is executed or failed. Bridge.submitSignedBatchBitcoin returns early unless
// Claims.shouldCreateBatch holds, which needs ClaimsHelper.currentBatchBlock == -1, and that is
// reset only when the batch is executed (ClaimsProcessor, status EXECUTED) or failed (status
// FAILED) and when a chain is registered (contracts of apex-bridge-smartcontracts,
// feat/btc-integration).
func (df *BitcoinBridgeDataFetcherImpl) LookupBatch(chainID string, batchID uint64) (*core.BatchLookup, error) {
	last, lastID, err := df.lastBatch(chainID)
	if err != nil {
		return &core.BatchLookup{}, err
	}

	return df.lookupBatch(chainID, batchID, last, lastID)
}

// LookupLastBatch is LookupBatch of the last batch of the bridge, fetched once.
func (df *BitcoinBridgeDataFetcherImpl) LookupLastBatch(chainID string) (*core.BatchLookup, error) {
	last, lastID, err := df.lastBatch(chainID)
	if err != nil || last == nil {
		return &core.BatchLookup{}, err
	}

	return df.lookupBatch(chainID, lastID, last, lastID)
}

// lookupBatch tells what the bridge knows about batchID, given its last batch (nil when it has none).
func (df *BitcoinBridgeDataFetcherImpl) lookupBatch(
	chainID string, batchID uint64, last *core.BridgeExpectedBitcoinTx, lastID uint64,
) (*core.BatchLookup, error) {
	if last == nil || batchID > lastID {
		return &core.BatchLookup{}, nil // no batch at all yet, or not reached
	}

	status, _, err := df.bridgeSC.GetBatchStatusAndTransactions(df.ctx, chainID, batchID)
	if err != nil {
		return nil, fmt.Errorf("failed to get the status of batch %d: %w", batchID, err)
	}

	lookup := &core.BatchLookup{Reached: true, Status: status}

	if batchID == lastID {
		lookup.Expected = last
	}

	return lookup, nil
}

// lastBatch returns the expected tx of the last batch of the bridge and its id; nil when the bridge
// has no batch for the chain.
func (df *BitcoinBridgeDataFetcherImpl) lastBatch(chainID string) (*core.BridgeExpectedBitcoinTx, uint64, error) {
	lastRaw, err := df.bridgeSC.GetRawTransactionFromLastBatch(df.ctx, chainID)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to get the last batch: %w", err)
	}

	if len(lastRaw) == 0 {
		return nil, 0, nil
	}

	last, err := ExpectedTxFromBatchRecord(chainID, lastRaw)
	if err != nil {
		return nil, 0, err
	}

	metadata, err := core.UnmarshalBtcMetadata[core.BatchExecutedBtcMetadata](last.Metadata)
	if err != nil {
		return nil, 0, err
	}

	return last, metadata.BatchNonceID, nil
}

// ExpectedTxFromBatchRecord builds the expected tx of a compact batch record: its Hash is the txid of
// the batch transaction, Record the record itself and TTL the lock time of cancel_b (the earliest
// height at which the batch may be cancelled, informational only; 0 without a cancel). The fetcher
// and the receiver both build it here, so the same batch always has the same DB key.
func ExpectedTxFromBatchRecord(chainID string, record []byte) (*core.BridgeExpectedBitcoinTx, error) {
	batch, err := wallet.DecodeBatch(record)
	if err != nil {
		return nil, fmt.Errorf("failed to decode batch record: %w", err)
	}

	batchID, err := BatchIDFromTx(batch.Tx.TxOut)
	if err != nil {
		return nil, err
	}

	metadata, err := core.MarshalBtcMetadata(core.BatchExecutedBtcMetadata{
		BridgingTxType: common.BridgingTxTypeBatchExecution,
		BatchNonceID:   batchID,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal metadata. err: %w", err)
	}

	var cancelHeight uint64
	if batch.Cancel != nil {
		cancelHeight = uint64(batch.Cancel.LockTime)
	}

	return &core.BridgeExpectedBitcoinTx{
		ChainID:  chainID,
		Hash:     batch.TxHash(),
		Metadata: metadata,
		TTL:      cancelHeight,
		Priority: 0,
		Record:   append([]byte(nil), record...),
	}, nil
}

// BatchIDFromTx returns the batch id of the one batch tag output of a transaction.
func BatchIDFromTx(outputs []*wire.TxOut) (uint64, error) {
	var (
		batchID uint64
		found   bool
	)

	for _, out := range outputs {
		id, ok := txbuilder.ParseBatchTag(out.PkScript)
		if !ok {
			continue
		}

		if found {
			return 0, errors.New("batch has more than one batch tag output")
		}

		batchID, found = id, true
	}

	if !found {
		return 0, errors.New("batch has no batch tag output")
	}

	return batchID, nil
}

func (df *BitcoinBridgeDataFetcherImpl) GetBatchTransactions(chainID string, batchID uint64) ([]eth.TxDataInfo, error) {
	_, txs, err := df.bridgeSC.GetBatchStatusAndTransactions(df.ctx, chainID, batchID)
	if err != nil {
		df.logger.Error("Failed to retrieve batch transactions", "chainID", chainID, "batchID", batchID, "err", err)

		return nil, err
	}

	df.logger.Info("Batch transactions retrieved", "chainID", chainID, "batchID", batchID, "txs", len(txs))

	return txs, nil
}
