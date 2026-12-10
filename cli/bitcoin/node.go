// Package clibitcoin holds the Bitcoin helper commands of the CLI (derive and check the bridge
// addresses, increase the hot wallet) and the pieces the Bitcoin parts of other commands share:
// the node connection, the local signer and the send helpers.
package clibitcoin

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/spf13/cobra"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
)

const (
	nodeAuthCookiePrefix = "cookie:"
	nodeAuthEnvPrefix    = "env:"

	nodeURLFlagBase      = "btc-node-url"
	nodeAuthFlagBase     = "btc-node-auth"
	nodeAuthFileFlagBase = "btc-node-auth-file"
)

// NodeFlags is the connection to a Bitcoin Core compatible node given on the command line. The
// same set of flags can be registered twice with different suffixes (for example "-dst" for the
// destination chain of sendtx).
type NodeFlags struct {
	URL      string
	Auth     string
	AuthFile string

	suffix string
}

// URLFlagName returns the name of the url flag for the suffix.
func URLFlagName(suffix string) string { return nodeURLFlagBase + suffix }

// RegisterFlags adds --btc-node-url, --btc-node-auth and --btc-node-auth-file (with the suffix
// appended to every name) to the command.
func (n *NodeFlags) RegisterFlags(cmd *cobra.Command, suffix, what string) {
	n.suffix = suffix

	cmd.Flags().StringVar(&n.URL, nodeURLFlagBase+suffix, "", what+" bitcoin node JSON-RPC url")
	cmd.Flags().StringVar(&n.Auth, nodeAuthFlagBase+suffix, "",
		what+" bitcoin node auth: cookie:<path to the .cookie file>, user:password or env:<VARIABLE> "+
			"holding one of them")
	cmd.Flags().StringVar(&n.AuthFile, nodeAuthFileFlagBase+suffix, "",
		"path to a file with the "+what+" bitcoin node auth (user:password or cookie:<path>)")
	cmd.MarkFlagsMutuallyExclusive(nodeAuthFlagBase+suffix, nodeAuthFileFlagBase+suffix)
}

// IsSet tells whether a node url was given.
func (n *NodeFlags) IsSet() bool { return n.URL != "" }

// Validate checks the url and the auth. Auth values are never put in an error.
func (n *NodeFlags) Validate() error {
	if !common.IsValidHTTPURL(n.URL) {
		return fmt.Errorf("invalid --%s flag", nodeURLFlagBase+n.suffix)
	}

	_, err := n.nodeRPC()

	return err
}

// NodeRPC returns the node endpoint as the chain config holds it; String of the result redacts
// the credentials.
func (n *NodeFlags) nodeRPC() (bitcointx.NodeRPC, error) {
	auth, err := n.resolveAuth()
	if err != nil {
		return bitcointx.NodeRPC{}, err
	}

	rpc := bitcointx.NodeRPC{URL: n.URL}

	switch {
	case auth == "":
	case strings.HasPrefix(auth, nodeAuthCookiePrefix):
		rpc.CookieFile = filepath.Clean(strings.TrimPrefix(auth, nodeAuthCookiePrefix))
		if rpc.CookieFile == "." {
			return rpc, fmt.Errorf("--%s: empty cookie file path", nodeAuthFlagBase+n.suffix)
		}
	default:
		user, password, ok := strings.Cut(auth, ":")
		if !ok || user == "" || password == "" {
			return rpc, fmt.Errorf("--%s must be user:password or %s<path>",
				nodeAuthFlagBase+n.suffix, nodeAuthCookiePrefix)
		}

		rpc.User, rpc.Password = user, password
	}

	return rpc, nil
}

func (n *NodeFlags) resolveAuth() (string, error) {
	switch {
	case n.Auth != "" && n.AuthFile != "":
		return "", fmt.Errorf("specify only one of --%s or --%s",
			nodeAuthFlagBase+n.suffix, nodeAuthFileFlagBase+n.suffix)
	case n.AuthFile != "":
		content, err := os.ReadFile(filepath.Clean(n.AuthFile))
		if err != nil {
			return "", fmt.Errorf("--%s: %w", nodeAuthFileFlagBase+n.suffix, err)
		}

		return strings.TrimSpace(string(content)), nil
	case strings.HasPrefix(n.Auth, nodeAuthEnvPrefix):
		name := strings.TrimPrefix(n.Auth, nodeAuthEnvPrefix)

		value := strings.TrimSpace(os.Getenv(name))
		if name == "" || value == "" {
			return "", fmt.Errorf("--%s: environment variable %q is empty or not set", nodeAuthFlagBase+n.suffix, name)
		}

		return value, nil
	default:
		return n.Auth, nil
	}
}

// NewProvider connects to the node. It makes no request.
func (n *NodeFlags) NewProvider(network btccommon.Network) (*provider.BitcoindClient, error) {
	rpc, err := n.nodeRPC()
	if err != nil {
		return nil, err
	}

	client, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		URL:        rpc.URL,
		User:       rpc.User,
		Password:   rpc.Password,
		CookieFile: rpc.CookieFile,
		Network:    network,
	})
	if err != nil {
		// the library keeps secrets out of its errors; the node is named by its redacted form
		return nil, fmt.Errorf("bitcoin node %s: %w", rpc, err)
	}

	return client, nil
}
