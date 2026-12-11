package successtxprocessors

import (
	"errors"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/stretchr/testify/require"
)

func TestRefundDisabledProcessor(t *testing.T) {
	t.Parallel()

	cfg := testutil.NewTestAppConfig(t, testutil.NewTestAddresses(t))
	p := NewRefundDisabledProcessor()
	tx := &core.BitcoinTx{OriginChainID: common.ChainIDStrBitcoin}

	require.Equal(t, common.TxTypeRefundRequest, p.GetType())
	require.NoError(t, p.PreValidate(tx, cfg))
	require.NoError(t, p.HandleBridgingProcessorPreValidate(tx, cfg))

	claims := &oCore.BridgeClaims{}

	require.ErrorContains(t, p.ValidateAndAddClaim(claims, tx, cfg), "refund is not enabled")
	require.Empty(t, claims.RefundRequestClaims)

	cause := errors.New("boom")
	err := p.HandleBridgingProcessorError(claims, tx, cfg, cause, "context")
	require.ErrorIs(t, err, cause)
	require.Empty(t, claims.RefundRequestClaims)
}
