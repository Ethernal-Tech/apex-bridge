package oracle

import (
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

// AD-1271: the oracle refuses to start without the per transfer cap in satoshis.
func TestNewBitcoinOracleRequiresTheCap(t *testing.T) {
	t.Parallel()

	cfg := testutil.NewTestAppConfig(t, testutil.NewTestAddresses(t))
	cfg.BitcoinChains[common.ChainIDStrBitcoin].MaxAmountAllowedToBridgeSats = 0

	_, err := NewBitcoinOracle(
		t.Context(), nil, common.NewTypeRegister(), cfg, nil, nil, nil, nil, hclog.NewNullLogger(), nil, nil)
	require.ErrorContains(t, err, "maxAmountAllowedToBridgeSats")
}
