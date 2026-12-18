package utils

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/stretchr/testify/require"
)

const (
	display = "4a5e1e4baab89f3a32518a88c31bc87f618f76673e2cc77ab2127b7afdeda33b"
	wire    = "3ba3edfd7a7b12b27ac72c3e67768f617fc81bc3888a51323a9fb8aa4b1e5e4a"
)

func converter() *common.ChainIDConverter {
	return (&common.ChainIDsConfigFile{ChainIDConfig: []common.ChainIDConfig{
		{ChainID: "bitcoin", ChainIDNum: 13, ChainType: common.ChainTypeBitcoinStr, BitcoinNetwork: "regtest"},
		{ChainID: "bitcointest", ChainIDNum: 14, ChainType: common.ChainTypeBitcoinStr, BitcoinNetwork: "testnet4"},
		{ChainID: common.ChainIDStrPrime, ChainIDNum: 1, ChainType: common.ChainTypeCardanoStr},
		{ChainID: common.ChainIDStrSolana, ChainIDNum: 12, ChainType: "solana"},
	}}).ToChainIDConverter()
}

func TestParseTxHashToBytesBitcoin(t *testing.T) {
	t.Parallel()

	conv := converter()

	for _, chain := range []string{"bitcoin", "bitcointest"} { // any chain registered as bitcoin, not one id
		got, err := ParseTxHashToBytes(conv, chain, display)
		require.NoError(t, err)
		require.Equal(t, wire, hex.EncodeToString(got), "the txid is kept in wire order, as the oracle stores it")

		for _, prefix := range []string{"0x", "0X"} {
			withPrefix, err := ParseTxHashToBytes(conv, chain, prefix+display)
			require.NoError(t, err)
			require.Equal(t, got, withPrefix)
		}
	}

	for _, bad := range []string{"", "00", display[1:], display + "0", strings.Repeat("zz", 32)} {
		_, err := ParseTxHashToBytes(conv, "bitcoin", bad)
		require.Error(t, err, bad)
	}
}

func TestParseTxHashToBytesOtherChains(t *testing.T) {
	t.Parallel()

	conv := converter()

	// cardano keeps its hex order
	got, err := ParseTxHashToBytes(conv, common.ChainIDStrPrime, display)
	require.NoError(t, err)
	require.Equal(t, display, hex.EncodeToString(got))

	// solana still takes a signature
	sig := strings.Repeat("ab", 64)
	got, err = ParseTxHashToBytes(conv, common.ChainIDStrSolana, sig)
	require.NoError(t, err)
	require.Len(t, got, 64)

	_, err = ParseTxHashToBytes(conv, common.ChainIDStrSolana, display)
	require.Error(t, err)
}

func TestTxHashBytesToString(t *testing.T) {
	t.Parallel()

	conv := converter()
	raw, err := hex.DecodeString(wire)
	require.NoError(t, err)

	require.Equal(t, display, TxHashBytesToString(conv, "bitcoin", raw))
	require.Equal(t, wire, TxHashBytesToString(conv, common.ChainIDStrPrime, raw))
	require.Equal(t, wire, TxHashBytesToString(nil, "bitcoin", raw))
}
