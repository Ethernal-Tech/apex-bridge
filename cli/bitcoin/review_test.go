package clibitcoin

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	btcsendtx "github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/Ethernal-Tech/apex-bridge/common"
)

var evmRecv = btcsendtx.Receiver{Encoding: btcsendtx.EncodingEVM, Bytes: bytes.Repeat([]byte{0xaa}, 20)}

// depositFixture is a built, unsigned deposit and the request it was built from.
type depositFixture struct {
	signer *Signer
	prov   *fakeProvider
	tx     *btcsendtx.Tx
	req    DepositRequest
}

func newDepositFixture(t *testing.T) *depositFixture {
	t.Helper()

	s := newTestSigner(t, AddressTypeP2WPKH)
	bridgeAddr, _ := bridgeAddress(t, s)
	prov := newFakeProvider()
	prov.fund(s.Address(), s.Script(), 500_000)

	req := DepositRequest{
		BridgeAddr: bridgeAddr, DstChainID: 3, Receiver: evmRecv,
		Amount: 100_000, BridgingFee: 1_000, OperationFee: 500,
	}

	tx, err := btcsendtx.CreateBridgingTx(context.Background(), prov, btcsendtx.BridgingTxDto{
		Network: s.Network(), SenderAddr: s.Address(), BridgeAddr: bridgeAddr, DstChainID: 3,
		Receiver: evmRecv, Amount: 100_000, BridgingFee: 1_000, OperationFee: 500,
	})
	require.NoError(t, err)

	return &depositFixture{signer: s, prov: prov, tx: tx, req: req}
}

// AD-1279: the note is compared with the request field by field, not only the value paid.
func TestCheckDepositComparesEveryNoteField(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		mutate func(r *DepositRequest)
		err    string
	}{
		"destination chain": {func(r *DepositRequest) { r.DstChainID = 4 }, "goes to chain 3, expected 4"},
		"receiver bytes": {func(r *DepositRequest) {
			r.Receiver = btcsendtx.Receiver{Encoding: btcsendtx.EncodingEVM, Bytes: bytes.Repeat([]byte{0xbb}, 20)}
		}, "another receiver"},
		"receiver encoding": {func(r *DepositRequest) {
			r.Receiver = btcsendtx.Receiver{Encoding: btcsendtx.EncodingCardano, Bytes: evmRecv.Bytes}
		}, "another receiver"},
		// the sum stays the same, so only the field comparison can catch these
		"bridging fee":  {func(r *DepositRequest) { r.BridgingFee, r.OperationFee = 500, 1_000 }, "bridging fee 1000, expected 500"},
		"operation fee": {func(r *DepositRequest) { r.BridgingFee, r.OperationFee = 1_500, 0 }, "bridging fee 1000, expected 1500"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newDepositFixture(t)
			_, err := checkDeposit(f.tx, f.signer, f.req)
			require.NoError(t, err)

			tc.mutate(&f.req)
			_, err = checkDeposit(f.tx, f.signer, f.req)
			require.ErrorContains(t, err, tc.err)
		})
	}

	t.Run("operation fee alone", func(t *testing.T) {
		t.Parallel()

		f := newDepositFixture(t)
		// bridging 1000 stays, the operation fee differs and so does V; make V match by moving
		// the amount, so that only the operation fee field can fail
		f.req.OperationFee = 700
		f.req.Amount = 99_800

		_, err := checkDeposit(f.tx, f.signer, f.req)
		require.ErrorContains(t, err, "operation fee 500, expected 700")
	})
}

func TestFundNoteCarriesNoFees(t *testing.T) {
	t.Parallel()

	s := newTestSigner(t, AddressTypeP2WPKH)
	bridgeAddr, _ := bridgeAddress(t, s)
	prov := newFakeProvider()
	prov.fund(s.Address(), s.Script(), 500_000)

	for _, fees := range [][2]uint64{{1_000, 0}, {0, 5}} {
		_, err := SendDeposit(context.Background(), prov, s, DepositRequest{
			BridgeAddr: bridgeAddr, DstChainID: 13, Receiver: evmRecv, Amount: 50_000, Fund: true,
			BridgingFee: fees[0], OperationFee: fees[1],
		})
		require.ErrorContains(t, err, "no fees")
	}

	require.Empty(t, prov.broadcast)
}

// AD-1279: a note that the library built with fees for a fund request is refused by checkDeposit.
func TestCheckDepositFundFees(t *testing.T) {
	t.Parallel()

	f := newDepositFixture(t)

	tx, err := btcsendtx.CreateFundTx(context.Background(), f.prov, btcsendtx.BridgingTxDto{
		Network: f.signer.Network(), SenderAddr: f.signer.Address(), BridgeAddr: f.req.BridgeAddr, DstChainID: 3,
		Receiver: evmRecv, Amount: 50_000, BridgingFee: 1_000,
	})
	require.NoError(t, err)

	req := f.req
	req.Fund, req.Amount, req.BridgingFee, req.OperationFee = true, 50_000, 0, 0

	_, err = checkDeposit(tx, f.signer, req)
	require.ErrorContains(t, err, "bridging fee 1000, expected 0")
}

// AD-1279: the whole transaction is audited, not only the outputs the oracle reads.
func TestAuditOutputs(t *testing.T) {
	t.Parallel()

	t.Run("an extra output is refused", func(t *testing.T) {
		t.Parallel()

		f := newDepositFixture(t)
		f.tx.Packet.UnsignedTx.AddTxOut(wire.NewTxOut(1_000, f.signer.Script()))
		f.tx.Packet.UnsignedTx.AddTxOut(wire.NewTxOut(1_000, f.signer.Script()))
		f.tx.Packet.Outputs = append(f.tx.Packet.Outputs, f.tx.Packet.Outputs[0], f.tx.Packet.Outputs[0])

		_, err := checkDeposit(f.tx, f.signer, f.req)
		require.ErrorContains(t, err, "outputs, expected")
	})

	t.Run("change to another script is refused", func(t *testing.T) {
		t.Parallel()

		f := newDepositFixture(t)
		outs := f.tx.Packet.UnsignedTx.TxOut
		require.Len(t, outs, 3, "bridge, note and change")

		other := newTestSignerKey(t, "0000000000000000000000000000000000000000000000000000000000000009", AddressTypeP2WPKH)
		outs[2].PkScript = other.Script()

		_, err := checkDeposit(f.tx, f.signer, f.req)
		require.ErrorContains(t, err, "change output does not go to the sender")
	})

	t.Run("a fee that is not the reported one is refused", func(t *testing.T) {
		t.Parallel()

		f := newDepositFixture(t)
		f.tx.Packet.UnsignedTx.TxOut[2].Value -= 10_000 // 10,000 sat more fee than reported

		_, err := checkDeposit(f.tx, f.signer, f.req)
		require.ErrorContains(t, err, "not the reported")
	})

	t.Run("plain transfer", func(t *testing.T) {
		t.Parallel()

		s := newTestSigner(t, AddressTypeP2WPKH)
		recvAddr, recvScript := bridgeAddress(t, s)
		prov := newFakeProvider()
		prov.fund(s.Address(), s.Script(), 500_000)

		build := func() *btcsendtx.Tx {
			tx, err := btcsendtx.CreateSendTx(context.Background(), prov, btcsendtx.SendTxDto{
				Network: s.Network(), SenderAddr: s.Address(),
				Receivers: []btcsendtx.SendReceiver{{Addr: recvAddr, Amount: 40_000}},
			})
			require.NoError(t, err)

			return tx
		}
		want := []*wire.TxOut{wire.NewTxOut(40_000, recvScript)}

		require.NoError(t, auditOutputs(build(), s, want))

		tx := build()
		tx.Packet.UnsignedTx.AddTxOut(wire.NewTxOut(10, s.Script()))
		tx.Packet.UnsignedTx.AddTxOut(wire.NewTxOut(10, s.Script()))
		require.ErrorContains(t, auditOutputs(tx, s, want), "outputs, expected")

		tx = build()
		tx.Packet.UnsignedTx.TxOut[0].Value++
		require.ErrorContains(t, auditOutputs(tx, s, want), "output 0 is not what was asked for")

		tx = build()
		tx.Packet.UnsignedTx.TxOut[1].PkScript = recvScript
		require.ErrorContains(t, auditOutputs(tx, s, want), "change output does not go to the sender")

		tx = build()
		tx.Fee++
		require.ErrorContains(t, auditOutputs(tx, s, want), "not the reported")
	})
}

// AD-1279: the refund script is the real first prevout, so the refund check can fail.
func TestCheckDepositUsesTheFirstPrevoutOfThePSBT(t *testing.T) {
	t.Parallel()

	t.Run("another standard script", func(t *testing.T) {
		t.Parallel()

		f := newDepositFixture(t)
		other := newTestSignerKey(t, "0000000000000000000000000000000000000000000000000000000000000009", AddressTypeP2WPKH)
		f.tx.Packet.Inputs[0].WitnessUtxo.PkScript = other.Script()

		_, err := checkDeposit(f.tx, f.signer, f.req)
		require.ErrorContains(t, err, "first input is not the sender")
	})

	t.Run("a script a refund cannot go to", func(t *testing.T) {
		t.Parallel()

		f := newDepositFixture(t)
		// a bare public key script is not a standard refund class
		f.tx.Packet.Inputs[0].WitnessUtxo.PkScript = append(append([]byte{0x21}, bytes.Repeat([]byte{2}, 33)...), 0xac)

		_, err := checkDeposit(f.tx, f.signer, f.req)
		require.ErrorContains(t, err, "cannot receive a refund")
	})

	t.Run("no witness utxo", func(t *testing.T) {
		t.Parallel()

		f := newDepositFixture(t)
		f.tx.Packet.Inputs[0].WitnessUtxo = nil

		_, err := checkDeposit(f.tx, f.signer, f.req)
		require.ErrorContains(t, err, "no witness UTXO")
	})
}

func TestSendDepositChecksTheAmountAgainstTheLimit(t *testing.T) {
	t.Parallel()

	s := newTestSigner(t, AddressTypeP2WPKH)
	bridgeAddr, _ := bridgeAddress(t, s)
	prov := newFakeProvider()
	prov.fund(s.Address(), s.Script(), 500_000)

	for _, amount := range []uint64{0, math.MaxInt64, math.MaxInt64 - 1_000, math.MaxUint64} {
		_, err := SendDeposit(context.Background(), prov, s, DepositRequest{
			BridgeAddr: bridgeAddr, DstChainID: 3, Receiver: evmRecv, Amount: amount, BridgingFee: 1_000, OperationFee: 500,
		})
		require.ErrorContains(t, err, "out of range", amount)
	}

	require.Empty(t, prov.broadcast)
}

func TestFeeLimits(t *testing.T) {
	t.Parallel()

	newEnv := func(t *testing.T) (*Signer, string, *fakeProvider) {
		t.Helper()

		s := newTestSigner(t, AddressTypeP2WPKH)
		addr, _ := bridgeAddress(t, s)
		prov := newFakeProvider()
		prov.fund(s.Address(), s.Script(), 500_000)

		return s, addr, prov
	}

	t.Run("fee above 10 percent of the amount needs force", func(t *testing.T) {
		t.Parallel()

		s, addr, prov := newEnv(t)

		// 1,000 sat sent, a fee of a few hundred sat
		_, err := SendPlain(context.Background(), prov, s, addr, 1_000, SendOptions{})
		require.ErrorContains(t, err, "needs --force")
		require.Empty(t, prov.broadcast)

		var logged string

		res, err := SendPlain(context.Background(), prov, s, addr, 1_000, SendOptions{
			Force: true, Log: func(m string) { logged = m },
		})
		require.NoError(t, err)
		require.Len(t, prov.broadcast, 1)
		require.Contains(t, logged, fmt.Sprintf("network fee %d sat", res.Fee))
		require.Contains(t, logged, "sat/vB")
	})

	t.Run("the fee is printed before the broadcast", func(t *testing.T) {
		t.Parallel()

		s, addr, prov := newEnv(t)

		var broadcastsAtLog = -1

		_, err := SendPlain(context.Background(), prov, s, addr, 100_000, SendOptions{
			Log: func(string) { broadcastsAtLog = len(prov.broadcast) },
		})
		require.NoError(t, err)
		require.Equal(t, 0, broadcastsAtLog)
	})

	t.Run("the fee rate is capped, estimated or given", func(t *testing.T) {
		t.Parallel()

		s, addr, prov := newEnv(t)
		prov.estimate = 1_000 // a node that estimates a fee spike

		_, err := SendPlain(context.Background(), prov, s, addr, 100_000, SendOptions{Force: true})
		require.ErrorContains(t, err, "fee rate", "the default cap of 500 sat/vB applies")
		require.Empty(t, prov.broadcast)

		_, err = SendPlain(context.Background(), prov, s, addr, 100_000, SendOptions{MaxFeeRate: 2_000, Force: true})
		require.NoError(t, err, "a raised cap lets it through")

		// a given rate above the cap
		_, err = SendPlain(context.Background(), prov, s, addr, 100_000, SendOptions{FeeRate: 900, MaxFeeRate: 800, Force: true})
		require.ErrorContains(t, err, "fee rate")
	})

	t.Run("deposit", func(t *testing.T) {
		t.Parallel()

		s, addr, prov := newEnv(t)
		prov.estimate = 1_000

		_, err := SendDeposit(context.Background(), prov, s, DepositRequest{
			BridgeAddr: addr, DstChainID: 3, Receiver: evmRecv, Amount: 100_000, BridgingFee: 1_000,
			SendOptions: SendOptions{Force: true},
		})
		require.ErrorContains(t, err, "fee rate")
		require.Empty(t, prov.broadcast)
	})
}

func TestFeeFlagsValidate(t *testing.T) {
	t.Parallel()

	require.NoError(t, (&FeeFlags{MaxFeeRate: 500}).Validate())
	require.NoError(t, (&FeeFlags{FeeRate: 500, MaxFeeRate: 500}).Validate())
	require.Error(t, (&FeeFlags{FeeRate: -1, MaxFeeRate: 500}).Validate())
	require.Error(t, (&FeeFlags{FeeRate: math.NaN(), MaxFeeRate: 500}).Validate())
	require.Error(t, (&FeeFlags{MaxFeeRate: 0}).Validate())
	require.ErrorContains(t, (&FeeFlags{FeeRate: 600, MaxFeeRate: 500}).Validate(), "above --btc-max-fee-rate")
}

// node counts the requests it gets: a command that refuses must not talk to the node at all.
func countingNode(t *testing.T) (url string, requests *atomic.Int64) {
	t.Helper()

	var n atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	return srv.URL, &n
}

// AD-1279: the hot wallet increment and the fee top-up refuse when Blade holds other addresses
// than the validator keys give, before any request to the node.
func TestHotWalletIncrementRefusesAMismatchWithBlade(t *testing.T) {
	t.Parallel()

	nodeURL, requests := countingNode(t)
	data := validatorData(t, 4)
	good, err := ResolveBridgeAddresses(context.Background(),
		&fakeReader{validators: data, registered: true, chain: RegisteredChain{ChainType: common.ChainTypeBitcoin}},
		testConverter(t), "bitcoin")
	require.NoError(t, err)

	wrong := newTestSignerKey(t, "0000000000000000000000000000000000000000000000000000000000000007", AddressTypeP2TR)
	require.NotEqual(t, good.Bridge, wrong.Address())

	for name, registered := range map[string]RegisteredChain{
		"bridging address": {ChainType: common.ChainTypeBitcoin, AddressMultisig: wrong.Address()},
		"fee address":      {ChainType: common.ChainTypeBitcoin, AddressMultisig: good.Bridge, AddressFeePayer: wrong.Address()},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p := &hotWalletIncrementParams{
				blade: BladeFlags{
					BridgeNodeURL: "http://127.0.0.1:10001", BridgeSCAddr: DefaultBridgeSCAddress,
					ChainID: "bitcoin", ChainIDsConfig: chainIDsFile(t),
					NewReader: func(string, ethAddress) (ChainReader, error) {
						return &fakeReader{validators: data, registered: true, chain: registered}, nil
					},
				},
				node: NodeFlags{URL: nodeURL}, key: KeyFlags{Key: testKey}, fee: FeeFlags{MaxFeeRate: 500},
				addressType: "p2wpkh", amount: MinHotWalletIncrementSats,
			}
			require.NoError(t, p.validateFlags())

			_, err := p.Execute(&nullOutputter{})
			require.ErrorContains(t, err, "on Blade is")
			require.EqualValues(t, 0, requests.Load(), "nothing may reach the node")
		})
	}
}

// AD-1279: key and auth files.
func TestSecretFilesMustBePrivate(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write := func(name string, mode os.FileMode, content string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(content), mode))
		require.NoError(t, os.Chmod(p, mode))

		return p
	}

	good := write("good", 0o600, testKey+"\n")
	got, err := ResolveSecret("key", "", "key-file", good)
	require.NoError(t, err)
	require.Equal(t, testKey, got)

	for _, mode := range []os.FileMode{0o640, 0o604, 0o644, 0o660, 0o666} {
		p := write(fmt.Sprintf("m%o", mode), mode, testKey)
		_, err := ResolveSecret("key", "", "key-file", p)
		require.ErrorContains(t, err, "readable by group or others", "%o", mode)
		require.NotContains(t, err.Error(), testKey)
	}

	_, err = ResolveSecret("key", "", "key-file", dir)
	require.ErrorContains(t, err, "not a regular file")

	// the same rule for the node auth file
	loose := write("auth", 0o644, "user:pass")
	n := NodeFlags{URL: "http://127.0.0.1:1", AuthFile: loose}
	require.ErrorContains(t, n.Validate(), "readable by group or others")

	tight := write("auth600", 0o600, "user:pass")
	n = NodeFlags{URL: "http://127.0.0.1:1", AuthFile: tight}
	require.NoError(t, n.Validate())
}

func TestKeyFlagsSources(t *testing.T) {
	t.Setenv("BTC_TEST_KEY", testKey)

	p := filepath.Join(t.TempDir(), "k")
	require.NoError(t, os.WriteFile(p, []byte(testKey), 0o600))

	want := newTestSigner(t, AddressTypeP2WPKH).Address()

	for name, k := range map[string]KeyFlags{
		"literal": {Key: testKey}, "env": {Key: "env:BTC_TEST_KEY"}, "file": {KeyFile: p},
	} {
		s, err := k.Signer("p2wpkh", btccommon.NetworkRegtest)
		require.NoError(t, err, name)
		require.Equal(t, want, s.Address(), name)
	}

	_, err := (&KeyFlags{Key: "env:BTC_TEST_KEY_UNSET"}).Signer("p2wpkh", btccommon.NetworkRegtest)
	require.ErrorContains(t, err, "empty or not set")

	_, err = (&KeyFlags{Key: testKey, KeyFile: p}).Signer("p2wpkh", btccommon.NetworkRegtest)
	require.ErrorContains(t, err, "only one of")

	// the error names the flag the command registered
	k := KeyFlags{keyFlag: "btc-key", fileFlag: "btc-key-file"}
	_, err = k.Signer("p2wpkh", btccommon.NetworkRegtest)
	require.ErrorContains(t, err, "--btc-key not specified")

	k.Key = "nothex"
	_, err = k.Signer("p2wpkh", btccommon.NetworkRegtest)
	require.ErrorContains(t, err, "--btc-key:")
}

func TestNodeAuthNeedsItsURL(t *testing.T) {
	t.Parallel()

	n := NodeFlags{suffix: "-dst", Auth: "u:p"}
	require.ErrorContains(t, n.ValidateOptional(), "--btc-node-auth-dst")

	n = NodeFlags{suffix: "-dst", AuthFile: "/x"}
	require.Error(t, n.ValidateOptional())

	n = NodeFlags{suffix: "-dst", Insecure: true}
	require.Error(t, n.ValidateOptional())

	require.NoError(t, (&NodeFlags{suffix: "-dst"}).ValidateOptional())
	require.NoError(t, (&NodeFlags{suffix: "-dst", URL: "http://127.0.0.1:1", Auth: "u:p"}).ValidateOptional())
}

func TestCredentialsNeedASafeTransport(t *testing.T) {
	t.Parallel()

	for url, safe := range map[string]bool{
		"https://8.8.8.8:8332":    true,
		"http://[fd00::1]:8332":   true,
		"http://127.0.0.1:8332":   true,
		"http://localhost:8332":   true,
		"http://[::1]:8332":       true,
		"http://10.1.2.3:8332":    true,
		"http://172.16.0.5:8332":  true,
		"http://192.168.1.9:8332": true,
		"http://8.8.8.8:8332":     false,
		"http://172.32.0.1:8332":  false,
		"http://169.254.1.1:8332": false,
		"http://LocalHost:8332":   true,
	} {
		n := NodeFlags{URL: url, Auth: "topuser:s3cretw0rd"}
		err := n.Validate()

		if safe {
			require.NoError(t, err, url)
		} else {
			require.ErrorContains(t, err, "btc-node-insecure", url)
			require.NotContains(t, err.Error(), "s3cretw0rd")
		}

		// the override
		n.Insecure = true
		require.NoError(t, n.Validate(), url)

		// without credentials there is nothing to protect
		require.NoError(t, (&NodeFlags{URL: url}).Validate(), url)
	}
}

// AD-1279: the key is not in String, nor in any error of NewSigner or Sign.
func TestKeyNeverLeaks(t *testing.T) {
	t.Parallel()

	secret := "00000000000000000000000000000000000000000000000000000000deadbeef"

	s, err := NewSigner(secret, AddressTypeP2TR, btccommon.NetworkRegtest)
	require.NoError(t, err)

	for _, out := range []string{
		s.String(), s.GoString(), fmt.Sprint(s), fmt.Sprintf("%+v", s), fmt.Sprintf("%#v", s), fmt.Sprintf("%v", *s),
	} {
		require.NotContains(t, out, "deadbeef")
		require.NotContains(t, out, secret)
	}

	for _, bad := range []string{
		secret + "00", secret[:62], "zz" + secret[2:],
		"ffffffffffffffffffffffffffffffffffffffffffffffffffffffffdeadbeef",
		"0000000000000000000000000000000000000000000000000000000000000000",
	} {
		_, err := NewSigner(bad, AddressTypeP2TR, btccommon.NetworkRegtest)
		require.Error(t, err)
		require.NotContains(t, err.Error(), bad)
		require.NotContains(t, err.Error(), "deadbeef")
	}

	// Sign errors name the address, never the key
	prov := newFakeProvider()
	other := newTestSigner(t, AddressTypeP2TR)
	prov.fund(other.Address(), other.Script(), 100_000)

	tx, err := btcsendtx.CreateSendTx(context.Background(), prov, btcsendtx.SendTxDto{
		Network: other.Network(), SenderAddr: other.Address(), SenderTaprootKey: other.TaprootKey(),
		Receivers: []btcsendtx.SendReceiver{{Addr: other.Address(), Amount: 50_000}},
	})
	require.NoError(t, err)

	_, err = s.Sign(tx.Packet)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "deadbeef")
	require.NotContains(t, err.Error(), secret)

	_ = btcwallet.XOnlyPubKeySize
}

func TestNegativeAmountsAreRejected(t *testing.T) {
	t.Parallel()

	require.ErrorContains(t, ValidateDepositAmount(0, false), "greater than 0")
}

// AD-1279: the CLI and the library agree on the transport: whatever Validate accepts, NewProvider
// builds, and a refusal comes before any request.
func TestNewProviderFollowsTheCLITransportRule(t *testing.T) {
	t.Parallel()

	for _, url := range []string{"http://10.1.2.3:8332", "http://192.168.1.9:8332", "http://LocalHost:8332"} {
		n := NodeFlags{URL: url, Auth: "u:p"}
		require.NoError(t, n.Validate(), url)

		_, err := n.NewProvider(btccommon.NetworkRegtest)
		require.NoError(t, err, "a private host is allowed by the CLI, so the library must allow it: %s", url)
	}

	// a public host needs --btc-node-insecure, for both the CLI and the library
	n := NodeFlags{URL: "http://8.8.8.8:8332", Auth: "u:p"}
	require.Error(t, n.Validate())

	_, err := n.NewProvider(btccommon.NetworkRegtest)
	require.Error(t, err, "the library refuses it too")

	n.Insecure = true
	require.NoError(t, n.Validate())

	_, err = n.NewProvider(btccommon.NetworkRegtest)
	require.NoError(t, err)

	// an API key in the path over plain http to a public host is refused, with no credentials
	n = NodeFlags{URL: "http://8.8.8.8:8332/secretapikey"}
	require.Error(t, n.Validate())
}

// AD-1279: userinfo in the url counts as credentials.
func TestUserinfoInTheURLIsACredential(t *testing.T) {
	t.Parallel()

	n := NodeFlags{URL: "http://topuser:s3cretw0rd@8.8.8.8:8332"}
	err := n.Validate()
	require.ErrorContains(t, err, "btc-node-insecure")
	require.NotContains(t, err.Error(), "s3cretw0rd")

	require.NoError(t, (&NodeFlags{URL: "http://topuser:s3cretw0rd@10.0.0.1:8332"}).Validate())

	n.Insecure = true
	require.NoError(t, n.Validate())
}

func TestForceHelpMentionsSmallDeposits(t *testing.T) {
	t.Parallel()

	cmd := &cobra.Command{}
	(&FeeFlags{}).RegisterFlags(cmd)
	require.Contains(t, cmd.Flags().Lookup("force").Usage, "small test deposits")
}
