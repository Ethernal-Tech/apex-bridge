package ethcontracts

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	ethtxhelper "github.com/Ethernal-Tech/apex-bridge/eth/txhelper"
	"github.com/ethereum/go-ethereum/accounts/abi"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

// fakeDeployNode accepts deployments, estimates every one at 100,000 gas and records the calls in order
type fakeDeployNode struct {
	t             *testing.T
	lock          sync.Mutex
	methods       []string
	sentTxs       []*types.Transaction
	failedReceipt bool
}

func (n *fakeDeployNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     json.RawMessage   `json:"id"`
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}

	require.NoError(n.t, json.NewDecoder(r.Body).Decode(&req))

	n.lock.Lock()
	defer n.lock.Unlock()

	n.methods = append(n.methods, req.Method)
	resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}

	switch req.Method {
	case "eth_chainId":
		resp["result"] = hexutil.Uint64(1337)
	case "eth_estimateGas":
		resp["result"] = hexutil.Uint64(100_000)
	case "eth_getTransactionCount":
		resp["result"] = hexutil.Uint64(len(n.sentTxs))
	case "eth_sendRawTransaction":
		var raw hexutil.Bytes

		require.NoError(n.t, json.Unmarshal(req.Params[0], &raw))

		tx := new(types.Transaction)
		require.NoError(n.t, tx.UnmarshalBinary(raw))

		n.sentTxs = append(n.sentTxs, tx)
		resp["result"] = tx.Hash()
	case "eth_getTransactionReceipt":
		var hash ethcommon.Hash

		require.NoError(n.t, json.Unmarshal(req.Params[0], &hash))

		status := "0x1"
		if n.failedReceipt {
			status = "0x0"
		}

		resp["result"] = map[string]any{
			"transactionHash":   hash,
			"transactionIndex":  "0x0",
			"blockHash":         ethcommon.Hash{1},
			"blockNumber":       "0x10",
			"cumulativeGasUsed": "0x5208",
			"gasUsed":           "0x5208",
			"status":            status,
			"logs":              []any{},
			"logsBloom":         hexutil.Bytes(make([]byte, 256)),
		}
	default:
		resp["error"] = map[string]any{"code": -32000, "message": "unsupported " + req.Method}
	}

	require.NoError(n.t, json.NewEncoder(w).Encode(resp))
}

func newTestArtifact(t *testing.T, abiJSON string) *Artifact {
	t.Helper()

	parsed, err := abi.JSON(strings.NewReader(abiJSON))
	require.NoError(t, err)

	return &Artifact{Abi: &parsed, Bytecode: []byte{0x60, 0x80, 0x60, 0x40}}
}

func TestEthContractUtils_DeployWithProxy(t *testing.T) {
	var (
		implementation = newTestArtifact(t, `[{"type":"function","name":"initialize","stateMutability":"nonpayable",
			"inputs":[{"name":"x","type":"uint256"}],"outputs":[]}]`)
		proxy = newTestArtifact(t, `[{"type":"constructor","stateMutability":"payable",
			"inputs":[{"name":"implementation","type":"address"},{"name":"_data","type":"bytes"}]}]`)
	)

	deploy := func(t *testing.T, deployGasLimit uint64) *fakeDeployNode {
		t.Helper()

		node := &fakeDeployNode{t: t}
		server := httptest.NewServer(node)

		t.Cleanup(server.Close)

		txHelper, err := ethtxhelper.NewEThTxHelper(ethtxhelper.WithNodeURL(server.URL))
		require.NoError(t, err)

		wallet, err := ethtxhelper.GenerateNewEthTxWallet()
		require.NoError(t, err)

		_, _, err = NewEthContractUtils(txHelper, wallet, 1.1, deployGasLimit).DeployWithProxy(
			context.Background(), implementation, proxy, nil, big.NewInt(7))
		require.NoError(t, err)
		require.Len(t, node.sentTxs, 2)

		return node
	}

	t.Run("estimates every deployment and waits for the implementation", func(t *testing.T) {
		node := deploy(t, 0)

		require.Equal(t, uint64(110_000), node.sentTxs[0].Gas())
		require.Equal(t, uint64(110_000), node.sentTxs[1].Gas())

		var calls []string

		for _, method := range node.methods {
			if method == "eth_estimateGas" || method == "eth_sendRawTransaction" || method == "eth_getTransactionReceipt" {
				calls = append(calls, method)
			}
		}

		require.Equal(t, []string{
			"eth_estimateGas", "eth_sendRawTransaction", // implementation
			"eth_getTransactionReceipt",                 // implementation on chain
			"eth_estimateGas", "eth_sendRawTransaction", // proxy
		}, calls)
	})

	t.Run("fixed gas limit", func(t *testing.T) {
		node := deploy(t, 7_000_000)

		require.Equal(t, uint64(7_000_000), node.sentTxs[0].Gas())
		require.Equal(t, uint64(7_000_000), node.sentTxs[1].Gas())
		require.NotContains(t, node.methods, "eth_estimateGas")
		require.NotContains(t, node.methods, "eth_getTransactionReceipt")
	})
}

func TestEthContractUtils_DeployWithProxyConstructorArgs(t *testing.T) {
	implementation := newTestArtifact(t, `[{"type":"constructor","stateMutability":"nonpayable",
		"inputs":[{"name":"decimals_","type":"uint8"}]},
		{"type":"function","name":"initialize","stateMutability":"nonpayable","inputs":[],"outputs":[]}]`)
	proxy := newTestArtifact(t, `[{"type":"constructor","stateMutability":"payable",
		"inputs":[{"name":"implementation","type":"address"},{"name":"_data","type":"bytes"}]}]`)

	for _, deployGasLimit := range []uint64{0, 7_000_000} {
		node := &fakeDeployNode{t: t}

		_, _, err := newTestContractUtils(t, node, deployGasLimit).DeployWithProxy(
			context.Background(), implementation, proxy, []any{uint8(6)})
		require.NoError(t, err)
		require.Len(t, node.sentTxs, 2)

		constructorArgs, err := implementation.Abi.Pack("", uint8(6))
		require.NoError(t, err)
		require.Equal(t, append(append([]byte{}, implementation.Bytecode...), constructorArgs...),
			node.sentTxs[0].Data(), "gas limit %d", deployGasLimit)
	}
}

func newTestContractUtils(t *testing.T, node *fakeDeployNode, deployGasLimit uint64) IEthContractUtils {
	t.Helper()

	server := httptest.NewServer(node)

	t.Cleanup(server.Close)

	txHelper, err := ethtxhelper.NewEThTxHelper(ethtxhelper.WithNodeURL(server.URL))
	require.NoError(t, err)

	wallet, err := ethtxhelper.GenerateNewEthTxWallet()
	require.NoError(t, err)

	return NewEthContractUtils(txHelper, wallet, 1.1, deployGasLimit)
}

func (n *fakeDeployNode) sendCalls() []string {
	var calls []string

	for _, method := range n.methods {
		if method == "eth_estimateGas" || method == "eth_sendRawTransaction" || method == "eth_getTransactionReceipt" {
			calls = append(calls, method)
		}
	}

	return calls
}

func TestEthContractUtils_Upgrade(t *testing.T) {
	implementation := newTestArtifact(t, `[{"type":"function","name":"upgradeToAndCall","stateMutability":"payable",
		"inputs":[{"name":"newImplementation","type":"address"},{"name":"data","type":"bytes"}],"outputs":[]}]`)
	proxyAddr := ethcommon.HexToAddress("0xabc")

	t.Run("estimates the upgrade once the implementation is on chain", func(t *testing.T) {
		node := &fakeDeployNode{t: t}

		_, _, err := newTestContractUtils(t, node, 0).Upgrade(context.Background(), implementation, proxyAddr, nil)
		require.NoError(t, err)
		require.Len(t, node.sentTxs, 2)
		require.Equal(t, proxyAddr, *node.sentTxs[1].To())
		require.Equal(t, uint64(110_000), node.sentTxs[1].Gas())
		require.Equal(t, []string{
			"eth_estimateGas", "eth_sendRawTransaction", // implementation
			"eth_getTransactionReceipt",                 // implementation on chain
			"eth_estimateGas", "eth_sendRawTransaction", // upgradeToAndCall
		}, node.sendCalls())
	})

	t.Run("fixed gas limit", func(t *testing.T) {
		node := &fakeDeployNode{t: t}

		_, _, err := newTestContractUtils(t, node, 7_000_000).Upgrade(
			context.Background(), implementation, proxyAddr, nil)
		require.NoError(t, err)
		require.Equal(t, uint64(7_000_000), node.sentTxs[1].Gas())
		require.NotContains(t, node.methods, "eth_estimateGas")
	})
}

func TestEthContractUtils_FailedImplementation(t *testing.T) {
	implementation := newTestArtifact(t, `[{"type":"function","name":"initialize","stateMutability":"nonpayable",
		"inputs":[],"outputs":[]}]`)
	proxy := newTestArtifact(t, `[{"type":"constructor","stateMutability":"payable",
		"inputs":[{"name":"implementation","type":"address"},{"name":"_data","type":"bytes"}]}]`)

	node := &fakeDeployNode{t: t, failedReceipt: true}

	_, _, err := newTestContractUtils(t, node, 0).DeployWithProxy(context.Background(), implementation, proxy, nil)
	require.ErrorContains(t, err, "implementation deployment")
	require.Len(t, node.sentTxs, 1) // the proxy is not sent
}

func TestRunGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	dir := t.TempDir()

	require.NoError(t, runGit(dir, "init", "--quiet", "--initial-branch", "main"))
	require.NoError(t, runGit(dir, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "--quiet",
		"--allow-empty", "-m", "init"))

	// git reports the switch on stderr, which must not count as a failure
	require.NoError(t, runGit(dir, "checkout", "main"))
	require.ErrorContains(t, runGit(dir, "checkout", "feat/does-not-exist"), "git checkout feat/does-not-exist failed")

	// a tag detaches HEAD, which CloneAndBuildContracts uses to skip the pull
	require.NoError(t, runGit(dir, "tag", "v1"))
	require.NoError(t, runGit(dir, "symbolic-ref", "-q", "HEAD"))
	require.NoError(t, runGit(dir, "checkout", "--quiet", "v1"))
	require.Error(t, runGit(dir, "symbolic-ref", "-q", "HEAD"))
}

func TestNpmInstallArgs(t *testing.T) {
	dir := t.TempDir()

	require.Equal(t, []string{"install", "--loglevel=error"}, NpmInstallArgs(dir))

	// with a lock file npm ci installs exactly what it pins and never rewrites it
	require.NoError(t, os.WriteFile(filepath.Join(dir, "package-lock.json"), []byte("{}"), 0600))
	require.Equal(t, []string{"ci", "--loglevel=error"}, NpmInstallArgs(dir))
}
