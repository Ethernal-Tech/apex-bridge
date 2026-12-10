package common

import (
	"bytes"
	"encoding/hex"
	"github.com/btcsuite/btcd/address/v2/bech32"
	"math/big"
	"strings"
	"testing"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSatsToWei(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		sats int64
		wei  string
	}{
		"zero":             {0, "0"},
		"one sat":          {1, "10000000000"},
		"dust p2wpkh":      {294, "2940000000000"},
		"dust p2tr":        {330, "3300000000000"},
		"dust p2pkh":       {546, "5460000000000"},
		"one btc":          {100_000_000, "1000000000000000000"},
		"max supply 21e14": {MaxBitcoinSupplySats, "21000000000000000000000000"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			in := big.NewInt(tc.sats)
			wei, err := SatsToWei(in)
			require.NoError(t, err)
			assert.Equal(t, tc.wei, wei.String())
			assert.Equal(t, big.NewInt(tc.sats), in, "input must not be modified")

			back, err := WeiToSats(wei)
			require.NoError(t, err)
			assert.Equal(t, big.NewInt(tc.sats).String(), back.String())
		})
	}
}

func TestSatsToWeiOutOfRange(t *testing.T) {
	t.Parallel()

	_, err := SatsToWei(big.NewInt(MaxBitcoinSupplySats + 1))
	require.ErrorIs(t, err, ErrSatsOutOfRange)

	_, err = SatsToWei(big.NewInt(-1))
	require.ErrorIs(t, err, ErrSatsOutOfRange)

	_, err = SatsToWei(nil)
	require.ErrorIs(t, err, ErrSatsOutOfRange)
}

func TestWeiToSatsRejects(t *testing.T) {
	t.Parallel()

	_, err := WeiToSats(big.NewInt(1))
	require.ErrorIs(t, err, ErrWeiNotWholeSats)

	_, err = WeiToSats(new(big.Int).Add(big.NewInt(330), big.NewInt(0).Mul(big.NewInt(0), big.NewInt(1))))
	require.ErrorIs(t, err, ErrWeiNotWholeSats) // 330 wei is far below one sat

	wei, _ := SatsToWei(big.NewInt(MaxBitcoinSupplySats))
	_, err = WeiToSats(new(big.Int).Add(wei, big.NewInt(10_000_000_000)))
	require.ErrorIs(t, err, ErrSatsOutOfRange)

	_, err = WeiToSats(big.NewInt(-10_000_000_000))
	require.ErrorIs(t, err, ErrSatsOutOfRange)

	_, err = WeiToSats(nil)
	require.ErrorIs(t, err, ErrSatsOutOfRange)

	// a huge value does not overflow, it is rejected
	_, err = WeiToSats(new(big.Int).Lsh(big.NewInt(1), 300))
	require.Error(t, err)
}

func TestSplitSatsForDfm(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		sats, bridged, remainder int64
	}{
		{0, 0, 0},
		{99, 0, 99},
		{100, 100, 0},
		{101, 100, 1},
		{330, 300, 30},
		{546, 500, 46},
		{12_345_678, 12_345_600, 78},
		{MaxBitcoinSupplySats, MaxBitcoinSupplySats, 0},
		{MaxBitcoinSupplySats - 1, MaxBitcoinSupplySats - 100, 99},
	} {
		bridged, rem, err := SplitSatsForDfm(big.NewInt(tc.sats))
		require.NoError(t, err)
		assert.Equal(t, big.NewInt(tc.bridged).String(), bridged.String(), "sats %d", tc.sats)
		assert.Equal(t, big.NewInt(tc.remainder).String(), rem.String(), "sats %d", tc.sats)
		assert.Equal(t, big.NewInt(tc.sats).String(), new(big.Int).Add(bridged, rem).String())
		assert.Zero(t, new(big.Int).Mod(bridged, big.NewInt(SatsPerDfm)).Sign())
	}

	_, _, err := SplitSatsForDfm(big.NewInt(-1))
	require.ErrorIs(t, err, ErrSatsOutOfRange)

	_, _, err = SplitSatsForDfm(big.NewInt(MaxBitcoinSupplySats + 1))
	require.ErrorIs(t, err, ErrSatsOutOfRange)

	// 100 sats are exactly one DFM
	assert.Equal(t, DfmToWei(big.NewInt(1)).String(), func() string {
		w, _ := SatsToWei(big.NewInt(SatsPerDfm))

		return w.String()
	}())
}

type btcAddrCase struct {
	name string
	addr string
}

func TestIsValidBitcoinAddress(t *testing.T) {
	t.Parallel()

	valid := map[btccommon.Network][]btcAddrCase{
		btccommon.NetworkMainnet: {
			{"p2wpkh", "bc1qqypqxpq9qcrsszg2pvxq6rs0zqg3yyc5fcj4z3"},
			{"p2wsh", "bc1qqypqxpq9qcrsszg2pvxq6rs0zqg3yyc5z5tpwxqergd3c8g7rusqyp0mu0"},
			{"p2tr", "bc1pqypqxpq9qcrsszg2pvxq6rs0zqg3yyc5z5tpwxqergd3c8g7rusqwk0jyn"},
			{"p2pkh", "16L5yRNPTuciSgXGHqYwn9N6NeoKqopAu"},
			{"p2sh", "3MaB7QVq3k4pQx3BhsvEADgzQonLSBwMdj"},
		},
		btccommon.NetworkTestnet4: {
			{"p2wpkh", "tb1qqypqxpq9qcrsszg2pvxq6rs0zqg3yyc5r7fxez"},
			{"p2wsh", "tb1qqypqxpq9qcrsszg2pvxq6rs0zqg3yyc5z5tpwxqergd3c8g7rusqnfe5xq"},
			{"p2tr", "tb1pqypqxpq9qcrsszg2pvxq6rs0zqg3yyc5z5tpwxqergd3c8g7rusqe7ea7u"},
			{"p2pkh", "mfcHP2WMCVLsVZA8yrovmhMgxNFW9r98xw"},
			{"p2sh", "2ND8PB9RrfCaAcjfjP1Y6nAgFd9zWHYX4DN"},
		},
		btccommon.NetworkSignet: {
			{"p2wpkh", "tb1qqypqxpq9qcrsszg2pvxq6rs0zqg3yyc5r7fxez"},
			{"p2tr", "tb1pqypqxpq9qcrsszg2pvxq6rs0zqg3yyc5z5tpwxqergd3c8g7rusqe7ea7u"},
		},
		btccommon.NetworkRegtest: {
			{"p2wpkh", "bcrt1qqypqxpq9qcrsszg2pvxq6rs0zqg3yyc5phstwt"},
			{"p2wsh", "bcrt1qqypqxpq9qcrsszg2pvxq6rs0zqg3yyc5z5tpwxqergd3c8g7rusq7snjn6"},
			{"p2tr", "bcrt1pqypqxpq9qcrsszg2pvxq6rs0zqg3yyc5z5tpwxqergd3c8g7rusq58nmtx"},
			{"p2pkh", "mfcHP2WMCVLsVZA8yrovmhMgxNFW9r98xw"},
			{"p2sh", "2ND8PB9RrfCaAcjfjP1Y6nAgFd9zWHYX4DN"},
		},
	}

	for network, cases := range valid {
		for _, tc := range cases {
			assert.True(t, IsValidBitcoinAddress(tc.addr, network), "%s %s", network, tc.name)
		}
	}

	// wrong network: every mainnet address is refused on test networks and the other way round
	for _, tc := range valid[btccommon.NetworkMainnet] {
		assert.False(t, IsValidBitcoinAddress(tc.addr, btccommon.NetworkTestnet4), "mainnet %s on testnet4", tc.name)
		assert.False(t, IsValidBitcoinAddress(tc.addr, btccommon.NetworkRegtest), "mainnet %s on regtest", tc.name)
	}

	for _, tc := range valid[btccommon.NetworkTestnet4] {
		assert.False(t, IsValidBitcoinAddress(tc.addr, btccommon.NetworkMainnet), "testnet %s on mainnet", tc.name)

		if tc.name == "p2pkh" || tc.name == "p2sh" {
			continue // base58 prefixes are shared by testnet and regtest
		}

		assert.False(t, IsValidBitcoinAddress(tc.addr, btccommon.NetworkRegtest), "testnet %s on regtest", tc.name)
	}

	for _, tc := range valid[btccommon.NetworkRegtest] {
		assert.False(t, IsValidBitcoinAddress(tc.addr, btccommon.NetworkMainnet), "regtest %s on mainnet", tc.name)
	}

	for _, addr := range []string{
		"",
		"bc1qqypqxpq9qcrsszg2pvxq6rs0zqg3yyc5fcj4z4",  // bad checksum
		"bc1qqypqxpq9qcrsszg2pvxq6rs0zqg3yyc5fcj4Z3",  // mixed case
		"BC1QQYPQXPQ9QCRSSZG2PVXQ6RS0ZQG3YYC5FCJ4Z3x", // garbage
		"16L5yRNPTuciSgXGHqYwn9N6NeoKqopAv",           // bad base58 checksum
		"bc1sw50qgdz25j",                              // witness v16, unsupported type
		"not an address",
		"0x1234567890123456789012345678901234567890",
	} {
		assert.False(t, IsValidBitcoinAddress(addr, btccommon.NetworkMainnet), addr)
	}

	assert.False(t, IsValidBitcoinAddress(valid[btccommon.NetworkMainnet][0].addr, btccommon.Network("nope")))
}

func TestIsBitcoinChainIDAndIsValidAddress(t *testing.T) {
	t.Parallel()

	cfg := &ChainIDsConfigFile{ChainIDConfig: []ChainIDConfig{
		{ChainID: ChainIDStrPrime, ChainIDNum: ChainIDIntPrime, ChainType: ChainTypeCardanoStr},
		{ChainID: ChainIDStrNexus, ChainIDNum: ChainIDIntNexus, ChainType: ChainTypeEVMStr},
		{ChainID: ChainIDStrSolana, ChainIDNum: ChainIDIntSolana, ChainType: ChainTypeSolanaStr},
		{ChainID: ChainIDStrBitcoin, ChainIDNum: ChainIDIntBitcoin, ChainType: ChainTypeBitcoinStr,
			BitcoinNetwork: "mainnet"},
		// another id is a bitcoin chain only because the config says so
		{ChainID: "btctest", ChainIDNum: 14, ChainType: ChainTypeBitcoinStr, BitcoinNetwork: "testnet4"},
		{ChainID: "btcbroken", ChainIDNum: 15, ChainType: ChainTypeBitcoinStr, BitcoinNetwork: "mainet"},
	}}

	require.NoError(t, (&ChainIDsConfigFile{ChainIDConfig: cfg.ChainIDConfig[:5]}).Validate())
	require.Error(t, cfg.Validate())

	conv := cfg.ToChainIDConverter()

	assert.Equal(t, 3, ChainTypeBitcoin)
	assert.Equal(t, ChainIDNum(13), conv.ToChainIDNum("bitcoin"))
	assert.True(t, conv.IsBitcoinChainID("bitcoin"))
	assert.True(t, conv.IsBitcoinChainID("btctest"))
	assert.False(t, conv.IsBitcoinChainID(ChainIDStrPrime))
	assert.False(t, conv.IsBitcoinChainID(ChainIDStrSolana))
	assert.False(t, conv.IsBitcoinChainID("unknown"))
	assert.False(t, conv.IsCardanoChainID("bitcoin"))
	assert.False(t, conv.IsEVMChainID("bitcoin"))
	assert.False(t, conv.IsSolanaChainID("bitcoin"))

	mainnet := "bc1qqypqxpq9qcrsszg2pvxq6rs0zqg3yyc5fcj4z3"
	testnet := "tb1qqypqxpq9qcrsszg2pvxq6rs0zqg3yyc5r7fxez"

	assert.True(t, IsValidAddress("bitcoin", mainnet, conv))
	assert.False(t, IsValidAddress("bitcoin", testnet, conv))
	assert.True(t, IsValidAddress("btctest", testnet, conv))
	assert.False(t, IsValidAddress("btctest", mainnet, conv))
	assert.False(t, IsValidAddress("btcbroken", mainnet, conv), "a chain without a valid network accepts nothing")
	assert.False(t, IsValidAddress(ChainIDStrPrime, mainnet, conv))
}

func TestBitcoinTxHashBytesToString(t *testing.T) {
	t.Parallel()

	// the genesis block coinbase: displayed txid and its internal (wire) byte order
	const display = "4a5e1e4baab89f3a32518a88c31bc87f618f76673e2cc77ab2127b7afdeda33b"

	internal, err := hex.DecodeString("3ba3edfd7a7b12b27ac72c3e67768f617fc81bc3888a51323a9fb8aa4b1e5e4a")
	require.NoError(t, err)

	assert.Equal(t, display, BitcoinTxHashBytesToString(internal))
	assert.Empty(t, BitcoinTxHashBytesToString(internal[:31]))
	assert.Empty(t, BitcoinTxHashBytesToString(nil))
	// the cardano-style rendering is not reversed, which is why it is not used
	assert.NotEqual(t, display, TxHashBytesToString(internal))
}

func segwitAddr(t *testing.T, hrp string, version byte, program []byte, bech32m bool) string {
	t.Helper()

	data, err := bech32.ConvertBits(program, 8, 5, true)
	require.NoError(t, err)

	data = append([]byte{version}, data...)

	var addr string
	if bech32m {
		addr, err = bech32.EncodeM(hrp, data)
	} else {
		addr, err = bech32.Encode(hrp, data)
	}

	require.NoError(t, err)

	return addr
}

// AD-1268: a bech32m address with a 20-byte program must not be accepted as a v0 P2WPKH payout address.
func TestIsValidBitcoinAddressRejectsAmbiguousEncodings(t *testing.T) {
	t.Parallel()

	prog20 := bytes.Repeat([]byte{0x11}, 20)
	prog32 := bytes.Repeat([]byte{0x22}, 32)

	// sanity: the well formed ones are accepted
	assert.True(t, IsValidBitcoinAddress(segwitAddr(t, "bc", 0, prog20, false), btccommon.NetworkMainnet))
	assert.True(t, IsValidBitcoinAddress(segwitAddr(t, "bc", 0, prog32, false), btccommon.NetworkMainnet))
	assert.True(t, IsValidBitcoinAddress(segwitAddr(t, "bc", 1, prog32, true), btccommon.NetworkMainnet))

	for name, addr := range map[string]string{
		"v1 with 20 byte program (would pay to OP_0)": segwitAddr(t, "bc", 1, prog20, true),
		"v0 encoded as bech32m (20)":                  segwitAddr(t, "bc", 0, prog20, true),
		"v0 encoded as bech32m (32)":                  segwitAddr(t, "bc", 0, prog32, true),
		"v1 encoded as bech32":                        segwitAddr(t, "bc", 1, prog32, false),
		"v2 with 32 bytes":                            segwitAddr(t, "bc", 2, prog32, true),
		"pay to anchor":                               "bc1pfeessrawgf",
		"33 byte hex pubkey":                          "02" + strings.Repeat("ab", 32),
		"65 byte hex pubkey":                          "04" + strings.Repeat("ab", 64),
	} {
		assert.False(t, IsValidBitcoinAddress(addr, btccommon.NetworkMainnet), name)
	}

	assert.False(t, IsValidBitcoinAddress(segwitAddr(t, "tb", 1, prog20, true), btccommon.NetworkTestnet4))

	// all upper case bech32 is valid, mixed case is not
	lower := "bc1qqypqxpq9qcrsszg2pvxq6rs0zqg3yyc5fcj4z3"
	assert.True(t, IsValidBitcoinAddress(strings.ToUpper(lower), btccommon.NetworkMainnet))
	assert.False(t, IsValidBitcoinAddress("bc1qqypqxpq9qcrsszg2pvxq6rs0zqg3yyc5fcj4Z3", btccommon.NetworkMainnet))
	assert.False(t, IsValidBitcoinAddress("BC1qqypqxpq9qcrsszg2pvxq6rs0zqg3yyc5fcj4z3", btccommon.NetworkMainnet))
	// base58 is case sensitive
	assert.False(t, IsValidBitcoinAddress(strings.ToLower("16L5yRNPTuciSgXGHqYwn9N6NeoKqopAu"), btccommon.NetworkMainnet))
}
