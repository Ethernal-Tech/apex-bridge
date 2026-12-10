package common

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// AD-1268: the chain ids loader validates the bitcoin network.
func TestLoadChainIDsConfig(t *testing.T) {
	t.Parallel()

	write := func(content string) string {
		p := filepath.Join(t.TempDir(), "c.json")
		require.NoError(t, os.WriteFile(p, []byte(content), 0o600))

		return p
	}

	cfg, err := LoadChainIDsConfig(write(
		`{"chainIDs":[{"chainID":"bitcoin","chainIDNum":13,"chainType":"bitcoin","bitcoinNetwork":"mainnet"}]}`), "")
	require.NoError(t, err)
	require.True(t, cfg.ToChainIDConverter().IsBitcoinChainID("bitcoin"))

	_, err = LoadChainIDsConfig(write(
		`{"chainIDs":[{"chainID":"bitcoin","chainIDNum":13,"chainType":"bitcoin"}]}`), "")
	require.ErrorContains(t, err, "unsupported bitcoin network")

	_, err = LoadChainIDsConfig(write(
		`{"chainIDs":[{"chainID":"prime","chainIDNum":1,"chainType":"cardano"}]}`), "")
	require.NoError(t, err)
}
