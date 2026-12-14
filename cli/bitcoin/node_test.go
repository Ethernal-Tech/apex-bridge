package clibitcoin

import (
	"os"
	"path/filepath"
	"testing"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/stretchr/testify/require"
)

func TestNodeFlagsValidate(t *testing.T) {
	dir := t.TempDir()
	authFile := filepath.Join(dir, "auth")
	require.NoError(t, os.WriteFile(authFile, []byte("user:pass\n"), 0o600))

	t.Setenv("BTC_TEST_AUTH_SET", "cookie:/tmp/.cookie")

	for name, tc := range map[string]struct {
		flags NodeFlags
		err   string
	}{
		"no auth":        {NodeFlags{URL: "http://127.0.0.1:18443"}, ""},
		"user password":  {NodeFlags{URL: "http://127.0.0.1:18443", Auth: "u:p"}, ""},
		"cookie":         {NodeFlags{URL: "http://127.0.0.1:18443", Auth: "cookie:/x/.cookie"}, ""},
		"env":            {NodeFlags{URL: "http://127.0.0.1:18443", Auth: "env:BTC_TEST_AUTH_SET"}, ""},
		"file":           {NodeFlags{URL: "http://127.0.0.1:18443", AuthFile: authFile}, ""},
		"bad url":        {NodeFlags{URL: "127.0.0.1"}, "invalid --btc-node-url"},
		"env missing":    {NodeFlags{URL: "http://127.0.0.1:1", Auth: "env:BTC_TEST_AUTH_UNSET"}, "empty or not set"},
		"only user":      {NodeFlags{URL: "http://127.0.0.1:1", Auth: "justuser"}, "user:password"},
		"empty password": {NodeFlags{URL: "http://127.0.0.1:1", Auth: "u:"}, "user:password"},
		"empty cookie":   {NodeFlags{URL: "http://127.0.0.1:1", Auth: "cookie:"}, "empty cookie"},
		"both":           {NodeFlags{URL: "http://127.0.0.1:1", Auth: "u:p", AuthFile: authFile}, "only one of"},
		"missing file":   {NodeFlags{URL: "http://127.0.0.1:1", AuthFile: filepath.Join(dir, "nope")}, "btc-node-auth-file"},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.flags.Validate()
			if tc.err == "" {
				require.NoError(t, err)

				return
			}

			require.ErrorContains(t, err, tc.err)
		})
	}
}

func TestNodeFlagsKeepCredentialsOutOfErrors(t *testing.T) {
	t.Parallel()

	n := NodeFlags{URL: "http://127.0.0.1:1", Auth: "topsecretuser:topsecretpass"}
	require.NoError(t, n.Validate())

	rpc, err := n.nodeRPC()
	require.NoError(t, err)
	require.Equal(t, "topsecretuser", rpc.User)
	require.NotContains(t, rpc.String(), "topsecret")

	// a malformed auth is not echoed
	bad := NodeFlags{URL: "http://127.0.0.1:1", Auth: "topsecretnocolon"}
	err = bad.Validate()
	require.Error(t, err)
	require.NotContains(t, err.Error(), "topsecret")

	// a provider can be made without a request
	_, err = n.NewProvider(btccommon.NetworkRegtest)
	require.NoError(t, err)
}
