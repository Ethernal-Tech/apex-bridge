// Package bitcointx holds what the Bitcoin oracle, batcher and relayer share: the chain config
// and the wallet (key) handling.
package bitcointx

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/url"
	"strings"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"

	"github.com/Ethernal-Tech/apex-bridge/common"
)

// Units, names and ranges below follow the bitcoin-infrastructure library on purpose: fee rates
// are integers in sat/kvB (1000 sat/kvB = 1 sat/vB) and multipliers are integer percents. The
// library types are not imported (the packages are not released yet); each field names the
// library field it feeds.

const (
	// CurrencyTokenName is the ChainSpecific value of the Bitcoin currency token in the direction
	// config. The only other token of a Bitcoin chain is a rune (see GetRuneToken).
	CurrencyTokenName = "btc"

	DefaultConfirmationBlockCount = uint(6)
	MaxConfirmationBlockCount     = uint(144)
	// MinMainnetConfirmationBlockCount is the least confirmations accepted on mainnet; other
	// networks accept 1.
	MinMainnetConfirmationBlockCount = uint(6)

	DefaultHeightRoundingThreshold = uint64(6)
	MinHeightRoundingThreshold     = uint64(3)
	MaxHeightRoundingThreshold     = uint64(144)

	DefaultNoBatchPeriodPercent = 0.2

	DefaultMaxFeeUtxoCount = 1
	// RequiredFeeInputCount is the number of fee inputs every batch spends besides the ones
	// MaxFeeUtxoCount allows: the batcher always passes exactly one txbuilder.BatchParams.RequiredFeeInputs
	// entry (the fee change of the previous batch, or the pinned input of batch 1), to payouts and
	// consolidations alike.
	RequiredFeeInputCount = 1
	// MaxFeeUtxoCount is the largest MaxFeeUtxoCount. The library refuses a batch whose required
	// and further fee inputs together exceed wallet.MaxWitnessSignatures / 2 (40), so the required
	// input's slot is reserved: 39.
	MaxFeeUtxoCount = btcwallet.MaxWitnessSignatures/2 - RequiredFeeInputCount
	// MaxInputsPerBatchLimit is wallet.MaxWitnessSignatures.
	MaxInputsPerBatchLimit = 80

	DefaultTipOffset = uint64(1)
	MaxTipOffset     = uint64(12)

	DefaultWindow = uint(1)
	MaxWindow     = uint(12)

	DefaultMaxTipLag = uint64(2)
	MaxMaxTipLag     = uint64(12)

	// DefaultMinFeeRate is 1 sat/vB, in sat/kvB.
	DefaultMinFeeRate = int64(1000)
	// MaxFeeRateCeiling is the highest fee rate accepted anywhere, 10,000 sat/vB in sat/kvB
	// (txbuilder.MaxBaseFeeRate, provider.DefaultMaxFeeRate).
	MaxFeeRateCeiling = int64(10_000_000)

	DefaultIncrementalRelayFee = int64(1000)
	DefaultMinRelayFee         = int64(1000)

	DefaultBatchMultiplierPct  = int64(120)
	DefaultCancelMultiplierPct = int64(175)
	MinMultiplierPct           = int64(100)
	// MaxMultiplierPct is an apex-bridge rule, tighter than the library's 1000.
	MaxMultiplierPct = int64(300)
	// MaxBoostFeeSatsLimit bounds StuckTx.MaxBoostFeeSats (0.1 BTC).
	MaxBoostFeeSatsLimit = int64(10_000_000)

	DefaultBoostAfterBlocks  = uint32(3)
	DefaultCancelAfterBlocks = uint32(6)
	MaxCancelAfterBlocks     = uint32(144)

	// DefaultStuckTxPollSeconds is how often the relayer asks its node for the tip (the
	// stuck-transaction routine acts only when the height changes).
	DefaultStuckTxPollSeconds = uint32(30)
	MaxStuckTxPollSeconds     = uint32(600)

	// FeePercentile is the fixed percentile of the block fee rates the base fee rate is built from
	// (P75 in the library). It is not configurable.
	FeePercentile = 75
)

// BitcoinChainConfig is the chain specific config of a Bitcoin chain. The batcher and the relayer
// read it as the ChainSpecific JSON of the chain.
//
// Fields marked "IDENTICAL" must have the same value on every validator: they change the bytes of
// a batch transaction or the moment it is built, so a validator that differs signs a different
// transaction and the batch never reaches the quorum. Fields marked "LOCAL" are per validator
// (node endpoint, relayer policy).
type BitcoinChainConfig struct {
	// ConfirmationBlockCount is the number of blocks after which a deposit/payout is confirmed
	// (indexer confirmed view). IDENTICAL. Default 6.
	ConfirmationBlockCount uint `json:"confirmationBlockCount"`
	// MaxInputsPerBatch caps the bridging inputs of a batch. 0 means only the transaction size
	// limit of the library applies; at most MaxInputsPerBatchLimit. IDENTICAL.
	MaxInputsPerBatch int `json:"maxInputsPerBatch"`
	// MinBridgingInputs makes a batch consolidate up to this many bridging UTXOs
	// (txbuilder.BatchParams.MinBridgingInputs). 0 = off, at most MaxInputsPerBatch when that is
	// set. IDENTICAL.
	MinBridgingInputs int `json:"minBridgingInputs"`
	// MaxFeeUtxoCount is the most fee inputs a batch may spend besides its required fee input
	// (txbuilder.BatchParams.MaxFeeUtxoCount). 1..MaxFeeUtxoCount (39), default 1. IDENTICAL.
	MaxFeeUtxoCount int `json:"maxFeeUtxoCount"`
	// MinFeeForBridging is the minimum bridging fee in wei (18 decimals). It must be a whole number
	// of satoshis (multiple of 10^10) and positive. IDENTICAL.
	MinFeeForBridging *big.Int `json:"minFeeForBridging"`
	// RuneRefundFee is what the refund of a deposit with runes costs, in wei of the rune, when the deposit
	// has no bitcoin to pay MinFeeForBridging with. It is required, a whole number of units (multiple of
	// 10^10) and positive when Tokens has a rune. IDENTICAL.
	RuneRefundFee     *big.Int                     `json:"runeRefundFee,omitempty"`
	DestinationChains map[string]common.TokenPairs `json:"destChain"`
	Tokens            map[uint16]common.Token      `json:"tokens"`
	// Network is one of the btccommon.SupportedNetworks (mainnet, testnet4, signet, regtest).
	// IDENTICAL (it fixes the addresses).
	Network string `json:"network"`
	// NodeRPC is the Bitcoin node endpoint. LOCAL.
	NodeRPC NodeRPC `json:"nodeRpc"`
	// FallbackBroadcasters are optional extra endpoints the relayer tries, in order, when
	// NodeRPC does not accept a batch transaction (sendrawtransaction only). LOCAL.
	FallbackBroadcasters []NodeRPC `json:"fallbackBroadcasters,omitempty"`
	// AnchorConfig is where the indexer starts. LOCAL, but all validators must reach the same
	// view of the chain from it.
	AnchorConfig AnchorConfig `json:"anchorConfig"`

	FeeRate FeeRate `json:"feeRate"`
	StuckTx StuckTx `json:"stuckTx"`
}

// NodeRPC is the endpoint of a Bitcoin Core compatible JSON-RPC node (provider.BitcoindConfig).
// The URL may carry an API key and User/Password are secrets: never log the struct with its
// fields; String, GoString and LogValue redact them.
type NodeRPC struct {
	// URL is http(s)://host:port[/path].
	URL      string `json:"url"`
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
	// CookieFile is the node's .cookie file, an alternative to User/Password.
	CookieFile string `json:"cookieFile,omitempty"`
	// AllowInsecureHTTP lets the credentials (user/password or cookieFile), or a URL path or query
	// that may hold an API key, go over plain http to a host that is not loopback
	// (provider.BitcoindConfig.AllowInsecureHTTP). They then travel in clear text and anyone on the
	// path can read them: set it only for a node on a trusted private network, and prefer https.
	// Without it such an endpoint is refused. LOCAL.
	AllowInsecureHTTP bool `json:"allowInsecureHttp,omitempty"`
}

// ProviderConfig is the bitcoind client config of the endpoint, with every setting of NodeRPC carried
// over (the credentials, the cookie file and the AllowInsecureHTTP opt-in). The caller sets what is
// its own (the logger, the fee rate cap). Every component that builds a bitcoind client uses it, so a
// setting cannot be left out in one of them.
func (n NodeRPC) ProviderConfig(network btccommon.Network) provider.BitcoindConfig {
	return provider.BitcoindConfig{
		URL:               n.URL,
		User:              n.User,
		Password:          n.Password,
		CookieFile:        n.CookieFile,
		AllowInsecureHTTP: n.AllowInsecureHTTP,
		Network:           network,
	}
}

func (n NodeRPC) String() string {
	host := "invalid"
	if u, err := url.Parse(n.URL); err == nil && u.Host != "" {
		host = u.Scheme + "://" + u.Host
	}

	insecure := ""
	if n.AllowInsecureHTTP {
		insecure = ", insecure: true"
	}

	return fmt.Sprintf("NodeRPC{host: %s, auth: %t%s}", host, n.User != "" || n.CookieFile != "", insecure)
}

// GoString keeps %#v from printing the credentials.
func (n NodeRPC) GoString() string { return n.String() }

// LogValue keeps slog from printing the credentials.
func (n NodeRPC) LogValue() slog.Value { return slog.StringValue(n.String()) }

// AnchorConfig is the block the indexer starts from. Both fields empty means the genesis block
// (only sensible on regtest).
type AnchorConfig struct {
	Height    uint64 `json:"height"`
	BlockHash string `json:"blockHash"`
}

// The ordering rules cancelMultiplierPct >= batchMultiplierPct, boostAfterBlocks < cancelAfterBlocks and
// cancelAfterBlocks <= 144, and the multiplier maximum of 300, are apex-bridge rules, not library ones.
//
// FeeRate configures the deterministic base fee rate and the multipliers. The first group feeds
// indexer.FeeRateConfig, the second txbuilder.BatchParams/CancelParams. Every field is
// IDENTICAL on all validators. The percentile is fixed at P75 (FeePercentile).
type FeeRate struct {
	// HeightRoundingThreshold rounds the tip height down to a multiple of it to get the reference
	// height of a batch (indexer.FeeRateConfig.HeightRoundingThreshold, txbuilder.BatchParams.Height).
	// 3..144, default 6. The single source: the batcher reads it from here.
	HeightRoundingThreshold uint64 `json:"heightRoundingThreshold"`
	// NoBatchPeriodPercent is the share of the rounding window at each end in which no batch is
	// made (indexer.FeeRateConfig.NoBatchPeriodPercent). In (0, 0.5), default 0.2. The single source.
	NoBatchPeriodPercent float64 `json:"noBatchPeriodPercent"`
	// TipOffset: indexer.FeeRateConfig.TipOffset, 1..12, default 1.
	TipOffset uint64 `json:"tipOffset"`
	// Window: indexer.FeeRateConfig.Window, 1..12, default 1. On mainnet use at least 3: the fee rate
	// is a percentile over this many blocks, so a single block cannot move it (AD-1273 review).
	Window uint `json:"window"`
	// MaxTipLag: indexer.FeeRateConfig.MaxTipLag, 1..12, default 2.
	MaxTipLag uint64 `json:"maxTipLag"`
	// MinFeeRateSatPerKvB: indexer.FeeRateConfig.MinFeeRate, default 1000.
	MinFeeRateSatPerKvB int64 `json:"minFeeRateSatPerKvB"`
	// MaxFeeRateSatPerKvB: indexer.FeeRateConfig.MaxFeeRate. REQUIRED, no default: it is the
	// spending cap. At most 10,000,000 and not below the minimum. The ceiling also applies AFTER the
	// multipliers: maxFeeRate x cancelMultiplierPct/100 (and x batchMultiplierPct/100) must stay
	// within 10,000,000, because the builders pay the multiplied rate. The 10,000,000 is a ceiling, not
	// a recommendation: on mainnet set this far below it (a few times the usual fee rate), because every
	// validator pays up to this rate from the fee pool when the network is congested or the source lies.
	MaxFeeRateSatPerKvB int64 `json:"maxFeeRateSatPerKvB"`
	// MinRelayFeeSatPerKvB: txbuilder.BatchParams.MinRelayFee, at least 1. In the library 0 means
	// "default", so here 0 is replaced by the default 1000 before validation.
	MinRelayFeeSatPerKvB int64 `json:"minRelayFeeSatPerKvB"`
	// IncrementalRelayFeeSatPerKvB: txbuilder.BatchParams.IncrementalRelayFee, at least 1; 0 means
	// the default 1000 (as in the library).
	IncrementalRelayFeeSatPerKvB int64 `json:"incrementalRelayFeeSatPerKvB"`
	// BatchMultiplierPct: txbuilder.BatchParams.BatchFeeMultiplierPct, 100..1000, default 120.
	BatchMultiplierPct int64 `json:"batchMultiplierPct"`
	// CancelMultiplierPct: txbuilder.BatchParams.CancelFeeMultiplierPct, 100..1000, default 175,
	// and not below BatchMultiplierPct (the cancel has to replace the batch).
	CancelMultiplierPct int64 `json:"cancelMultiplierPct"`
}

// StuckTx configures what the relayer does with a batch that does not confirm.
type StuckTx struct {
	// BoostAfterBlocks is the number of blocks after which the relayer boosts a batch with a CPFP
	// child. LOCAL. Default 3; must be below CancelAfterBlocks.
	BoostAfterBlocks uint32 `json:"boostAfterBlocks"`
	// CancelAfterBlocks: txbuilder.BatchParams.CancelAfterBlocks; it is part of the nLockTime of
	// the cancel transaction, so it is IDENTICAL. 1..144, default 6. The batcher and the relayer
	// read this one field, so the block at which the relayer broadcasts cancel_b
	// (H_submit + CancelAfterBlocks) and the lock time the validators signed
	// (H_b + CancelAfterBlocks) cannot drift apart.
	CancelAfterBlocks uint32 `json:"cancelAfterBlocks"`
	// MaxBoostFeeRateSatPerKvB is the highest target fee rate of a boost
	// (txbuilder.ChildParams.TargetFeeRate). LOCAL. REQUIRED, at most 10,000,000.
	MaxBoostFeeRateSatPerKvB int64 `json:"maxBoostFeeRateSatPerKvB"`
	// MaxBoostFeeSats is the most a boost may pay (txbuilder.ChildParams.MaxFee, required there).
	// LOCAL. REQUIRED, above zero.
	MaxBoostFeeSats int64 `json:"maxBoostFeeSats"`
	// PollIntervalSeconds is how often the relayer polls its node's tip. LOCAL. 1..600,
	// default 30.
	PollIntervalSeconds uint32 `json:"pollIntervalSeconds"`
}

// NewBitcoinChainConfig parses the ChainSpecific JSON, fills the defaults and validates it.
func NewBitcoinChainConfig(rawMessage json.RawMessage) (*BitcoinChainConfig, error) {
	var cfg BitcoinChainConfig
	if err := json.Unmarshal(rawMessage, &cfg); err != nil {
		return nil, fmt.Errorf("failed to unmarshal Bitcoin configuration: %w", err)
	}

	cfg.ApplyDefaults()

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	return &cfg, nil
}

func (config BitcoinChainConfig) Serialize() ([]byte, error) {
	return json.Marshal(config)
}

// ApplyDefaults sets every field that is zero to its default. MaxFeeRateSatPerKvB,
// MaxBoostFeeRateSatPerKvB, MaxBoostFeeSats, Network and NodeRPC have no default.
func (config *BitcoinChainConfig) ApplyDefaults() {
	setU := func(v *uint, d uint) {
		if *v == 0 {
			*v = d
		}
	}

	setU(&config.ConfirmationBlockCount, DefaultConfirmationBlockCount)

	if config.MaxFeeUtxoCount == 0 {
		config.MaxFeeUtxoCount = DefaultMaxFeeUtxoCount
	}

	f := &config.FeeRate

	if f.HeightRoundingThreshold == 0 {
		f.HeightRoundingThreshold = DefaultHeightRoundingThreshold
	}

	if f.NoBatchPeriodPercent == 0 {
		f.NoBatchPeriodPercent = DefaultNoBatchPeriodPercent
	}

	if f.TipOffset == 0 {
		f.TipOffset = DefaultTipOffset
	}

	setU(&f.Window, DefaultWindow)

	if f.MaxTipLag == 0 {
		f.MaxTipLag = DefaultMaxTipLag
	}

	setI := func(v *int64, d int64) {
		if *v == 0 {
			*v = d
		}
	}

	setI(&f.MinFeeRateSatPerKvB, DefaultMinFeeRate)
	setI(&f.MinRelayFeeSatPerKvB, DefaultMinRelayFee)
	setI(&f.IncrementalRelayFeeSatPerKvB, DefaultIncrementalRelayFee)
	setI(&f.BatchMultiplierPct, DefaultBatchMultiplierPct)
	setI(&f.CancelMultiplierPct, DefaultCancelMultiplierPct)

	if config.StuckTx.BoostAfterBlocks == 0 {
		config.StuckTx.BoostAfterBlocks = DefaultBoostAfterBlocks
	}

	if config.StuckTx.CancelAfterBlocks == 0 {
		config.StuckTx.CancelAfterBlocks = DefaultCancelAfterBlocks
	}

	if config.StuckTx.PollIntervalSeconds == 0 {
		config.StuckTx.PollIntervalSeconds = DefaultStuckTxPollSeconds
	}
}

// Validate checks a config with the defaults applied (zero values are errors).
func (config BitcoinChainConfig) Validate() error {
	if err := config.validateChain(); err != nil {
		return err
	}

	if err := config.NodeRPC.validate(); err != nil {
		return err
	}

	for i, fb := range config.FallbackBroadcasters {
		if err := fb.validate(); err != nil {
			return fmt.Errorf("fallbackBroadcasters[%d]: %w", i, err)
		}
	}

	if err := config.FeeRate.validate(); err != nil {
		return err
	}

	return config.StuckTx.validate()
}

func (config BitcoinChainConfig) validateChain() error {
	switch {
	case config.ConfirmationBlockCount < 1 || config.ConfirmationBlockCount > MaxConfirmationBlockCount:
		return fmt.Errorf("confirmationBlockCount %d is not in [1, %d]",
			config.ConfirmationBlockCount, MaxConfirmationBlockCount)
	case isMainnet(config.Network) && config.ConfirmationBlockCount < MinMainnetConfirmationBlockCount:
		return fmt.Errorf("confirmationBlockCount %d is below %d, the minimum on mainnet",
			config.ConfirmationBlockCount, MinMainnetConfirmationBlockCount)
	case config.MaxInputsPerBatch < 0 || config.MaxInputsPerBatch > MaxInputsPerBatchLimit:
		return fmt.Errorf("maxInputsPerBatch %d is not in [0, %d]", config.MaxInputsPerBatch, MaxInputsPerBatchLimit)
	case config.MinBridgingInputs < 0 ||
		(config.MaxInputsPerBatch > 0 && config.MinBridgingInputs > config.MaxInputsPerBatch) ||
		config.MinBridgingInputs > MaxInputsPerBatchLimit:
		return fmt.Errorf("minBridgingInputs %d is negative or above maxInputsPerBatch", config.MinBridgingInputs)
	case config.MaxFeeUtxoCount < 1 || config.MaxFeeUtxoCount > MaxFeeUtxoCount:
		return fmt.Errorf("maxFeeUtxoCount %d is not in [1, %d]: every batch also spends %d required fee input "+
			"and the library allows %d fee inputs in total", config.MaxFeeUtxoCount, MaxFeeUtxoCount,
			RequiredFeeInputCount, btcwallet.MaxWitnessSignatures/2)
	case config.MinFeeForBridging == nil || config.MinFeeForBridging.Sign() <= 0:
		return errors.New("minFeeForBridging must be set and positive")
	}

	if _, err := common.WeiToSats(config.MinFeeForBridging); err != nil {
		return fmt.Errorf("minFeeForBridging: %w", err)
	}

	if _, err := btccommon.ParseNetwork(config.Network); err != nil {
		return err
	}

	if (config.AnchorConfig.Height == 0) != (config.AnchorConfig.BlockHash == "") {
		return errors.New("anchorConfig needs both height and blockHash, or neither")
	}

	return config.validateTokens()
}

func (config BitcoinChainConfig) validateTokens() error {
	token, err := config.GetRuneToken()
	if err != nil || token == nil {
		return err
	}

	fee, err := WeiToRunes(config.RuneRefundFee)
	if err != nil {
		return fmt.Errorf("runeRefundFee: %w", err)
	}

	if fee.IsZero() {
		return errors.New("runeRefundFee must be positive")
	}

	return nil
}

func (n NodeRPC) validate() error {
	u, err := url.Parse(n.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("nodeRpc.url must be an http(s) url") // never echo the url: it can hold a key
	}

	hasUser := n.User != "" || n.Password != ""
	if hasUser && (n.User == "" || n.Password == "") {
		return errors.New("nodeRpc.user and nodeRpc.password must be set together")
	}

	if hasUser && n.CookieFile != "" {
		return errors.New("nodeRpc: use either user/password or cookieFile")
	}

	if strings.TrimSpace(n.CookieFile) != n.CookieFile {
		return errors.New("nodeRpc.cookieFile has surrounding spaces")
	}

	// the rule of the library (checkTransportSecurity of provider.BitcoindConfig), checked here so
	// that config validation reports it and not only the start of the node client
	if u.Scheme == "http" && !n.AllowInsecureHTTP && !isLoopbackHost(u.Hostname()) &&
		(hasUser || n.CookieFile != "" || urlMayHoldSecret(u)) {
		return errors.New("nodeRpc: credentials (user/password or cookieFile) or a url path or query " +
			"would go over plain http to a host that is not loopback; use https, or set " +
			"nodeRpc.allowInsecureHttp for a node on a trusted private network")
	}

	return nil
}

// isLoopbackHost is localhost or a loopback IP, as the library decides it.
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

// urlMayHoldSecret reports userinfo, a path beyond the root (an API key or a wallet name) or a
// query, as the library decides it.
func urlMayHoldSecret(u *url.URL) bool {
	return u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != ""
}

func (f FeeRate) validate() error {
	switch {
	case f.HeightRoundingThreshold < MinHeightRoundingThreshold || f.HeightRoundingThreshold > MaxHeightRoundingThreshold:
		return fmt.Errorf("feeRate.heightRoundingThreshold %d is not in [%d, %d]", f.HeightRoundingThreshold,
			MinHeightRoundingThreshold, MaxHeightRoundingThreshold)
	case !(f.NoBatchPeriodPercent > 0 && f.NoBatchPeriodPercent < 0.5):
		return fmt.Errorf("feeRate.noBatchPeriodPercent %v is not in (0, 0.5)", f.NoBatchPeriodPercent)
	case f.TipOffset < 1 || f.TipOffset > MaxTipOffset:
		return fmt.Errorf("feeRate.tipOffset %d is not in [1, %d]", f.TipOffset, MaxTipOffset)
	case f.Window < 1 || f.Window > MaxWindow:
		return fmt.Errorf("feeRate.window %d is not in [1, %d]", f.Window, MaxWindow)
	case f.MaxTipLag < 1 || f.MaxTipLag > MaxMaxTipLag:
		return fmt.Errorf("feeRate.maxTipLag %d is not in [1, %d]", f.MaxTipLag, MaxMaxTipLag)
	case f.MinFeeRateSatPerKvB <= 0:
		return fmt.Errorf("feeRate.minFeeRateSatPerKvB %d is not positive", f.MinFeeRateSatPerKvB)
	case f.MaxFeeRateSatPerKvB <= 0:
		return errors.New("feeRate.maxFeeRateSatPerKvB is required")
	case f.MaxFeeRateSatPerKvB > MaxFeeRateCeiling:
		return fmt.Errorf("feeRate.maxFeeRateSatPerKvB %d is above %d", f.MaxFeeRateSatPerKvB, MaxFeeRateCeiling)
	case f.MaxFeeRateSatPerKvB < f.MinFeeRateSatPerKvB:
		return fmt.Errorf("feeRate.maxFeeRateSatPerKvB %d is below the minimum %d",
			f.MaxFeeRateSatPerKvB, f.MinFeeRateSatPerKvB)
	case f.MinRelayFeeSatPerKvB < 1 || f.MinRelayFeeSatPerKvB > MaxFeeRateCeiling:
		return fmt.Errorf("feeRate.minRelayFeeSatPerKvB %d is not in [1, %d]", f.MinRelayFeeSatPerKvB, MaxFeeRateCeiling)
	case f.IncrementalRelayFeeSatPerKvB < 1 || f.IncrementalRelayFeeSatPerKvB > MaxFeeRateCeiling:
		return fmt.Errorf("feeRate.incrementalRelayFeeSatPerKvB %d is not in [1, %d]",
			f.IncrementalRelayFeeSatPerKvB, MaxFeeRateCeiling)
	case f.BatchMultiplierPct < MinMultiplierPct || f.BatchMultiplierPct > MaxMultiplierPct:
		return fmt.Errorf("feeRate.batchMultiplierPct %d is not in [%d, %d]",
			f.BatchMultiplierPct, MinMultiplierPct, MaxMultiplierPct)
	case f.CancelMultiplierPct < MinMultiplierPct || f.CancelMultiplierPct > MaxMultiplierPct:
		return fmt.Errorf("feeRate.cancelMultiplierPct %d is not in [%d, %d]",
			f.CancelMultiplierPct, MinMultiplierPct, MaxMultiplierPct)
	case f.CancelMultiplierPct < f.BatchMultiplierPct:
		return fmt.Errorf("feeRate.cancelMultiplierPct %d is below batchMultiplierPct %d",
			f.CancelMultiplierPct, f.BatchMultiplierPct)
	case f.MaxFeeRateSatPerKvB*f.CancelMultiplierPct/100 > MaxFeeRateCeiling:
		return fmt.Errorf("feeRate.maxFeeRateSatPerKvB %d times cancelMultiplierPct %d%% is above %d",
			f.MaxFeeRateSatPerKvB, f.CancelMultiplierPct, MaxFeeRateCeiling)
	case f.MaxFeeRateSatPerKvB*f.BatchMultiplierPct/100 > MaxFeeRateCeiling:
		return fmt.Errorf("feeRate.maxFeeRateSatPerKvB %d times batchMultiplierPct %d%% is above %d",
			f.MaxFeeRateSatPerKvB, f.BatchMultiplierPct, MaxFeeRateCeiling)
	}

	if !noBatchPeriodLeavesActiveBlocks(f.HeightRoundingThreshold, f.NoBatchPeriodPercent) {
		return fmt.Errorf("feeRate: threshold %d with noBatchPeriodPercent %v leaves no active block",
			f.HeightRoundingThreshold, f.NoBatchPeriodPercent)
	}

	return nil
}

// noBatchPeriodLeavesActiveBlocks mirrors indexer.noBatchPeriodOnBothSides (bitcoin-infrastructure,
// indexer/fee_rate.go): the no-batch period must
// be non-empty at both ends of the window and leave at least one active block.
// To be replaced with indexer.FeeRateConfig.Validate once the library release is merged.
func noBatchPeriodLeavesActiveBlocks(threshold uint64, percent float64) bool {
	if threshold < 3 {
		return false
	}

	low := uint64(float64(threshold) * percent)
	high := uint64(float64(threshold) * (1.0 - percent))

	return low >= 1 && high <= threshold-2 && low <= high
}

func (s StuckTx) validate() error {
	switch {
	case s.CancelAfterBlocks < 1 || s.CancelAfterBlocks > MaxCancelAfterBlocks:
		return fmt.Errorf("stuckTx.cancelAfterBlocks %d is not in [1, %d]", s.CancelAfterBlocks, MaxCancelAfterBlocks)
	case s.BoostAfterBlocks < 1 || s.BoostAfterBlocks >= s.CancelAfterBlocks:
		return fmt.Errorf("stuckTx.boostAfterBlocks %d is not in [1, cancelAfterBlocks %d)",
			s.BoostAfterBlocks, s.CancelAfterBlocks)
	case s.MaxBoostFeeRateSatPerKvB <= 0:
		return errors.New("stuckTx.maxBoostFeeRateSatPerKvB is required")
	case s.MaxBoostFeeRateSatPerKvB > MaxFeeRateCeiling:
		return fmt.Errorf("stuckTx.maxBoostFeeRateSatPerKvB %d is above %d", s.MaxBoostFeeRateSatPerKvB, MaxFeeRateCeiling)
	case s.MaxBoostFeeSats <= 0:
		return errors.New("stuckTx.maxBoostFeeSats is required")
	case s.MaxBoostFeeSats > MaxBoostFeeSatsLimit:
		return fmt.Errorf("stuckTx.maxBoostFeeSats %d is above %d", s.MaxBoostFeeSats, MaxBoostFeeSatsLimit)
	case s.PollIntervalSeconds < 1 || s.PollIntervalSeconds > MaxStuckTxPollSeconds:
		return fmt.Errorf("stuckTx.pollIntervalSeconds %d is not in [1, %d]", s.PollIntervalSeconds, MaxStuckTxPollSeconds)
	}

	return nil
}

func (config BitcoinChainConfig) GetTokenID(chainSpecific string) (uint16, error) {
	for id, token := range config.Tokens {
		if token.ChainSpecific == chainSpecific {
			return id, nil
		}
	}

	return 0, errors.New("token not found in chain config")
}

// GetCurrencyID returns the id of the Bitcoin currency token (ChainSpecific CurrencyTokenName).
func (config BitcoinChainConfig) GetCurrencyID() (uint16, error) {
	return config.GetTokenID(CurrencyTokenName)
}

func isMainnet(name string) bool {
	n, err := btccommon.ParseNetwork(name)

	return err == nil && n == btccommon.NetworkMainnet
}

// ParsedNetwork returns the parsed Network of the config.
func (config BitcoinChainConfig) ParsedNetwork() (btccommon.Network, error) {
	return btccommon.ParseNetwork(config.Network)
}
