package successtxprocessors

import (
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

func TestHotWalletIncrementProcessor(t *testing.T) {
	t.Parallel()

	cfg := testutil.NewTestAppConfig(t, testutil.NewTestAddresses(t))
	p := NewBitcoinHotWalletIncrementProcessor(hclog.NewNullLogger())

	newTx := func() *core.BitcoinTx {
		return &core.BitcoinTx{
			OriginChainID: common.ChainIDStrBitcoin, TxID: core.Hash{4}, Value: testutil.SatsWei(50_000),
		}
	}

	t.Run("valid", func(t *testing.T) {
		t.Parallel()

		tx := newTx()
		claims := &oCore.BridgeClaims{}

		require.NoError(t, p.ValidateAndAddClaim(claims, tx, cfg))
		require.Len(t, claims.HotWalletIncrementClaims, 1)

		claim := claims.HotWalletIncrementClaims[0]
		require.Equal(t, testutil.SatsWei(50_000), claim.Amount)
		require.Equal(t, tx.TxID[:], claim.TxHash)
		require.Equal(t, common.ChainIDIntBitcoin, claim.ChainId)
		require.Zero(t, claim.AmountWrapped.Sign())
	})

	// AD-1271: a dust fund is not a claim
	t.Run("below the minimum hot wallet increment", func(t *testing.T) {
		t.Parallel()

		tx := newTx()
		tx.Value = testutil.SatsWei(testutil.TestMinFeeSats - 1) // the default minimum is the minimum fee
		require.ErrorContains(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, cfg), "below the minimum")

		tx.Value = testutil.SatsWei(testutil.TestMinFeeSats)
		require.NoError(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, cfg))

		cfg2 := testutil.NewTestAppConfig(t, testutil.NewTestAddresses(t))
		cfg2.BitcoinChains[common.ChainIDStrBitcoin].MinHotWalletIncrementSats = 5_000
		tx.Value = testutil.SatsWei(4_999)
		require.ErrorContains(t, p.ValidateAndAddClaim(&oCore.BridgeClaims{}, tx, cfg2), "below the minimum")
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
