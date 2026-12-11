// Package clibitcoin holds the Bitcoin helper commands of the CLI (derive and check the bridge
// addresses, increase the hot wallet) and the pieces the Bitcoin parts of other commands share:
// the node connection, the local signer and the send helpers.
package clibitcoin

import (
	"fmt"
	"net/netip"
	"net/url"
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
	nodeInsecureFlagBase = "btc-node-insecure"
)

// NodeFlags is the connection to a Bitcoin Core compatible node given on the command line. The
// same set of flags can be registered twice with different suffixes (for example "-dst" for the
// destination chain of sendtx).
type NodeFlags struct {
	URL      string
	Auth     string
	AuthFile string
	// Insecure allows credentials over plain http to a host that is not loopback or private.
	Insecure bool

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
	cmd.Flags().BoolVar(&n.Insecure, nodeInsecureFlagBase+suffix, false,
		"allow the "+what+" bitcoin node credentials over plain http to a host that is not loopback or private")
	cmd.MarkFlagsMutuallyExclusive(nodeAuthFlagBase+suffix, nodeAuthFileFlagBase+suffix)
}

// IsSet tells whether a node url was given.
func (n *NodeFlags) IsSet() bool { return n.URL != "" }

// Validate checks the url and the auth. Auth values are never put in an error.
func (n *NodeFlags) Validate() error {
	if !common.IsValidHTTPURL(n.URL) {
		return fmt.Errorf("invalid --%s flag", nodeURLFlagBase+n.suffix)
	}

	rpc, err := n.nodeRPC()
	if err != nil {
		return err
	}

	// userinfo in the url (http://user:pass@host) is a credential too
	hasCreds := rpc.User != "" || rpc.CookieFile != "" || urlHasUserinfo(n.URL)
	if hasCreds && !n.Insecure && !safeForCredentials(n.URL) {
		return fmt.Errorf("--%s: credentials would go over plain http to a host that is not loopback or private; "+
			"use https or pass --%s", nodeURLFlagBase+n.suffix, nodeInsecureFlagBase+n.suffix)
	}

	// build the client (no request), so that a refusal of the library shows before anything is
	// sent; the network does not matter for the transport rules
	_, err = n.NewProvider(btccommon.NetworkMainnet)

	return err
}

func urlHasUserinfo(rawURL string) bool {
	u, err := url.Parse(rawURL)

	return err == nil && u.User != nil
}

// ValidateOptional is Validate for a node that may be left out. Auth given without a url is an
// error: it would be silently ignored.
func (n *NodeFlags) ValidateOptional() error {
	if n.IsSet() {
		return n.Validate()
	}

	if n.Auth != "" || n.AuthFile != "" || n.Insecure {
		return fmt.Errorf("--%s and --%s need --%s",
			nodeAuthFlagBase+n.suffix, nodeAuthFileFlagBase+n.suffix, nodeURLFlagBase+n.suffix)
	}

	return nil
}

// safeForCredentials is true for https, and for http to a loopback or private (RFC1918, ULA)
// address or localhost.
func safeForCredentials(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}

	if u.Scheme == "https" {
		return true
	}

	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}

	ip, err := netip.ParseAddr(host)

	return err == nil && (ip.IsLoopback() || ip.IsPrivate())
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
	return ResolveSecret(
		nodeAuthFlagBase+n.suffix, n.Auth, nodeAuthFileFlagBase+n.suffix, n.AuthFile)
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
		// the library refuses credentials over plain http to a host that is not loopback; the CLI
		// also takes private hosts, or anything with --btc-node-insecure
		AllowInsecureHTTP: n.Insecure || safeForCredentials(n.URL),
	})
	if err != nil {
		// the library keeps secrets out of its errors; the node is named by its redacted form
		return nil, fmt.Errorf("bitcoin node %s: %w", rpc, err)
	}

	return client, nil
}
