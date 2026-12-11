package batcher

import (
	"context"
	"math/big"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/batcher/core"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// plainOps hands out the given batches one per round; it compares TxHash, as every chain but Bitcoin.
type plainOps struct {
	batches []*core.GeneratedBatchTxData
	round   int
	submits int
}

func (o *plainOps) GenerateBatchTransaction(
	context.Context, string, []eth.ConfirmedTransaction, uint64,
) (*core.GeneratedBatchTxData, error) {
	b := o.batches[min(o.round, len(o.batches)-1)]
	o.round++

	return b, nil
}

func (*plainOps) SignBatchTransaction(*core.GeneratedBatchTxData) (*core.BatchSignatures, error) {
	return &core.BatchSignatures{Multisig: []byte{1}}, nil
}

func (*plainOps) IsSynchronized(context.Context, eth.IBridgeSmartContract, string) (bool, error) {
	return true, nil
}

func (o *plainOps) Submit(context.Context, eth.IBridgeSmartContract, eth.SignedBatch) error {
	o.submits++

	return nil
}

// keyedOps is plainOps that also implements core.BatchKeyer, as the Bitcoin operations do.
type keyedOps struct{ plainOps }

func (*keyedOps) BatchKey(d *core.GeneratedBatchTxData) string { return string(d.TxRaw) }

// AD-1273: the re-sign skip check of the batcher compares TxHash, which for Bitcoin is the txid of b
// and does not cover cancel_b. A chain that implements core.BatchKeyer is compared by its own key,
// so a changed cancel under the same b is submitted again. Other chains keep comparing TxHash.
func TestBatcherSkipsResignByBatchKey(t *testing.T) {
	t.Parallel()

	config := &core.BatcherConfiguration{
		Chain:            core.ChainConfig{ChainID: common.ChainIDStrPrime, ChainType: "Cardano"},
		ChainIDConverter: common.NewTestChainIDConverter(),
	}

	sameBHashDifferentRecord := []*core.GeneratedBatchTxData{
		{TxHash: "b", TxRaw: []byte("record 1")},
		{TxHash: "b", TxRaw: []byte("record 1")},
		{TxHash: "b", TxRaw: []byte("record 2")},
	}

	txs := []eth.ConfirmedTransaction{{
		Nonce: 5, ObservedTransactionHash: []byte{1}, BlockHeight: big.NewInt(10),
		SourceChainId: common.ChainIDIntPrime, TransactionType: uint8(common.BridgingConfirmedTxType),
		Receivers: []eth.BridgeReceiver{{DestinationAddress: "0x333", Amount: big.NewInt(10)}},
	}}

	count := func(ops core.ChainOperations, submits func() int) int {
		bridge := &eth.BridgeSmartContractMock{}
		bridge.On("GetNextBatchID", mock.Anything, common.ChainIDStrPrime).Return(uint64(1), nil)
		bridge.On("GetConfirmedTransactions", mock.Anything, common.ChainIDStrPrime).Return(txs, nil)

		b := NewBatcher(config, ops, bridge, &common.BridgingRequestStateUpdaterMock{ReturnNil: true}, nil, nil,
			hclog.NewNullLogger())

		for range 3 {
			_, err := b.execute(context.Background())
			require.NoError(t, err)
		}

		return submits()
	}

	// round 1 submits; round 2 is the same record (skipped); round 3 has another cancel under the same b
	keyed := &keyedOps{plainOps{batches: sameBHashDifferentRecord}}
	require.Equal(t, 2, count(keyed, func() int { return keyed.submits }),
		"Bitcoin: the changed record is submitted again")

	plain := &plainOps{batches: sameBHashDifferentRecord}
	require.Equal(t, 1, count(plain, func() int { return plain.submits }),
		"other chains: unchanged behaviour, TxHash only")
}
