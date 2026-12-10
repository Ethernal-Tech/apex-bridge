package core

import (
	"math/big"
	"testing"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	brAddrManager "github.com/Ethernal-Tech/apex-bridge/bridging_addresses_manager"
	cardanotx "github.com/Ethernal-Tech/apex-bridge/cardano"
	"github.com/Ethernal-Tech/apex-bridge/common"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	cardanowallet "github.com/Ethernal-Tech/cardano-infrastructure/wallet"
	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/stretchr/testify/require"
)

// Fixtures of the unit tests of the Bitcoin oracle.

const (
	testWrappedBTCName = "29f8873beb52e126f207a2dfd50f7cff556806b5b4cba9834a7b26a8.4254435f31"

	TestCardanoAddr = "addr_test1vq6xsx99frfepnsjuhzac48vl9s2lc9awkvfknkgs89srqqslj660"
	TestEthAddr     = "0xA4d1233A67776575425Ab185f6a9251aa00fEA25"
	TestPrimeFeeAdr = "addr_test1vqqj5apwf5npsmudw0ranypkj9jw98t25wk4h83jy5mwypswekttt"

	TestBitcoinCurrencyID = uint16(1)
	TestPrimeTokenID      = uint16(2)
	TestPrimeBTCTokenID   = uint16(3)
	TestNexusTokenID      = uint16(4)
	TestNexusCurrencyID   = uint16(5)

	TestMinFeeSats       = int64(1000)
	TestMinOperationSats = int64(500)
	TestMinAmountSats    = int64(10_000)
)

// SatsWei converts satoshis to wei for the fixtures.
func SatsWei(sats int64) *big.Int {
	wei, _ := common.SatsToWei(big.NewInt(sats))

	return wei
}

// NewTestChainIDConverter knows the chains of the fixtures, among them the Bitcoin chain.
func NewTestChainIDConverter() *common.ChainIDConverter {
	conv := common.NewTestChainIDConverter()
	conv.StrToInt[common.ChainIDStrBitcoin] = common.ChainIDIntBitcoin
	conv.IntToStr[common.ChainIDIntBitcoin] = common.ChainIDStrBitcoin
	conv.BitcoinChains = []string{common.ChainIDStrBitcoin}
	conv.BitcoinNetworks = map[string]btccommon.Network{common.ChainIDStrBitcoin: btccommon.NetworkRegtest}
	conv.CardanoChains = []string{common.ChainIDStrPrime}

	return conv
}

// TestAddresses are the addresses of a test bridge.
type TestAddresses struct {
	Bridge, Fee             string
	BridgeScript, FeeScript []byte
}

func testScript(tb testing.TB, seed byte) (string, []byte) {
	tb.Helper()

	keys := make([]wallet.XOnlyPubKey, 3)

	for i := range keys {
		raw := make([]byte, 32)
		raw[0], raw[31] = seed, byte(i+1)

		key, err := wallet.NewKey(raw)
		require.NoError(tb, err)

		keys[i] = key.PublicKey()
	}

	script, err := wallet.NewBridgeMultiATaprootScript(keys)
	require.NoError(tb, err)

	addr, err := script.Address(btccommon.NetworkRegtest)
	require.NoError(tb, err)

	return addr, script.PkScript()
}

func NewTestAddresses(tb testing.TB) TestAddresses {
	tb.Helper()

	var a TestAddresses

	a.Bridge, a.BridgeScript = testScript(tb, 1)
	a.Fee, a.FeeScript = testScript(tb, 2)

	return a
}

// P2WPKH returns a regtest P2WPKH address and its script (the user wallet of a deposit).
func P2WPKH(tb testing.TB, seed byte) (string, []byte) {
	tb.Helper()

	hash := make([]byte, 20)
	hash[0] = seed

	addr, err := address.NewAddressWitnessPubKeyHash(hash, &chaincfg.RegressionNetParams)
	require.NoError(tb, err)

	script, err := txscript.PayToAddrScript(addr)
	require.NoError(tb, err)

	return addr.EncodeAddress(), script
}

// NewTestAppConfig is an app config with a Bitcoin chain and the destinations of the tests: a
// Cardano chain (Prime), an EVM chain (Nexus) and Solana.
func NewTestAppConfig(tb testing.TB, addrs TestAddresses) *oCore.AppConfig {
	tb.Helper()

	brAddrManagerMock := &brAddrManager.BridgingAddressesManagerMock{}
	brAddrManagerMock.On("GetAllPaymentAddresses", common.ChainIDIntBitcoin).Return([]string{addrs.Bridge}, nil)
	brAddrManagerMock.On("GetFeeMultisigAddress", common.ChainIDIntBitcoin).Return(addrs.Fee)
	brAddrManagerMock.On("GetAllPaymentAddresses", common.ChainIDIntPrime).Return([]string{TestCardanoAddr}, nil)
	brAddrManagerMock.On("GetFeeMultisigAddress", common.ChainIDIntPrime).Return(TestPrimeFeeAdr)

	config := &oCore.AppConfig{
		BridgingAddressesManager: brAddrManagerMock,
		RefundEnabled:            true,
		ChainIDConverter:         NewTestChainIDConverter(),
		BitcoinChains: map[string]*oCore.BitcoinChainConfig{
			common.ChainIDStrBitcoin: {
				BitcoinChainConfig: bitcointx.BitcoinChainConfig{
					Network:           "regtest",
					MinFeeForBridging: SatsWei(TestMinFeeSats),
					Tokens: map[uint16]common.Token{
						TestBitcoinCurrencyID: {ChainSpecific: bitcointx.CurrencyTokenName, LockUnlock: true},
					},
					DestinationChains: map[string]common.TokenPairs{
						common.ChainIDStrPrime: {{
							SourceTokenID: TestBitcoinCurrencyID, DestinationTokenID: TestPrimeBTCTokenID, TrackSourceToken: true,
						}},
						common.ChainIDStrNexus: {{
							SourceTokenID: TestBitcoinCurrencyID, DestinationTokenID: TestNexusTokenID, TrackSourceToken: true,
						}},
					},
				},
				FeeAddrBridgingAmount:      2000,
				MinOperationFee:            uint64(TestMinOperationSats),
				MinColCoinsAllowedToBridge: uint64(TestMinAmountSats),
			},
		},
		CardanoChains: map[string]*oCore.CardanoChainConfig{
			common.ChainIDStrPrime: {
				CardanoChainConfig: cardanotx.CardanoChainConfig{
					NetworkID:     cardanowallet.TestNetNetwork,
					UtxoMinAmount: 1_000_000,
					Tokens: map[uint16]common.Token{
						TestPrimeTokenID:    {ChainSpecific: cardanowallet.AdaTokenName, LockUnlock: true},
						TestPrimeBTCTokenID: {ChainSpecific: testWrappedBTCName, IsWrappedCurrency: true},
					},
				},
				FeeAddrBridgingAmount:      1_000_000,
				MinColCoinsAllowedToBridge: 1000,
			},
		},
		EthChains: map[string]*oCore.EthChainConfig{
			common.ChainIDStrNexus: {
				FeeAddrBridgingAmount:      SatsWei(0),
				MinColCoinsAllowedToBridge: big.NewInt(0),
				Tokens: map[uint16]common.Token{
					TestNexusCurrencyID: {ChainSpecific: cardanowallet.AdaTokenName, LockUnlock: true},
					TestNexusTokenID:    {ChainSpecific: "wBTC", IsWrappedCurrency: true},
				},
			},
		},
		BridgingSettings: oCore.BridgingSettings{
			MaxAmountAllowedToBridge: SatsWei(1_000_000_000),
		},
		TryCountLimits: oCore.TryCountLimits{MaxBatchTryCount: 3, MaxSubmitTryCount: 3, MaxRefundTryCount: 3},
	}
	config.FillOut()

	return config
}

// NewTestTx makes a confirmed tx. The inputs spend the given scripts; the first one carries
// the refund address of the sender.
func NewTestTx(txIDSeed byte, height int64, inputs []indexer.TxInput, outputs []indexer.TxOutput) *indexer.Tx {
	return &indexer.Tx{
		TxID:    indexer.Hash{txIDSeed},
		Height:  height,
		Inputs:  inputs,
		Outputs: outputs,
	}
}

// UserInput is an input that spends a coin of the user's address.
func UserInput(seed byte, addr string, script []byte, value int64) indexer.TxInput {
	return indexer.TxInput{
		TxID: indexer.Hash{0xaa, seed}, Vout: 0,
		Prevout: &indexer.TxOutput{Value: value, PkScript: script, Address: addr},
	}
}

// NoteOutput is the OP_RETURN output of a SKY note.
func NoteOutput(tb testing.TB, note *sendtx.Note) indexer.TxOutput {
	tb.Helper()

	script, err := sendtx.NoteScript(note)
	require.NoError(tb, err)

	return indexer.TxOutput{PkScript: script}
}
