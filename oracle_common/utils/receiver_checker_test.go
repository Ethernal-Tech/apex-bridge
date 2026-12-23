package utils

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	goEthCommon "github.com/ethereum/go-ethereum/common"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestReceiverChecker(t *testing.T) {
	const receiver = "0xA4d1233A67776575425Ab185f6a9251aa00fEA26"

	newGateway := func(allowed bool, err error) *eth.EVMGatewaySmartContractMock {
		gateway := &eth.EVMGatewaySmartContractMock{}
		gateway.On("IsReceiverAllowed", mock.Anything, uint16(7), goEthCommon.HexToAddress(receiver)).
			Return(allowed, err)

		return gateway
	}

	newChecker := func(gateway eth.IEVMGatewaySmartContract) *ReceiverChecker {
		return NewReceiverChecker("tempo", gateway, hclog.NewNullLogger())
	}

	t.Run("allowed", func(t *testing.T) {
		require.NoError(t, newChecker(newGateway(true, nil)).Check(7, receiver))
	})

	t.Run("not allowed", func(t *testing.T) {
		err := newChecker(newGateway(false, nil)).Check(7, receiver)
		require.ErrorContains(t, err, "cannot be credited")
		require.NotErrorIs(t, err, core.ErrTransientValidation)
	})

	t.Run("failed call is transient and pauses the checks", func(t *testing.T) {
		gateway := newGateway(false, errors.New("i/o timeout"))
		checker := newChecker(gateway)

		err := checker.Check(7, receiver)
		require.ErrorIs(t, err, core.ErrTransientValidation)
		require.ErrorContains(t, err, "i/o timeout")

		// fails fast without asking the Gateway again
		err = checker.Check(7, receiver)
		require.ErrorIs(t, err, core.ErrTransientValidation)
		require.ErrorContains(t, err, "paused")
		gateway.AssertNumberOfCalls(t, "IsReceiverAllowed", 1)
	})

	t.Run("asks the Gateway again once the pause is over", func(t *testing.T) {
		gateway := newGateway(true, nil)
		checker := newChecker(gateway)
		checker.pausedUntil = time.Now().UTC().Add(-time.Second)

		require.NoError(t, checker.Check(7, receiver))
		gateway.AssertNumberOfCalls(t, "IsReceiverAllowed", 1)
	})

	t.Run("concurrent checks", func(t *testing.T) {
		checker := newChecker(newGateway(false, errors.New("i/o timeout")))

		var wg sync.WaitGroup

		for range 10 {
			wg.Add(1)

			go func() {
				defer wg.Done()

				require.ErrorIs(t, checker.Check(7, receiver), core.ErrTransientValidation)
			}()
		}

		wg.Wait()
	})
}

func TestReceiverCheckers_Check(t *testing.T) {
	const (
		receiver   = "0xA4d1233A67776575425Ab185f6a9251aa00fEA26"
		srcTokenID = uint16(1)
		dstTokenID = uint16(7)
	)

	destinationChains := map[string]common.TokenPairs{
		"tempo": {{SourceTokenID: srcTokenID, DestinationTokenID: dstTokenID}},
	}

	gateway := &eth.EVMGatewaySmartContractMock{}
	gateway.On("IsReceiverAllowed", mock.Anything, dstTokenID, goEthCommon.HexToAddress(receiver)).Return(false, nil)

	checkers := ReceiverCheckers{"tempo": NewReceiverChecker("tempo", gateway, hclog.NewNullLogger())}

	t.Run("checks receivers with the destination token id, not the fee receiver", func(t *testing.T) {
		err := checkers.Check("prime", destinationChains, "tempo", common.EthZeroAddr, []ReceiverToCheck{
			{Address: common.EthZeroAddr, SourceTokenID: srcTokenID},
			{Address: receiver, SourceTokenID: srcTokenID},
		})
		require.ErrorContains(t, err, "cannot be credited with token 7")
		gateway.AssertNumberOfCalls(t, "IsReceiverAllowed", 1)
	})

	t.Run("destination without a checker", func(t *testing.T) {
		require.NoError(t, checkers.Check("prime", destinationChains, "nexus", common.EthZeroAddr,
			[]ReceiverToCheck{{Address: receiver, SourceTokenID: srcTokenID}}))
	})
}

func TestNewReceiverCheckers(t *testing.T) {
	appConfig := &core.AppConfig{
		EthChains: map[string]*core.EthChainConfig{
			"tempo": {ChainID: "tempo", CheckReceivers: true, NodeURL: "http://localhost:8545"},
			"nexus": {ChainID: "nexus", NodeURL: "http://localhost:8546"},
		},
	}

	checkers, err := NewReceiverCheckers(appConfig, hclog.NewNullLogger())
	require.NoError(t, err)
	require.Len(t, checkers, 1)
	require.Equal(t, "tempo", checkers["tempo"].chainID)
}
