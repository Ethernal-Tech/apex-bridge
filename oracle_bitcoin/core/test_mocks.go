package core

import (
	"github.com/Ethernal-Tech/apex-bridge/eth"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/mock"
)

type BitcoinTxsReceiverMock struct {
	mock.Mock
	NewUnprocessedTxsFn func(originChainID string, txs []*indexer.Tx) ([]*indexer.Tx, error)
}

var _ BitcoinTxsReceiver = (*BitcoinTxsReceiverMock)(nil)

func (m *BitcoinTxsReceiverMock) NewUnprocessedTxs(
	originChainID string, txs []*indexer.Tx, latestConfirmedHeight int64,
) ([]*indexer.Tx, error) {
	if m.NewUnprocessedTxsFn != nil {
		return m.NewUnprocessedTxsFn(originChainID, txs)
	}

	args := m.Called(originChainID, txs, latestConfirmedHeight)

	handled, _ := args.Get(0).([]*indexer.Tx)

	return handled, args.Error(1)
}

type BitcoinBridgeDataFetcherMock struct {
	mock.Mock
}

var _ BitcoinBridgeDataFetcher = (*BitcoinBridgeDataFetcherMock)(nil)

func (m *BitcoinBridgeDataFetcherMock) GetBatchTransactions(chainID string, batchID uint64) ([]eth.TxDataInfo, error) {
	args := m.Called(chainID, batchID)

	txs, _ := args.Get(0).([]eth.TxDataInfo)

	return txs, args.Error(1)
}

func (m *BitcoinBridgeDataFetcherMock) FetchExpectedTx(chainID string) (*BridgeExpectedBitcoinTx, error) {
	args := m.Called(chainID)

	tx, _ := args.Get(0).(*BridgeExpectedBitcoinTx)

	return tx, args.Error(1)
}

func (m *BitcoinBridgeDataFetcherMock) LookupLastBatch(chainID string) (*BatchLookup, error) {
	args := m.Called(chainID)

	lookup, _ := args.Get(0).(*BatchLookup)

	return lookup, args.Error(1)
}

func (m *BitcoinBridgeDataFetcherMock) LookupBatch(chainID string, batchID uint64) (*BatchLookup, error) {
	args := m.Called(chainID, batchID)

	lookup, _ := args.Get(0).(*BatchLookup)

	return lookup, args.Error(1)
}

type BitcoinBridgeSubmitterMock struct {
	mock.Mock
}

func (m *BitcoinBridgeSubmitterMock) SubmitClaims(
	claims *oCore.BridgeClaims, submitOpts *eth.SubmitOpts,
) (*types.Receipt, error) {
	args := m.Called(claims, submitOpts)

	receipt, _ := args.Get(0).(*types.Receipt)

	return receipt, args.Error(1)
}

func (m *BitcoinBridgeSubmitterMock) SubmitBlocks(chainID string, blocks []eth.CardanoBlock) error {
	args := m.Called(chainID, blocks)

	return args.Error(0)
}
