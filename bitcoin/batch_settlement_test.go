package bitcointx

import (
	"testing"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// hashWith is a hash with one byte set: index 0 is the least significant byte as stored, 31 the first byte
// of the txid as displayed (the order that decides).
func hashWith(index int, value byte) chainhash.Hash {
	var h chainhash.Hash

	h[index] = value

	return h
}

func op(h chainhash.Hash, vout uint32) wire.OutPoint { return wire.OutPoint{Hash: h, Index: vout} }

func TestCompareOutPoints(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		a, b wire.OutPoint
		want int
	}{
		"equal":                         {op(hashWith(0, 1), 2), op(hashWith(0, 1), 2), 0},
		"the displayed first byte wins": {op(hashWith(31, 1), 0), op(hashWith(0, 9), 0), 1},
		"not the stored first byte":     {op(hashWith(0, 9), 0), op(hashWith(31, 1), 0), -1},
		"last byte as displayed":        {op(hashWith(0, 1), 0), op(hashWith(0, 2), 0), -1},
		"same txid, vout decides":       {op(hashWith(5, 1), 7), op(hashWith(5, 1), 3), 1},
		"txid before vout":              {op(hashWith(5, 1), 9), op(hashWith(5, 2), 0), -1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tc.want, CompareOutPoints(tc.a, tc.b))
			require.Equal(t, -tc.want, CompareOutPoints(tc.b, tc.a))
		})
	}
}

func TestOlderOutPoint(t *testing.T) {
	t.Parallel()

	a, b := op(hashWith(31, 1), 0), op(hashWith(31, 2), 0)

	require.True(t, OlderOutPoint(1, b, 2, a), "height first")
	require.False(t, OlderOutPoint(2, a, 1, b))
	require.True(t, OlderOutPoint(5, a, 5, b), "same height: the txid as displayed")
	require.False(t, OlderOutPoint(5, b, 5, a))
	require.True(t, OlderOutPoint(5, op(a.Hash, 1), 5, op(a.Hash, 2)), "same txid: the vout")
	require.False(t, OlderOutPoint(5, a, 5, a), "an outpoint is not older than itself")
}

func TestOldestFeeCoin(t *testing.T) {
	t.Parallel()

	coin := func(h chainhash.Hash, vout uint32, height int64, coinbase bool) FeeCoin {
		return FeeCoin{OutPoint: op(h, vout), Height: height, Coinbase: coinbase}
	}

	for name, tc := range map[string]struct {
		coins []FeeCoin
		want  int
	}{
		"empty":                          {nil, -1},
		"only coinbase":                  {[]FeeCoin{coin(hashWith(0, 1), 0, 1, true)}, -1},
		"lowest height":                  {[]FeeCoin{coin(hashWith(0, 1), 0, 9, false), coin(hashWith(0, 2), 0, 3, false)}, 1},
		"equal height, displayed txid":   {[]FeeCoin{coin(hashWith(31, 2), 0, 3, false), coin(hashWith(31, 1), 0, 3, false)}, 1},
		"equal height, byte order swap":  {[]FeeCoin{coin(hashWith(0, 9), 0, 3, false), coin(hashWith(31, 1), 0, 3, false)}, 0},
		"equal txid, lower vout":         {[]FeeCoin{coin(hashWith(4, 1), 2, 3, false), coin(hashWith(4, 1), 1, 3, false)}, 1},
		"an older coinbase is skipped":   {[]FeeCoin{coin(hashWith(0, 1), 0, 1, true), coin(hashWith(0, 2), 0, 8, false)}, 1},
		"order of the input is no input": {[]FeeCoin{coin(hashWith(0, 2), 0, 8, false), coin(hashWith(0, 1), 0, 1, true)}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tc.want, OldestFeeCoin(tc.coins))
		})
	}
}

type mapLookup map[chainhash.Hash]*indexer.Tx

func (m mapLookup) GetTx(txid indexer.Hash) (*indexer.Tx, error) {
	if tx, ok := m[txid]; ok {
		return tx, nil
	}

	return nil, indexer.ErrNotFound
}

func TestFeeInputCandidates(t *testing.T) {
	t.Parallel()

	var keys []wallet.XOnlyPubKey

	for i := 1; i <= 3; i++ {
		key, err := wallet.NewKey(append(make([]byte, 31), byte(i)))
		require.NoError(t, err)

		keys = append(keys, key.PublicKey())
	}

	fee, err := wallet.NewBridgeMultiATaprootScript(keys)
	require.NoError(t, err)

	feePk := fee.PkScript()
	feeOut := indexer.TxOutput{PkScript: feePk, Value: 5_000}
	tagOut := func(id uint64) indexer.TxOutput { return indexer.TxOutput{PkScript: txbuilder.BatchTagScript(id)} }
	spendsFee := []indexer.TxInput{{Prevout: &indexer.TxOutput{PkScript: feePk}}}
	spendsOther := []indexer.TxInput{{Prevout: &indexer.TxOutput{PkScript: []byte{0x51}}}}

	// the record spends the fee outputs fa, fb (vout 1 of each creator): fa is the oldest
	fa, fb := hashWith(31, 1), hashWith(31, 2)
	feeInputs := func(ops ...wire.OutPoint) *wallet.Batch {
		b := &wallet.Batch{Tx: wire.NewMsgTx(3), Fee: fee}

		for _, o := range ops {
			b.Tx.AddTxIn(wire.NewTxIn(&o, nil, nil))
			b.Groups = append(b.Groups, wallet.GroupFee)
		}

		return b
	}

	for name, tc := range map[string]struct {
		id      uint64
		creator map[chainhash.Hash]*indexer.Tx
		want    []wire.OutPoint
	}{
		"batch 1: only the oldest": {
			1,
			map[chainhash.Hash]*indexer.Tx{
				fa: {Height: 10, Outputs: []indexer.TxOutput{{}, feeOut}},
				fb: {Height: 20, Inputs: spendsFee, Outputs: []indexer.TxOutput{tagOut(0), feeOut}},
			},
			[]wire.OutPoint{op(fa, 1)},
		},
		"a coinbase input is never the oldest, and never a tagged candidate": {
			3,
			map[chainhash.Hash]*indexer.Tx{
				fa: {Height: 5, Coinbase: true, Outputs: []indexer.TxOutput{{}, feeOut}},
				fb: {Height: 20, Inputs: spendsOther, Outputs: []indexer.TxOutput{{}, feeOut}},
			},
			[]wire.OutPoint{op(fb, 1)},
		},
		"a genuine fee change of batch id-1 is a candidate next to the oldest": {
			3,
			map[chainhash.Hash]*indexer.Tx{
				fa: {Height: 10, Outputs: []indexer.TxOutput{{}, feeOut}},
				fb: {Height: 20, Inputs: spendsFee, Outputs: []indexer.TxOutput{tagOut(2), feeOut}},
			},
			[]wire.OutPoint{op(fa, 1), op(fb, 1)},
		},
		"a tagged creator that spends no fee coin is not a candidate": {
			3,
			map[chainhash.Hash]*indexer.Tx{
				fa: {Height: 10, Outputs: []indexer.TxOutput{{}, feeOut}},
				fb: {Height: 20, Inputs: spendsOther, Outputs: []indexer.TxOutput{tagOut(2), feeOut}},
			},
			[]wire.OutPoint{op(fa, 1)},
		},
		"a creator with two fee outputs is not a candidate": {
			3,
			map[chainhash.Hash]*indexer.Tx{
				fa: {Height: 10, Outputs: []indexer.TxOutput{{}, feeOut}},
				fb: {Height: 20, Inputs: spendsFee, Outputs: []indexer.TxOutput{tagOut(2), feeOut, feeOut}},
			},
			[]wire.OutPoint{op(fa, 1)},
		},
		"a tag of another batch is not a candidate": {
			3,
			map[chainhash.Hash]*indexer.Tx{
				fa: {Height: 10, Outputs: []indexer.TxOutput{{}, feeOut}},
				fb: {Height: 20, Inputs: spendsFee, Outputs: []indexer.TxOutput{tagOut(1), feeOut}},
			},
			[]wire.OutPoint{op(fa, 1)},
		},
		"id 1 has no tagged candidates": {
			1,
			map[chainhash.Hash]*indexer.Tx{
				fa: {Height: 10, Outputs: []indexer.TxOutput{{}, feeOut}},
				fb: {Height: 20, Inputs: spendsFee, Outputs: []indexer.TxOutput{tagOut(0), feeOut}},
			},
			[]wire.OutPoint{op(fa, 1)},
		},
		"a creator that is not indexed": {
			3,
			map[chainhash.Hash]*indexer.Tx{fa: {Height: 10, Outputs: []indexer.TxOutput{{}, feeOut}}},
			nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, err := FeeInputCandidates(feeInputs(op(fa, 1), op(fb, 1)), tc.id, mapLookup(tc.creator))
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}
