package batcher

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/batcher/core"
	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestBitcoinGenerate_TwoValidatorsBuildIdenticalBatches(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	store := env.newStore(btcActiveTip)
	txs := env.simpleTxs()

	opsA, _ := env.ops(0, store, btcFeeRef(60, 12_000), nil)
	// another validator: its own wallet, its own store with the coins in another order
	opsB, _ := env.ops(1, store.clone(), btcFeeRef(60, 12_000), nil)

	a, b := mustGenerate(t, opsA, txs, 1), mustGenerate(t, opsB, txs, 1)

	require.Equal(t, a.TxRaw, b.TxRaw, "records are compared byte for byte on Blade")
	require.Equal(t, a.TxHash, b.TxHash)
	require.Equal(t, eth.BatchTypeNormal, a.BatchType)
	require.True(t, a.IsPaymentSignNeeded)
	require.False(t, a.IsStakeSignNeeded)

	// and again from scratch: nothing (clock, randomness, map order) enters the record
	for range 3 {
		again, _ := env.ops(2, store.clone(), btcFeeRef(60, 12_000), nil)
		require.Equal(t, a.TxRaw, mustGenerate(t, again, txs, 1).TxRaw)
	}

	batch := decodeRecord(t, a)
	require.Equal(t, a.TxHash, batch.TxHash().String())
	require.NotNil(t, batch.Cancel, "every batch carries its pre-signed cancel")
	require.EqualValues(t, btcwallet.BatchTxVersion, batch.Tx.Version)
	require.Equal(t, btcTestH, batch.Tx.LockTime)
}

func TestBitcoinGenerate_ReceiversOrderDoesNotMatter(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	store := env.newStore(btcActiveTip)
	txs := env.simpleTxs()
	reversed := []eth.ConfirmedTransaction{txs[1], txs[0]}

	opsA, _ := env.ops(0, store, btcFeeRef(60, 12_000), nil)
	opsB, _ := env.ops(1, store.clone(), btcFeeRef(60, 12_000), nil)

	require.Equal(t, mustGenerate(t, opsA, txs, 1).TxRaw, mustGenerate(t, opsB, reversed, 1).TxRaw)
}

// settle records tx as confirmed at the height in the store: its inputs are spent, its outputs to
// the bridging and the fee address become UTXOs.
func (e *btcEnv) settle(store *fakeBtcStore, tx *wire.MsgTx, height int64) {
	spends := make([]wire.OutPoint, 0, len(tx.TxIn))
	scripts := make([][]byte, 0, len(tx.TxOut))
	values := make([]int64, 0, len(tx.TxOut))

	for _, in := range tx.TxIn {
		spends = append(spends, in.PreviousOutPoint)

		for i := range store.utxos {
			if u := &store.utxos[i]; u.txid == in.PreviousOutPoint.Hash && u.vout == in.PreviousOutPoint.Index {
				u.spent = height
			}
		}
	}

	for i, out := range tx.TxOut {
		scripts = append(scripts, out.PkScript)
		values = append(values, out.Value)

		switch {
		case bytes.Equal(out.PkScript, e.scripts.Bridge.PkScript()):
			store.utxos = append(store.utxos, btcTestUtxo{addr: e.bridgeAddr, txid: tx.TxHash(), vout: uint32(i),
				value: out.Value, height: height})
		case bytes.Equal(out.PkScript, e.scripts.Fee.PkScript()):
			store.utxos = append(store.utxos, btcTestUtxo{addr: e.feeAddr, txid: tx.TxHash(), vout: uint32(i),
				value: out.Value, height: height})
		}
	}

	store.addTx(tx.TxHash(), height, spends, scripts, values)

	// the node reports the output every input spends: the scripts of the fee and the bridging coins
	added := store.txs[tx.TxHash()]
	for i, in := range added.Inputs {
		for _, u := range store.utxos {
			if u.txid != in.TxID || u.vout != in.Vout {
				continue
			}

			script := e.scripts.Bridge.PkScript()
			if u.addr == e.feeAddr {
				script = e.scripts.Fee.PkScript()
			}

			added.Inputs[i].Prevout = &indexer.TxOutput{Value: u.value, PkScript: script}
		}
	}
}

// settledPrevious builds batch 1, settles it (its b, or its cancel) at the height and returns the
// store after it with the bridge's view of it.
func settledPrevious(t *testing.T, env *btcEnv, settleHeight int64, settleCancel bool,
) (*fakeBtcStore, *eth.ConfirmedBatch, *btcwallet.Batch) {
	t.Helper()

	store := env.newStore(btcActiveTip)
	ops, _ := env.ops(0, store.clone(), btcFeeRef(60, 12_000), nil)
	first := mustGenerate(t, ops, env.simpleTxs(), 1)
	b := decodeRecord(t, first)

	settled := b.Tx
	if settleCancel {
		settled = b.Cancel
	}

	env.settle(store, settled, settleHeight)

	return store, &eth.ConfirmedBatch{ID: 1, RawTransaction: first.TxRaw}, b
}

func TestBitcoinGenerate_ReferenceHeightNeverBelowPreviousBatch(t *testing.T) {
	t.Parallel()

	for name, settleCancel := range map[string]bool{"batch confirmed": false, "cancel confirmed": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			env := newBtcEnv(t)
			// the tip rounds down to 60, but the previous batch settled at 61: its change is only in the
			// UTXO set as of 61
			store, prev, first := settledPrevious(t, env, 61, settleCancel)

			ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), prev)
			txs := []eth.ConfirmedTransaction{
				btcTx(3, common.BridgingConfirmedTxType, btcRecv(env.receiverAddr(3), 700_000)),
			}

			if settleCancel {
				// the cancel only returns the fee input: the bridging coins are all still there
				txs = env.simpleTxs()
			}

			data := mustGenerate(t, ops, txs, 2)
			next := decodeRecord(t, data)

			require.Equal(t, uint32(61), next.Tx.LockTime, "H is the settling height, not the rounded tip")
			require.NotEmpty(t, store.utxoCalls)

			// the last two reads are the coin selection (bridging and fee address); the ones before are the
			// lookup of the transaction that settled the previous batch
			calls := store.utxoCalls
			require.GreaterOrEqual(t, len(calls), 2)
			require.EqualValues(t, 61, calls[len(calls)-1])
			require.EqualValues(t, 61, calls[len(calls)-2])

			if !settleCancel {
				// the first batch spent coins that must not be spent again
				for _, in := range next.Tx.TxIn {
					for _, old := range first.Tx.TxIn {
						require.NotEqual(t, old.PreviousOutPoint, in.PreviousOutPoint)
					}
				}
			}
		})
	}
}

func TestBitcoinGenerate_PreviousBatchChecks(t *testing.T) {
	t.Parallel()

	t.Run("the previous batch is not settled yet", func(t *testing.T) {
		t.Parallel()

		env := newBtcEnv(t)
		store, prev, _ := settledPrevious(t, env, 61, false)
		// undo the settlement: its fee input is unspent again
		for i := range store.utxos {
			store.utxos[i].spent = 0
		}

		ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), prev)
		_, err := ops.GenerateBatchTransaction(context.Background(), btcTestChainID, env.simpleTxs(), 2)
		require.ErrorIs(t, err, errBitcoinPreviousBatchNotIndexed)
	})

	t.Run("the last confirmed batch is not the predecessor", func(t *testing.T) {
		t.Parallel()

		env := newBtcEnv(t)
		store, prev, _ := settledPrevious(t, env, 61, false)

		ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), prev)
		_, err := ops.GenerateBatchTransaction(context.Background(), btcTestChainID, env.simpleTxs(), 7)
		require.ErrorIs(t, err, errBitcoinPreviousBatchIDMismatch)
		require.ErrorContains(t, err, "the last confirmed batch is 1, expected 6")
	})

	t.Run("a later batch without a predecessor", func(t *testing.T) {
		t.Parallel()

		env := newBtcEnv(t)
		ops, _ := env.ops(0, env.newStore(btcActiveTip), btcFeeRef(60, 12_000), nil)
		_, err := ops.GenerateBatchTransaction(context.Background(), btcTestChainID, env.simpleTxs(), 3)
		require.ErrorIs(t, err, errBitcoinPreviousBatchIDMismatch)
		require.ErrorContains(t, err, "no confirmed predecessor")
	})
}

func TestBitcoinGenerate_NoBatchPeriod(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	txs := env.simpleTxs()

	// confirmed tips that differ by one block and both lie inside the no-batch window (offsets 0
	// and 5 of a window of 6): neither validator builds anything and neither touches the UTXO set
	for _, tips := range [][2]int64{{66, 65}, {60, 59}, {61 + 5, 61 + 4 + 1}} {
		a := env.newStore(tips[0])
		b := env.newStore(tips[1])
		opsA, feeA := env.ops(0, a, btcFeeRef(60, 12_000), nil)
		opsB, feeB := env.ops(1, b, btcFeeRef(60, 12_000), nil)

		for _, c := range []struct {
			ops   *BitcoinChainOperations
			store *fakeBtcStore
			fee   *fakeBtcFeeSource
		}{{opsA, a, feeA}, {opsB, b, feeB}} {
			_, err := c.ops.GenerateBatchTransaction(context.Background(), btcTestChainID, txs, 1)
			require.ErrorIs(t, err, errNonActiveBatchPeriod, "tip %d", c.store.tip)
			require.Empty(t, c.store.utxoCalls, "no UTXO is read in the no-batch period")
			require.Zero(t, c.fee.calls.Load())
		}
	}

	// outside it, tips one block apart build the very same batch
	for tip := int64(61); tip <= 63; tip++ {
		opsA, _ := env.ops(0, env.newStore(tip), btcFeeRef(60, 12_000), nil)
		opsB, _ := env.ops(1, env.newStore(tip+1), btcFeeRef(60, 12_000), nil)

		require.Equal(t, mustGenerate(t, opsA, txs, 1).TxRaw, mustGenerate(t, opsB, txs, 1).TxRaw, "tip %d", tip)
	}
}

func TestBitcoinGenerate_FeeHeightNeverFeedsUtxoSelection(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	txs := env.simpleTxs()

	// a big coin that confirmed above H (but below the confirmed tip) and a head height far above
	// everything: neither may influence which coins are spent
	store := env.newStore(btcActiveTip)
	store.utxos = append(store.utxos, env.utxo(env.bridgeAddr, 50, 5_000_000, 61))

	low, high := store, store.clone()
	opsLow, _ := env.ops(0, low, btcFeeRef(60, 12_000), nil)
	opsHigh, _ := env.ops(1, high, btcFeeRef(66, 40_000), nil)

	a, b := mustGenerate(t, opsLow, txs, 1), mustGenerate(t, opsHigh, txs, 1)
	batchA, batchB := decodeRecord(t, a), decodeRecord(t, b)

	for _, calls := range [][]int64{low.utxoCalls, high.utxoCalls} {
		for _, h := range calls {
			require.EqualValues(t, btcTestH, h, "the UTXO set is read as of H, never as of H_fee")
		}
	}

	require.Equal(t, inputPoints(batchA), inputPoints(batchB), "same coins whatever the head says")

	for _, in := range batchA.Tx.TxIn {
		require.NotEqual(t, env.utxo(env.bridgeAddr, 50, 0, 0).txid, in.PreviousOutPoint.Hash,
			"a coin above H is not spent")
	}

	// only the fee differs, and the cancel's lock time follows the head height
	feeA, _, err := txbuilder.Fees(batchA)
	require.NoError(t, err)

	feeB, _, err := txbuilder.Fees(batchB)
	require.NoError(t, err)
	require.Greater(t, feeB, feeA)
	require.Equal(t, uint32(60+1+6), batchA.Cancel.LockTime)
	require.Equal(t, uint32(66+1+6), batchB.Cancel.LockTime)
	require.Equal(t, btcTestH, batchA.Tx.LockTime)
	require.Equal(t, btcTestH, batchB.Tx.LockTime)
}

func inputPoints(b *btcwallet.Batch) []wire.OutPoint {
	points := make([]wire.OutPoint, 0, len(b.Tx.TxIn))

	for _, in := range b.Tx.TxIn {
		points = append(points, in.PreviousOutPoint)
	}

	return points
}

func TestBitcoinGenerate_OnlyCurrentAddressesAreSpent(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	store := env.newStore(btcActiveTip)
	// an old bridging address (before a validator set update) and a stranger hold coins too
	other := newBtcEnv(t)
	store.utxos = append(store.utxos,
		other.utxo(other.bridgeAddr, 1, 9_000_000, 10), other.utxo(other.feeAddr, 2, 9_000_000, 10))

	ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), nil)
	batch := decodeRecord(t, mustGenerate(t, ops, env.simpleTxs(), 1))

	for _, in := range batch.Tx.TxIn {
		require.NotEqual(t, other.utxo(other.bridgeAddr, 1, 0, 0).txid, in.PreviousOutPoint.Hash)
		require.NotEqual(t, other.utxo(other.feeAddr, 2, 0, 0).txid, in.PreviousOutPoint.Hash)
	}

	// the scripts of the record are the ones derived from the on-chain keys
	require.Equal(t, env.scripts.Bridge.PkScript(), batch.Bridge.PkScript())
	require.Equal(t, env.scripts.Fee.PkScript(), batch.Fee.PkScript())
}

func TestBitcoinGenerate_FeeBlockMustBeOnBestChain(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	store := env.newStore(btcActiveTip)

	ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), nil)
	ops.chain = &fakeBtcChain{hashes: map[int64]chainhash.Hash{60: chainhash.HashH([]byte("orphan"))}}

	_, err := ops.GenerateBatchTransaction(context.Background(), btcTestChainID, env.simpleTxs(), 1)
	require.ErrorIs(t, err, errBitcoinFeeBlockNotOnBestChain)
}

func TestBitcoinGenerate_FeeSourceErrors(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)

	t.Run("non active fee period is a no-batch period", func(t *testing.T) {
		t.Parallel()

		ops, source := env.ops(0, env.newStore(btcActiveTip), nil, nil)
		source.err = fmt.Errorf("%w: tip 62", indexer.ErrNonActiveFeePeriod)

		_, err := ops.GenerateBatchTransaction(context.Background(), btcTestChainID, env.simpleTxs(), 1)
		require.ErrorIs(t, err, errNonActiveBatchPeriod)
	})

	t.Run("a stale fee tip builds nothing", func(t *testing.T) {
		t.Parallel()

		store := env.newStore(btcActiveTip)
		ops, source := env.ops(0, store, nil, nil)
		source.err = indexer.ErrFeeTipStale

		_, err := ops.GenerateBatchTransaction(context.Background(), btcTestChainID, env.simpleTxs(), 1)
		require.ErrorIs(t, err, indexer.ErrFeeTipStale)
	})
}

func TestBitcoinGenerate_TrucInputCapAndConsolidation(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	store := env.newStore(btcActiveTip)
	store.utxos = nil

	// 150 small coins: a payout of 1,000,000 sat needs ~100 of them, more than one TRUC batch holds
	// (10,000 vB, 133.5 vB per input at 3-of-4)
	for i := range 150 {
		store.utxos = append(store.utxos, env.utxo(env.bridgeAddr, i, 10_000+int64(i)*10, 10))
	}

	store.utxos = append(store.utxos, env.utxo(env.feeAddr, 1000, 500_000, 10))

	ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), nil)
	txs := []eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType, btcRecv(env.receiverAddr(1), 1_000_000))}

	data := mustGenerate(t, ops, txs, 1)
	batch := decodeRecord(t, data)

	require.Equal(t, eth.BatchTypeConsolidation, data.BatchType)
	require.True(t, data.IsConsolidation())

	bridging := countGroup(batch, btcwallet.GroupBridging)
	require.GreaterOrEqual(t, bridging, 2)
	require.LessOrEqual(t, bridging, txbuilder.MaxInputsPerBatch(2, env.scripts.Bridge))

	vsize, cancelVSize, err := batch.SignedVSize()
	require.NoError(t, err)
	require.LessOrEqual(t, vsize, 10_000, "TRUC limit")
	require.LessOrEqual(t, cancelVSize, 10_000)

	// the largest coins are merged, into one output that holds exactly their sum: nothing leaves the
	// bridging address
	var sumIn int64

	for i, g := range batch.Groups {
		if g == btcwallet.GroupBridging {
			sumIn += batch.Amounts[i]
		}
	}

	require.Equal(t, env.scripts.Bridge.PkScript(), batch.Tx.TxOut[0].PkScript)
	require.Equal(t, sumIn, batch.Tx.TxOut[0].Value)
	require.Equal(t, int64(10_000+149*10), maxAmount(batch), "the largest coin is among the merged ones")
	require.NoError(t, validateBatchGroups(batch))

	// consolidations are deterministic too
	other, _ := env.ops(1, store.clone(), btcFeeRef(60, 12_000), nil)
	require.Equal(t, data.TxRaw, mustGenerate(t, other, txs, 1).TxRaw)
}

func maxAmount(b *btcwallet.Batch) int64 {
	var m int64

	for i, g := range b.Groups {
		if g == btcwallet.GroupBridging {
			m = max(m, b.Amounts[i])
		}
	}

	return m
}

func TestBitcoinGenerate_ConfiguredInputCapAndConsolidation(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t, func(c *bitcointx.BitcoinChainConfig) { c.MaxInputsPerBatch = 5 })
	store := env.newStore(btcActiveTip)
	store.utxos = nil

	for i := range 12 {
		store.utxos = append(store.utxos, env.utxo(env.bridgeAddr, i, 100_000, 10))
	}

	store.utxos = append(store.utxos, env.utxo(env.feeAddr, 1000, 500_000, 10))

	ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), nil)

	// 3 coins are enough: a normal batch within the cap
	small := []eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType, btcRecv(env.receiverAddr(1), 250_000))}
	data := mustGenerate(t, ops, small, 1)
	require.Equal(t, eth.BatchTypeNormal, data.BatchType)
	require.LessOrEqual(t, countGroup(decodeRecord(t, data), btcwallet.GroupBridging), 5)

	// 8 coins are needed: more than the cap, so the coins are consolidated, 5 of them
	big := []eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType, btcRecv(env.receiverAddr(1), 750_000))}
	data = mustGenerate(t, ops, big, 1)
	require.Equal(t, eth.BatchTypeConsolidation, data.BatchType)
	require.Equal(t, 5, countGroup(decodeRecord(t, data), btcwallet.GroupBridging))
}

// TestBitcoinGenerate_MaxFeeUtxoCountAtConfigMaximum (AD-1273 regression) checks that the largest
// maxFeeUtxoCount the config accepts still builds: every batch adds one required fee input, and the
// library refuses required plus further fee inputs above wallet.MaxWitnessSignatures / 2
// (ErrInvalidParams).
func TestBitcoinGenerate_MaxFeeUtxoCountAtConfigMaximum(t *testing.T) {
	t.Parallel()

	atMax := func(c *bitcointx.BitcoinChainConfig) { c.MaxFeeUtxoCount = bitcointx.MaxFeeUtxoCount }

	t.Run("payout", func(t *testing.T) {
		t.Parallel()

		env := newBtcEnv(t, atMax)
		ops, _ := env.ops(0, env.newStore(btcActiveTip), btcFeeRef(60, 12_000), nil)

		data := mustGenerate(t, ops, env.simpleTxs(), 1)
		require.Equal(t, eth.BatchTypeNormal, data.BatchType)
	})

	t.Run("payout with fee top-ups", func(t *testing.T) {
		t.Parallel()

		env := newBtcEnv(t, atMax)
		store := env.newStore(btcActiveTip)
		store.utxos = store.utxos[:5] // bridging coins only

		// small fee coins: the batch needs several of them
		for i := range 60 {
			store.utxos = append(store.utxos, env.utxo(env.feeAddr, 100+i, 3_000, 10))
		}

		ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), nil)
		batch := decodeRecord(t, mustGenerate(t, ops, env.simpleTxs(), 1))

		fee := countGroup(batch, btcwallet.GroupFee)
		require.Greater(t, fee, 1)
		require.LessOrEqual(t, fee, btcwallet.MaxWitnessSignatures/2)
	})

	t.Run("consolidation", func(t *testing.T) {
		t.Parallel()

		env := newBtcEnv(t, func(c *bitcointx.BitcoinChainConfig) {
			atMax(c)
			c.MaxInputsPerBatch = 5
		})
		store := env.newStore(btcActiveTip)
		store.utxos = nil

		for i := range 12 {
			store.utxos = append(store.utxos, env.utxo(env.bridgeAddr, i, 100_000, 10))
		}

		store.utxos = append(store.utxos, env.utxo(env.feeAddr, 1000, 500_000, 10))

		ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), nil)
		txs := []eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType, btcRecv(env.receiverAddr(1), 750_000))}

		data := mustGenerate(t, ops, txs, 1)
		require.Equal(t, eth.BatchTypeConsolidation, data.BatchType)
	})
}

func TestBitcoinGenerate_NothingToConsolidate(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t, func(c *bitcointx.BitcoinChainConfig) { c.MaxInputsPerBatch = 1 })
	store := env.newStore(btcActiveTip)
	ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), nil)

	// a cap of one input: the payout needs two coins and a consolidation merges nothing
	txs := []eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType, btcRecv(env.receiverAddr(1), 300_000))}
	_, err := ops.GenerateBatchTransaction(context.Background(), btcTestChainID, txs, 1)
	require.ErrorIs(t, err, txbuilder.ErrNothingToConsolidate)
}

func TestBitcoinGenerate_NetworkFeeOnlyFromFeeInputs(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	store := env.newStore(btcActiveTip)
	ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), nil)

	txs := []eth.ConfirmedTransaction{
		btcTx(1, common.BridgingConfirmedTxType, btcRecv(env.receiverAddr(1), 150_000), btcRecv(common.EthZeroAddr, 2_000)),
		btcTx(2, common.RefundConfirmedTxType, btcRecv(env.receiverAddr(2), 80_000)),
	}

	batch := decodeRecord(t, mustGenerate(t, ops, txs, 1))

	var bridgingIn, feeIn int64

	for i, g := range batch.Groups {
		if g == btcwallet.GroupBridging {
			bridgingIn += batch.Amounts[i]
		} else {
			feeIn += batch.Amounts[i]
		}
	}

	var receivers, bridgingChange, feeChange int64

	for _, out := range batch.Tx.TxOut {
		switch {
		case bytes.Equal(out.PkScript, env.scripts.Bridge.PkScript()):
			bridgingChange = out.Value
		case bytes.Equal(out.PkScript, env.scripts.Fee.PkScript()):
			feeChange = out.Value
		case bytes.Equal(out.PkScript, txbuilder.AnchorScript()) || txbuilder.IsOpReturn(out.PkScript):
			if txbuilder.IsOpReturn(out.PkScript) {
				continue
			}
		default:
			receivers += out.Value
		}
	}

	// refund: the user gets 80,000 less the 1,000 sat minimum fee; the fee amounts go to the fee address
	require.Equal(t, int64(150_000+80_000-1_000), receivers)

	feeReceivers := int64(2_000 + 1_000)

	// the bridging address loses exactly the receivers and the fee amounts: ChainTokens stays exact
	require.Equal(t, receivers+feeReceivers, bridgingIn-bridgingChange)

	// the network fee is paid by the fee address alone
	fee, cancelFee, err := txbuilder.Fees(batch)
	require.NoError(t, err)
	require.Positive(t, fee)
	require.Greater(t, cancelFee, fee, "the cancel outbids the batch")
	require.Equal(t, fee, feeIn+feeReceivers-feeChange-txbuilder.AnchorValue)
}

func TestBitcoinGenerate_FeeMatchesExactVSize(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	store := env.newStore(btcActiveTip)

	const rate = int64(12_345) // sat/kvB

	ops, _ := env.ops(0, store, btcFeeRef(60, rate), nil)
	data := mustGenerate(t, ops, env.simpleTxs(), 1)
	batch := decodeRecord(t, data)

	// the signed transaction, assembled from real witnesses of k validators
	witnesses := make([]*btcwallet.BitcoinKeyWitness, 0, 6)

	for i := range 3 {
		payment, fee, err := btcwallet.CreateTxWitness(batch, env.wallets[i])
		require.NoError(t, err)

		witnesses = append(witnesses, payment, fee)
	}

	signed, err := btcwallet.AssembleTxWitnesses(batch, witnesses)
	require.NoError(t, err)

	weight := signed.SerializeSizeStripped()*3 + signed.SerializeSize()
	realVSize := int64((weight + 3) / 4)

	fee, _, err := txbuilder.Fees(batch)
	require.NoError(t, err)

	// 1.20 x the base rate, rounded up, on the real size of the signed transaction
	require.Equal(t, (realVSize*rate*120+99_999)/100_000, fee)

	predicted, _, err := batch.SignedVSize()
	require.NoError(t, err)
	require.EqualValues(t, realVSize, predicted)
}

func TestBitcoinGenerate_FeePool(t *testing.T) {
	t.Parallel()

	t.Run("waits and alerts when the fee address cannot pay", func(t *testing.T) {
		t.Parallel()

		env := newBtcEnv(t)
		store := env.newStore(btcActiveTip)

		for i := range store.utxos {
			if store.utxos[i].addr == env.feeAddr {
				store.utxos[i].value = 1_000 // below the fee of the batch and its cancel
			}
		}

		ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), nil)
		_, err := ops.GenerateBatchTransaction(context.Background(), btcTestChainID, env.simpleTxs(), 1)
		require.ErrorIs(t, err, errBitcoinFeePoolInsufficient)
		require.ErrorIs(t, err, txbuilder.ErrFeePoolInsufficient)
	})

	t.Run("no fee UTXO at all", func(t *testing.T) {
		t.Parallel()

		env := newBtcEnv(t)
		store := env.newStore(btcActiveTip)
		store.utxos = store.utxos[:5] // bridging coins only

		ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), nil)
		_, err := ops.GenerateBatchTransaction(context.Background(), btcTestChainID, env.simpleTxs(), 1)
		require.ErrorIs(t, err, errBitcoinFeePoolInsufficient)
	})

	t.Run("a second fee input pays when the configuration allows it", func(t *testing.T) {
		t.Parallel()

		env := newBtcEnv(t, func(c *bitcointx.BitcoinChainConfig) { c.MaxFeeUtxoCount = 2 })
		store := env.newStore(btcActiveTip)
		store.utxos = store.utxos[:5]
		store.utxos = append(store.utxos, env.utxo(env.feeAddr, 1, 8_000, 5), env.utxo(env.feeAddr, 2, 7_500, 10))

		ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), nil)
		batch := decodeRecord(t, mustGenerate(t, ops, env.simpleTxs(), 1))
		require.Equal(t, 2, countGroup(batch, btcwallet.GroupFee))
		require.Len(t, batch.Cancel.TxIn, 2, "the cancel spends every fee input of the batch")
	})
}

func TestBitcoinGenerate_BridgingChangeDustIsNotRetried(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	store := env.newStore(btcActiveTip)
	store.utxos = []btcTestUtxo{
		env.utxo(env.bridgeAddr, 1, 100_000, 10),
		env.utxo(env.feeAddr, 2, 100_000, 10),
	}

	ops, _ := env.ops(0, store, btcFeeRef(60, 12_000), nil)

	// 99,900 of 100,000: a remainder of 100 sat, below dust, and nothing else to add
	txs := []eth.ConfirmedTransaction{btcTx(1, common.BridgingConfirmedTxType, btcRecv(env.receiverAddr(1), 99_900))}
	_, err := ops.GenerateBatchTransaction(context.Background(), btcTestChainID, txs, 1)
	require.ErrorIs(t, err, txbuilder.ErrBridgingChangeDust)
	require.ErrorContains(t, err, "new UTXOs")
}

func TestBitcoinGenerate_Receivers(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	ops, _ := env.ops(0, env.newStore(btcActiveTip), btcFeeRef(60, 12_000), nil)

	gen := func(txs ...eth.ConfirmedTransaction) error {
		_, err := ops.GenerateBatchTransaction(context.Background(), btcTestChainID, txs, 1)

		return err
	}

	t.Run("a wrapped amount cannot be paid on Bitcoin", func(t *testing.T) {
		t.Parallel()

		r := btcRecv(env.receiverAddr(1), 100_000)
		r.AmountWrapped = big.NewInt(1)

		require.ErrorContains(t, gen(btcTx(1, common.BridgingConfirmedTxType, r)), "BTC only")
	})

	t.Run("an amount that is not whole sats", func(t *testing.T) {
		t.Parallel()

		r := btcRecv(env.receiverAddr(1), 100_000)
		r.Amount = new(big.Int).Add(r.Amount, big.NewInt(1))

		require.ErrorIs(t, gen(btcTx(1, common.BridgingConfirmedTxType, r)), common.ErrWeiNotWholeSats)
	})

	t.Run("an address of another network", func(t *testing.T) {
		t.Parallel()

		err := gen(btcTx(1, common.BridgingConfirmedTxType,
			btcRecv("bc1qar0srrr7xfkvy5l643lydnw9re59gtzzwf5mdq", 100_000)))
		require.ErrorContains(t, err, "invalid bitcoin address")
	})

	t.Run("a refund that does not cover the minimum fee", func(t *testing.T) {
		t.Parallel()

		require.ErrorContains(t, gen(btcTx(1, common.RefundConfirmedTxType, btcRecv(env.receiverAddr(1), 1_000))),
			"minimum fee")
	})

	t.Run("a receiver below dust", func(t *testing.T) {
		t.Parallel()

		require.ErrorIs(t, gen(btcTx(1, common.BridgingConfirmedTxType, btcRecv(env.receiverAddr(1), 100))),
			txbuilder.ErrDustOutput)
	})

	t.Run("nothing to pay", func(t *testing.T) {
		t.Parallel()

		require.ErrorContains(t, gen(btcTx(1, common.BridgingConfirmedTxType, btcRecv(common.EthZeroAddr, 5_000))),
			"pay no receiver")
	})

	t.Run("two payouts to one address are one output", func(t *testing.T) {
		t.Parallel()

		addr := env.receiverAddr(9)
		batch := decodeRecord(t, mustGenerate(t, ops, []eth.ConfirmedTransaction{
			btcTx(1, common.BridgingConfirmedTxType, btcRecv(addr, 50_000)),
			btcTx(2, common.BridgingConfirmedTxType, btcRecv(addr, 60_000)),
		}, 1))

		var found int

		for _, out := range batch.Tx.TxOut {
			if out.Value == 110_000 {
				found++
			}
		}

		require.Equal(t, 1, found)
	})
}

func TestBitcoinSign(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	store := env.newStore(btcActiveTip)
	opsOf := func(i int) (*BitcoinChainOperations, *core.GeneratedBatchTxData) {
		ops, _ := env.ops(i, store, btcFeeRef(60, 12_000), nil)

		return ops, mustGenerate(t, ops, env.simpleTxs(), 1)
	}

	_, data := opsOf(0)

	batch := decodeRecord(t, data)

	witnesses := make([]*btcwallet.BitcoinKeyWitness, 0, 2*len(env.wallets))

	for i, w := range env.wallets {
		ops, _ := opsOf(i)

		sigs, err := ops.SignBatchTransaction(data)
		require.NoError(t, err)
		require.Empty(t, sigs.MultsigStake, "no stake key on Bitcoin")
		require.NotEmpty(t, sigs.Multisig)
		require.NotEmpty(t, sigs.Fee)

		// both witnesses verify against the registered keys, as the precompile does
		require.NoError(t, btcwallet.VerifyBatchWitness(data.TxRaw, sigs.Multisig, w.MultiSig.PublicKey()))
		require.NoError(t, btcwallet.VerifyBatchWitness(data.TxRaw, sigs.Fee, w.Fee.PublicKey()))
		// a key does not sign for the other address
		require.Error(t, btcwallet.VerifyBatchWitness(data.TxRaw, sigs.Multisig, w.Fee.PublicKey()))

		payment, err := btcwallet.DecodeBitcoinKeyWitness(sigs.Multisig)
		require.NoError(t, err)
		require.Len(t, payment.Signatures, countGroup(batch, btcwallet.GroupBridging), "payment key: bridging inputs only")

		fee, err := btcwallet.DecodeBitcoinKeyWitness(sigs.Fee)
		require.NoError(t, err)
		// fee key: the fee inputs of b and of cancel_b
		require.Len(t, fee.Signatures, countGroup(batch, btcwallet.GroupFee)+len(batch.Cancel.TxIn))

		witnesses = append(witnesses, payment, fee)
	}

	// quorum of validators: b and cancel_b assemble into fully signed transactions
	signed, err := btcwallet.AssembleTxWitnesses(batch, witnesses)
	require.NoError(t, err)
	require.NotNil(t, signed)

	cancel, err := btcwallet.AssembleCancelWitnesses(batch, witnesses)
	require.NoError(t, err)
	require.NotNil(t, cancel)

	t.Run("refuses a record that is not the batch it was built for", func(t *testing.T) {
		t.Parallel()

		ops, _ := opsOf(0)

		tampered := *data
		tampered.TxRaw = append(append([]byte{}, data.TxRaw...), 0)

		_, err := ops.SignBatchTransaction(&tampered)
		require.Error(t, err)

		wrongHash := *data
		wrongHash.TxHash = chainhash.HashH([]byte("x")).String()

		_, err = ops.SignBatchTransaction(&wrongHash)
		require.ErrorContains(t, err, "does not match the record")
	})

	t.Run("a validator whose keys are not in the batch cannot sign", func(t *testing.T) {
		t.Parallel()

		// the stranger's own batch (its keys are in no script of the record) cannot be signed with the
		// wallet of a validator that is not in the set: sign the record of env with a foreign wallet
		stranger := newBtcEnv(t)
		ops, _ := opsOf(0)
		ops.wallet = stranger.wallets[0]

		_, err := ops.SignBatchTransaction(data)
		require.ErrorIs(t, err, btcwallet.ErrKeyNotInScript)
	})
}

func TestValidateBatchGroups(t *testing.T) {
	t.Parallel()

	require.ErrorContains(t, validateBatchGroups(&btcwallet.Batch{Groups: []btcwallet.InputGroup{btcwallet.GroupFee}}),
		"no bridging input")
	require.ErrorContains(t, validateBatchGroups(&btcwallet.Batch{Groups: []btcwallet.InputGroup{btcwallet.GroupBridging}}),
		"no fee input")
	require.NoError(t, validateBatchGroups(&btcwallet.Batch{
		Groups: []btcwallet.InputGroup{btcwallet.GroupBridging, btcwallet.GroupFee}}))
}

func TestBitcoinIsSynchronized(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)

	check := func(indexerHeight int64, observed *big.Int, bridgeErr error) (bool, error) {
		bridge := &eth.BridgeSmartContractMock{}
		bridge.On("GetLastObservedBlock", mock.Anything, btcTestChainID).
			Return(eth.CardanoBlock{BlockSlot: observed}, bridgeErr)

		ops, _ := env.opsWithBridge(0, env.newStore(indexerHeight), nil, bridge)

		return ops.IsSynchronized(context.Background(), bridge, btcTestChainID)
	}

	ok, err := check(100, big.NewInt(100), nil)
	require.NoError(t, err)
	require.True(t, ok, "indexer height at the observed height")

	ok, err = check(100, big.NewInt(99), nil)
	require.NoError(t, err)
	require.True(t, ok)

	ok, err = check(100, big.NewInt(101), nil)
	require.NoError(t, err)
	require.False(t, ok, "the indexer is behind what Blade observed")

	_, err = check(100, big.NewInt(1), errors.New("rpc down"))
	require.ErrorContains(t, err, "rpc down")

	_, err = check(100, nil, nil)
	require.Error(t, err)
}

func TestBitcoinSubmit(t *testing.T) {
	t.Parallel()

	env := newBtcEnv(t)
	bridge := &eth.BridgeSmartContractMock{}
	ops, _ := env.opsWithBridge(0, env.newStore(btcActiveTip), nil, bridge)

	batch := eth.SignedBatch{Id: 4, RawTransaction: []byte{1}}

	bridge.On("SubmitSignedBatchBitcoin", mock.Anything, batch, mock.Anything).Return(nil).Once()
	require.NoError(t, ops.Submit(context.Background(), bridge, batch))

	bridge.On("SubmitSignedBatchBitcoin", mock.Anything, batch, mock.Anything).Return(errors.New("boom")).Once()
	require.ErrorContains(t, ops.Submit(context.Background(), bridge, batch), "boom")

	bridge.AssertNotCalled(t, "SubmitSignedBatch", mock.Anything, mock.Anything, mock.Anything)
}
