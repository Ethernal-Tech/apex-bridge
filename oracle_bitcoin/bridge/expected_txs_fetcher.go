package bridge

import (
	"context"
	"fmt"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/hashicorp/go-hclog"
)

const (
	TickTimeMs = 5000
)

type ExpectedTxsFetcherImpl struct {
	ctx               context.Context
	bridgeDataFetcher core.BitcoinBridgeDataFetcher
	appConfig         *oCore.AppConfig
	db                core.BridgeExpectedBitcoinTxsDB
	logger            hclog.Logger
	// after is time.After; tests replace it
	after func(time.Duration) <-chan time.Time
}

var _ oCore.ExpectedTxsFetcher = (*ExpectedTxsFetcherImpl)(nil)

func NewExpectedTxsFetcher(
	ctx context.Context,
	bridgeDataFetcher core.BitcoinBridgeDataFetcher,
	appConfig *oCore.AppConfig,
	db core.BridgeExpectedBitcoinTxsDB,
	logger hclog.Logger,
) *ExpectedTxsFetcherImpl {
	return &ExpectedTxsFetcherImpl{
		ctx:               ctx,
		bridgeDataFetcher: bridgeDataFetcher,
		appConfig:         appConfig,
		db:                db,
		logger:            logger,
		after:             time.After,
	}
}

func (f *ExpectedTxsFetcherImpl) Start() {
	f.logger.Debug("Starting ExpectedTxsFetcher")

	for {
		select {
		case <-f.ctx.Done():
			return
		case <-f.after(TickTimeMs * time.Millisecond):
			// both cases may be ready at once: a stopped oracle fetches nothing more
			if f.ctx.Err() != nil {
				return
			}

			err := f.fetchData()
			if err != nil {
				f.logger.Error("error while fetching data", "err", err)
			}
		}
	}
}

func (f *ExpectedTxsFetcherImpl) fetchData() error {
	var expectedTxs []*core.BridgeExpectedBitcoinTx

	for chainID := range f.appConfig.BitcoinChains {
		existingExpectedTxs, err := f.db.GetAllExpectedTxs(chainID, 0)
		if err != nil {
			f.logger.Error("Failed to GetExpectedTxs from db", "chainId", chainID, "err", err)

			continue
		}

		if len(existingExpectedTxs) > 0 {
			// no new batch can be executed until a claim is produced for the previous batch
			continue
		}

		f.logger.Debug("Fetching expected txs", "chainID", chainID)

		expectedTx, err := f.bridgeDataFetcher.FetchExpectedTx(chainID)
		if err != nil {
			f.logger.Error("Failed to fetch expected tx from bridge", "chainId", chainID, "err", err)

			continue
		}

		f.logger.Debug("Got expected tx", "chainID", chainID, "expectedTx", expectedTx)

		if expectedTx != nil {
			expectedTxs = append(expectedTxs, expectedTx)
		}
	}

	if len(expectedTxs) > 0 {
		err := f.db.AddExpectedTxs(expectedTxs)
		if err != nil {
			f.logger.Error("failed to add expected txs", "err", err)

			return fmt.Errorf("failed to add expected txs. err: %w", err)
		}
	}

	f.logger.Debug("Added expected txs to db", "expectedTxs", expectedTxs)

	return nil
}
