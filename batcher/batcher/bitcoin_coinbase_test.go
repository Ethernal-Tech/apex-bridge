package batcher

import (
	"testing"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

const (
	// the tip rounds down to H = 300; a coinbase coin of height h is usable when h <= H-99 = 201
	cbTip = int64(302)
	cbH   = int64(300)
)

func coinbaseOf(u btcTestUtxo) btcTestUtxo {
	u.coinbase = true

	return u
}

func opOf(u btcTestUtxo) wire.OutPoint { return wire.OutPoint{Hash: u.txid, Index: u.vout} }

func cbStore(env *btcEnv, tip int64, utxos ...btcTestUtxo) *fakeBtcStore {
	store := env.newStore(tip)
	store.utxos = utxos

	return store
}

func cbGenerate(env *btcEnv, store *fakeBtcStore, h int64, txs []eth.ConfirmedTransaction) (*btcwallet.Batch, error) {
	ops, _ := env.ops(0, store, btcFeeRef(h, 12_000), nil)

	return btcGenerate(ops, txs, 1)
}

func oneTx(env *btcEnv, sats int64) []eth.ConfirmedTransaction {
	return []eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType, btcRecv(env.receiverAddr(1), sats))}
}

// AD-1305: an immature coinbase UTXO at the bridging address is not spent (a spend under 100
// confirmations is rejected and the batch would stall); the boundary is h = H-99 (usable) against
// h = H-98 (not), and a mature coinbase coin is used like any other.
func TestBitcoinGenerate_ImmatureBridgingCoinbaseIsSkipped(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	fee := env.utxo(env.feeAddr, 1, 500_000, 10)

	for name, tc := range map[string]struct {
		height int64
		used   bool
	}{
		"h = H-100 is mature":    {cbH - 100, true},
		"h = H-99 is mature":     {cbH - 99, true},
		"h = H-98 is immature":   {cbH - 98, false},
		"a long mature coinbase": {50, true},
		"the tip block itself":   {cbH, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cb := coinbaseOf(env.utxo(env.bridgeAddr, 7, 5_000_000, tc.height))
			small := env.utxo(env.bridgeAddr, 8, 6_000_000, 10)

			// 7,000,000 needs both coins (5,000,000 and 6,000,000): without the coinbase coin it cannot be paid
			batch, err := cbGenerate(env, cbStore(env, cbTip, fee, cb, small), cbH, oneTx(env, 7_000_000))
			if !tc.used {
				require.ErrorIs(t, err, txbuilder.ErrInsufficientFunds)

				return
			}

			require.NoError(t, err)
			require.True(t, spendsOutpoint(batch, opOf(cb)))
			require.True(t, spendsOutpoint(batch, opOf(small)))
		})
	}

	t.Run("only an immature coinbase coin: not payable, not built", func(t *testing.T) {
		t.Parallel()

		cb := coinbaseOf(env.utxo(env.bridgeAddr, 7, 5_000_000, cbH-98))

		_, err := cbGenerate(env, cbStore(env, cbTip, fee, cb), cbH, oneTx(env, 3_000_000))
		require.ErrorIs(t, err, txbuilder.ErrInsufficientFunds)
	})
}

// AD-1305: the same filter for the fee address, for the coins that join the required input.
func TestBitcoinGenerate_ImmatureFeeCoinbaseIsNotAnExtra(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	// the oldest non-coinbase fee coin is too small to pay: an extra must join it
	required := env.utxo(env.feeAddr, 1, 400, 10)
	bridge := env.utxo(env.bridgeAddr, 2, 5_000_000, 10)
	immature := coinbaseOf(env.utxo(env.feeAddr, 3, 9_000_000, cbH-98))
	mature := coinbaseOf(env.utxo(env.feeAddr, 4, 2_000_000, cbH-99))

	batch, err := cbGenerate(env, cbStore(env, cbTip, required, bridge, immature, mature), cbH, oneTx(env, 1_000_000))
	require.NoError(t, err)
	require.True(t, spendsOutpoint(batch, opOf(required)))
	require.True(t, spendsOutpoint(batch, opOf(mature)), "the mature coinbase coin joins")
	require.False(t, spendsOutpoint(batch, opOf(immature)), "the larger immature one does not")
}

// AD-1305: batch 1 requires the oldest NON-coinbase fee coin, even when a mature coinbase coin is
// older; with only coinbase fee coins the fee pool is insufficient.
func TestBitcoinGenerate_Batch1RequiredFeeInputIsNeverCoinbase(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	bridge := env.utxo(env.bridgeAddr, 2, 5_000_000, 10)
	oldCoinbase := coinbaseOf(env.utxo(env.feeAddr, 1, 1_000_000, 5)) // oldest and mature
	regular := env.utxo(env.feeAddr, 3, 500_000, 50)

	batch, err := cbGenerate(env, cbStore(env, cbTip, bridge, oldCoinbase, regular), cbH, oneTx(env, 1_000_000))
	require.NoError(t, err)
	require.True(t, spendsOutpoint(batch, opOf(regular)))
	require.False(t, spendsOutpoint(batch, opOf(oldCoinbase)))

	_, err = cbGenerate(env, cbStore(env, cbTip, bridge, oldCoinbase), cbH, oneTx(env, 1_000_000))
	require.ErrorIs(t, err, txbuilder.ErrFeePoolInsufficient)
}

// AD-1305: two versions of batch 1, one built before a coinbase fee coin matures and one after, require
// the same input, so they conflict (otherwise both could confirm and pay out twice).
func TestBitcoinGenerate_Batch1VersionsAcrossCoinbaseMaturityConflict(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	bridge := env.utxo(env.bridgeAddr, 2, 5_000_000, 10)
	// older than the regular coin, immature at H = 300 (202 > 201), mature at H = 306 (202 <= 207)
	cb := coinbaseOf(env.utxo(env.feeAddr, 1, 1_000_000, 202))
	regular := env.utxo(env.feeAddr, 3, 500_000, 250)

	before, err := cbGenerate(env, cbStore(env, cbTip, bridge, cb, regular), cbH, oneTx(env, 1_000_000))
	require.NoError(t, err)

	after, err := cbGenerate(env, cbStore(env, cbTip+6, bridge, cb, regular), cbH+6, oneTx(env, 1_000_000))
	require.NoError(t, err)

	require.NotEqual(t, before.TxHash(), after.TxHash())
	require.True(t, spendsOutpoint(before, opOf(regular)))
	require.True(t, spendsOutpoint(after, opOf(regular)), "the same required input after the maturity")
}

// AD-1305: a consolidation does not merge an immature coinbase coin either.
func TestBitcoinGenerate_ConsolidationSkipsImmatureCoinbase(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t, func(c *bitcointx.BitcoinChainConfig) { c.MaxInputsPerBatch = 2 })
	fee := env.utxo(env.feeAddr, 1, 500_000, 10)
	immature := coinbaseOf(env.utxo(env.bridgeAddr, 2, 9_000_000, cbH-98))
	mature := coinbaseOf(env.utxo(env.bridgeAddr, 3, 1_000_000, 100))
	small := []btcTestUtxo{
		env.utxo(env.bridgeAddr, 4, 300_000, 10), env.utxo(env.bridgeAddr, 5, 300_000, 10), env.utxo(env.bridgeAddr, 6, 300_000, 10),
	}

	// 1,800,000 needs three coins of the usable ones: more than the cap of two
	store := cbStore(env, cbTip, append([]btcTestUtxo{fee, immature, mature}, small...)...)
	ops, _ := env.ops(0, store, btcFeeRef(cbH, 12_000), nil)

	data, err := ops.GenerateBatchTransaction(t.Context(), btcTestChainID, oneTx(env, 1_800_000), 1)
	require.NoError(t, err)
	require.Equal(t, eth.BatchTypeConsolidation, data.BatchType)

	batch := decodeRecord(t, data)
	require.False(t, spendsOutpoint(batch, opOf(immature)))
	require.True(t, spendsOutpoint(batch, opOf(mature)), "the mature coinbase coin is merged")
}

// AD-1305: skipped immature coinbase coins are logged (count and value) at debug level, only when there
// are some.
func TestBitcoinGetUtxos_LogsSkippedImmatureCoinbase(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	cb1 := coinbaseOf(env.utxo(env.bridgeAddr, 1, 1_000, cbH-98))
	cb2 := coinbaseOf(env.utxo(env.bridgeAddr, 2, 2_000, cbH))
	ops, _ := env.ops(0, cbStore(env, cbTip, cb1, cb2, env.utxo(env.bridgeAddr, 3, 5_000, 10)), btcFeeRef(cbH, 12_000), nil)

	buf := &logCapture{}
	ops.logger = hclog.New(&hclog.LoggerOptions{Output: buf, Level: hclog.Debug, DisableTime: true})

	got, _, err := ops.getUtxos(env.bridgeAddr, uint32(cbH))
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, 1, buf.count("immature coinbase UTXOs left out"))
	require.Contains(t, buf.String(), "count=2")
	require.Contains(t, buf.String(), "sats=3000")

	buf.Reset()

	_, _, err = ops.getUtxos(env.feeAddr, uint32(cbH))
	require.NoError(t, err)
	require.Zero(t, buf.count("immature"), "nothing skipped, nothing logged")
}
