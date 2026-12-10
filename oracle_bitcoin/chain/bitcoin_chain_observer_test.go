package chain

import (
	"testing"

	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/stretchr/testify/require"
)

func TestIsStalled(t *testing.T) {
	t.Parallel()

	before := int64(indexer.BeforeGenesisHeight)
	point := func(h int64) *indexer.BlockPoint { return &indexer.BlockPoint{Height: h} }

	// confirmations = 3: with the tip at 110 the newest confirmable height is 108
	t.Run("up to date is not a stall", func(t *testing.T) {
		t.Parallel()

		require.False(t, IsStalled(108, point(108), 110, 3, 0))
	})

	t.Run("behind and no progress is a stall", func(t *testing.T) {
		t.Parallel()

		require.True(t, IsStalled(100, point(100), 110, 3, 0))
	})

	t.Run("behind but progressing is not a stall", func(t *testing.T) {
		t.Parallel()

		require.False(t, IsStalled(95, point(100), 110, 3, 0))
	})

	t.Run("nothing confirmed yet", func(t *testing.T) {
		t.Parallel()

		require.True(t, IsStalled(before, nil, 110, 3, 5))
		// the chain is not deep enough yet
		require.False(t, IsStalled(before, nil, 6, 3, 5))
	})
}
