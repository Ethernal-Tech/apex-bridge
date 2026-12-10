package bitcointx

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"os"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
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
	assert.Equal(t, uint64(6), cfg.HeightRoundingThreshold)
	assert.Equal(t, 0.2, cfg.NoBatchPeriodPercent)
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

	// the fee rate part follows the top level rounding values when only those are set
	cfg = minimalConfig()
	cfg.HeightRoundingThreshold = 12
	cfg.NoBatchPeriodPercent = 0.25
	cfg.ApplyDefaults()
	require.NoError(t, cfg.Validate())
	assert.Equal(t, uint64(12), cfg.FeeRate.HeightRoundingThreshold)
	assert.Equal(t, 0.25, cfg.FeeRate.NoBatchPeriodPercent)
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
		"confirmations zero":         {func(c *BitcoinChainConfig) { c.ConfirmationBlockCount = 0 }, "confirmationBlockCount"},
		"confirmations high":         {func(c *BitcoinChainConfig) { c.ConfirmationBlockCount = 145 }, "confirmationBlockCount"},
		"threshold low":              {func(c *BitcoinChainConfig) { c.HeightRoundingThreshold = 2 }, "heightRoundingThreshold"},
		"threshold high":             {func(c *BitcoinChainConfig) { c.HeightRoundingThreshold = 145 }, "heightRoundingThreshold"},
		"no batch zero":              {func(c *BitcoinChainConfig) { c.NoBatchPeriodPercent = 0 }, "noBatchPeriodPercent"},
		"no batch half":              {func(c *BitcoinChainConfig) { c.NoBatchPeriodPercent = 0.5 }, "noBatchPeriodPercent"},
		"max inputs high":            {func(c *BitcoinChainConfig) { c.MaxInputsPerBatch = 81 }, "maxInputsPerBatch"},
		"max inputs negative":        {func(c *BitcoinChainConfig) { c.MaxInputsPerBatch = -1 }, "maxInputsPerBatch"},
		"min bridging above max":     {func(c *BitcoinChainConfig) { c.MaxInputsPerBatch = 5; c.MinBridgingInputs = 6 }, "minBridgingInputs"},
		"fee utxo count high":        {func(c *BitcoinChainConfig) { c.MaxFeeUtxoCount = 41 }, "maxFeeUtxoCount"},
		"min fee zero":               {func(c *BitcoinChainConfig) { c.MinFeeForBridging = big.NewInt(0) }, "minFeeForBridging"},
		"min fee not whole sats":     {func(c *BitcoinChainConfig) { c.MinFeeForBridging = big.NewInt(1_000_000_000_001) }, "minFeeForBridging"},
		"network unknown":            {func(c *BitcoinChainConfig) { c.Network = "testnet3" }, "unsupported bitcoin network"},
		"anchor half":                {func(c *BitcoinChainConfig) { c.AnchorConfig.Height = 5 }, "anchorConfig"},
		"foreign token":              {func(c *BitcoinChainConfig) { c.Tokens = map[uint16]common.Token{2: {ChainSpecific: "lovelace"}} }, "token 2"},
		"fee window zero":            {func(c *BitcoinChainConfig) { c.FeeRate.Window = 0 }, "feeRate.window"},
		"fee window high":            {func(c *BitcoinChainConfig) { c.FeeRate.Window = 13 }, "feeRate.window"},
		"tip offset zero":            {func(c *BitcoinChainConfig) { c.FeeRate.TipOffset = 0 }, "feeRate.tipOffset"},
		"tip offset high":            {func(c *BitcoinChainConfig) { c.FeeRate.TipOffset = 13 }, "feeRate.tipOffset"},
		"tip lag zero":               {func(c *BitcoinChainConfig) { c.FeeRate.MaxTipLag = 0 }, "feeRate.maxTipLag"},
		"tip lag high":               {func(c *BitcoinChainConfig) { c.FeeRate.MaxTipLag = 13 }, "feeRate.maxTipLag"},
		"min fee rate zero":          {func(c *BitcoinChainConfig) { c.FeeRate.MinFeeRateSatPerKvB = 0 }, "minFeeRateSatPerKvB"},
		"max fee rate above ceiling": {func(c *BitcoinChainConfig) { c.FeeRate.MaxFeeRateSatPerKvB = 10_000_001 }, "above"},
		"max fee rate below min":     {func(c *BitcoinChainConfig) { c.FeeRate.MaxFeeRateSatPerKvB = 999 }, "below the minimum"},
		"rounding mismatch":          {func(c *BitcoinChainConfig) { c.FeeRate.HeightRoundingThreshold = 12 }, "differs"},
		"no batch mismatch":          {func(c *BitcoinChainConfig) { c.FeeRate.NoBatchPeriodPercent = 0.3 }, "differs"},
		"rounding without active":    {func(c *BitcoinChainConfig) { c.HeightRoundingThreshold = 3; c.FeeRate.HeightRoundingThreshold = 3 }, "no active block"},
		"min relay negative":         {func(c *BitcoinChainConfig) { c.FeeRate.MinRelayFeeSatPerKvB = -1 }, "minRelayFee"},
		"incremental high":           {func(c *BitcoinChainConfig) { c.FeeRate.IncrementalRelayFeeSatPerKvB = 10_000_001 }, "incrementalRelayFee"},
		"batch multiplier low":       {func(c *BitcoinChainConfig) { c.FeeRate.BatchMultiplierPct = 99 }, "batchMultiplierPct"},
		"batch multiplier high":      {func(c *BitcoinChainConfig) { c.FeeRate.BatchMultiplierPct = 1001 }, "batchMultiplierPct"},
		"cancel multiplier low":      {func(c *BitcoinChainConfig) { c.FeeRate.CancelMultiplierPct = 99 }, "cancelMultiplierPct"},
		"cancel multiplier high":     {func(c *BitcoinChainConfig) { c.FeeRate.CancelMultiplierPct = 1001 }, "cancelMultiplierPct"},
		"cancel below batch":         {func(c *BitcoinChainConfig) { c.FeeRate.CancelMultiplierPct = 110 }, "below batchMultiplierPct"},
		"cancel after zero":          {func(c *BitcoinChainConfig) { c.StuckTx.CancelAfterBlocks = 0 }, "cancelAfterBlocks"},
		"cancel after high":          {func(c *BitcoinChainConfig) { c.StuckTx.CancelAfterBlocks = 145 }, "cancelAfterBlocks"},
		"boost zero":                 {func(c *BitcoinChainConfig) { c.StuckTx.BoostAfterBlocks = 0 }, "boostAfterBlocks"},
		"boost not before cancel":    {func(c *BitcoinChainConfig) { c.StuckTx.BoostAfterBlocks = 6 }, "boostAfterBlocks"},
		"boost rate above ceiling":   {func(c *BitcoinChainConfig) { c.StuckTx.MaxBoostFeeRateSatPerKvB = 10_000_001 }, "maxBoostFeeRateSatPerKvB"},
		"node url empty":             {func(c *BitcoinChainConfig) { c.NodeRPC.URL = "" }, "nodeRpc.url"},
		"node url scheme":            {func(c *BitcoinChainConfig) { c.NodeRPC.URL = "ftp://host" }, "nodeRpc.url"},
		"node user without password": {func(c *BitcoinChainConfig) { c.NodeRPC.Password = "" }, "together"},
		"node user and cookie":       {func(c *BitcoinChainConfig) { c.NodeRPC.CookieFile = "/x/.cookie" }, "either"},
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
		"threshold max":    func(c *BitcoinChainConfig) { c.HeightRoundingThreshold = 144; c.FeeRate.HeightRoundingThreshold = 144 },
		"threshold 7":      func(c *BitcoinChainConfig) { c.HeightRoundingThreshold = 7; c.FeeRate.HeightRoundingThreshold = 7 },
		"window max":       func(c *BitcoinChainConfig) { c.FeeRate.Window = 12 },
		"tip offset max":   func(c *BitcoinChainConfig) { c.FeeRate.TipOffset = 12 },
		"tip lag max":      func(c *BitcoinChainConfig) { c.FeeRate.MaxTipLag = 12 },
		"max fee ceiling":  func(c *BitcoinChainConfig) { c.FeeRate.MaxFeeRateSatPerKvB = 10_000_000 },
		"max fee eq min":   func(c *BitcoinChainConfig) { c.FeeRate.MaxFeeRateSatPerKvB = 1000 },
		"multipliers 1000": func(c *BitcoinChainConfig) { c.FeeRate.BatchMultiplierPct = 1000; c.FeeRate.CancelMultiplierPct = 1000 },
		"max inputs 80":    func(c *BitcoinChainConfig) { c.MaxInputsPerBatch = 80; c.MinBridgingInputs = 80 },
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
}
