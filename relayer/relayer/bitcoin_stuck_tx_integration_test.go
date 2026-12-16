//go:build integration

package relayer

import (
	"context"
	"crypto/sha256"
	"math"
	"os"
	"os/exec"
	"testing"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/testutil/regtest"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/txbuilder"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

// buildStuck builds a batch with a P2A anchor in b and in cancel_b (the shape the CPFP child
// needs) that pays about bRate sat/vB, and a cancel_b that pays enough to replace b alone but not
// b with a boost. cancel_b is final CancelAfterBlocks (6) blocks after the current height.
func (r *regtestBatch) buildStuck(t *testing.T, node *regtest.Node, sats int64, bRate float64) {
	t.Helper()

	receiver, err := btcwallet.PkScriptFromAddress(node.NewAddress(t), btccommon.NetworkRegtest)
	require.NoError(t, err)

	var bFee, cancelFee int64 = 1000, 1500

	for range 2 { // the fees do not change the sizes, the second pass has the sized fees
		tx := wire.NewMsgTx(btcwallet.BatchTxVersion)

		for _, out := range []wire.OutPoint{r.bridgeOut, r.feeOut} {
			in := wire.NewTxIn(&out, nil, nil)
			in.Sequence = txbuilder.BatchSequence

			tx.AddTxIn(in)
		}

		feeChange := r.feeValue - txbuilder.AnchorValue - bFee

		tx.AddTxOut(wire.NewTxOut(sats, receiver))
		tx.AddTxOut(wire.NewTxOut(r.bridgeValue-sats, r.bridge.PkScript()))
		tx.AddTxOut(wire.NewTxOut(feeChange, r.fee.PkScript()))
		tx.AddTxOut(wire.NewTxOut(txbuilder.AnchorValue, txbuilder.AnchorScript()))

		cancel := wire.NewMsgTx(btcwallet.BatchTxVersion)
		cancelIn := wire.NewTxIn(&r.feeOut, nil, nil)
		cancelIn.Sequence = txbuilder.BatchSequence

		cancel.AddTxIn(cancelIn)
		cancel.AddTxOut(wire.NewTxOut(r.feeValue-txbuilder.AnchorValue-cancelFee, r.fee.PkScript()))
		cancel.AddTxOut(wire.NewTxOut(txbuilder.AnchorValue, txbuilder.AnchorScript()))

		cancel.LockTime = uint32(node.BlockCount(t)) + 6

		batch := &btcwallet.Batch{
			Tx:      tx,
			Amounts: []int64{r.bridgeValue, r.feeValue},
			Groups:  []btcwallet.InputGroup{btcwallet.GroupBridging, btcwallet.GroupFee},
			Bridge:  r.bridge,
			Fee:     r.fee,
			Cancel:  cancel,
		}

		vsize, cancelVSize, err := batch.SignedVSize()
		require.NoError(t, err)

		// b pays bRate; the fee that b pays is the fee inputs it spends minus its fee change,
		// plus what the bridging inputs leave: sats + bridge change = bridgeValue, so only
		// feeValue - feeChange - anchor remains
		bFee = int64(math.Ceil(float64(vsize) * bRate))
		// cancel_b out-pays b (plus the incremental relay fee) but not b together with a boost
		cancelFee = bFee + int64(cancelVSize)*3/2

		r.record, err = btcwallet.EncodeBatch(batch)
		require.NoError(t, err)
	}

	r.decoded, err = btcwallet.DecodeBatch(r.record)
	require.NoError(t, err)
}

// requireBitcoind skips the test when there is no bitcoind to start.
func requireBitcoind(t *testing.T) {
	t.Helper()

	if bin := os.Getenv(regtest.EnvBitcoind); bin != "" {
		if _, err := os.Stat(bin); err == nil {
			return
		}
	} else if _, err := exec.LookPath("bitcoind"); err == nil {
		return
	}

	t.Skip("bitcoind not found (set BITCOIND_BINARY or add it to PATH)")
}

type stuckIntegrationEnv struct {
	node    *regtest.Node
	client  *provider.BitcoindClient
	ops     *BitcoinChainOperations
	routine *stuckTxRoutine
	r       *regtestBatch
}

// newStuckIntegration starts a node that does not mine transactions below minBlockFeeSatVB, funds
// the relayer wallet and submits one cheap batch.
func newStuckIntegration(t *testing.T, minBlockFee string) *stuckIntegrationEnv {
	t.Helper()

	requireBitcoind(t)

	node := regtest.StartLocal(t, "-blockmintxfee="+minBlockFee)
	r := newRegtestFixture(t, node)

	raw := sha256.Sum256([]byte("relayer-it-key"))

	signer, err := bitcointx.NewRelayerSigner(raw[:])
	require.NoError(t, err)

	address, err := signer.Address(btccommon.NetworkRegtest)
	require.NoError(t, err)

	node.Fund(t, address, 300_000)
	node.Mine(t, 1)

	r.buildStuck(t, node, 250_000, 1.2)

	ops, client := newRegtestOps(t, node)
	ops.logger = hclog.NewNullLogger()

	require.NoError(t, ops.SendTx(context.Background(), nil, r.confirmed(t, 1, 0, 1, 2)))

	cfg := testStuckCfg()
	cfg.MaxBoostFeeSats = 20_000
	feeCfg := bitcointx.FeeRate{MinRelayFeeSatPerKvB: 1000, IncrementalRelayFeeSatPerKvB: 1000}

	return &stuckIntegrationEnv{
		node: node, client: client, ops: ops, r: r,
		routine: newStuckTxRoutine("btc", client, ops.store, signer, address, cfg, feeCfg, hclog.NewNullLogger(), nil),
	}
}

// advance mines n blocks, one at a time, and lets the routine act after each.
func (e *stuckIntegrationEnv) advance(t *testing.T, n int) {
	t.Helper()

	for range n {
		e.node.Mine(t, 1)
		require.NoError(t, e.routine.step(context.Background(), e.node.BlockCount(t)))
	}
}

func (e *stuckIntegrationEnv) status(t *testing.T, id chainhash.Hash) provider.TxState {
	t.Helper()

	st, err := e.client.GetTxStatus(context.Background(), id)
	require.NoError(t, err)

	return st.State
}

// A batch that pays 1.2 sat/vB is not mined by a node that wants 1.5; the boost at +3 lifts the
// package of b and its child above that, and the next block confirms both.
func TestIntegrationBitcoinStuckTxBoostThenConfirm(t *testing.T) {
	e := newStuckIntegration(t, "0.000015")
	b, cancel := e.r.decoded.TxHash(), e.r.decoded.Cancel.TxHash()

	e.advance(t, 2)
	require.Equal(t, provider.TxStateMempool, e.status(t, b), "stuck: below the block minimum")

	sub, err := e.ops.store.Get()
	require.NoError(t, err)
	require.Nil(t, sub.Boost)

	// the block of H+3: the routine boosts, the next block mines the package
	e.advance(t, 1)

	sub, err = e.ops.store.Get()
	require.NoError(t, err)
	require.NotNil(t, sub.Boost)
	require.True(t, sub.Boost.Accepted)
	require.Equal(t, provider.TxStateMempool, e.status(t, mustHash(sub.Boost.TxID)))

	e.advance(t, 1)

	require.Equal(t, provider.TxStateConfirmed, e.status(t, b))
	require.Equal(t, provider.TxStateConfirmed, e.status(t, mustHash(sub.Boost.TxID)))

	// confirmed: the routine does nothing more, in particular it never cancels
	e.advance(t, 7)

	sub, err = e.ops.store.Get()
	require.NoError(t, err)
	require.False(t, sub.CancelStarted)
	require.Equal(t, provider.TxStateNotFound, e.status(t, cancel))
}

// With a node that wants 3 sat/vB the boost (about 1.8) does not help either; at +6 cancel_b alone
// cannot replace b and its boost, so it goes with a child of its own as a package, which pays
// enough and is mined.
func TestIntegrationBitcoinStuckTxBoostThenCancel(t *testing.T) {
	e := newStuckIntegration(t, "0.00003")
	b, cancel := e.r.decoded.TxHash(), e.r.decoded.Cancel.TxHash()

	e.advance(t, 3)

	sub, err := e.ops.store.Get()
	require.NoError(t, err)
	require.NotNil(t, sub.Boost)
	require.True(t, sub.Boost.Accepted)

	boostID := mustHash(sub.Boost.TxID)

	e.advance(t, 2)
	require.Equal(t, provider.TxStateMempool, e.status(t, b))
	require.Equal(t, provider.TxStateMempool, e.status(t, boostID))

	// the block of H+6 makes cancel_b final: the routine sends the package; the next block mines it
	e.advance(t, 1)

	sub, err = e.ops.store.Get()
	require.NoError(t, err)
	require.True(t, sub.CancelStarted)
	require.NotNil(t, sub.CancelBoost, "cancel_b alone cannot replace b with its boost")
	require.True(t, sub.CancelBoost.Accepted)
	require.Equal(t, provider.TxStateMempool, e.status(t, cancel))
	require.Equal(t, provider.TxStateNotFound, e.status(t, b), "b and its boost were replaced")
	require.Equal(t, provider.TxStateNotFound, e.status(t, boostID))

	e.advance(t, 1)

	require.Equal(t, provider.TxStateConfirmed, e.status(t, cancel))
	require.Equal(t, provider.TxStateNotFound, e.status(t, b))
}

func mustHash(s string) chainhash.Hash {
	h, _ := chainhash.NewHashFromStr(s)

	return *h
}
