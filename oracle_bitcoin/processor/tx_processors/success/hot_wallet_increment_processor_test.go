package successtxprocessors

import (
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

func TestHotWalletIncrementProcessor(t *testing.T) {
	t.Parallel()

	cfg := core.NewTestAppConfig(t, core.NewTestAddresses(t))
	p := NewBitcoinHotWalletIncrementProcessor(hclog.NewNullLogger())

	newTx := func() *core.BitcoinTx {
		return &core.BitcoinTx{
			OriginChainID: common.ChainIDStrBitcoin, TxID: core.Hash{4}, Value: core.SatsWei(50_000),
		}
	}

	t.Run("valid", func(t *testing.T) {
		t.Parallel()

		tx := newTx()
		claims := &oCore.BridgeClaims{}

		require.NoError(t, p.ValidateAndAddClaim(claims, tx, cfg))
		require.Len(t, claims.HotWalletIncrementClaims, 1)

		claim := claims.HotWalletIncrementClaims[0]
		require.Equal(t, core.SatsWei(50_000), claim.Amount)
		require.Equal(t, tx.TxID[:], claim.TxHash)
		require.Equal(t, common.ChainIDIntBitcoin, claim.ChainId)
		require.Zero(t, claim.AmountWrapped.Sign())
	})

	t.Run("metadata is not empty", func(t *testing.T) {
		t.Parallel()

		tx := newTx()
		tx.Metadata = []byte(`{"t":"bridge"}`)

		require.ErrorContains(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, cfg), "metadata should be empty")
	})

	t.Run("no value", func(t *testing.T) {
		t.Parallel()

		tx := newTx()
		tx.Value = nil

		require.ErrorContains(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, cfg), "zero or not set")
	})

	t.Run("chain not registered", func(t *testing.T) {
		t.Parallel()

		tx := newTx()
		tx.OriginChainID = "unknown"

		require.ErrorContains(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, cfg), "not registered")
	})
}
