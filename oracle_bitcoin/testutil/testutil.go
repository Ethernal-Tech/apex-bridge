package testutil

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
	"github.com/Ethernal-Tech/bitcoin-infrastructure/runes"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	cardanowallet "github.com/Ethernal-Tech/cardano-infrastructure/wallet"
	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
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
	TestMaxAmountSats    = uint64(1_000_000_000)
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

func testScriptObj(tb testing.TB, seed byte) *wallet.MultiATaprootScript {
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

	return script
}

func testScript(tb testing.TB, seed byte) (string, []byte) {
	tb.Helper()

	script := testScriptObj(tb, seed)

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

// P2TR returns a regtest taproot address and its script (a user wallet that holds runes).
func P2TR(tb testing.TB, seed byte) (string, []byte) {
	tb.Helper()

	raw := make([]byte, 32)
	raw[0], raw[31] = 0x77, seed

	key, err := wallet.NewKey(raw)
	require.NoError(tb, err)

	pub := key.PublicKey()

	addr, err := address.NewAddressTaproot(pub[:], &chaincfg.RegressionNetParams)
	require.NoError(tb, err)

	return addr.EncodeAddress(), wallet.P2TRPkScript(pub)
}

// TestRuneID is the rune AddRune configures, TestRuneRefundFee its refund fee in units.
var TestRuneID = runes.RuneID{Block: 120, Tx: 1}

const (
	TestRuneTokenID   = uint16(6)
	TestRuneRefundFee = int64(5_000_000)
)

// AddRune makes the Bitcoin chain of config bridge a rune to and from the currency of Prime.
func AddRune(config *oCore.AppConfig) {
	chain := config.BitcoinChains[common.ChainIDStrBitcoin]
	chain.RuneRefundFee = SatsWei(TestRuneRefundFee) // 8 decimals, as bitcoin
	chain.Tokens[TestRuneTokenID] = common.Token{
		ChainSpecific: TestRuneID.String(), LockUnlock: true, IsWrappedCurrency: true,
	}
	chain.DestinationChains[common.ChainIDStrPrime] = append(chain.DestinationChains[common.ChainIDStrPrime],
		common.TokenPair{
			SourceTokenID: TestRuneTokenID, DestinationTokenID: TestPrimeTokenID,
			TrackSourceToken: true, TrackDestinationToken: true,
		})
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
				FeeAddrBridgingAmount:        2000,
				MinOperationFee:              uint64(TestMinOperationSats),
				MinColCoinsAllowedToBridge:   uint64(TestMinAmountSats),
				MaxAmountAllowedToBridgeSats: TestMaxAmountSats,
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

// NewBatch builds a valid unsigned batch of the test bridge: one bridging input, a change output to
// the bridge address and the batch tag output (SKYB, batchID). utxoSeed makes the txid unique.
func NewBatch(tb testing.TB, batchID uint64, utxoSeed byte) *wallet.Batch {
	tb.Helper()

	bridge, fee := testScriptObj(tb, 1), testScriptObj(tb, 2)

	msg := wire.NewMsgTx(wallet.BatchTxVersion)
	prev := chainhash.Hash{0xee, utxoSeed}

	in := wire.NewTxIn(wire.NewOutPoint(&prev, 0), nil, nil)
	in.Sequence = 0xfffffffd

	msg.AddTxIn(in)
	msg.AddTxOut(wire.NewTxOut(90_000, bridge.PkScript()))
	msg.AddTxOut(wire.NewTxOut(0, txbuilder.BatchTagScript(batchID)))

	batch := &wallet.Batch{
		Tx: msg, Amounts: []int64{100_000}, Groups: []wallet.InputGroup{wallet.GroupBridging},
		Bridge: bridge, Fee: fee,
	}
	require.NoError(tb, batch.Validate())

	return batch
}

// NewBatchRecord is the compact record of NewBatch, as the bridge contract stores it.
func NewBatchRecord(tb testing.TB, batchID uint64, utxoSeed byte) []byte {
	tb.Helper()

	record, err := wallet.EncodeBatch(NewBatch(tb, batchID, utxoSeed))
	require.NoError(tb, err)

	return record
}

// BatchSpec describes a batch with a fee input and its pre-signed cancel, the shape the Bitcoin
// batcher builds: bridging inputs, the required fee input, the receivers, bridge change, fee
// change, the P2A anchor and the SKYB tag. Versions of one batch share FeeInput and Receivers and
// differ in BridgeChange (another fee rate) or BridgingInputs.
type BatchSpec struct {
	BatchID        uint64
	BridgingInputs []wire.OutPoint
	// FeeInput is the required fee input F; ExtraFeeInputs are top-ups the batch also spends.
	FeeInput       wire.OutPoint
	ExtraFeeInputs []wire.OutPoint
	Receivers      []*wire.TxOut
	// BridgeChange is the change back to the bridge address; the fee of b is what is left.
	BridgeChange int64
	// SigningHeight is H_b; cancel_b is final from SigningHeight + the default CancelAfterBlocks.
	SigningHeight uint32
}

const (
	// BatchBridgingInputValue and BatchFeeInputValue are the values of the inputs of a BatchSpec.
	BatchBridgingInputValue = int64(1_000_000)
	BatchFeeInputValue      = int64(200_000)
)

// Receiver is a payout output to the P2WPKH address of seed.
func Receiver(tb testing.TB, seed byte, value int64) *wire.TxOut {
	tb.Helper()

	_, script := P2WPKH(tb, seed)

	return wire.NewTxOut(value, script)
}

// DefaultBatchSpec is a batch of one bridging input that pays two receivers.
func DefaultBatchSpec(tb testing.TB, batchID uint64) BatchSpec {
	tb.Helper()

	seed := byte(batchID % 256)

	return BatchSpec{
		BatchID:        batchID,
		BridgingInputs: []wire.OutPoint{{Hash: chainhash.Hash{0xb1, seed}, Index: 0}},
		FeeInput:       wire.OutPoint{Hash: chainhash.Hash{0xfe, seed}, Index: 1},
		Receivers:      []*wire.TxOut{Receiver(tb, 31, 300_000), Receiver(tb, 32, 200_000)},
		BridgeChange:   495_000,
		SigningHeight:  100,
	}
}

// NewBatchWithCancel builds the batch of spec and its cancel_b with txbuilder.BuildCancel.
func NewBatchWithCancel(tb testing.TB, spec BatchSpec) *wallet.Batch {
	tb.Helper()

	bridge, fee := testScriptObj(tb, 1), testScriptObj(tb, 2)

	msg := wire.NewMsgTx(wallet.BatchTxVersion)

	batch := &wallet.Batch{Tx: msg, Bridge: bridge, Fee: fee}

	for _, op := range spec.BridgingInputs {
		in := wire.NewTxIn(&op, nil, nil)
		in.Sequence = txbuilder.BatchSequence

		msg.AddTxIn(in)

		batch.Amounts = append(batch.Amounts, BatchBridgingInputValue)
		batch.Groups = append(batch.Groups, wallet.GroupBridging)
	}

	for _, op := range append([]wire.OutPoint{spec.FeeInput}, spec.ExtraFeeInputs...) {
		feeIn := wire.NewTxIn(&op, nil, nil)
		feeIn.Sequence = txbuilder.BatchSequence

		msg.AddTxIn(feeIn)

		batch.Amounts = append(batch.Amounts, BatchFeeInputValue)
		batch.Groups = append(batch.Groups, wallet.GroupFee)
	}

	for _, out := range spec.Receivers {
		msg.AddTxOut(wire.NewTxOut(out.Value, out.PkScript))
	}

	msg.AddTxOut(wire.NewTxOut(spec.BridgeChange, bridge.PkScript()))
	feeIn := BatchFeeInputValue * int64(1+len(spec.ExtraFeeInputs))
	msg.AddTxOut(wire.NewTxOut(feeIn-txbuilder.AnchorValue-1_000, fee.PkScript()))
	msg.AddTxOut(wire.NewTxOut(txbuilder.AnchorValue, txbuilder.AnchorScript()))
	msg.AddTxOut(wire.NewTxOut(0, txbuilder.BatchTagScript(spec.BatchID)))

	require.NoError(tb, batch.Validate())

	cancel, err := txbuilder.BuildCancel(batch, txbuilder.CancelParams{
		BatchID: spec.BatchID, SigningHeight: spec.SigningHeight, BaseFeeRate: 1_000,
	})
	require.NoError(tb, err)

	batch.Cancel = cancel
	require.NoError(tb, batch.Validate())

	return batch
}

// EncodeBatch is the compact record of a batch, as the bridge contract stores it.
func EncodeBatch(tb testing.TB, batch *wallet.Batch) []byte {
	tb.Helper()

	record, err := wallet.EncodeBatch(batch)
	require.NoError(tb, err)

	return record
}

// IndexerTx is how the indexer reports a tx of a batch confirmed at height: the bridging inputs
// spend the bridge address, the fee inputs the fee address.
func IndexerTx(tx *wire.MsgTx, batch *wallet.Batch, height int64) *indexer.Tx {
	result := &indexer.Tx{TxID: tx.TxHash(), Height: height}

	for _, in := range tx.TxIn {
		script, value := batch.Fee.PkScript(), BatchFeeInputValue

		for i, bin := range batch.Tx.TxIn {
			if bin.PreviousOutPoint == in.PreviousOutPoint && batch.Groups[i] == wallet.GroupBridging {
				script, value = batch.Bridge.PkScript(), BatchBridgingInputValue
			}
		}

		result.Inputs = append(result.Inputs, indexer.TxInput{
			TxID: in.PreviousOutPoint.Hash, Vout: in.PreviousOutPoint.Index,
			Prevout: &indexer.TxOutput{Value: value, PkScript: script},
		})
	}

	for _, out := range tx.TxOut {
		result.Outputs = append(result.Outputs, indexer.TxOutput{Value: out.Value, PkScript: out.PkScript})
	}

	return result
}

// RequireBitcoinBatcherAccepts is a replica of the Bitcoin batcher's getReceivers logic (PR #493,
// batcher/batcher/bitcoin_chain_operations.go) applied to the receivers of one bridging claim: a
// receiver at the zero or the fee address is a fee amount in whole satoshis, every other one
// carries no wrapped amount and passes bitcointx.ValidateBitcoinReceiver with the batcher's
// arguments (regtest, not a refund, the minimum bridging fee, the bridge and fee scripts of
// addrs), and at least one receiver is paid. Replace it with a call of the batcher's own
// getReceivers once #493 merges.
func RequireBitcoinBatcherAccepts(
	tb testing.TB, receivers []oCore.BridgingRequestReceiver, addrs TestAddresses, minFee *big.Int,
) {
	tb.Helper()

	payouts := 0

	for i, recv := range receivers {
		require.Zero(tb, recv.AmountWrapped.Sign(), "receiver %d carries a wrapped amount", i)
		require.NotNil(tb, recv.Amount, "receiver %d has no amount", i)

		if recv.Amount.Sign() == 0 {
			continue
		}

		if recv.DestinationAddress == common.EthZeroAddr || recv.DestinationAddress == addrs.Fee {
			_, err := common.WeiToSats(recv.Amount)
			require.NoError(tb, err)

			continue
		}

		_, err := bitcointx.ValidateBitcoinReceiver(recv.DestinationAddress, recv.Amount, false,
			btccommon.NetworkRegtest, minFee, addrs.BridgeScript, addrs.FeeScript)
		require.NoError(tb, err, "receiver %d", i)

		payouts++
	}

	require.Positive(tb, payouts, "the claim pays no receiver")
}
