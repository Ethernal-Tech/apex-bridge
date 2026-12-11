package clibridgeadmin

import (
	"context"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	clibitcoin "github.com/Ethernal-Tech/apex-bridge/cli/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
)

func btcConverter(t *testing.T) *common.ChainIDConverter {
	t.Helper()

	p := filepath.Join(t.TempDir(), "c.json")
	require.NoError(t, os.WriteFile(p, []byte(`{"chainIDs":[
		{"chainID":"prime","chainIDNum":1,"chainType":"cardano"},
		{"chainID":"bitcoin","chainIDNum":13,"chainType":"bitcoin","bitcoinNetwork":"regtest"}]}`), 0o600))

	cfg, err := common.LoadChainIDsConfig(p, "")
	require.NoError(t, err)

	return cfg.ToChainIDConverter()
}

type stubReader struct {
	data  []eth.ValidatorChainData
	chain clibitcoin.RegisteredChain
}

func (r stubReader) ValidatorsChainData(context.Context, uint8) ([]eth.ValidatorChainData, error) {
	return r.data, nil
}

func (r stubReader) RegisteredChain(context.Context, uint8) (clibitcoin.RegisteredChain, bool, error) {
	c := r.chain
	c.ChainType = common.ChainTypeBitcoin

	return c, true, nil
}

func validators(t *testing.T, n int) []eth.ValidatorChainData {
	t.Helper()

	data := make([]eth.ValidatorChainData, n)

	for i := range data {
		w, err := btcwallet.GenerateWallet()
		require.NoError(t, err)

		data[i].Key = [4]*big.Int{
			new(big.Int).SetBytes(w.MultiSig.PublicKey().Bytes()),
			new(big.Int).SetBytes(w.Fee.PublicKey().Bytes()), big.NewInt(0), big.NewInt(0),
		}
	}

	return data
}

func wei(sats int64) *big.Int { return new(big.Int).Mul(big.NewInt(sats), big.NewInt(1e10)) }

func TestValidateBitcoinDefund(t *testing.T) {
	t.Parallel()

	conv := btcConverter(t)
	addr := "bcrt1qw508d6qejxtdg4y5r3zarvary0c5xw7kygt080"
	zero := big.NewInt(0)

	require.NoError(t, validateBitcoinDefund(conv, "bitcoin", wei(100_000), zero, 0, addr))

	// not a whole satoshi
	require.ErrorContains(t, validateBitcoinDefund(conv, "bitcoin", big.NewInt(5), zero, 0, addr), "whole number")
	// dust
	require.ErrorContains(t, validateBitcoinDefund(conv, "bitcoin", wei(100), zero, 0, addr), "dust")
	// no wrapped token or colored token on bitcoin
	require.ErrorContains(t, validateBitcoinDefund(conv, "bitcoin", wei(100_000), big.NewInt(1), 0, addr), "only its currency")
	require.ErrorContains(t, validateBitcoinDefund(conv, "bitcoin", wei(100_000), zero, 2, addr), "only its currency")
	// address of another network
	require.ErrorContains(t, validateBitcoinDefund(conv, "bitcoin", wei(100_000), zero, 0,
		"bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"), "--addr")
}

func TestValidateBitcoinTokenQuantity(t *testing.T) {
	t.Parallel()

	require.NoError(t, validateBitcoinTokenQuantity(wei(5), false))
	require.NoError(t, validateBitcoinTokenQuantity(new(big.Int).Neg(wei(5)), false))
	require.ErrorContains(t, validateBitcoinTokenQuantity(wei(5), true), "no wrapped token")
	require.ErrorContains(t, validateBitcoinTokenQuantity(big.NewInt(3), false), "whole number")
}

func TestValidateBitcoinAdditionalFlags(t *testing.T) {
	t.Parallel()

	conv := btcConverter(t)
	data := validators(t, 4)
	scripts, err := bitcointx.DeriveBridgeScripts(data)
	require.NoError(t, err)

	bridge, fee, err := scripts.Addresses(btccommon.NetworkRegtest)
	require.NoError(t, err)

	require.NoError(t, validateBitcoinAdditionalFlags(conv, "bitcoin", bridge, fee))
	require.ErrorContains(t, validateBitcoinAdditionalFlags(conv, "bitcoin", bridge, bridge), "must differ")
	require.ErrorContains(t, validateBitcoinAdditionalFlags(conv, "bitcoin", "bcrt1qw508d6qejxtdg4y5r3zarvary0c5xw7kygt080", fee), "taproot")
	require.ErrorContains(t, validateBitcoinAdditionalFlags(conv, "bitcoin", bridge, "junk"), "--fee-addr")
}

// Guard: set-additional-data must not store an address the validator keys do not give.
func TestCheckBitcoinAdditionalData(t *testing.T) {
	t.Parallel()

	conv := btcConverter(t)
	data := validators(t, 4)
	scripts, err := bitcointx.DeriveBridgeScripts(data)
	require.NoError(t, err)

	bridge, fee, err := scripts.Addresses(btccommon.NetworkRegtest)
	require.NoError(t, err)

	reader := stubReader{data: data}
	ctx := context.Background()

	require.NoError(t, checkBitcoinAdditionalData(ctx, reader, conv, "bitcoin", bridge, fee))

	// the fee address in the bridging slot, and an address of other validators
	require.ErrorContains(t, checkBitcoinAdditionalData(ctx, reader, conv, "bitcoin", fee, fee), "--bridging-addr")

	other, err := bitcointx.DeriveBridgeScripts(validators(t, 4))
	require.NoError(t, err)

	ob, of, err := other.Addresses(btccommon.NetworkRegtest)
	require.NoError(t, err)
	require.Error(t, checkBitcoinAdditionalData(ctx, reader, conv, "bitcoin", ob, of))
	require.ErrorContains(t, checkBitcoinAdditionalData(ctx, reader, conv, "bitcoin", bridge, of), "--fee-addr")
}

type captureOut struct{ b []byte }

func (*captureOut) SetError(error)                           {}
func (*captureOut) SetCommandResult(common.ICommandResult)   {}
func (*captureOut) WriteOutput()                             {}
func (*captureOut) WriteCommandResult(common.ICommandResult) {}
func (c *captureOut) Write(p []byte) (int, error) {
	c.b = append(c.b, p...)

	return len(p), nil
}

func TestPrintBitcoinChainData(t *testing.T) {
	t.Parallel()

	data := validators(t, 3)
	out := &captureOut{}

	require.NoError(t, printBitcoinChainData("bitcoin", data, btccommon.NetworkRegtest, "regB", "regF", out))
	s := string(out.b)
	require.Contains(t, s, "PaymentKey=")
	require.Contains(t, s, "FeeKey=")
	require.Contains(t, s, "bcrt1p")
	require.Contains(t, s, "regB")

	// a malformed registration prints no address
	data[0].Key[2] = big.NewInt(1)
	require.Error(t, printBitcoinChainData("bitcoin", data, btccommon.NetworkRegtest, "", "", &captureOut{}))
}

func TestBitcoinFeeTopUpValidate(t *testing.T) {
	t.Parallel()

	good := func() *bitcoinFeeTopUpParams {
		p := &bitcoinFeeTopUpParams{
			key: clibitcoin.KeyFlags{Key: "0000000000000000000000000000000000000000000000000000000000000001"},
			fee: clibitcoin.FeeFlags{MaxFeeRate: 500}, addressType: "p2wpkh", amount: 5000,
			node: clibitcoin.NodeFlags{URL: "http://127.0.0.1:18443"},
		}
		p.blade = clibitcoin.BladeFlags{
			BridgeNodeURL: "http://127.0.0.1:10001", BridgeSCAddr: clibitcoin.DefaultBridgeSCAddress, ChainID: "bitcoin",
		}
		cfg := filepath.Join(t.TempDir(), "c.json")
		require.NoError(t, os.WriteFile(cfg, []byte(`{"chainIDs":[{"chainID":"bitcoin","chainIDNum":13,"chainType":"bitcoin","bitcoinNetwork":"regtest"}]}`), 0o600))
		p.blade.ChainIDsConfig = cfg

		return p
	}

	require.NoError(t, good().ValidateFlags())

	p := good()
	p.amount = 0
	require.ErrorContains(t, p.ValidateFlags(), "--amount")

	p = good()
	p.key = clibitcoin.KeyFlags{}
	require.ErrorContains(t, p.ValidateFlags(), "--key")
}

// AD-1279: the fee top-up refuses when Blade holds other addresses than the validator keys give,
// before any request to the node.
func TestBitcoinFeeTopUpRefusesAMismatchWithBlade(t *testing.T) {
	t.Parallel()

	var requests atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	data := validators(t, 4)
	conv := btcConverter(t)

	good, err := clibitcoin.ResolveBridgeAddresses(context.Background(), stubReader{data: data}, conv, "bitcoin")
	require.NoError(t, err)

	other, err := bitcointx.DeriveBridgeScripts(validators(t, 4))
	require.NoError(t, err)

	wrongBridge, wrongFee, err := other.Addresses(btccommon.NetworkRegtest)
	require.NoError(t, err)

	for name, chain := range map[string]clibitcoin.RegisteredChain{
		"bridging address": {AddressMultisig: wrongBridge, AddressFeePayer: good.Fee},
		"fee address":      {AddressMultisig: good.Bridge, AddressFeePayer: wrongFee},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cfg := filepath.Join(t.TempDir(), "c.json")
			require.NoError(t, os.WriteFile(cfg, []byte(`{"chainIDs":[{"chainID":"bitcoin","chainIDNum":13,`+
				`"chainType":"bitcoin","bitcoinNetwork":"regtest"}]}`), 0o600))

			p := &bitcoinFeeTopUpParams{
				key: clibitcoin.KeyFlags{Key: "0000000000000000000000000000000000000000000000000000000000000001"},
				fee: clibitcoin.FeeFlags{MaxFeeRate: 500}, addressType: "p2wpkh", amount: 5000,
				node: clibitcoin.NodeFlags{URL: srv.URL},
			}
			p.blade = clibitcoin.BladeFlags{
				BridgeNodeURL: "http://127.0.0.1:10001", BridgeSCAddr: clibitcoin.DefaultBridgeSCAddress,
				ChainID: "bitcoin", ChainIDsConfig: cfg,
				NewReader: func(string, ethcommon.Address) (clibitcoin.ChainReader, error) {
					return stubReader{data: data, chain: chain}, nil
				},
			}
			require.NoError(t, p.ValidateFlags())

			_, err := p.Execute(&captureOut{})
			require.ErrorContains(t, err, "on Blade is")
			require.EqualValues(t, 0, requests.Load(), "nothing may reach the node")
		})
	}
}

func TestBitcoinFeeTopUpKeyFlagNames(t *testing.T) {
	t.Parallel()

	p := &bitcoinFeeTopUpParams{}
	cmd := &cobra.Command{}
	p.RegisterFlags(cmd)

	require.NotNil(t, cmd.Flags().Lookup("btc-key"))
	require.NotNil(t, cmd.Flags().Lookup("btc-key-file"))
	require.NotNil(t, cmd.Flags().Lookup("btc-max-fee-rate"))
	require.NotNil(t, cmd.Flags().Lookup("force"))

	// the flags set the defaults, so they are registered before the values are set
	q := &bitcoinFeeTopUpParams{}
	q.RegisterFlags(&cobra.Command{})
	q.amount, q.addressType, q.fee = 5000, "p2wpkh", clibitcoin.FeeFlags{MaxFeeRate: 500}
	q.node.URL = "http://127.0.0.1:1"
	q.blade.BridgeNodeURL, q.blade.BridgeSCAddr, q.blade.ChainID =
		"http://127.0.0.1:10001", clibitcoin.DefaultBridgeSCAddress, "bitcoin"

	cfg := filepath.Join(t.TempDir(), "c.json")
	require.NoError(t, os.WriteFile(cfg, []byte(`{"chainIDs":[{"chainID":"bitcoin","chainIDNum":13,`+
		`"chainType":"bitcoin","bitcoinNetwork":"regtest"}]}`), 0o600))
	q.blade.ChainIDsConfig = cfg

	// AD-1279: the error names --btc-key, not --key
	err := q.ValidateFlags()
	require.ErrorContains(t, err, "--btc-key not specified")
}

func TestBitcoinAdditionalFlagsOrderIsFixed(t *testing.T) {
	t.Parallel()

	conv := btcConverter(t)
	// both addresses are wrong: the first error is always about the bridging address
	for range 20 {
		err := validateBitcoinAdditionalFlags(conv, "bitcoin", "junk1", "junk2")
		require.ErrorContains(t, err, "--bridging-addr")
	}
}
