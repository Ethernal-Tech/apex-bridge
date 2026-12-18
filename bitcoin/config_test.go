package bitcointx

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"os"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// minimalConfig has only what has no default.
func minimalConfig() BitcoinChainConfig {
	return BitcoinChainConfig{
		MinFeeForBridging: new(big.Int).Mul(big.NewInt(1000), big.NewInt(10_000_000_000)), // 1000 sats
		Network:           "regtest",
		NodeRPC:           NodeRPC{URL: "http://127.0.0.1:18443", User: "u", Password: "p"},
		FeeRate:           FeeRate{MaxFeeRateSatPerKvB: 100_000},
		StuckTx:           StuckTx{MaxBoostFeeRateSatPerKvB: 200_000, MaxBoostFeeSats: 50_000},
	}
}

func validConfig() BitcoinChainConfig {
	cfg := minimalConfig()
	cfg.ApplyDefaults()

	return cfg
}

func TestDefaults(t *testing.T) {
	t.Parallel()

	cfg := minimalConfig()
	cfg.ApplyDefaults()
	require.NoError(t, cfg.Validate())

	assert.Equal(t, uint(6), cfg.ConfirmationBlockCount)
	assert.Equal(t, 1, cfg.MaxFeeUtxoCount)
	assert.Equal(t, uint64(6), cfg.FeeRate.HeightRoundingThreshold)
	assert.Equal(t, 0.2, cfg.FeeRate.NoBatchPeriodPercent)
	assert.Equal(t, uint64(1), cfg.FeeRate.TipOffset)
	assert.Equal(t, uint(1), cfg.FeeRate.Window)
	assert.Equal(t, uint64(2), cfg.FeeRate.MaxTipLag)
	assert.Equal(t, int64(1000), cfg.FeeRate.MinFeeRateSatPerKvB)
	assert.Equal(t, int64(1000), cfg.FeeRate.MinRelayFeeSatPerKvB)
	assert.Equal(t, int64(1000), cfg.FeeRate.IncrementalRelayFeeSatPerKvB)
	assert.Equal(t, int64(120), cfg.FeeRate.BatchMultiplierPct)
	assert.Equal(t, int64(175), cfg.FeeRate.CancelMultiplierPct)
	assert.Equal(t, uint32(3), cfg.StuckTx.BoostAfterBlocks)
	assert.Equal(t, uint32(6), cfg.StuckTx.CancelAfterBlocks)
	assert.Equal(t, uint32(30), cfg.StuckTx.PollIntervalSeconds)
}

func TestValidateRequired(t *testing.T) {
	t.Parallel()

	// zero values without defaults applied are not valid
	require.Error(t, minimalConfig().Validate())

	cfg := validConfig()
	cfg.FeeRate.MaxFeeRateSatPerKvB = 0
	cfg.ApplyDefaults() // MaxFeeRate must not be defaulted
	require.ErrorContains(t, cfg.Validate(), "maxFeeRateSatPerKvB is required")

	cfg = validConfig()
	cfg.StuckTx.MaxBoostFeeRateSatPerKvB = 0
	require.ErrorContains(t, cfg.Validate(), "maxBoostFeeRateSatPerKvB is required")

	cfg = validConfig()
	cfg.StuckTx.MaxBoostFeeSats = 0
	require.ErrorContains(t, cfg.Validate(), "maxBoostFeeSats is required")

	cfg = validConfig()
	cfg.MinFeeForBridging = nil
	require.Error(t, cfg.Validate())
}

func TestValidateBounds(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		mutate func(c *BitcoinChainConfig)
		errSub string
	}{
		"confirmations zero":          {func(c *BitcoinChainConfig) { c.ConfirmationBlockCount = 0 }, "confirmationBlockCount"},
		"confirmations high":          {func(c *BitcoinChainConfig) { c.ConfirmationBlockCount = 145 }, "confirmationBlockCount"},
		"threshold low":               {func(c *BitcoinChainConfig) { c.FeeRate.HeightRoundingThreshold = 2 }, "feeRate.heightRoundingThreshold"},
		"threshold high":              {func(c *BitcoinChainConfig) { c.FeeRate.HeightRoundingThreshold = 145 }, "feeRate.heightRoundingThreshold"},
		"no batch high":               {func(c *BitcoinChainConfig) { c.FeeRate.NoBatchPeriodPercent = 0.5 }, "noBatchPeriodPercent"},
		"no batch negative":           {func(c *BitcoinChainConfig) { c.FeeRate.NoBatchPeriodPercent = -0.1 }, "noBatchPeriodPercent"},
		"max inputs high":             {func(c *BitcoinChainConfig) { c.MaxInputsPerBatch = 81 }, "maxInputsPerBatch"},
		"max inputs negative":         {func(c *BitcoinChainConfig) { c.MaxInputsPerBatch = -1 }, "maxInputsPerBatch"},
		"min bridging above max":      {func(c *BitcoinChainConfig) { c.MaxInputsPerBatch = 5; c.MinBridgingInputs = 6 }, "minBridgingInputs"},
		"fee utxo count high":         {func(c *BitcoinChainConfig) { c.MaxFeeUtxoCount = 41 }, "maxFeeUtxoCount"},
		"fee utxo count 40":           {func(c *BitcoinChainConfig) { c.MaxFeeUtxoCount = 40 }, "maxFeeUtxoCount"},
		"min fee zero":                {func(c *BitcoinChainConfig) { c.MinFeeForBridging = big.NewInt(0) }, "minFeeForBridging"},
		"min fee not whole sats":      {func(c *BitcoinChainConfig) { c.MinFeeForBridging = big.NewInt(1_000_000_000_001) }, "minFeeForBridging"},
		"network unknown":             {func(c *BitcoinChainConfig) { c.Network = "testnet3" }, "unsupported bitcoin network"},
		"anchor half":                 {func(c *BitcoinChainConfig) { c.AnchorConfig.Height = 5 }, "anchorConfig"},
		"foreign token":               {func(c *BitcoinChainConfig) { c.Tokens = map[uint16]common.Token{2: {ChainSpecific: "lovelace"}} }, "token 2"},
		"fee window zero":             {func(c *BitcoinChainConfig) { c.FeeRate.Window = 0 }, "feeRate.window"},
		"fee window high":             {func(c *BitcoinChainConfig) { c.FeeRate.Window = 13 }, "feeRate.window"},
		"tip offset zero":             {func(c *BitcoinChainConfig) { c.FeeRate.TipOffset = 0 }, "feeRate.tipOffset"},
		"tip offset high":             {func(c *BitcoinChainConfig) { c.FeeRate.TipOffset = 13 }, "feeRate.tipOffset"},
		"tip lag zero":                {func(c *BitcoinChainConfig) { c.FeeRate.MaxTipLag = 0 }, "feeRate.maxTipLag"},
		"tip lag high":                {func(c *BitcoinChainConfig) { c.FeeRate.MaxTipLag = 13 }, "feeRate.maxTipLag"},
		"min fee rate zero":           {func(c *BitcoinChainConfig) { c.FeeRate.MinFeeRateSatPerKvB = 0 }, "minFeeRateSatPerKvB"},
		"max fee rate above ceiling":  {func(c *BitcoinChainConfig) { c.FeeRate.MaxFeeRateSatPerKvB = 10_000_001 }, "above"},
		"max fee rate below min":      {func(c *BitcoinChainConfig) { c.FeeRate.MaxFeeRateSatPerKvB = 999 }, "below the minimum"},
		"rounding without active":     {func(c *BitcoinChainConfig) { c.FeeRate.HeightRoundingThreshold = 3 }, "no active block"},
		"rounding 5 without active":   {func(c *BitcoinChainConfig) { c.FeeRate.HeightRoundingThreshold = 5 }, "no active block"},
		"min relay negative":          {func(c *BitcoinChainConfig) { c.FeeRate.MinRelayFeeSatPerKvB = -1 }, "minRelayFee"},
		"incremental negative":        {func(c *BitcoinChainConfig) { c.FeeRate.IncrementalRelayFeeSatPerKvB = -1 }, "incrementalRelayFee"},
		"incremental high":            {func(c *BitcoinChainConfig) { c.FeeRate.IncrementalRelayFeeSatPerKvB = 10_000_001 }, "incrementalRelayFee"},
		"batch multiplier low":        {func(c *BitcoinChainConfig) { c.FeeRate.BatchMultiplierPct = 99 }, "batchMultiplierPct"},
		"batch multiplier high":       {func(c *BitcoinChainConfig) { c.FeeRate.BatchMultiplierPct = 301 }, "batchMultiplierPct"},
		"cancel multiplier low":       {func(c *BitcoinChainConfig) { c.FeeRate.CancelMultiplierPct = 99 }, "cancelMultiplierPct"},
		"cancel multiplier high":      {func(c *BitcoinChainConfig) { c.FeeRate.CancelMultiplierPct = 301 }, "cancelMultiplierPct"},
		"cancel below batch":          {func(c *BitcoinChainConfig) { c.FeeRate.CancelMultiplierPct = 110 }, "below batchMultiplierPct"},
		"cap after cancel multiplier": {func(c *BitcoinChainConfig) { c.FeeRate.MaxFeeRateSatPerKvB = 5_714_287 }, "cancelMultiplierPct"},
		"cap after batch multiplier": {func(c *BitcoinChainConfig) {
			c.FeeRate.BatchMultiplierPct, c.FeeRate.CancelMultiplierPct = 200, 200
			c.FeeRate.MaxFeeRateSatPerKvB = 5_000_001
		}, "above"},
		"boost fee sats high":           {func(c *BitcoinChainConfig) { c.StuckTx.MaxBoostFeeSats = 10_000_001 }, "maxBoostFeeSats"},
		"mainnet confirmations 5":       {func(c *BitcoinChainConfig) { c.Network = "mainnet"; c.ConfirmationBlockCount = 5 }, "minimum on mainnet"},
		"mainnet alias confirmations 1": {func(c *BitcoinChainConfig) { c.Network = "main"; c.ConfirmationBlockCount = 1 }, "minimum on mainnet"},
		"cancel after zero":             {func(c *BitcoinChainConfig) { c.StuckTx.CancelAfterBlocks = 0 }, "cancelAfterBlocks"},
		"cancel after high":             {func(c *BitcoinChainConfig) { c.StuckTx.CancelAfterBlocks = 145 }, "cancelAfterBlocks"},
		"poll interval high":            {func(c *BitcoinChainConfig) { c.StuckTx.PollIntervalSeconds = 601 }, "pollIntervalSeconds"},
		"boost zero":                    {func(c *BitcoinChainConfig) { c.StuckTx.BoostAfterBlocks = 0 }, "boostAfterBlocks"},
		"boost not before cancel":       {func(c *BitcoinChainConfig) { c.StuckTx.BoostAfterBlocks = 6 }, "boostAfterBlocks"},
		"boost rate above ceiling":      {func(c *BitcoinChainConfig) { c.StuckTx.MaxBoostFeeRateSatPerKvB = 10_000_001 }, "maxBoostFeeRateSatPerKvB"},
		"node url empty":                {func(c *BitcoinChainConfig) { c.NodeRPC.URL = "" }, "nodeRpc.url"},
		"node url scheme":               {func(c *BitcoinChainConfig) { c.NodeRPC.URL = "ftp://host" }, "nodeRpc.url"},
		"node user without password":    {func(c *BitcoinChainConfig) { c.NodeRPC.Password = "" }, "together"},
		"fallback url scheme": {func(c *BitcoinChainConfig) {
			c.FallbackBroadcasters = []NodeRPC{{URL: "http://127.0.0.1:1"}, {URL: "ftp://host"}}
		}, "fallbackBroadcasters[1]"},
		"node user and cookie": {func(c *BitcoinChainConfig) { c.NodeRPC.CookieFile = "/x/.cookie" }, "either"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cfg := validConfig()
			tc.mutate(&cfg)
			require.ErrorContains(t, cfg.Validate(), tc.errSub)
		})
	}

	// the edges are valid
	for name, mutate := range map[string]func(c *BitcoinChainConfig){
		"threshold max":  func(c *BitcoinChainConfig) { c.FeeRate.HeightRoundingThreshold = 144 },
		"threshold 6":    func(c *BitcoinChainConfig) { c.FeeRate.HeightRoundingThreshold = 6 },
		"window max":     func(c *BitcoinChainConfig) { c.FeeRate.Window = 12 },
		"tip offset max": func(c *BitcoinChainConfig) { c.FeeRate.TipOffset = 12 },
		"tip lag max":    func(c *BitcoinChainConfig) { c.FeeRate.MaxTipLag = 12 },
		"max fee ceiling": func(c *BitcoinChainConfig) {
			c.FeeRate.BatchMultiplierPct, c.FeeRate.CancelMultiplierPct = 100, 100
			c.FeeRate.MaxFeeRateSatPerKvB = 10_000_000
		},
		"max fee eq min": func(c *BitcoinChainConfig) { c.FeeRate.MaxFeeRateSatPerKvB = 1000 },
		"multipliers 300": func(c *BitcoinChainConfig) {
			c.FeeRate.BatchMultiplierPct, c.FeeRate.CancelMultiplierPct = 300, 300
			c.FeeRate.MaxFeeRateSatPerKvB = 3_333_333
		},
		"max inputs 80":             func(c *BitcoinChainConfig) { c.MaxInputsPerBatch = 80; c.MinBridgingInputs = 80 },
		"fee utxo count 39":         func(c *BitcoinChainConfig) { c.MaxFeeUtxoCount = 39 },
		"regtest one confirmation":  func(c *BitcoinChainConfig) { c.ConfirmationBlockCount = 1 },
		"mainnet six confirmations": func(c *BitcoinChainConfig) { c.Network = "mainnet"; c.ConfirmationBlockCount = 6 },
		"cookie auth": func(c *BitcoinChainConfig) {
			c.NodeRPC = NodeRPC{URL: "https://node.example:8332/key", CookieFile: "/x/.cookie"}
		},
		"anchor": func(c *BitcoinChainConfig) {
			c.AnchorConfig = AnchorConfig{Height: 100, BlockHash: "00"}
		},
	} {
		cfg := validConfig()
		mutate(&cfg)
		require.NoError(t, cfg.Validate(), name)
	}
}

func TestSampleConfigLoadsAndRoundTrips(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("testdata/sample_chain_config.json")
	require.NoError(t, err)

	cfg, err := NewBitcoinChainConfig(raw)
	require.NoError(t, err)

	id, err := cfg.GetCurrencyID()
	require.NoError(t, err)
	assert.Equal(t, uint16(1), id)
	assert.Equal(t, "regtest", cfg.Network)
	assert.Equal(t, int64(500000), cfg.FeeRate.MaxFeeRateSatPerKvB)

	serialized, err := cfg.Serialize()
	require.NoError(t, err)

	again, err := NewBitcoinChainConfig(serialized)
	require.NoError(t, err)
	assert.Equal(t, cfg, again)

	// the serialized form carries the node credentials (the batcher needs them), so it is not logged
	var generic map[string]any
	require.NoError(t, json.Unmarshal(serialized, &generic))
	assert.Contains(t, generic, "nodeRpc")

	_, err = NewBitcoinChainConfig([]byte(`{`))
	require.Error(t, err)

	// MaxFeeRate is required: dropping it from the sample is an error
	var m map[string]any

	require.NoError(t, json.Unmarshal(raw, &m))
	delete(m["feeRate"].(map[string]any), "maxFeeRateSatPerKvB")

	noMax, err := json.Marshal(m)
	require.NoError(t, err)

	_, err = NewBitcoinChainConfig(noMax)
	require.ErrorContains(t, err, "maxFeeRateSatPerKvB is required")
}

// AD-1274: credentials, or a url path or query, over plain http to a host that is not loopback are
// refused by validation unless nodeRpc.allowInsecureHttp is set, the same rule as the library's
// node client. The flag is checked on the fallback broadcasters too.
func TestNodeRPCTransportSecurity(t *testing.T) {
	t.Parallel()

	const errSub = "allowInsecureHttp"

	for name, tc := range map[string]struct {
		rpc     NodeRPC
		refused bool
	}{
		"http private ip, user":         {NodeRPC{URL: "http://10.0.0.5:8332", User: "u", Password: "p"}, true},
		"http hostname, cookie":         {NodeRPC{URL: "http://bitcoind:8332", CookieFile: "/x/.cookie"}, true},
		"http remote, key in path":      {NodeRPC{URL: "http://node.example/key"}, true},
		"http remote, query":            {NodeRPC{URL: "http://node.example/?k=v"}, true},
		"http remote, userinfo":         {NodeRPC{URL: "http://u:p@node.example"}, true},
		"http private ip, user, opt in": {NodeRPC{URL: "http://10.0.0.5:8332", User: "u", Password: "p", AllowInsecureHTTP: true}, false},
		"http hostname, cookie, opt in": {NodeRPC{URL: "http://bitcoind:8332", CookieFile: "/x/.cookie", AllowInsecureHTTP: true}, false},
		"https remote, user":            {NodeRPC{URL: "https://node.example:8332/key", User: "u", Password: "p"}, false},
		"http loopback ip, user":        {NodeRPC{URL: "http://127.0.0.1:18443", User: "u", Password: "p"}, false},
		"http ipv6 loopback, cookie":    {NodeRPC{URL: "http://[::1]:18443", CookieFile: "/x/.cookie"}, false},
		"http localhost, user":          {NodeRPC{URL: "http://LocalHost:18443/wallet", User: "u", Password: "p"}, false},
		"http remote, no credentials":   {NodeRPC{URL: "http://node.example:8332"}, false},
		"http remote, root path":        {NodeRPC{URL: "http://node.example:8332/"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			err := tc.rpc.validate()
			if !tc.refused {
				require.NoError(t, err)

				return
			}

			require.ErrorContains(t, err, errSub)
			require.NotContains(t, err.Error(), "node.example", "the url is never echoed")

			// the chain config refuses it as the node and as a fallback broadcaster
			cfg := validConfig()
			cfg.NodeRPC = tc.rpc
			require.ErrorContains(t, cfg.Validate(), errSub)

			cfg = validConfig()
			cfg.FallbackBroadcasters = []NodeRPC{tc.rpc}
			require.ErrorContains(t, cfg.Validate(), "fallbackBroadcasters[0]")
		})
	}

	// the flag shows in String, the credentials never do
	n := NodeRPC{URL: "http://10.0.0.5:8332/SECRETKEY", User: "SECRETUSER", Password: "SECRETPASS", AllowInsecureHTTP: true}
	require.Contains(t, n.String(), "insecure: true")
	require.NotContains(t, n.String(), "SECRET")
	require.NotContains(t, NodeRPC{URL: "https://node.example"}.String(), "insecure")

	// the json name of the field
	raw, err := json.Marshal(n)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"allowInsecureHttp":true`)
}

func TestNodeRPCDoesNotLeak(t *testing.T) {
	t.Parallel()

	n := NodeRPC{URL: "https://host.example/SECRETKEY", User: "SECRETUSER", Password: "SECRETPASS"}

	for _, s := range []string{
		n.String(), fmt.Sprintf("%v", n), fmt.Sprintf("%+v", n), fmt.Sprintf("%#v", n), n.LogValue().String(),
		slog.AnyValue(n).Resolve().String(),
	} {
		assert.NotContains(t, s, "SECRET")
	}

	err := NodeRPC{URL: "ftp://host.example/SECRETKEY"}.validate()
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "SECRET")

	// AD-1271: hclog in JSON format marshals a struct field by field, so the redacting String()
	// is what must be logged, never the struct itself
	for _, format := range []bool{false, true} {
		var buf bytes.Buffer

		logger := hclog.New(&hclog.LoggerOptions{Output: &buf, JSONFormat: format, Level: hclog.Debug})
		logger.Debug("node", "node", n.String())
		assert.NotContains(t, buf.String(), "SECRET", "json=%v", format)
		assert.Contains(t, buf.String(), "host.example")
	}
}

// AD-1268: boundary values of the rule of indexer.noBatchPeriodOnBothSides (the library has no test of it).
func TestNoBatchPeriodLeavesActiveBlocks(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		threshold uint64
		percent   float64
		want      bool
	}{
		{2, 0.2, false}, {3, 0.2, false}, {5, 0.2, false}, {6, 0.2, true}, {7, 0.2, true}, {144, 0.2, true},
		{3, 0.34, true}, {3, 0.49, true}, {4, 0.25, false}, {6, 0.49, true}, {6, 0.1, false}, {10, 0.05, false},
	} {
		assert.Equal(t, tc.want, noBatchPeriodLeavesActiveBlocks(tc.threshold, tc.percent),
			"threshold %d percent %v", tc.threshold, tc.percent)
	}
}

// AD-1268: the lower bound of the relay fees is observable only without the defaulting step, as
// ApplyDefaults turns 0 into the default 1000.
func TestFeeRateRelayFeeLowerBound(t *testing.T) {
	t.Parallel()

	valid := validConfig().FeeRate
	require.NoError(t, valid.validate())

	f := valid
	f.MinRelayFeeSatPerKvB = 0
	require.ErrorContains(t, f.validate(), "minRelayFeeSatPerKvB")

	f = valid
	f.IncrementalRelayFeeSatPerKvB = 0
	require.ErrorContains(t, f.validate(), "incrementalRelayFeeSatPerKvB")
}

// AD-1278: every NodeRPC setting reaches the bitcoind client config, AllowInsecureHTTP included.
func TestNodeRPCProviderConfig(t *testing.T) {
	t.Parallel()

	n := NodeRPC{URL: "http://10.0.0.5:8332", User: "u", Password: "p", CookieFile: "c", AllowInsecureHTTP: true}
	cfg := n.ProviderConfig(btccommon.NetworkRegtest)

	require.Equal(t, n.URL, cfg.URL)
	require.Equal(t, "u", cfg.User)
	require.Equal(t, "p", cfg.Password)
	require.Equal(t, "c", cfg.CookieFile)
	require.True(t, cfg.AllowInsecureHTTP)
	require.Equal(t, btccommon.NetworkRegtest, cfg.Network)

	// and the provider accepts an authenticated http node on a private network only with the flag
	n.CookieFile = ""

	_, err := provider.NewBitcoindClient(n.ProviderConfig(btccommon.NetworkRegtest))
	require.NoError(t, err)

	n.AllowInsecureHTTP = false
	_, err = provider.NewBitcoindClient(n.ProviderConfig(btccommon.NetworkRegtest))
	require.Error(t, err)
}
