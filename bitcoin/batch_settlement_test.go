package bitcointx

import (
	"testing"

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
