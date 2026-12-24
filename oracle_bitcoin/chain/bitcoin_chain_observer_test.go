package chain

import (
	"bytes"
	"testing"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/hashicorp/go-hclog"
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

// AD-1274: nodeRpc.allowInsecureHttp reaches the oracle's node client; without it the library
// refuses credentials over plain http to a host that is not loopback. No request is made.
func TestNewBitcoindSourceAllowInsecureHTTP(t *testing.T) {
	t.Parallel()

	addrs := testutil.NewTestAddresses(t)
	cfg := testutil.NewTestAppConfig(t, addrs).BitcoinChains[common.ChainIDStrBitcoin]
	cfg.NodeRPC = bitcointx.NodeRPC{URL: "http://10.0.0.5:8332", User: "u", Password: "p", AllowInsecureHTTP: true}

	_, err := newBitcoindSource(cfg, btccommon.NetworkRegtest, hclog.NewNullLogger())
	require.NoError(t, err)

	cfg.NodeRPC.AllowInsecureHTTP = false
	_, err = newBitcoindSource(cfg, btccommon.NetworkRegtest, hclog.NewNullLogger())
	require.ErrorIs(t, err, provider.ErrInvalidConfig)
}

// AD-1271: the observer logs the node endpoint without its credentials, in the JSON format too.
func TestObserverStartDoesNotLogCredentials(t *testing.T) {
	t.Parallel()

	addrs := testutil.NewTestAddresses(t)
	cfg := testutil.NewTestAppConfig(t, addrs).BitcoinChains[common.ChainIDStrBitcoin]
	// plain http to a remote host with credentials: the node client refuses it when it is built,
	// before any request, so Start fails right after the log line without a node
	cfg.NodeRPC = bitcointx.NodeRPC{URL: "http://node.example/SECRETKEY", User: "SECRETUSER", Password: "SECRETPASS"}

	for _, json := range []bool{false, true} {
		var buf bytes.Buffer

		logger := hclog.New(&hclog.LoggerOptions{Output: &buf, JSONFormat: json, Level: hclog.Debug})

		observer, err := NewBitcoinChainObserver(
			t.Context(), cfg, []string{addrs.Bridge}, []string{addrs.Bridge}, &core.BitcoinTxsReceiverMock{}, nil, logger, logger)
		require.NoError(t, err)

		require.ErrorContains(t, observer.Start(), "failed to create the node client")
		require.Contains(t, buf.String(), "Starting bitcoin chain observer")
		require.NotContains(t, buf.String(), "SECRET", "json=%v", json)
	}
}
