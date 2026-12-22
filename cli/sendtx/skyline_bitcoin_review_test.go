package clisendtx

import (
	"bytes"
	"context"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	clibitcoin "github.com/Ethernal-Tech/apex-bridge/cli/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
)

type memOutputter struct{ out bytes.Buffer }

func (*memOutputter) SetError(error)                           {}
func (*memOutputter) SetCommandResult(common.ICommandResult)   {}
func (*memOutputter) WriteOutput()                             {}
func (*memOutputter) WriteCommandResult(common.ICommandResult) {}
func (o *memOutputter) Write(p []byte) (int, error)            { return o.out.Write(p) }

type bladeStub struct {
	data  []eth.ValidatorChainData
	chain clibitcoin.RegisteredChain
}

func (b bladeStub) ValidatorsChainData(context.Context, uint8) ([]eth.ValidatorChainData, error) {
	return b.data, nil
}

func (b bladeStub) RegisteredChain(context.Context, uint8) (clibitcoin.RegisteredChain, bool, error) {
	c := b.chain
	c.ChainType = common.ChainTypeBitcoin

	return c, true, nil
}

func derived(t *testing.T, data []eth.ValidatorChainData) (bridge, fee string) {
	t.Helper()

	scripts, err := bitcointx.DeriveBridgeScripts(data)
	require.NoError(t, err)

	bridge, fee, err = scripts.Addresses(btccommon.NetworkRegtest)
	require.NoError(t, err)

	return bridge, fee
}

func keysOf(t *testing.T, seed byte) []eth.ValidatorChainData {
	t.Helper()

	data := make([]eth.ValidatorChainData, 4)

	for i := range data {
		// four payment and four fee keys from the fixed private keys seed*10+i, never equal
		pay, err := clibitcoin.NewSigner(hex32(int(seed)*20+i+1), clibitcoin.AddressTypeP2TR, btccommon.NetworkRegtest)
		require.NoError(t, err)

		fee, err := clibitcoin.NewSigner(hex32(int(seed)*20+i+11), clibitcoin.AddressTypeP2TR, btccommon.NetworkRegtest)
		require.NoError(t, err)

		data[i].Key = [4]*big.Int{
			new(big.Int).SetBytes(pay.TaprootKey()), new(big.Int).SetBytes(fee.TaprootKey()),
			big.NewInt(0), big.NewInt(0),
		}
	}

	return data
}

func hex32(n int) string {
	b := make([]byte, 32)
	b[31], b[30] = byte(n), byte(n>>8)

	const digits = "0123456789abcdef"

	out := make([]byte, 64)
	for i, v := range b {
		out[2*i], out[2*i+1] = digits[v>>4], digits[v&0xf]
	}

	return string(out)
}

// AD-1279: with Blade the bridging address is derived and a different --addr-multisig-src, even a
// valid taproot one, is refused before anything is sent.
func TestResolveBridgeAddressChecksBlade(t *testing.T) {
	t.Parallel()

	data := keysOf(t, 1)
	bridge, fee := derived(t, data)
	wrong, _ := derived(t, keysOf(t, 2))
	require.NotEqual(t, bridge, wrong)

	ctx := context.Background()

	t.Run("a wrong but valid taproot address is refused", func(t *testing.T) {
		t.Parallel()

		p := bitcoinParams(t)
		p.multisigAddrSrc = wrong
		p.btcBlade = clibitcoin.BladeFlags{
			BridgeNodeURL: "http://127.0.0.1:10001", BridgeSCAddr: clibitcoin.DefaultBridgeSCAddress,
			NewReader: func(string, ethcommon.Address) (clibitcoin.ChainReader, error) { return bladeStub{data: data}, nil },
		}
		require.NoError(t, p.validateFlags(), "it is a valid taproot address, only Blade can tell")

		_, err := p.resolveBridgeAddress(ctx, &memOutputter{})
		require.ErrorContains(t, err, "is not the bridging address the validator keys give: "+bridge)
	})

	t.Run("the given address is accepted when it matches", func(t *testing.T) {
		t.Parallel()

		p := bitcoinParams(t)
		p.multisigAddrSrc = bridge
		p.btcBlade.BridgeNodeURL, p.btcBlade.BridgeSCAddr = "http://127.0.0.1:10001", clibitcoin.DefaultBridgeSCAddress
		p.btcBlade.NewReader = func(string, ethcommon.Address) (clibitcoin.ChainReader, error) {
			return bladeStub{data: data}, nil
		}
		require.NoError(t, p.validateFlags())

		got, err := p.resolveBridgeAddress(ctx, &memOutputter{})
		require.NoError(t, err)
		require.Equal(t, bridge, got)
	})

	t.Run("it defaults to the derived address", func(t *testing.T) {
		t.Parallel()

		p := bitcoinParams(t)
		p.multisigAddrSrc = ""
		p.btcBlade.BridgeNodeURL, p.btcBlade.BridgeSCAddr = "http://127.0.0.1:10001", clibitcoin.DefaultBridgeSCAddress
		p.btcBlade.NewReader = func(string, ethcommon.Address) (clibitcoin.ChainReader, error) {
			return bladeStub{data: data}, nil
		}
		require.NoError(t, p.validateFlags())

		got, err := p.resolveBridgeAddress(ctx, &memOutputter{})
		require.NoError(t, err)
		require.Equal(t, bridge, got)
	})

	t.Run("Blade holding other addresses than the keys give is refused", func(t *testing.T) {
		t.Parallel()

		p := bitcoinParams(t)
		p.multisigAddrSrc = bridge
		p.btcBlade.BridgeNodeURL, p.btcBlade.BridgeSCAddr = "http://127.0.0.1:10001", clibitcoin.DefaultBridgeSCAddress
		p.btcBlade.NewReader = func(string, ethcommon.Address) (clibitcoin.ChainReader, error) {
			return bladeStub{data: data, chain: clibitcoin.RegisteredChain{AddressMultisig: wrong, AddressFeePayer: fee}}, nil
		}
		require.NoError(t, p.validateFlags())

		_, err := p.resolveBridgeAddress(ctx, &memOutputter{})
		require.ErrorContains(t, err, "bridging address on Blade")
	})

	t.Run("without Blade it warns", func(t *testing.T) {
		t.Parallel()

		p := bitcoinParams(t)
		require.NoError(t, p.validateFlags())

		out := &memOutputter{}

		got, err := p.resolveBridgeAddress(ctx, out)
		require.NoError(t, err)
		require.Equal(t, p.multisigAddrSrc, got)
		require.Contains(t, out.out.String(), "WARNING")
		require.Contains(t, out.out.String(), "--bridge-url")
	})
}

func TestBridgeAddressIsNeededWithoutBlade(t *testing.T) {
	t.Parallel()

	p := bitcoinParams(t)
	p.multisigAddrSrc = ""
	require.ErrorContains(t, p.validateFlags(), "--addr-multisig-src")

	p.btcBlade.BridgeNodeURL = "nope"
	require.ErrorContains(t, p.validateFlags(), "--bridge-url")
}

// AD-1279: the key can come from a file or the environment.
func TestSendBitcoinKeySources(t *testing.T) {
	t.Setenv("BTC_SENDTX_KEY", btcTestKey)

	want := bitcoinParams(t)
	require.NoError(t, want.validateFlags())

	p := bitcoinParams(t)
	p.privateKeyRaw = "env:BTC_SENDTX_KEY"
	require.NoError(t, p.validateFlags())
	require.Equal(t, want.btcSigner.Address(), p.btcSigner.Address())

	file := filepath.Join(t.TempDir(), "key")
	require.NoError(t, os.WriteFile(file, []byte(btcTestKey), 0o600))

	p = bitcoinParams(t)
	p.privateKeyRaw = ""
	p.btcKey.KeyFile = file
	require.NoError(t, p.validateCommonFlags())
	require.NoError(t, p.validateFlags())
	require.Equal(t, want.btcSigner.Address(), p.btcSigner.Address())

	require.NoError(t, os.Chmod(file, 0o644))
	require.ErrorContains(t, p.validateFlags(), "readable by group or others")

	p = bitcoinParams(t)
	p.privateKeyRaw = ""
	require.ErrorContains(t, p.validateFlags(), "--key")
}

func TestSendBitcoinFlagsExist(t *testing.T) {
	t.Parallel()

	cmd := getSendSkylineTxCommand()

	sub, _, err := cmd.Find([]string{"bitcoin"})
	require.NoError(t, err)

	for _, name := range []string{
		"btc-node-url", "btc-node-auth", "btc-node-auth-file", "btc-node-insecure", "key-file", "bridge-url",
		"btc-fee-rate", "btc-max-fee-rate", "force", "addr-multisig-src",
	} {
		require.NotNil(t, sub.Flags().Lookup(name), name)
	}

	// the other sources can wait on a Bitcoin destination
	evm, _, err := cmd.Find([]string{"evm"})
	require.NoError(t, err)
	require.NotNil(t, evm.Flags().Lookup("btc-node-url-dst"))
	require.NotNil(t, evm.Flags().Lookup("btc-node-insecure-dst"))
	require.Nil(t, evm.Flags().Lookup("force"))

	// the limits that refund a deposit are in the help
	for _, name := range []string{"fee", "operation-fee", "receiver"} {
		require.Contains(t, sub.Flags().Lookup(name).Usage, "chain's", name)
	}

	require.Contains(t, sub.Flags().Lookup("receiver").Usage, "MaxAmountAllowedToBridgeSats")
	require.Contains(t, sub.Flags().Lookup("operation-fee").Usage, "MinOperationFee")
	require.Contains(t, sub.Flags().Lookup("receiver").Usage, "MinColCoinsAllowedToBridge")
}

func TestBitcoinDestinationAuthNeedsItsURL(t *testing.T) {
	t.Parallel()

	p := bitcoinParams(t)
	addBitcoinDestinationFlags(&cobra.Command{}, p)
	p.btcNodeDst.Auth = "u:p"

	require.ErrorContains(t, p.validateDestinationURLFlags(), "--btc-node-auth-dst")
}

// AD-1287: the node url of an EVM or a Solana source was taken for a destination url, so neither
// could send to Bitcoin.
func TestBitcoinDestinationAcceptsTheSourceURL(t *testing.T) {
	t.Parallel()

	const url = "http://127.0.0.1:8545"

	for name, tc := range map[string]struct {
		txType  string
		mutate  func(p *sendSkylineTxParams)
		refused bool
	}{
		"evm source rpc url":       {common.ChainTypeEVMStr, func(p *sendSkylineTxParams) { p.rpcURL = url }, false},
		"solana source url":        {common.ChainTypeSolanaStr, func(p *sendSkylineTxParams) { p.solanaURL = url }, false},
		"evm with rpc url dst":     {common.ChainTypeEVMStr, func(p *sendSkylineTxParams) { p.rpcURLDst = url }, true},
		"evm with solana url":      {common.ChainTypeEVMStr, func(p *sendSkylineTxParams) { p.solanaURL = url }, true},
		"evm with ogmios dst":      {common.ChainTypeEVMStr, func(p *sendSkylineTxParams) { p.ogmiosURLDst = url }, true},
		"solana with rpc url":      {common.ChainTypeSolanaStr, func(p *sendSkylineTxParams) { p.rpcURL = url }, true},
		"cardano with rpc url":     {common.ChainTypeCardanoStr, func(p *sendSkylineTxParams) { p.rpcURL = url }, true},
		"cardano with solana url":  {common.ChainTypeCardanoStr, func(p *sendSkylineTxParams) { p.solanaURL = url }, true},
		"default type and rpc url": {"", func(p *sendSkylineTxParams) { p.rpcURL = url }, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			chainIDsConfig, err := common.LoadChainIDsConfig(chainIDsConfigFile(t), "")
			require.NoError(t, err)

			p := &sendSkylineTxParams{
				txType: tc.txType, chainIDDst: "bitcoin", chainIDConverter: chainIDsConfig.ToChainIDConverter(),
			}
			tc.mutate(p)

			err = p.validateDestinationURLFlags()
			if tc.refused {
				require.ErrorContains(t, err, "--btc-node-url-dst")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestNegativeReceiverAmount(t *testing.T) {
	t.Parallel()

	p := bitcoinParams(t)
	p.receivers = []string{evmReceiver + ":-5"}

	err := p.validateFlags()
	require.ErrorContains(t, err, "must be positive")
}

// AD-1279: the wait amounts go straight from satoshis to the destination unit.
func TestWaitAmounts(t *testing.T) {
	t.Parallel()

	recv := func(addr string, sats int64) *receiverAmount {
		return &receiverAmount{ReceiverAddr: addr, Amount: big.NewInt(sats)}
	}

	// EVM: 18 decimals, 1 sat is 10^10 wei, also below 100 sat
	got, err := waitAmounts([]*receiverAmount{recv("a", 50)}, weiPerSat, 1)
	require.NoError(t, err)
	require.Equal(t, "500000000000", got[0].Amount.String())

	// Solana: 9 decimals
	got, err = waitAmounts([]*receiverAmount{recv("a", 50)}, lamportsPerSat, 1)
	require.NoError(t, err)
	require.EqualValues(t, 500, got[0].Amount.Int64())

	// Cardano: 6 decimals, a multiple of 100 sat
	got, err = waitAmounts([]*receiverAmount{recv("a", 12_300)}, 1, common.SatsPerDfm)
	require.NoError(t, err)
	require.EqualValues(t, 123, got[0].Amount.Int64())

	// an amount that rounds to 0 is refused, not waited for
	_, err = waitAmounts([]*receiverAmount{recv("a", 50)}, 1, common.SatsPerDfm)
	require.ErrorContains(t, err, "must be positive")

	// the same address twice is waited for once, with the sum
	got, err = waitAmounts([]*receiverAmount{recv("a", 10), recv("b", 5), recv("a", 20)}, weiPerSat, 1)
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, "a", got[0].ReceiverAddr)
	require.Equal(t, "300000000000", got[0].Amount.String())
	require.Equal(t, "50000000000", got[1].Amount.String())
}

func TestMergeReceiversRefusesZero(t *testing.T) {
	t.Parallel()

	_, err := mergeReceivers([]*receiverAmount{{ReceiverAddr: "a", Amount: big.NewInt(0)}})
	require.ErrorContains(t, err, "must be positive")

	_, err = mergeReceivers([]*receiverAmount{{ReceiverAddr: "a", Amount: nil}})
	require.Error(t, err)

	// the merge does not change its input
	in := []*receiverAmount{{ReceiverAddr: "a", Amount: big.NewInt(1)}, {ReceiverAddr: "a", Amount: big.NewInt(2)}}
	out, err := mergeReceivers(in)
	require.NoError(t, err)
	require.EqualValues(t, 3, out[0].Amount.Int64())
	require.EqualValues(t, 1, in[0].Amount.Int64())
}
