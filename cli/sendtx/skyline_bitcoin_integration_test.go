//go:build integration

package clisendtx

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"math/big"
	"testing"
	"time"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	btcsendtx "github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/testutil/regtest"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/stretchr/testify/require"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	clibitcoin "github.com/Ethernal-Tech/apex-bridge/cli/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
)

// Smoke test of `sendtx skyline bitcoin` and of the wait on a Bitcoin destination on regtest.
// Run it with a bitcoind binary:
//
//	BITCOIND_BINARY=<path>/bitcoind go test -tags "testenv integration" -run Integration ./cli/sendtx/

type stubOutputter struct{ out bytes.Buffer }

func (*stubOutputter) SetError(error)                         {}
func (*stubOutputter) SetCommandResult(common.ICommandResult) {}
func (*stubOutputter) WriteOutput()                           {}
func (*stubOutputter) WriteCommandResult(common.ICommandResult) {
}
func (o *stubOutputter) Write(p []byte) (int, error) { return o.out.Write(p) }

func randomKey(t *testing.T) string {
	t.Helper()

	b := make([]byte, 32)
	_, err := rand.Read(b)
	require.NoError(t, err)

	b[0] &= 0x7f // far below the group order

	return hex.EncodeToString(b)
}

// bridgeScripts derives the bridging and fee address the way the batcher does.
func bridgeScripts(t *testing.T) (bridge, fee string) {
	t.Helper()

	data := make([]eth.ValidatorChainData, 4)

	for i := range data {
		w, err := btcwallet.GenerateWallet()
		require.NoError(t, err)

		data[i].Key = [4]*big.Int{
			new(big.Int).SetBytes(w.MultiSig.PublicKey().Bytes()),
			new(big.Int).SetBytes(w.Fee.PublicKey().Bytes()),
			big.NewInt(0), big.NewInt(0),
		}
	}

	scripts, err := bitcointx.DeriveBridgeScripts(data)
	require.NoError(t, err)

	bridge, fee, err = scripts.Addresses(btccommon.NetworkRegtest)
	require.NoError(t, err)

	return bridge, fee
}

func newRegtestProvider(t *testing.T, node *regtest.Node) *provider.BitcoindClient {
	t.Helper()

	prov, err := provider.NewBitcoindClient(provider.BitcoindConfig{
		Network: btccommon.NetworkRegtest, URL: node.RPCURL, User: node.RPCUser, Password: node.RPCPassword,
		Retry: provider.RetryConfig{RetryCount: 120, RetryWait: 250 * time.Millisecond},
	})
	require.NoError(t, err)

	return prov
}

func TestIntegrationSendTxSkylineBitcoin(t *testing.T) {
	node := regtest.Start(t)
	prov := newRegtestProvider(t, node)
	bridgeAddress, _ := bridgeScripts(t)

	bridgeScript, err := btcwallet.PkScriptFromAddress(bridgeAddress, btccommon.NetworkRegtest)
	require.NoError(t, err)

	for _, dst := range []struct {
		name, chain, receiver string
		amount                string
	}{
		{"evm", "nexus", evmReceiver, "123456"},     // not a multiple of 100: fine for EVM
		{"cardano", "prime", primeAddr, "123400"},   // multiple of 100: needed for Cardano
		{"solana", "solana", solanaPubKey, "50000"}, // base58 32-byte key
	} {
		for _, typ := range []string{"p2wpkh", "p2tr"} {
			t.Run(dst.name+"/"+typ, func(t *testing.T) {
				keyHex := randomKey(t)
				signer, err := clibitcoin.NewSigner(keyHex, clibitcoin.AddressType(typ), btccommon.NetworkRegtest)
				require.NoError(t, err)

				node.Fund(t, signer.Address(), 1_000_000)

				p := &sendSkylineTxParams{
					txType:             common.ChainTypeBitcoinStr,
					privateKeyRaw:      keyHex,
					receivers:          []string{dst.receiver + ":" + dst.amount},
					chainIDSrc:         "bitcoin",
					chainIDDst:         dst.chain,
					feeString:          "1000",
					operationFeeString: "250",
					tokenFullNameDst:   "lovelace",
					chainIDsConfig:     chainIDsConfigFile(t),
					multisigAddrSrc:    bridgeAddress,
					btcAddressType:     typ,
					btcFee:             clibitcoin.FeeFlags{FeeRate: 3, MaxFeeRate: 500},
					btcNodeSrc: clibitcoin.NodeFlags{
						URL: node.RPCURL, Auth: node.RPCUser + ":" + node.RPCPassword,
					},
				}
				require.NoError(t, p.validateFlags())

				res, err := p.Execute(&stubOutputter{})
				require.NoError(t, err)

				out, ok := res.(CmdResult)
				require.True(t, ok)
				require.Equal(t, signer.Address(), out.SenderAddr)

				node.Mine(t, 1)

				// the transaction on the chain is a deposit as the oracle reads it
				txid := mustHash(t, out.TxHash)
				tx, err := prov.GetTx(context.Background(), txid)
				require.NoError(t, err)

				deposit, err := btcsendtx.ParseDeposit(tx, [][]byte{bridgeScript}, signer.Script())
				require.NoError(t, err)

				amount, _ := new(big.Int).SetString(dst.amount, 10)

				require.Equal(t, btcsendtx.TypeBridge, deposit.Note.Type)
				require.EqualValues(t, amount.Int64(), deposit.BridgedAmount)
				require.EqualValues(t, amount.Int64()+1250, deposit.Value)
				require.EqualValues(t, 1000, deposit.Note.BridgingFee)
				require.EqualValues(t, 250, deposit.Note.OperationFee)
				require.EqualValues(t, p.chainIDConverter.ToChainIDNum(dst.chain), deposit.Note.DestChainID)
				require.Equal(t, signer.Script(), deposit.RefundScript)

				// exactly one output pays the bridge
				paid := 0

				for _, o := range tx.TxOut {
					if bytes.Equal(o.PkScript, bridgeScript) {
						paid++
					}
				}

				require.Equal(t, 1, paid)
			})
		}
	}
}

func TestIntegrationWaitForBitcoinDestination(t *testing.T) {
	node := regtest.Start(t)
	prov := newRegtestProvider(t, node)

	receiver := node.NewAddress(t)
	// the receiver already holds funds: they must not count
	node.Fund(t, receiver, 20_000)

	done := make(chan error, 1)

	go func() {
		done <- waitForBitcoinSkylineTx(context.Background(), prov, []*receiverAmount{
			{ReceiverAddr: receiver, Amount: big.NewInt(50_000)},
		})
	}()

	// let the wait read the starting balance, then pay the address directly
	time.Sleep(2 * time.Second)

	select {
	case err := <-done:
		require.FailNow(t, "the wait ended before the funds arrived", "%v", err)
	default:
	}

	node.Fund(t, receiver, 50_000)

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(90 * time.Second):
		require.FailNow(t, "the wait did not see the funds")
	}
}
