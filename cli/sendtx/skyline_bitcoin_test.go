package clisendtx

import (
	"context"
	"math/big"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	btcprovider "github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	clibitcoin "github.com/Ethernal-Tech/apex-bridge/cli/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
)

const (
	btcTestKey   = "0000000000000000000000000000000000000000000000000000000000000001"
	btcOtherKey  = "0000000000000000000000000000000000000000000000000000000000000002"
	primeAddr    = "addr_test1vq6xsx99frfepnsjuhzac48vl9s2lc9awkvfknkgs89srqqslj660"
	evmReceiver  = "0x00000000000000000000000000000000000000aa"
	solanaPubKey = "11111111111111111111111111111112"
)

func chainIDsConfigFile(t *testing.T) string {
	t.Helper()

	p := filepath.Join(t.TempDir(), "chain_ids.json")
	require.NoError(t, os.WriteFile(p, []byte(`{"chainIDs":[
		{"chainID":"prime","chainIDNum":1,"chainType":"cardano"},
		{"chainID":"nexus","chainIDNum":3,"chainType":"evm"},
		{"chainID":"solana","chainIDNum":9,"chainType":"solana"},
		{"chainID":"bitcoin","chainIDNum":13,"chainType":"bitcoin","bitcoinNetwork":"regtest"}]}`), 0o600))

	return p
}

// bridgeAddr is a taproot address of the regtest network.
func bridgeAddr(t *testing.T) string {
	t.Helper()

	s, err := clibitcoin.NewSigner(btcOtherKey, clibitcoin.AddressTypeP2TR, btccommon.NetworkRegtest)
	require.NoError(t, err)

	return s.Address()
}

// bitcoinParams is a valid `sendtx skyline bitcoin` request to an EVM chain.
func bitcoinParams(t *testing.T) *sendSkylineTxParams {
	t.Helper()

	return &sendSkylineTxParams{
		txType:             common.ChainTypeBitcoinStr,
		privateKeyRaw:      btcTestKey,
		receivers:          []string{evmReceiver + ":100000"},
		chainIDSrc:         "bitcoin",
		chainIDDst:         "nexus",
		feeString:          "1000",
		operationFeeString: "0",
		tokenFullNameDst:   "lovelace",
		chainIDsConfig:     chainIDsConfigFile(t),
		multisigAddrSrc:    bridgeAddr(t),
		btcAddressType:     "p2wpkh",
		btcNodeSrc:         clibitcoin.NodeFlags{URL: "http://127.0.0.1:18443"},
	}
}

func TestSendBitcoinValidateFlags(t *testing.T) {
	t.Parallel()

	require.NoError(t, bitcoinParams(t).validateFlags())

	for name, tc := range map[string]struct {
		mutate func(p *sendSkylineTxParams)
		err    string
	}{
		"no key":             {func(p *sendSkylineTxParams) { p.privateKeyRaw = "" }, "--key"},
		"bad key":            {func(p *sendSkylineTxParams) { p.privateKeyRaw = "nothex" }, "--key"},
		"bad address type":   {func(p *sendSkylineTxParams) { p.btcAddressType = "p2sh" }, "--address-type"},
		"no node":            {func(p *sendSkylineTxParams) { p.btcNodeSrc = clibitcoin.NodeFlags{} }, "--btc-node-url"},
		"no bridge address":  {func(p *sendSkylineTxParams) { p.multisigAddrSrc = "" }, "--addr-multisig-src"},
		"bridge not taproot": {func(p *sendSkylineTxParams) { p.multisigAddrSrc = "bcrt1qw508d6qejxtdg4y5r3zarvary0c5xw7kygt080" }, "taproot"},
		"bridge other net": {func(p *sendSkylineTxParams) {
			p.multisigAddrSrc = "tb1pqqqqp399et2xygdj5xreqhjjvcmzhxw4aywxecjdzew6hylgvsesf3hn0c"
		}, "--addr-multisig-src"},
		"bridge garbage":      {func(p *sendSkylineTxParams) { p.multisigAddrSrc = "xyz" }, "--addr-multisig-src"},
		"fee below minimum":   {func(p *sendSkylineTxParams) { p.feeString = "999" }, "below the minimum"},
		"fee not given":       {func(p *sendSkylineTxParams) { p.feeString = "0" }, "below the minimum"},
		"fee too large":       {func(p *sendSkylineTxParams) { p.operationFeeString = "4294967296" }, "a note can carry"},
		"fee not a number":    {func(p *sendSkylineTxParams) { p.feeString = "x" }, "--fee"},
		"no receiver":         {func(p *sendSkylineTxParams) { p.receivers = nil }, "--receiver"},
		"two receivers":       {func(p *sendSkylineTxParams) { p.receivers = append(p.receivers, evmReceiver+":1") }, "exactly one"},
		"zero amount":         {func(p *sendSkylineTxParams) { p.receivers = []string{evmReceiver + ":0"} }, "greater than 0"},
		"huge amount":         {func(p *sendSkylineTxParams) { p.receivers = []string{evmReceiver + ":99999999999999999999999"} }, "too large"},
		"bad receiver":        {func(p *sendSkylineTxParams) { p.receivers = []string{"nope:1000"} }, "invalid address"},
		"bitcoin to bitcoin":  {func(p *sendSkylineTxParams) { p.chainIDDst = "bitcoin" }, "not supported"},
		"source not bitcoin":  {func(p *sendSkylineTxParams) { p.chainIDSrc = "prime" }, "must be a Bitcoin chain"},
		"negative fee rate":   {func(p *sendSkylineTxParams) { p.btcFeeRate = -1 }, "--btc-fee-rate"},
		"unknown src":         {func(p *sendSkylineTxParams) { p.chainIDSrc = "nope" }, "unsupported chain ID"},
		"evm wait no token":   {func(p *sendSkylineTxParams) { p.rpcURL = "http://127.0.0.1:8545" }, "dst-token-contract-addr"},
		"ogmios for evm":      {func(p *sendSkylineTxParams) { p.ogmiosURLDst = "http://127.0.0.1:1337" }, "--ogmios-dst"},
		"btc dst url for evm": {func(p *sendSkylineTxParams) { p.btcNodeDst = clibitcoin.NodeFlags{URL: "http://127.0.0.1:18443"} }, "Bitcoin destination"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p := bitcoinParams(t)
			tc.mutate(p)
			require.ErrorContains(t, p.validateFlags(), tc.err)
		})
	}
}

// Guard: Cardano has 6 decimals, so a deposit to it must be a multiple of 100 sat.
func TestSendBitcoinToCardanoNeedsWholeDfm(t *testing.T) {
	t.Parallel()

	p := bitcoinParams(t)
	p.chainIDDst = "prime"
	p.receivers = []string{primeAddr + ":100000"}
	require.NoError(t, p.validateFlags())

	p = bitcoinParams(t)
	p.chainIDDst = "prime"
	p.receivers = []string{primeAddr + ":100050"}
	require.ErrorContains(t, p.validateFlags(), "multiple of 100")

	// the same amount to an EVM chain is fine
	p = bitcoinParams(t)
	p.receivers = []string{evmReceiver + ":100050"}
	require.NoError(t, p.validateFlags())
}

func TestSendBitcoinWaitNeedsTheWrappedToken(t *testing.T) {
	t.Parallel()

	p := bitcoinParams(t)
	p.rpcURL = "http://127.0.0.1:8545"
	p.tokenContractAddrDst = evmReceiver
	require.NoError(t, p.validateFlags())

	p = bitcoinParams(t)
	p.chainIDDst = "prime"
	p.receivers = []string{primeAddr + ":100000"}
	p.ogmiosURLDst = "http://127.0.0.1:1337"
	require.ErrorContains(t, p.validateFlags(), "dst-token-name")
}

func TestSendBitcoinKeyIsNotEchoed(t *testing.T) {
	t.Parallel()

	p := bitcoinParams(t)
	p.privateKeyRaw = "deadbeef-not-a-key"

	err := p.validateFlags()
	require.Error(t, err)
	require.NotContains(t, err.Error(), "deadbeef")
}

// A Bitcoin destination: the node flag, whole satoshis and no dust.
func TestSendToBitcoinDestination(t *testing.T) {
	t.Parallel()

	btcReceiver := bridgeAddr(t) // any regtest address

	cardano := func(amount string) *sendSkylineTxParams {
		return &sendSkylineTxParams{
			txType:             common.ChainTypeCardanoStr,
			privateKeyRaw:      "5820" + "00",
			receivers:          []string{btcReceiver + ":" + amount},
			chainIDSrc:         "prime",
			chainIDDst:         "bitcoin",
			chainIDConverter:   nil,
			chainIDsConfig:     chainIDsConfigFile(t),
			feeString:          "1000010",
			operationFeeString: "0",
			tokenFullNameDst:   "lovelace",
		}
	}

	withNode := func(p *sendSkylineTxParams, url string) *sendSkylineTxParams {
		addBitcoinDestinationFlags(&cobra.Command{}, p)
		p.btcNodeDst.URL = url

		return p
	}

	validate := func(p *sendSkylineTxParams) error {
		if err := p.parseAmountFlags(); err != nil {
			return err
		}

		return p.validateCommonFlags()
	}

	// 5000 DFM is 500000 sat
	p := withNode(cardano("5000"), "http://127.0.0.1:18443")
	require.NoError(t, validate(p))
	require.NoError(t, p.parseReceivers())

	// 1 DFM is 100 sat: below the dust limit of a taproot output (330)
	p = withNode(cardano("1"), "http://127.0.0.1:18443")
	require.NoError(t, validate(p))
	require.ErrorContains(t, p.parseReceivers(), "dust")

	// the bitcoin node url must be valid
	p = withNode(cardano("5000"), "nope")
	require.NoError(t, validate(p))
	require.ErrorContains(t, p.parseReceivers(), "--btc-node-url-dst")

	// another chain's url is not how a Bitcoin destination is watched
	p = withNode(cardano("5000"), "http://127.0.0.1:18443")
	p.ogmiosURLDst = "http://127.0.0.1:1337"
	require.ErrorContains(t, validate(p), "--btc-node-url-dst")
}

func TestReceiverSatsIsWholeOrRefused(t *testing.T) {
	t.Parallel()

	p := &sendSkylineTxParams{txType: common.ChainTypeEVMStr}

	// 10^10 wei is one satoshi
	sats, err := p.receiverSats(new(big.Int).Exp(big.NewInt(10), big.NewInt(10), nil))
	require.NoError(t, err)
	require.EqualValues(t, 1, sats.Int64())

	_, err = p.receiverSats(big.NewInt(1))
	require.ErrorContains(t, err, "whole number of satoshis")

	p.txType = common.ChainTypeSolanaStr // 9 decimals: 10 lamports are one sat
	sats, err = p.receiverSats(big.NewInt(10))
	require.NoError(t, err)
	require.EqualValues(t, 1, sats.Int64())

	_, err = p.receiverSats(big.NewInt(15))
	require.Error(t, err)

	p.txType = common.ChainTypeCardanoStr // 1 DFM is 100 sat
	sats, err = p.receiverSats(big.NewInt(7))
	require.NoError(t, err)
	require.EqualValues(t, 700, sats.Int64())
}

func TestReceiversInDfmForBitcoinSource(t *testing.T) {
	t.Parallel()

	p := &sendSkylineTxParams{
		txType:          common.ChainTypeBitcoinStr,
		receiversParsed: []*receiverAmount{{ReceiverAddr: "a", Amount: big.NewInt(12_345)}},
	}

	// rounded down: waiting for a little less is safe
	require.EqualValues(t, 123, p.receiversInDfm()[0].Amount.Int64())
}

// balanceProvider reports a balance that grows after the first reads.
type balanceProvider struct {
	btcprovider.ITxProvider

	calls atomic.Int64
}

func (b *balanceProvider) GetUtxos(context.Context, string) ([]btcprovider.Utxo, error) {
	utxos := []btcprovider.Utxo{{Value: 1_000, Confirmed: true}}

	// the funds arrive after the first read (the start of the wait)
	if b.calls.Add(1) > 1 {
		utxos = append(utxos,
			btcprovider.Utxo{OutPoint: wire.OutPoint{Index: 1}, Value: 50_000, Confirmed: true},
			btcprovider.Utxo{OutPoint: wire.OutPoint{Index: 2}, Value: 99_000_000, Confirmed: false})
	}

	return utxos, nil
}

func TestWaitForBitcoinCountsOnlyWhatArrives(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	prov := &balanceProvider{}
	// the receiver already held 1000 sat: only the 50000 that arrive count, and the unconfirmed
	// output does not
	require.NoError(t, waitForBitcoinSkylineTx(ctx, prov, []*receiverAmount{
		{ReceiverAddr: "x", Amount: big.NewInt(50_000)},
	}))
	require.GreaterOrEqual(t, prov.calls.Load(), int64(2))
}

func mustHash(t *testing.T, s string) chainhash.Hash {
	t.Helper()

	h, err := chainhash.NewHashFromStr(s)
	require.NoError(t, err)

	return *h
}
