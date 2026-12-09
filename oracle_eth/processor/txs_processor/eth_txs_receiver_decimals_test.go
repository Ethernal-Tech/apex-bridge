package processor

import (
	"math/big"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/contractbinding"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_eth/core"
	"github.com/Ethernal-Tech/ethgo"
	ethereum_common "github.com/ethereum/go-ethereum/common"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

// Gateway events carry amounts in the chain's own units; the receiver must store them in internal
// 18-decimal units.
func TestEthTxsReceiver_ConvertsAmountsToInternalUnits(t *testing.T) {
	events, err := eth.GetGatewayEventSignatures()
	require.NoError(t, err)

	gatewayABI, err := contractbinding.GatewayMetaData.GetAbi()
	require.NoError(t, err)

	newLog := func(t *testing.T, eventSig ethgo.Hash, args ...any) *ethgo.Log {
		t.Helper()

		eventABI, err := gatewayABI.EventByID(ethereum_common.Hash(eventSig))
		require.NoError(t, err)

		// indexed arguments go to topics, the rest to data
		data, err := eventABI.Inputs.NonIndexed().Pack(args...)
		require.NoError(t, err)

		return &ethgo.Log{Data: data, Topics: []ethgo.Hash{eventSig}}
	}

	for _, tc := range []struct {
		name     string
		decimals uint8
		factor   *big.Int
	}{
		{"18 decimals (default)", 0, big.NewInt(1)},
		{"6 decimals", 6, common.DfmToWei(big.NewInt(1))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receiver := NewEthTxsReceiverImpl(&oCore.AppConfig{
				ChainIDConverter: common.NewTestChainIDConverter(),
				EthChains: map[string]*oCore.EthChainConfig{
					common.ChainIDStrNexus: {Decimals: tc.decimals},
				},
			}, nil, nil, nil, hclog.NewNullLogger())
			internal := func(amount int64) *big.Int {
				return new(big.Int).Mul(big.NewInt(amount), tc.factor)
			}

			t.Run("withdraw", func(t *testing.T) {
				log := newLog(t, events[1],
					common.ChainIDIntPrime, ethereum_common.Address{}, []ReceiverWithdraw{
						{Receiver: "addr1", Amount: big.NewInt(1_000_000), TokenID: 1},
						{Receiver: "addr2", Amount: big.NewInt(250), TokenID: 2},
					},
					big.NewInt(300), big.NewInt(40), big.NewInt(1_000_300),
				)

				tx, err := receiver.logToTx(common.ChainIDStrNexus, log)
				require.NoError(t, err)

				metadata, err := core.UnmarshalEthMetadata[core.BridgingRequestEthMetadata](tx.Metadata)
				require.NoError(t, err)

				require.Equal(t, internal(1_000_300), tx.Value)
				require.Equal(t, internal(300), metadata.BridgingFee)
				require.Equal(t, internal(40), metadata.OperationFee)
				require.Equal(t, internal(1_000_000), metadata.Transactions[0].Amount)
				require.Equal(t, internal(250), metadata.Transactions[1].Amount)
			})

			t.Run("funds deposited", func(t *testing.T) {
				log := newLog(t, events[2], big.NewInt(777))
				log.Topics = append(log.Topics, ethgo.BytesToHash(ethereum_common.Address{1}.Bytes()))

				tx, err := receiver.logToTx(common.ChainIDStrNexus, log)
				require.NoError(t, err)
				require.Equal(t, internal(777), tx.Value)
			})
		})
	}
}
