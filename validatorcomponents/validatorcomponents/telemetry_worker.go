package validatorcomponents

import (
	"context"
	"math/big"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/contractbinding"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	oracleCommonCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/apex-bridge/telemetry"
	btcIndexer "github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	eventTrackerStore "github.com/Ethernal-Tech/blockchain-event-tracker/store"
	"github.com/Ethernal-Tech/cardano-infrastructure/indexer"
	solanaTrackerStore "github.com/Ethernal-Tech/solana-infrastructure/tracker/store"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/hashicorp/go-hclog"
)

// BitcoinTelemetryStore is the part of a Bitcoin indexer database the telemetry worker reads: the
// confirmed view and the head view of the fee statistics.
type BitcoinTelemetryStore interface {
	btcIndexer.StorageHandler
	btcIndexer.FeeStatsStorage
}

// BitcoinBaseRateFn returns the base fee rate, in sat/kvB, of a Bitcoin chain; ok is false when the
// chain has no rate at the moment (the no batch period of the rounding window).
type BitcoinBaseRateFn func(ctx context.Context) (rate int64, ok bool, err error)

const (
	// bitcoinRateTimeout bounds the node call of the base rate of one chain
	bitcoinRateTimeout        = 10 * time.Second
	bitcoinBridgingMetricName = "bitcoinBridging"
	feeMetricName             = "fee"
	multisigMetricName        = "multisig"
	nativeTokenMetricName     = "nativeToken"
)

var apexBridgeAdminScAddress = common.HexToAddress("0xABEF000000000000000000000000000000000006")

type TelemetryWorker struct {
	etxHelperWrapper                   *eth.EthHelperWrapper
	cardanoDBs                         map[string]indexer.Database
	ethDBs                             map[string]eventTrackerStore.EventTrackerStore
	solanaDBs                          map[string]solanaTrackerStore.StorageHandler
	bitcoinDBs                         map[string]BitcoinTelemetryStore
	bitcoinBaseRates                   map[string]BitcoinBaseRateFn
	bitcoinRateTimeout                 time.Duration
	latestBitcoinConfirmed             map[string]btcIndexer.BlockPoint
	latestBitcoinFeeMultisig           map[string]int64
	latestBitcoinBridging              map[string]int64
	config                             *oracleCommonCore.AppConfig
	waitTime                           time.Duration
	latestBlockCardano                 map[string]*indexer.BlockPoint
	latestBlockEvm                     map[string]uint64
	latestBlockSolana                  map[string]*solanaTrackerStore.BlockPoint
	latestFinalizedBlockSolana         map[string]uint64
	latestHotWalletState               map[string]*big.Int
	latestHotWalletStateForNativeToken map[string]*big.Int
	latestFeeMultisigState             map[string]uint64
	logger                             hclog.Logger
}

func NewTelemetryWorker(
	txHelper *eth.EthHelperWrapper,
	cardanoDBs map[string]indexer.Database,
	ethDBs map[string]eventTrackerStore.EventTrackerStore,
	solanaDBs map[string]solanaTrackerStore.StorageHandler,
	bitcoinDBs map[string]BitcoinTelemetryStore,
	bitcoinBaseRates map[string]BitcoinBaseRateFn,
	config *oracleCommonCore.AppConfig,
	waitTime time.Duration,
	logger hclog.Logger,
) *TelemetryWorker {
	return &TelemetryWorker{
		etxHelperWrapper:                   txHelper,
		cardanoDBs:                         cardanoDBs,
		ethDBs:                             ethDBs,
		solanaDBs:                          solanaDBs,
		bitcoinDBs:                         bitcoinDBs,
		bitcoinBaseRates:                   bitcoinBaseRates,
		bitcoinRateTimeout:                 bitcoinRateTimeout,
		latestBitcoinConfirmed:             map[string]btcIndexer.BlockPoint{},
		latestBitcoinFeeMultisig:           map[string]int64{},
		latestBitcoinBridging:              map[string]int64{},
		config:                             config,
		latestBlockCardano:                 map[string]*indexer.BlockPoint{},
		latestBlockEvm:                     map[string]uint64{},
		latestBlockSolana:                  map[string]*solanaTrackerStore.BlockPoint{},
		latestFinalizedBlockSolana:         map[string]uint64{},
		latestHotWalletState:               map[string]*big.Int{},
		latestHotWalletStateForNativeToken: map[string]*big.Int{},
		latestFeeMultisigState:             map[string]uint64{},
		waitTime:                           waitTime,
		logger:                             logger,
	}
}

func (ti *TelemetryWorker) Start(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(ti.waitTime):
			ti.execute(ctx)
		}
	}
}

func (ti *TelemetryWorker) execute(ctx context.Context) {
	// the Bitcoin metrics come last and have their own timeouts, so they cannot hold up the others
	defer ti.executeBitcoin(ctx)

	for chainID, db := range ti.cardanoDBs {
		bp, err := db.GetLatestBlockPoint()
		if err != nil {
			ti.logger.Warn("failed to retrieve block point", "chain", chainID, "err", err)
		} else if cache := ti.latestBlockCardano[chainID]; cache == nil ||
			cache.BlockHash != bp.BlockHash || cache.BlockSlot != bp.BlockSlot {
			ti.latestBlockCardano[chainID] = bp

			telemetry.UpdateIndexersBlockCounter(chainID, 1)
		}

		ti.updateFeeHotWalletState(db, chainID)
	}

	for chainID, db := range ti.ethDBs {
		blockNumber, err := db.GetLastProcessedBlock()
		if err != nil {
			ti.logger.Warn("failed to retrieve latest processed block", "chain", chainID, "err", err)
		} else if cache := ti.latestBlockEvm[chainID]; cache != blockNumber {
			ti.latestBlockEvm[chainID] = blockNumber

			telemetry.UpdateIndexersBlockCounter(chainID, 1)
		}
	}

	for chainID, db := range ti.solanaDBs {
		bp, err := db.GetLatestBlockPoint()
		if err != nil {
			ti.logger.Warn("failed to retrieve block point", "chain", chainID, "err", err)
		} else if bp == nil {
			ti.logger.Debug("no block point available yet", "chain", chainID)
		} else if cache := ti.latestBlockSolana[chainID]; cache == nil ||
			cache.BlockHash != bp.BlockHash || cache.BlockSlot != bp.BlockSlot {
			ti.latestBlockSolana[chainID] = bp

			telemetry.UpdateIndexersBlockCounter(chainID, 1)
		}

		blockNumber, err := db.GetLatestFinalizedBlockNumber()
		if err != nil {
			ti.logger.Warn("failed to retrieve latest finalized block", "chain", chainID, "err", err)
		} else if cache := ti.latestFinalizedBlockSolana[chainID]; cache != blockNumber {
			ti.latestFinalizedBlockSolana[chainID] = blockNumber

			telemetry.UpdateIndexersFinalizedBlockCounter(chainID, 1)
		}
	}

	ethTxHelper, err := ti.etxHelperWrapper.GetEthHelper()
	if err != nil {
		ti.logger.Warn("failed to create eth helper", "err", err)

		return
	}

	contract, err := contractbinding.NewAdminContract(
		apexBridgeAdminScAddress,
		ethTxHelper.GetClient())
	if err != nil {
		ti.logger.Warn("failed to create contract", "err", err)

		return
	}

	for chainID := range ti.cardanoDBs {
		if val := ti.getHotWalletState(contract, chainID); val != nil {
			telemetry.UpdateHotWalletState(chainID, multisigMetricName, common.WeiToDfm(val).Uint64())
		}
	}

	for chainID := range ti.ethDBs {
		if val := ti.getHotWalletState(contract, chainID); val != nil {
			telemetry.UpdateHotWalletState(chainID, multisigMetricName, common.WeiToDfm(val).Uint64())
		}
	}

	for chainID := range ti.solanaDBs {
		if val := ti.getHotWalletState(contract, chainID); val != nil {
			telemetry.UpdateHotWalletState(chainID, multisigMetricName, common.WeiToDfm(val).Uint64())
		}
	}

	if ti.config.RunMode == common.SkylineMode {
		for chainID := range ti.cardanoDBs {
			if val := ti.getHotWalletStateForNativeToken(contract, chainID); val != nil {
				telemetry.UpdateHotWalletState(chainID, nativeTokenMetricName, common.WeiToDfm(val).Uint64())
			}
		}
	}
}

func (ti *TelemetryWorker) updateFeeHotWalletState(db indexer.Database, chainID string) {
	txInOuts, err := db.GetAllTxOutputs(ti.config.GetFeeMultisigAddress(chainID), true)
	if err != nil {
		ti.logger.Warn("failed to retrieve utxos for fee multisig", "chain", chainID, "err", err)
	} else {
		stateSum := uint64(0)

		for _, x := range txInOuts {
			// do not count utxos with tokens - reactor only
			if len(x.Output.Tokens) == 0 {
				stateSum += x.Output.Amount
			}
		}

		if cache := ti.latestFeeMultisigState[chainID]; cache != stateSum {
			ti.latestFeeMultisigState[chainID] = stateSum
			telemetry.UpdateHotWalletState(chainID, feeMetricName, stateSum)
		}
	}
}

func (ti *TelemetryWorker) getHotWalletState(
	contract *contractbinding.AdminContract, chainID string,
) (value *big.Int) {
	val, err := contract.GetChainTokenQuantity(&bind.CallOpts{}, ti.config.ChainIDConverter.ToChainIDNum(chainID))
	if err != nil {
		ti.logger.Warn("failed to retrieve hot wallet state", "chain", chainID, "err", err)
	} else if cache := ti.latestHotWalletState[chainID]; cache == nil || cache.Cmp(val) != 0 {
		ti.latestHotWalletState[chainID] = val

		value = val
	}

	return value
}

func (ti *TelemetryWorker) getHotWalletStateForNativeToken(
	contract *contractbinding.AdminContract, chainID string,
) (value *big.Int) {
	val, err := contract.GetChainWrappedTokenQuantity(&bind.CallOpts{}, ti.config.ChainIDConverter.ToChainIDNum(chainID))
	if err != nil {
		ti.logger.Warn("failed to retrieve hot wallet state for native token", "chain", chainID, "err", err)
	} else if cache := ti.latestHotWalletStateForNativeToken[chainID]; cache == nil || cache.Cmp(val) != 0 {
		ti.latestHotWalletStateForNativeToken[chainID] = val

		value = val
	}

	return value
}

// executeBitcoin reports the Bitcoin metrics: the confirmed and head heights, the bridge UTXO count,
// the balance of the bridging and fee addresses (satoshis) and the base fee rate. Every metric is
// independent, a failure of one is logged and does not stop the others.
func (ti *TelemetryWorker) executeBitcoin(ctx context.Context) {
	for chainID, db := range ti.bitcoinDBs {
		point, err := db.GetLatestConfirmedPoint()
		if err != nil {
			ti.logger.Warn("failed to retrieve the latest confirmed bitcoin block", "chain", chainID, "err", err)

			continue
		}

		if point == nil {
			ti.logger.Debug("no confirmed bitcoin block available yet", "chain", chainID)

			continue
		}

		head := point.Height

		if tip, err := db.GetFeeTip(); err != nil {
			ti.logger.Warn("failed to retrieve the bitcoin head view", "chain", chainID, "err", err)
		} else if tip != nil && tip.Height > head {
			head = tip.Height
		}

		telemetry.UpdateIndexersBitcoinHeights(chainID, point.Height, head)

		// the balances only change with the confirmed view: read the UTXOs when its height changed (and
		// again after a failed read)
		// (the hash too: a reorg to a block at the same height changes the view)
		if cache, ok := ti.latestBitcoinConfirmed[chainID]; !ok || cache != *point {
			if ti.updateBitcoinBalances(db, chainID, point.Height) {
				ti.latestBitcoinConfirmed[chainID] = *point

				telemetry.UpdateIndexersBlockCounter(chainID, 1)
			}
		}

		if baseRate := ti.bitcoinBaseRates[chainID]; baseRate != nil {
			rateCtx, cancel := context.WithTimeout(ctx, ti.bitcoinRateTimeout)
			rate, ok, err := baseRate(rateCtx)

			cancel()

			switch {
			case err != nil:
				ti.logger.Warn("failed to retrieve the bitcoin base rate", "chain", chainID, "err", err)
			case ok:
				telemetry.UpdateBitcoinBaseRate(chainID, rate)
			}
		}
	}
}

// updateBitcoinBalances reports the UTXO count and balance of the bridging address and the balance of
// the fee address, as of the confirmed height. The balances are in satoshis, in the high/low gauge
// split of UpdateHotWalletState (hotwallet_bitcoinBridging_* and hotwallet_fee_*), not in the DFM of
// the other chains. It returns false when a read failed.
func (ti *TelemetryWorker) updateBitcoinBalances(db BitcoinTelemetryStore, chainID string, height int64) bool {
	var (
		count int
		sum   int64
	)

	for _, addr := range ti.config.GetBridgingMultisigAddresses(chainID) {
		utxos, err := db.GetUTXOsByAddress(addr, height)
		if err != nil {
			ti.logger.Warn("failed to retrieve utxos of the bitcoin bridging address", "chain", chainID, "err", err)

			return false
		}

		count += len(utxos)

		for _, u := range utxos {
			sum += u.Value
		}
	}

	telemetry.UpdateBitcoinBridgeUtxoCount(chainID, count)

	if cache, ok := ti.latestBitcoinBridging[chainID]; !ok || cache != sum {
		ti.latestBitcoinBridging[chainID] = sum
		telemetry.UpdateHotWalletState(chainID, bitcoinBridgingMetricName, uint64(sum))
	}

	feeAddr := ti.config.GetFeeMultisigAddress(chainID)
	if feeAddr == "" {
		return true
	}

	utxos, err := db.GetUTXOsByAddress(feeAddr, height)
	if err != nil {
		ti.logger.Warn("failed to retrieve utxos of the bitcoin fee address", "chain", chainID, "err", err)

		return false
	}

	var feeSum int64
	for _, u := range utxos {
		feeSum += u.Value
	}

	if cache, ok := ti.latestBitcoinFeeMultisig[chainID]; !ok || cache != feeSum {
		ti.latestBitcoinFeeMultisig[chainID] = feeSum
		telemetry.UpdateHotWalletState(chainID, feeMetricName, uint64(feeSum))
	}

	return true
}
