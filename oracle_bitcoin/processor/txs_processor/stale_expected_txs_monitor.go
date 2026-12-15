package processor

import (
	"sync"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/apex-bridge/telemetry"
	"github.com/hashicorp/go-hclog"
)

// StaleExpectedTxsMonitor warns when an expected batch tx has not been settled on chain for many
// confirmed blocks.
//
// By design it NEVER changes state: Bitcoin has no TTL, so a batch that is not settled yet may
// still confirm, and failing it because blocks passed could pay its receivers twice. A batch fails
// only when its cancel is confirmed (batch_settlement.go); until then it stays IN_PROGRESS and the
// later batches wait. The monitor only makes a long wait visible (a warning and the
// stale_expected_tx counter). The age is counted from the confirmed height at which the monitor
// first saw the tx, so a restart restarts the count.
type StaleExpectedTxsMonitor struct {
	db     core.BridgeExpectedBitcoinTxsDB
	config *oCore.BitcoinChainConfig
	logger hclog.Logger

	mu        sync.Mutex
	firstSeen map[core.Hash]int64
}

func NewStaleExpectedTxsMonitor(
	db core.BridgeExpectedBitcoinTxsDB, config *oCore.BitcoinChainConfig, logger hclog.Logger,
) *StaleExpectedTxsMonitor {
	return &StaleExpectedTxsMonitor{
		db: db, config: config, logger: logger.Named("stale_expected_txs_monitor"),
		firstSeen: map[core.Hash]int64{},
	}
}

// OnConfirmedBlock checks the expected txs at the given latest confirmed height and returns the
// stale ones.
func (m *StaleExpectedTxsMonitor) OnConfirmedBlock(chainID string, height int64) []core.Hash {
	expected, err := m.db.GetAllExpectedTxs(chainID, 0)
	if err != nil {
		m.logger.Warn("Failed to read the expected txs", "chainID", chainID, "err", err)

		return nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	live := make(map[core.Hash]struct{}, len(expected))
	stale := []core.Hash{}
	limit := int64(m.config.StaleExpectedTxBlocksOrDefault()) //nolint:gosec

	for _, tx := range expected {
		live[tx.Hash] = struct{}{}

		first, ok := m.firstSeen[tx.Hash]
		if !ok {
			m.firstSeen[tx.Hash] = height

			continue
		}

		if height-first >= limit {
			stale = append(stale, tx.Hash)
		}
	}

	for hash := range m.firstSeen {
		if _, ok := live[hash]; !ok {
			delete(m.firstSeen, hash)
		}
	}

	cancelHeights := make(map[core.Hash]uint64, len(expected))
	for _, tx := range expected {
		cancelHeights[tx.Hash] = tx.TTL
	}

	for _, hash := range stale {
		// cancelFromHeight (TTL) is informational: the batch fails only once its cancel is confirmed
		m.logger.Warn("An expected batch tx was not settled on chain for many confirmed blocks, "+
			"later batches wait until the batch or its cancel is confirmed",
			"chainID", chainID, "txHash", common.BitcoinTxHashBytesToString(hash[:]),
			"firstSeenHeight", m.firstSeen[hash], "latestConfirmedHeight", height,
			"cancelFromHeight", cancelHeights[hash])
		telemetry.UpdateOracleBitcoinAlertCounter(chainID, telemetry.BitcoinAlertStaleExpectedTx)
	}

	return stale
}
