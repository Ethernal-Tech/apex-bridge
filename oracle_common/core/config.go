package core

import (
	"errors"
	"fmt"
	"math/big"
	"time"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	cardanotx "github.com/Ethernal-Tech/apex-bridge/cardano"
	"github.com/Ethernal-Tech/apex-bridge/common"
	solana "github.com/Ethernal-Tech/apex-bridge/solana"
	"github.com/Ethernal-Tech/cardano-infrastructure/indexer/gouroboros"
	"github.com/Ethernal-Tech/cardano-infrastructure/logger"
	cardanowallet "github.com/Ethernal-Tech/cardano-infrastructure/wallet"
	ethcommon "github.com/ethereum/go-ethereum/common"
)

type BridgingAddresses struct {
	BridgingAddress string `json:"address"`
	FeeAddress      string `json:"feeAddress"`
}

type EthBridgingAddresses struct {
	BridgingAddress string `json:"address"`
}

type CardanoChainConfigUtxo struct {
	// Transaction hash
	Hash [32]byte `json:"id"`
	// Output index
	Index uint32 `json:"index"`
	// Output address
	Address string `json:"address"`
	// Amount of currency
	Amount uint64 `json:"amount"`
	// List of tokens including their name, policy ID, and amount
	Tokens []cardanowallet.TokenAmount `json:"tokens,omitempty"`
	// Output slot
	Slot uint64 `json:"slot"`
} // @name CardanoChainConfigUtxo

type EthChainConfig struct {
	ChainID                               string                       `json:"-"`
	BridgingAddresses                     EthBridgingAddresses         `json:"-"`
	NodeURL                               string                       `json:"nodeUrl"`
	EVMChainID                            uint64                       `json:"evmChainId"`
	SyncBatchSize                         uint64                       `json:"syncBatchSize"`
	ConfirmationStrategy                  string                       `json:"confirmationStrategy"`
	NumBlockConfirmations                 uint64                       `json:"numBlockConfirmations"`
	StartBlockNumber                      uint64                       `json:"startBlockNumber"`
	PoolIntervalMiliseconds               uint64                       `json:"poolIntervalMs"`
	TTLBlockNumberInc                     uint64                       `json:"ttlBlockNumberInc"`
	BlockRoundingThreshold                uint64                       `json:"blockRoundingThreshold"`
	NoBatchPeriodPercent                  float64                      `json:"noBatchPeriodPercent"`
	DynamicTx                             bool                         `json:"dynamicTx"`
	TestMode                              uint8                        `json:"testMode"`
	MinFeeForBridging                     *big.Int                     `json:"minFeeForBridging"`
	MinOperationFee                       *big.Int                     `json:"minOperationFee"`
	MinColCoinsAllowedToBridge            *big.Int                     `json:"minColCoinsAllowedToBridge"`
	RestartTrackerPullCheck               time.Duration                `json:"restartTrackerPullCheck"`
	FeeAddrBridgingAmount                 *big.Int                     `json:"feeAddressBridgingAmount"`
	DestinationChains                     map[string]common.TokenPairs `json:"destChain"`
	Tokens                                map[uint16]common.Token      `json:"tokens"`
	AlwaysTrackCurrencyAndWrappedCurrency bool                         `json:"alwaysTrackCurrencyAndWrappedCurrency"`
}

type CardanoChainConfig struct {
	cardanotx.CardanoChainConfig
	ChainID                    string                   `json:"-"`
	NetworkAddress             string                   `json:"networkAddress"`
	StartBlockHash             string                   `json:"startBlockHash"`
	StartSlot                  uint64                   `json:"startSlot"`
	ConfirmationBlockCount     uint                     `json:"confirmationBlockCount"`
	OtherAddressesOfInterest   []string                 `json:"otherAddressesOfInterest"`
	InitialUtxos               []CardanoChainConfigUtxo `json:"initialUtxos"`
	FeeAddrBridgingAmount      uint64                   `json:"feeAddressBridgingAmount"`
	MinOperationFee            uint64                   `json:"minOperationFee"`
	MinColCoinsAllowedToBridge uint64                   `json:"minColCoinsAllowedToBridge"`
	TreasuryAddress            string                   `json:"treasuryAddress"`
	// NetworkTLS turns on mutual TLS for the connection to the Cardano node (nil: plain tcp or unix socket)
	NetworkTLS *gouroboros.TLSConfig `json:"networkTls,omitempty"`
}

type SolanaChainConfig struct {
	solana.SolanaChainConfig
	ChainID                    string        `json:"-"`
	TrackedProgram             string        `json:"trackedProgram"`
	BlockFetchDelayMiliseconds time.Duration `json:"blockFetchDelayMiliseconds"`
	RetryTimeoutMiliseconds    time.Duration `json:"retryTimeoutMs"`
	RestartTrackerPullCheck    time.Duration `json:"restartTrackerPullCheck"`
	FeeAddrBridgingAmount      uint64        `json:"feeAddressBridgingAmount"`
	MinColCoinsAllowedToBridge uint64        `json:"minColCoinsAllowedToBridge"`
	MinOperationFee            uint64        `json:"minOperationFee"`
	TreasuryAddress            string        `json:"treasuryAddress"`
	TrackerStartSlot           uint64        `json:"trackerStartSlot"`
	TrackerStartBlockNumber    uint64        `json:"trackerStartBlockNumber"`
	DisableRateLimiting        bool          `json:"disableRateLimit"`
	RPCMethodLimitsConfigPath  string        `json:"rpcMethodLimitsConfig,omitempty"`
	AvgSlotTime                time.Duration `json:"avgSlotTime"`
	ChainHeadTargetBlockCount  uint64        `json:"chainHeadTargetBlockCount"`
	ChainHeadSlotOffset        uint64        `json:"chainHeadSlotOffset"`
}

// BitcoinChainConfig is the oracle side config of a Bitcoin chain; the embedded part is shared
// with the batcher and the relayer.
type BitcoinChainConfig struct {
	bitcointx.BitcoinChainConfig
	ChainID               string `json:"-"`
	FeeAddrBridgingAmount uint64 `json:"feeAddressBridgingAmount"` // in satoshis
	TreasuryAddress       string `json:"treasuryAddress"`
	// MinOperationFee and MinColCoinsAllowedToBridge are in satoshis.
	MinOperationFee            uint64 `json:"minOperationFee"`
	MinColCoinsAllowedToBridge uint64 `json:"minColCoinsAllowedToBridge"`
	// RestartSyncerPullCheck is how often the chain observer checks that the indexer still makes
	// progress and restarts it when it does not; DefaultRestartSyncerPullCheck when zero.
	RestartSyncerPullCheck time.Duration `json:"restartSyncerPullCheck"`
	// MaxAmountAllowedToBridgeSats is the per-transfer cap in satoshis. It is required (> 0): the
	// oracle refuses to start without it. The shared MaxAmountAllowedToBridge (wei) is a second bound.
	MaxAmountAllowedToBridgeSats uint64 `json:"maxAmountAllowedToBridgeSats"`
	// MinHotWalletIncrementSats is the least value of a fund (hot wallet increment) deposit in
	// satoshis; the minimum bridging fee when zero.
	MinHotWalletIncrementSats uint64 `json:"minHotWalletIncrementSats"`
	// DeferredBatchTxMaxBlocks is how many confirmed blocks a spend of bridge UTXOs that carries a
	// batch id the bridge has not reached yet waits for the batch; DefaultDeferredBatchTxMaxBlocks
	// when zero. After that it is a critical alert. It is also the lag of the Blade RPC the oracle
	// tolerates: a Bitcoin batch can be confirmed on Bitcoin before the Blade node the oracle asks
	// shows the batch, so set it above the Bitcoin blocks that lag can take (a node that is further
	// behind turns a real batch into a critical alert and a dropped tx).
	DeferredBatchTxMaxBlocks uint `json:"deferredBatchTxMaxBlocks"`
	// StaleExpectedTxBlocks is the age in confirmed blocks after which an expected batch tx that
	// was not seen on chain raises a warning; DefaultStaleExpectedTxBlocks when zero.
	StaleExpectedTxBlocks uint `json:"staleExpectedTxBlocks"`
}

const (
	// DefaultRestartSyncerPullCheck is the watchdog period of the Bitcoin chain observer.
	DefaultRestartSyncerPullCheck = time.Minute
	// DefaultDeferredBatchTxMaxBlocks bounds how long a tagged bridge spend waits for its batch.
	DefaultDeferredBatchTxMaxBlocks = uint(6)
	// DefaultStaleExpectedTxBlocks is the age of an expected batch tx that is worth a warning.
	DefaultStaleExpectedTxBlocks = uint(36)
)

// ValidateOracleSettings checks the settings the Bitcoin oracle needs on top of the shared ones.
func (config BitcoinChainConfig) ValidateOracleSettings() error {
	if config.MaxAmountAllowedToBridgeSats == 0 {
		return fmt.Errorf("bitcoin chain %s: maxAmountAllowedToBridgeSats is required and must be positive",
			config.ChainID)
	}

	return nil
}

// DeferredBatchTxMaxBlocksOrDefault is DeferredBatchTxMaxBlocks with its default applied.
func (config BitcoinChainConfig) DeferredBatchTxMaxBlocksOrDefault() uint {
	if config.DeferredBatchTxMaxBlocks == 0 {
		return DefaultDeferredBatchTxMaxBlocks
	}

	return config.DeferredBatchTxMaxBlocks
}

// StaleExpectedTxBlocksOrDefault is StaleExpectedTxBlocks with its default applied.
func (config BitcoinChainConfig) StaleExpectedTxBlocksOrDefault() uint {
	if config.StaleExpectedTxBlocks == 0 {
		return DefaultStaleExpectedTxBlocks
	}

	return config.StaleExpectedTxBlocks
}

type SubmitConfig struct {
	ConfirmedBlocksThreshold  int             `json:"confirmedBlocksThreshold"`
	ConfirmedBlocksSubmitTime int             `json:"confirmedBlocksSubmitTime"`
	EmptyBlocksThreshold      map[string]uint `json:"emptyBlocksThreshold"`
	UpdateFromIndexerDB       bool            `json:"updateFromIndexerDb"`
}

type BridgeConfig struct {
	NodeURL              string `json:"nodeUrl"`
	DynamicTx            bool   `json:"dynamicTx"`
	SmartContractAddress string `json:"scAddress"`
	// ClaimsHelperAddress and ValidatorsAddress are the ClaimsHelper and Validators contracts behind
	// the bridge (the bridge does not expose them). The Bitcoin oracle reads the claim votes and the
	// quorum there to verify the txid of a spend for an older settled batch. Optional.
	ClaimsHelperAddress string `json:"claimsHelperAddress,omitempty"`
	ValidatorsAddress   string `json:"validatorsAddress,omitempty"`
	// AllowUnverifiedOlderBatches is for non-mainnet only (regtest, signet, testnet4; set the addresses on
	// public testnets): it lets the Bitcoin oracle start
	// without the two addresses above, and then the txid of a spend for an older settled batch is
	// NOT verified (KNOWN GAP of AD-1309). It is refused for a mainnet chain.
	AllowUnverifiedOlderBatches bool         `json:"allowUnverifiedOlderBatches,omitempty"`
	SubmitConfig                SubmitConfig `json:"submitConfig"`
}

// ValidateClaimVotesAddresses checks the ClaimsHelper and Validators addresses: both set or neither,
// each a hex address and not the zero address. It reports whether they are set.
func (config BridgeConfig) ValidateClaimVotesAddresses() (bool, error) {
	if config.ClaimsHelperAddress == "" && config.ValidatorsAddress == "" {
		return false, nil
	}

	for _, field := range [][2]string{
		{"claimsHelperAddress", config.ClaimsHelperAddress}, {"validatorsAddress", config.ValidatorsAddress},
	} {
		name, addr := field[0], field[1]

		if addr == "" {
			return false, fmt.Errorf("bridge config: claimsHelperAddress and validatorsAddress go together, %s is empty", name)
		}

		if !ethcommon.IsHexAddress(addr) {
			return false, fmt.Errorf("bridge config: %s is not a hex address", name)
		}

		if ethcommon.HexToAddress(addr) == (ethcommon.Address{}) {
			return false, fmt.Errorf("bridge config: %s is the zero address", name)
		}
	}

	return true, nil
}

type AppSettings struct {
	Logger  logger.LoggerConfig `json:"logger"`
	DbsPath string              `json:"dbsPath"`
}

type BridgingSettings struct {
	MaxAmountAllowedToBridge       *big.Int `json:"maxAmountAllowedToBridge"`
	MaxTokenAmountAllowedToBridge  *big.Int `json:"maxTokenAmountAllowedToBridge"`
	MaxReceiversPerBridgingRequest int      `json:"maxReceiversPerBridgingRequest"`
	MaxBridgingClaimsToGroup       int      `json:"maxBridgingClaimsToGroup"`
}

type RetryUnprocessedSettings struct {
	BaseTimeout time.Duration `json:"baseTimeout"`
	MaxTimeout  time.Duration `json:"maxTimeout"`
}

type TryCountLimits struct {
	MaxBatchTryCount  uint32 `json:"maxBatchTryCount"`
	MaxSubmitTryCount uint32 `json:"maxSubmitTryCount"`
	MaxRefundTryCount uint32 `json:"maxRefundTryCount"`
}

type AppConfig struct {
	RunMode                  common.VCRunMode                `json:"-"`
	BridgingAddressesManager common.BridgingAddressesManager `json:"-"`
	RefundEnabled            bool                            `json:"refundEnabled"`
	ValidatorDataDir         string                          `json:"validatorDataDir"`
	ValidatorConfigPath      string                          `json:"validatorConfigPath"`
	ChainIDConverter         *common.ChainIDConverter        `json:"chainIdConverter"`
	CardanoChains            map[string]*CardanoChainConfig  `json:"cardanoChains"`
	EthChains                map[string]*EthChainConfig      `json:"ethChains"`
	SolanaChains             map[string]*SolanaChainConfig   `json:"solanaChains"`
	BitcoinChains            map[string]*BitcoinChainConfig  `json:"bitcoinChains"`
	Bridge                   BridgeConfig                    `json:"bridge"`
	Settings                 AppSettings                     `json:"appSettings"`
	BridgingSettings         BridgingSettings                `json:"bridgingSettings"`
	RetryUnprocessedSettings RetryUnprocessedSettings        `json:"retryUnprocessedSettings"`
	TryCountLimits           TryCountLimits                  `json:"tryCountLimits"`
}

func (appConfig *AppConfig) GetFeeMultisigAddress(chainID string) string {
	chainIDNum := appConfig.ChainIDConverter.ToChainIDNum(chainID)

	return appConfig.BridgingAddressesManager.GetFeeMultisigAddress(chainIDNum)
}

func (appConfig *AppConfig) GetBridgingMultisigAddresses(chainID string) []string {
	chainIDNum := appConfig.ChainIDConverter.ToChainIDNum(chainID)

	return appConfig.BridgingAddressesManager.GetAllPaymentAddresses(chainIDNum)
}

func (appConfig *AppConfig) GetTreasuryAddress(chainID string) string {
	if _, exists := appConfig.CardanoChains[chainID]; exists {
		return appConfig.CardanoChains[chainID].TreasuryAddress
	} else if _, exists := appConfig.SolanaChains[chainID]; exists {
		return appConfig.SolanaChains[chainID].TreasuryAddress
	} else if _, exists := appConfig.BitcoinChains[chainID]; exists {
		return appConfig.BitcoinChains[chainID].TreasuryAddress
	} else {
		return ""
	}
}

func (appConfig *AppConfig) FillOut() {
	for chainID, cardanoChainConfig := range appConfig.CardanoChains {
		cardanoChainConfig.ChainID = chainID
	}

	for chainID, ethChainConfig := range appConfig.EthChains {
		ethChainConfig.ChainID = chainID
	}

	for chainID, solanaChainConfig := range appConfig.SolanaChains {
		solanaChainConfig.ChainID = chainID
	}

	for chainID, bitcoinChainConfig := range appConfig.BitcoinChains {
		bitcoinChainConfig.ChainID = chainID
	}
}

func (config CardanoChainConfig) CreateTxProvider() (cardanowallet.ITxProvider, error) {
	if config.OgmiosURL != "" {
		return cardanowallet.NewTxProviderOgmios(config.OgmiosURL), nil
	}

	if config.SocketPath != "" {
		return cardanowallet.NewTxProviderCli(
			uint(config.NetworkMagic), config.SocketPath, cardanowallet.ResolveCardanoCliBinary(config.CardanoCliBinaryName))
	}

	if config.BlockfrostURL != "" {
		return cardanowallet.NewTxProviderBlockFrost(config.BlockfrostURL, config.BlockfrostAPIKey), nil
	}

	return nil, errors.New("neither a blockfrost nor a ogmios nor a socket path is specified")
}

func (config EthChainConfig) GetCurrencyID() (uint16, error) {
	for id, token := range config.Tokens {
		if token.ChainSpecific == cardanowallet.AdaTokenName {
			return id, nil
		}
	}

	return 0, fmt.Errorf("currency id not found for chain %s", config.ChainID)
}

func (config SolanaChainConfig) GetTokenIDByName(tokenName string) (tokenID uint16, err error) {
	for tokenID, token := range config.Tokens {
		if token.ChainSpecific == tokenName {
			return tokenID, nil
		}
	}

	return 0, fmt.Errorf("token not found in chain config")
}

func (config SolanaChainConfig) GetCurrencyID() (uint16, error) {
	for id, token := range config.Tokens {
		// wTODO: Replace with the actual currency token name in solana-infra
		if token.ChainSpecific == cardanowallet.AdaTokenName {
			return id, nil
		}
	}

	return 0, fmt.Errorf("currency id not found for chain %s", config.ChainID)
}

// GetCurrencyID returns the id of the Bitcoin currency token. It matches the explicit
// bitcointx.CurrencyTokenName and does not reuse the Cardano "lovelace" name.
func (config BitcoinChainConfig) GetCurrencyID() (uint16, error) {
	id, err := config.BitcoinChainConfig.GetCurrencyID()
	if err != nil {
		return 0, fmt.Errorf("currency id not found for chain %s", config.ChainID)
	}

	return id, nil
}
