package relayermanager

import (
	"context"
	"math/big"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/relayer/core"
	"github.com/Ethernal-Tech/apex-bridge/telemetry"
	"github.com/hashicorp/go-hclog"
)

// TelemetryWorker periodically reports the balance of the accounts the relayer
// submits batches with, for every chain whose operations can report it, and whether
// the Gateway's wallet can still send the currency token where an issuer can stop it
type TelemetryWorker struct {
	reporters        map[string]core.BalanceReporter
	walletReporters  map[string]core.GatewayWalletReporter
	waitTime         time.Duration
	latestBalances   map[string]*big.Int
	latestAuthorized map[string]bool
	logger           hclog.Logger
}

func NewTelemetryWorker(
	operations map[string]core.ChainOperations,
	waitTime time.Duration,
	logger hclog.Logger,
) *TelemetryWorker {
	reporters := make(map[string]core.BalanceReporter, len(operations))
	walletReporters := make(map[string]core.GatewayWalletReporter)

	for chainID, ops := range operations {
		if walletReporter, ok := ops.(core.GatewayWalletReporter); ok && walletReporter.ReportsGatewayWallet() {
			walletReporters[chainID] = walletReporter
		}

		reporter, ok := ops.(core.BalanceReporter)
		if !ok {
			logger.Debug("Chain can not report the relayer balance", "chain", chainID)

			continue
		}

		reporters[chainID] = reporter

		logger.Info("Reporting relayer balance", "chain", chainID, "addr", reporter.GetRelayerAddress())
	}

	return &TelemetryWorker{
		reporters:        reporters,
		walletReporters:  walletReporters,
		waitTime:         waitTime,
		latestBalances:   map[string]*big.Int{},
		latestAuthorized: map[string]bool{},
		logger:           logger,
	}
}

func (tw *TelemetryWorker) Start(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(tw.waitTime):
			tw.execute(ctx)
		}
	}
}

func (tw *TelemetryWorker) execute(ctx context.Context) {
	for chainID, reporter := range tw.reporters {
		balance, err := reporter.GetRelayerBalance(ctx)
		if err != nil {
			tw.logger.Warn("failed to retrieve relayer balance", "chain", chainID, "err", err)

			continue
		}

		if cache := tw.latestBalances[chainID]; cache == nil || cache.Cmp(balance) != 0 {
			tw.latestBalances[chainID] = balance

			telemetry.UpdateRelayerBalance(chainID, common.WeiToDfm(balance).Uint64())
		}
	}

	for chainID, reporter := range tw.walletReporters {
		authorized, err := reporter.IsGatewayWalletAuthorized(ctx)
		if err != nil {
			tw.logger.Warn("failed to check the gateway wallet", "chain", chainID, "err", err)

			continue
		}

		if cache, exists := tw.latestAuthorized[chainID]; !exists || cache != authorized {
			tw.latestAuthorized[chainID] = authorized

			telemetry.UpdateRelayerGatewayWalletAuthorized(chainID, authorized)

			if !authorized {
				tw.logger.Error("Gateway wallet can not send the currency token, deposits paying it out will fail",
					"chain", chainID)
			}
		}
	}
}
