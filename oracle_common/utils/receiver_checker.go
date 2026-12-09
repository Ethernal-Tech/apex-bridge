package utils

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	ethtxhelper "github.com/Ethernal-Tech/apex-bridge/eth/txhelper"
	"github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	goEthCommon "github.com/ethereum/go-ethereum/common"
	"github.com/hashicorp/go-hclog"
)

const (
	receiverCheckTimeout = 5 * time.Second
	// receiverCheckPause is how long a checker fails fast after a failed call, so that an
	// unresponsive node delays a tick by one timeout instead of one timeout per request
	receiverCheckPause = 5 * time.Second
)

// ReceiverChecker asks an EVM chain's Gateway whether it can credit receivers.
type ReceiverChecker struct {
	chainID string
	gateway eth.IEVMGatewaySmartContract
	logger  hclog.Logger

	lock        sync.Mutex
	pausedUntil time.Time
}

func NewReceiverChecker(
	chainID string, gateway eth.IEVMGatewaySmartContract, logger hclog.Logger,
) *ReceiverChecker {
	return &ReceiverChecker{
		chainID: chainID,
		gateway: gateway,
		logger:  logger,
	}
}

// Check returns nil when the Gateway can credit the receiver with the token and an error when it
// cannot (blocked by a token policy, or the Gateway is paused). When the Gateway could not be
// asked, the error wraps core.ErrTransientValidation.
func (c *ReceiverChecker) Check(tokenID uint16, receiver string) error {
	c.lock.Lock()
	pausedUntil := c.pausedUntil
	c.lock.Unlock()

	if time.Now().UTC().Before(pausedUntil) {
		return fmt.Errorf("%w: receiver checks on chain %s paused after a failed call",
			core.ErrTransientValidation, c.chainID)
	}

	ctx, cancel := context.WithTimeout(context.Background(), receiverCheckTimeout)
	defer cancel()

	allowed, err := c.gateway.IsReceiverAllowed(ctx, tokenID, goEthCommon.HexToAddress(receiver))
	if err != nil {
		c.lock.Lock()
		c.pausedUntil = time.Now().UTC().Add(receiverCheckPause)
		c.lock.Unlock()

		// logged once per pause, the requests skipped meanwhile are only logged at debug level
		c.logger.Error("Receiver check failed, requests to the chain wait until it succeeds",
			"chainID", c.chainID, "pause", receiverCheckPause, "err", err)

		return fmt.Errorf("%w: failed to check receiver %s on chain %s: %w",
			core.ErrTransientValidation, receiver, c.chainID, err)
	}

	if !allowed {
		return fmt.Errorf("receiver %s cannot be credited with token %d on chain %s",
			receiver, tokenID, c.chainID)
	}

	return nil
}

// ReceiverCheckers holds the receiver checkers of the EVM chains configured with checkReceivers,
// by chain ID. The oracles share them.
type ReceiverCheckers map[string]*ReceiverChecker

// ReceiverToCheck is a receiver from bridging request metadata.
type ReceiverToCheck struct {
	Address       string
	SourceTokenID uint16
}

func NewReceiverCheckers(appConfig *core.AppConfig, logger hclog.Logger) (ReceiverCheckers, error) {
	checkers := make(ReceiverCheckers)

	for _, ethChain := range appConfig.EthChains {
		if !ethChain.CheckReceivers {
			continue
		}

		gatewayLogger := logger.Named("gateway_" + ethChain.ChainID)
		ethHelper := eth.NewEthHelperWrapper(gatewayLogger, ethtxhelper.WithNodeURL(ethChain.NodeURL))

		gateway, err := eth.NewSimpleEVMGatewaySmartContract(
			ethChain.BridgingAddresses.BridgingAddress, ethHelper, gatewayLogger)
		if err != nil {
			return nil, fmt.Errorf("failed to create gateway for chain %s: %w", ethChain.ChainID, err)
		}

		checkers[ethChain.ChainID] = NewReceiverChecker(ethChain.ChainID, gateway, gatewayLogger)
	}

	return checkers, nil
}

// Check checks every receiver of a request from srcChainID to destChainID except the fee
// receiver, when destChainID has a checker. Call it last in a validation, so that requests
// rejected by the other checks cost no RPC calls.
func (checkers ReceiverCheckers) Check(
	srcChainID string, srcDestinationChains map[string]common.TokenPairs,
	destChainID string, destFeeAddress string, receivers []ReceiverToCheck,
) error {
	checker, ok := checkers[destChainID]
	if !ok {
		return nil
	}

	for _, receiver := range receivers {
		if NormalizeAddr(receiver.Address) == NormalizeAddr(destFeeAddress) {
			continue
		}

		tokenPair, err := GetTokenPair(srcDestinationChains, srcChainID, destChainID, receiver.SourceTokenID)
		if err != nil {
			return fmt.Errorf("invalid receiver %s: %w", receiver.Address, err)
		}

		if err := checker.Check(tokenPair.DestinationTokenID, receiver.Address); err != nil {
			return err
		}
	}

	return nil
}
