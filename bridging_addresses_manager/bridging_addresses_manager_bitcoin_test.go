package bridgingaddressmanager

import (
	"bytes"
	"context"
	"math/big"
	"strings"
	"testing"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	oracleCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const testBitcoinChainID = "bitcoin"

func bitcoinConverter() *common.ChainIDConverter {
	return (&common.ChainIDsConfigFile{ChainIDConfig: []common.ChainIDConfig{
		{ChainID: testBitcoinChainID, ChainIDNum: 13, ChainType: common.ChainTypeBitcoinStr, BitcoinNetwork: "regtest"},
	}}).ToChainIDConverter()
}

func bitcoinValidators(t *testing.T, n int) []eth.ValidatorChainData {
	t.Helper()

	data := make([]eth.ValidatorChainData, n)

	for i := range data {
		w, err := btcwallet.GenerateWallet()
		require.NoError(t, err)

		data[i] = eth.ValidatorChainData{Key: [4]*big.Int{
			new(big.Int).SetBytes(w.MultiSig.PublicKey().Bytes()),
			new(big.Int).SetBytes(w.Fee.PublicKey().Bytes()),
			big.NewInt(0), big.NewInt(0),
		}}
	}

	return data
}

// AD-1278: the manager fills in the Bitcoin bridging and fee addresses from the same derivation the
// Bitcoin batcher uses, so the oracles, the batcher and the API agree on them.
func TestBridgingAddressesManagerBitcoin(t *testing.T) {
	t.Parallel()

	validators := bitcoinValidators(t, 4)

	scripts, err := bitcointx.DeriveBridgeScripts(validators)
	require.NoError(t, err)

	wantBridge, wantFee, err := scripts.Addresses(btccommon.NetworkRegtest)
	require.NoError(t, err)

	configured := map[string]*oracleCore.BitcoinChainConfig{testBitcoinChainID: {}}

	newManager := func(t *testing.T, chains []eth.Chain, data []eth.ValidatorChainData) common.BridgingAddressesManager {
		t.Helper()

		sc := &eth.BridgeSmartContractMock{}
		sc.On("GetAllRegisteredChains", mock.Anything).Return(chains, nil)
		sc.On("GetValidatorsChainData", mock.Anything, testBitcoinChainID).Return(data, nil)

		m, err := NewBridgingAdressesManager(
			context.Background(), nil, configured, bitcoinConverter(), sc, hclog.NewNullLogger())
		require.NoError(t, err)

		return m
	}

	t.Run("equal to the batcher derivation", func(t *testing.T) {
		t.Parallel()

		m := newManager(t, []eth.Chain{{Id: 13, ChainType: common.ChainTypeBitcoin}}, validators)

		require.Equal(t, []string{wantBridge}, m.GetAllPaymentAddresses(13))
		require.Equal(t, wantFee, m.GetFeeMultisigAddress(13))
		require.Contains(t, wantFee, "bcrt1p")
		require.Equal(t, wantFee, strings.ToLower(wantFee), "the fee address is canonical lower-case bech32m")

		// a Bitcoin chain has no stake and no custodial address
		require.Empty(t, m.GetAllStakeAddresses(13))

		_, ok := m.GetCustodialAddress(13)
		require.False(t, ok)

		idx, ok := m.GetPaymentAddressIndex(13, wantBridge)
		require.True(t, ok)
		require.Equal(t, uint8(0), idx)
	})

	t.Run("a chain of another type with the same id string is not derived as Bitcoin", func(t *testing.T) {
		t.Parallel()

		m := newManager(t, []eth.Chain{{Id: 13, ChainType: common.ChainTypeEVM}}, validators)

		require.Empty(t, m.GetAllPaymentAddresses(13))
		require.Empty(t, m.GetFeeMultisigAddress(13))
	})

	t.Run("a registered chain this validator has no config for is skipped", func(t *testing.T) {
		t.Parallel()

		sc := &eth.BridgeSmartContractMock{}
		sc.On("GetAllRegisteredChains", mock.Anything).Return([]eth.Chain{{Id: 13, ChainType: common.ChainTypeBitcoin}}, nil)

		// no GetValidatorsChainData expectation: it must not even be asked
		m, err := NewBridgingAdressesManager(
			context.Background(), nil, nil, bitcoinConverter(), sc, hclog.NewNullLogger())
		require.NoError(t, err)
		require.Empty(t, m.GetAllPaymentAddresses(13))
		sc.AssertNotCalled(t, "GetValidatorsChainData", mock.Anything, mock.Anything)
	})

	t.Run("a bad registration is logged, leaves the chain without addresses and does not stop startup", func(t *testing.T) {
		t.Parallel()

		var out bytes.Buffer

		logger := hclog.New(&hclog.LoggerOptions{Output: &out, Level: hclog.Debug})

		sc := &eth.BridgeSmartContractMock{}
		sc.On("GetAllRegisteredChains", mock.Anything).Return([]eth.Chain{
			{Id: 13, ChainType: common.ChainTypeBitcoin},
			{Id: 1, ChainType: common.ChainTypeCardano},
		}, nil)
		sc.On("GetValidatorsChainData", mock.Anything, testBitcoinChainID).Return([]eth.ValidatorChainData{}, nil)
		sc.On("GetValidatorsChainData", mock.Anything, "prime").Return([]eth.ValidatorChainData{{
			Key: [4]*big.Int{big.NewInt(1), big.NewInt(2), big.NewInt(3), big.NewInt(4)},
		}}, nil)
		sc.On("GetBridgingAddressesCount", mock.Anything, "prime").Return(uint8(1), nil)

		conv := bitcoinConverter()
		conv.StrToInt["prime"] = 1
		conv.IntToStr[1] = "prime"
		conv.CardanoChains = []string{"prime"}

		m, err := NewBridgingAdressesManager(context.Background(),
			map[string]*oracleCore.CardanoChainConfig{"prime": {ChainID: "prime"}}, configured, conv, sc, logger)
		require.NoError(t, err)
		require.Empty(t, m.GetAllPaymentAddresses(13))
		require.Empty(t, m.GetFeeMultisigAddress(13))
		require.Contains(t, out.String(), "[ERROR]")
		require.Contains(t, out.String(), "Failed to derive the bitcoin bridging addresses")
		require.Len(t, m.GetAllPaymentAddresses(1), 1, "the other chains still work")
	})
}
