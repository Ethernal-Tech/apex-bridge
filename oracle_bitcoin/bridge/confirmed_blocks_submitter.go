package bridge

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/eth"
	bitcoinCore "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	oracleCommon "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/hashicorp/go-hclog"
)

// ConfirmedBlocksSubmitterImpl submits the confirmed blocks of a Bitcoin chain to the bridge
// contract as (height, block hash). The block hash is in the internal byte order of Bitcoin, the
// same order as every txid the oracle stores.
type ConfirmedBlocksSubmitterImpl struct {
	bridgeSubmitter oracleCommon.BridgeBlocksSubmitter
	appConfig       *oracleCommon.AppConfig
	chainID         string
	oracleDB        bitcoinCore.BitcoinTxsProcessorDB
	indexerDB       indexer.StorageHandler
	latestInfo      oracleCommon.BlocksSubmitterInfo
	logger          hclog.Logger
}

var _ oracleCommon.ConfirmedBlocksSubmitter = (*ConfirmedBlocksSubmitterImpl)(nil)

func NewConfirmedBlocksSubmitter(
	bridgeSubmitter oracleCommon.BridgeBlocksSubmitter,
	appConfig *oracleCommon.AppConfig,
	oracleDB bitcoinCore.BitcoinTxsProcessorDB,
	indexerDB indexer.StorageHandler,
	chainID string,
	logger hclog.Logger,
) (*ConfirmedBlocksSubmitterImpl, error) {
	latestInfo, err := oracleDB.GetBlocksSubmitterInfo(chainID)
	if err != nil {
		return nil, err
	}

	if appConfig.Bridge.SubmitConfig.UpdateFromIndexerDB {
		point, err := indexerDB.GetLatestConfirmedPoint()
		if err != nil {
			return nil, fmt.Errorf("failed to create block submitter for %s: %w", chainID, err)
		}

		if point != nil && point.Height > 0 && latestInfo.BlockNumOrSlot < uint64(point.Height) {
			latestInfo.BlockNumOrSlot = uint64(point.Height)
			latestInfo.CounterEmpty = 0
		}
	}

	return &ConfirmedBlocksSubmitterImpl{
		bridgeSubmitter: bridgeSubmitter,
		appConfig:       appConfig,
		chainID:         chainID,
		oracleDB:        oracleDB,
		indexerDB:       indexerDB,
		latestInfo:      latestInfo,
		logger:          logger.Named("confirmed_blocks_submitter_" + chainID),
	}, nil
}

func (bs *ConfirmedBlocksSubmitterImpl) Start(ctx context.Context) {
	waitTime := time.Millisecond * time.Duration(bs.appConfig.Bridge.SubmitConfig.ConfirmedBlocksSubmitTime)

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(waitTime):
				if err := bs.execute(); err != nil {
					bs.logger.Error("error while executing", "chainID", bs.chainID, "err", err)
				}
			}
		}
	}()
}

func (bs *ConfirmedBlocksSubmitterImpl) execute() error {
	// BlockNumOrSlot is the last submitted height; nothing is submitted before height 0, so the
	// first block to submit is the first one the indexer stores.
	from := bs.latestInfo.BlockNumOrSlot
	if from != 0 {
		from++
	}

	if config := bs.appConfig.BitcoinChains[bs.chainID]; config != nil && config.AnchorConfig.Height > from {
		from = config.AnchorConfig.Height
	}

	blocksToSubmit, latestInfo, err := bs.getBlocksToSubmit(from)
	if err != nil {
		return err
	}

	if err := bs.bridgeSubmitter.SubmitBlocks(bs.chainID, blocksToSubmit); err != nil {
		return fmt.Errorf("error submitting blocks: %w", err)
	}

	if err := bs.oracleDB.SetBlocksSubmitterInfo(bs.chainID, latestInfo); err != nil {
		return fmt.Errorf("error saving confirmed blocks. err %w", err)
	}

	bs.latestInfo = latestInfo

	bs.logger.Info("Submitted confirmed blocks",
		"chainID", bs.chainID, "height", bs.latestInfo.BlockNumOrSlot, "counter", bs.latestInfo.CounterEmpty)

	return nil
}

func (bs *ConfirmedBlocksSubmitterImpl) getBlocksToSubmit(from uint64) (
	result []eth.CardanoBlock, latestInfo oracleCommon.BlocksSubmitterInfo, err error,
) {
	bs.logger.Debug("Executing", "chainID", bs.chainID, "from", from)

	latestInfo = bs.latestInfo

	point, err := bs.indexerDB.GetLatestConfirmedPoint()
	if err != nil {
		return result, latestInfo, fmt.Errorf("error getting latest confirmed block: %w", err)
	}

	if point == nil || point.Height < 0 || uint64(point.Height) < from {
		return result, latestInfo, nil
	}

	//nolint:gosec
	to := min(uint64(point.Height), from+uint64(bs.appConfig.Bridge.SubmitConfig.ConfirmedBlocksThreshold)-1)

	for height := from; height <= to; height++ {
		block, err := bs.indexerDB.GetConfirmedBlockByHeight(int64(height)) //nolint:gosec
		if err != nil {
			if errors.Is(err, indexer.ErrNotFound) {
				// below the first block the indexer stores or reverted: nothing to submit yet
				break
			}

			return result, latestInfo, fmt.Errorf("failed to get block %d: %w", height, err)
		}

		if len(block.TxIDs) == 0 {
			latestInfo.BlockNumOrSlot = height
			latestInfo.CounterEmpty++

			threshold, ok := bs.appConfig.Bridge.SubmitConfig.EmptyBlocksThreshold[bs.chainID]
			if !ok {
				return result, latestInfo, fmt.Errorf("empty blocks threshold not configured for chain: %s", bs.chainID)
			}

			if threshold > uint(math.MaxInt) {
				return result, latestInfo, fmt.Errorf("threshold too large: %d", threshold)
			}

			// add an empty block only when the threshold is reached
			if latestInfo.CounterEmpty < int(threshold) {
				continue
			}
		} else {
			allProcessed, err := bs.checkIfBlockIsProcessed(block.TxIDs)
			if err != nil {
				return result, latestInfo, err
			} else if !allProcessed {
				latestInfo.CounterEmpty = 0

				break // do not submit any more block until this block is fully processed
			}
		}

		latestInfo.CounterEmpty = 0
		latestInfo.BlockNumOrSlot = height

		result = append(result, eth.CardanoBlock{
			BlockSlot: new(big.Int).SetUint64(height),
			BlockHash: block.Hash,
		})
	}

	return result, latestInfo, nil
}

func (bs *ConfirmedBlocksSubmitterImpl) checkIfBlockIsProcessed(txIDs []indexer.Hash) (bool, error) {
	for _, txID := range txIDs {
		prTx, err := bs.oracleDB.GetProcessedTx(oracleCommon.DBTxID{
			ChainID: bs.chainID,
			DBKey:   txID[:],
		})
		if err != nil {
			return false, fmt.Errorf("failed to check if tx %s is processed: %w", txID, err)
		}

		if prTx == nil {
			return false, nil
		}
	}

	return true, nil
}
