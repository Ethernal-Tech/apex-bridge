package ethcontracts

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os/exec"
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
	t       *testing.T
	lock    sync.Mutex
	methods []string
	sentTxs []*types.Transaction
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

		resp["result"] = map[string]any{
			"transactionHash":   hash,
			"transactionIndex":  "0x0",
			"blockHash":         ethcommon.Hash{1},
			"blockNumber":       "0x10",
			"cumulativeGasUsed": "0x5208",
			"gasUsed":           "0x5208",
			"status":            "0x1",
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
			context.Background(), implementation, proxy, big.NewInt(7))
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
}
