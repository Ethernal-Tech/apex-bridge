package batcher

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// AD-1273: once this batcher built a record of batch 1, every later version of batch 1 spends the
// required fee input of that record. Blade keeps the votes of every version it was sent, so an earlier
// version could still reach a quorum: it must conflict with every later one, as for batch N > 1.
func TestBitcoinGenerate_Batch1PinsTheRequiredFeeInput(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	bridge := env.utxo(env.bridgeAddr, 2, 5_000_000, 10)
	older := env.utxo(env.feeAddr, 1, 500_000, 10)
	newer := env.utxo(env.feeAddr, 3, 500_000, 50)

	t.Run("AD-1273: F spent after the first version: the round is skipped", func(t *testing.T) {
		t.Parallel()

		ops, source := env.ops(0, cbStore(env, cbTip, bridge, older, newer), btcFeeRef(cbH, 12_000), nil)

		first, err := btcGenerate(ops, oneTx(env, 1_000_000), 1)
		require.NoError(t, err)
		require.True(t, spendsOutpoint(first, opOf(older)))

		// F is spent (not by a version of batch 1): the next oldest coin would give a version that
		// does not conflict with the first one
		later := cbStore(env, cbTip, bridge, newer)
		ops.db = later
		source.ref = btcFeeRef(cbH, 30_000)

		_, err = btcGenerate(ops, oneTx(env, 1_000_000), 1)
		require.ErrorIs(t, err, errBitcoinRequiredFeeInputMissing)

		// a batcher with no record of batch 1 picks the next oldest coin: the pin is what skips
		fresh, err := cbGenerate(env, later, cbH, oneTx(env, 1_000_000))
		require.NoError(t, err)
		require.True(t, spendsOutpoint(fresh, opOf(newer)))
	})

	t.Run("AD-1273: F still there, an older coin appears: the same F", func(t *testing.T) {
		t.Parallel()

		ops, source := env.ops(0, cbStore(env, cbTip, bridge, newer), btcFeeRef(cbH, 12_000), nil)

		first, err := btcGenerate(ops, oneTx(env, 1_000_000), 1)
		require.NoError(t, err)
		require.True(t, spendsOutpoint(first, opOf(newer)))

		// an older non-coinbase coin shows up in the view (a late-indexed top-up, for example)
		later := cbStore(env, cbTip, bridge, newer, older)
		ops.db = later
		source.ref = btcFeeRef(cbH, 30_000)

		second, err := btcGenerate(ops, oneTx(env, 1_000_000), 1)
		require.NoError(t, err)
		require.NotEqual(t, first.TxHash(), second.TxHash(), "another version of batch 1")
		require.True(t, spendsOutpoint(second, opOf(newer)), "the same required input, so the versions conflict")

		// a batcher with no record of batch 1 picks the older coin
		fresh, err := cbGenerate(env, later, cbH, oneTx(env, 1_000_000))
		require.NoError(t, err)
		require.True(t, spendsOutpoint(fresh, opOf(older)))
		require.False(t, spendsOutpoint(fresh, opOf(newer)))
	})

	t.Run("AD-1273: the record of batch 1 pins nothing for batch 2", func(t *testing.T) {
		t.Parallel()

		ops, _ := env.ops(0, cbStore(env, cbTip, bridge, older, newer), btcFeeRef(cbH, 12_000), nil)

		_, err := btcGenerate(ops, oneTx(env, 1_000_000), 1)
		require.NoError(t, err)
		require.NotNil(t, ops.pinnedFeeInput(1))
		require.Nil(t, ops.pinnedFeeInput(2))
	})
}
