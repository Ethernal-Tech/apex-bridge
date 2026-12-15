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
	"github.com/Ethernal-Tech/apex-bridge/telemetry"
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

var _ bitcoinCore.ConfirmedBlocksSubmitter = (*ConfirmedBlocksSubmitterImpl)(nil)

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
			latestInfo.Submitted = true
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

// Start runs the submitter on its own goroutine until ctx is done.
func (bs *ConfirmedBlocksSubmitterImpl) Start(ctx context.Context) {
	go bs.Run(ctx)
}

// Run submits the confirmed blocks on every tick until ctx is done. It returns after the submission
// in progress, if any, has ended.
func (bs *ConfirmedBlocksSubmitterImpl) Run(ctx context.Context) {
	waitTime := time.Millisecond * time.Duration(bs.appConfig.Bridge.SubmitConfig.ConfirmedBlocksSubmitTime)

	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(waitTime):
			// both cases may be ready at once: a stopped oracle submits nothing more
			if ctx.Err() != nil {
				return
			}

			if err := bs.execute(ctx); err != nil {
				bs.logger.Error("error while executing", "chainID", bs.chainID, "err", err)
			}
		}
	}
}

// execute submits the confirmed blocks after the last submitted one. It submits nothing once ctx is
// done; a submission already sent when ctx is cancelled may still complete.
func (bs *ConfirmedBlocksSubmitterImpl) execute(ctx context.Context) error {
	// BlockNumOrSlot is the last submitted height once anything was submitted (also at height 0);
	// before that the first block to submit is the first one the indexer stores.
	from := bs.latestInfo.BlockNumOrSlot
	if bs.latestInfo.Submitted || from != 0 {
		from++
	}

	if config := bs.appConfig.BitcoinChains[bs.chainID]; config != nil && config.AnchorConfig.Height > from {
		from = config.AnchorConfig.Height
	}

	blocksToSubmit, latestInfo, err := bs.getBlocksToSubmit(from)
	if err != nil {
		return err
	}

	// reading the blocks takes a while: the oracle may have stopped in the meantime
	if ctx.Err() != nil {
		return nil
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
			latestInfo.Submitted = true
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
			waitingFor, err := bs.checkIfBlockIsProcessed(block.TxIDs)
			if err != nil {
				return result, latestInfo, err
			} else if waitingFor != nil {
				// do not submit any more block until this block is fully processed. A tx that stays
				// unprocessed (a tagged spend the bridge has not reached, a tx the receiver defers) holds
				// the chain here, so it is made visible. CounterEmpty keeps the empty blocks before it.
				bs.logger.Warn("A confirmed block waits for an unprocessed tx",
					"chainID", bs.chainID, "height", height, "txID", waitingFor.String())
				telemetry.UpdateOracleBitcoinAlertCounter(bs.chainID, telemetry.BitcoinAlertBlockWaitsForTx)

				break
			}
		}

		latestInfo.CounterEmpty = 0
		latestInfo.BlockNumOrSlot = height
		latestInfo.Submitted = true

		result = append(result, eth.CardanoBlock{
			BlockSlot: new(big.Int).SetUint64(height),
			BlockHash: block.Hash,
		})
	}

	return result, latestInfo, nil
}

// checkIfBlockIsProcessed returns the first tx of the block that is not processed yet, or nil.
func (bs *ConfirmedBlocksSubmitterImpl) checkIfBlockIsProcessed(txIDs []indexer.Hash) (*indexer.Hash, error) {
	for _, txID := range txIDs {
		prTx, err := bs.oracleDB.GetProcessedTx(oracleCommon.DBTxID{
			ChainID: bs.chainID,
			DBKey:   txID[:],
		})
		if err != nil {
			return nil, fmt.Errorf("failed to check if tx %s is processed: %w", txID, err)
		}

		if prTx == nil {
			return &txID, nil
		}
	}

	return nil, nil
}
