package validatorcomponents

import (
	"math/big"
	"testing"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	oracleCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/stretchr/testify/require"
)

func testBitcoinChainConfig(network string) *oracleCore.BitcoinChainConfig {
	return &oracleCore.BitcoinChainConfig{BitcoinChainConfig: bitcointx.BitcoinChainConfig{
		MinFeeForBridging: new(big.Int).Mul(big.NewInt(1000), big.NewInt(10_000_000_000)),
		Network:           network,
		NodeRPC:           bitcointx.NodeRPC{URL: "http://127.0.0.1:18443"},
		FeeRate:           bitcointx.FeeRate{MaxFeeRateSatPerKvB: 100_000},
		StuckTx:           bitcointx.StuckTx{MaxBoostFeeRateSatPerKvB: 100_000, MaxBoostFeeSats: 1000},
	}}
}

// AD-1268: the network of the chain config and of the chain ids config must agree.
func TestPrepareBitcoinChain(t *testing.T) {
	t.Parallel()

	conv := (&common.ChainIDsConfigFile{ChainIDConfig: []common.ChainIDConfig{
		{ChainID: "bitcoin", ChainIDNum: 13, ChainType: common.ChainTypeBitcoinStr, BitcoinNetwork: "regtest"},
		{ChainID: "nonet", ChainIDNum: 14, ChainType: common.ChainTypeBitcoinStr},
	}}).ToChainIDConverter()

	cfg := testBitcoinChainConfig("regtest")
	require.NoError(t, prepareBitcoinChain(conv, "bitcoin", cfg))
	require.Equal(t, "bitcoin", cfg.ChainID)

	require.ErrorContains(t, prepareBitcoinChain(conv, "bitcoin", testBitcoinChainConfig("testnet4")), "differs")
	require.ErrorContains(t, prepareBitcoinChain(conv, "nonet", testBitcoinChainConfig("regtest")), "no valid bitcoinNetwork")
	require.ErrorContains(t, prepareBitcoinChain(conv, "absent", testBitcoinChainConfig("regtest")), "no valid bitcoinNetwork")
	require.Error(t, prepareBitcoinChain(conv, "bitcoin", testBitcoinChainConfig("bogus")))
}
