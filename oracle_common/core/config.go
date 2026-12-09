package core

import (
	"errors"
	"fmt"
	"math/big"
	"time"

	cardanotx "github.com/Ethernal-Tech/apex-bridge/cardano"
	"github.com/Ethernal-Tech/apex-bridge/common"
	solana "github.com/Ethernal-Tech/apex-bridge/solana"
	"github.com/Ethernal-Tech/cardano-infrastructure/indexer/gouroboros"
	"github.com/Ethernal-Tech/cardano-infrastructure/logger"
	cardanowallet "github.com/Ethernal-Tech/cardano-infrastructure/wallet"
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

// EthChainConfig is the oracle config of an EVM chain. Decimals are the decimals of the chain's
// currency and tokens (0 means 18). MinFeeForBridging, MinOperationFee, MinColCoinsAllowedToBridge
// and FeeAddrBridgingAmount are in the chain's own units; convert them with ToInternal before
// comparing them with internal 18-decimal amounts. With CheckReceivers, the oracles ask
// the chain's Gateway whether each receiver can be credited and refunds requests it cannot.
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
	Decimals                              uint8                        `json:"decimals,omitempty"`
	CheckReceivers                        bool                         `json:"checkReceivers"`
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

type SubmitConfig struct {
	ConfirmedBlocksThreshold  int             `json:"confirmedBlocksThreshold"`
	ConfirmedBlocksSubmitTime int             `json:"confirmedBlocksSubmitTime"`
	EmptyBlocksThreshold      map[string]uint `json:"emptyBlocksThreshold"`
	UpdateFromIndexerDB       bool            `json:"updateFromIndexerDb"`
}

type BridgeConfig struct {
	NodeURL              string       `json:"nodeUrl"`
	DynamicTx            bool         `json:"dynamicTx"`
	SmartContractAddress string       `json:"scAddress"`
	SubmitConfig         SubmitConfig `json:"submitConfig"`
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

// GetDecimals returns the decimals of the chain's amounts (18 when not configured).
func (config EthChainConfig) GetDecimals() uint8 {
	if config.Decimals == 0 {
		return common.WeiDecimals
	}

	return config.Decimals
}

// ToInternal converts an amount in the chain's own units to internal 18-decimal units.
func (config EthChainConfig) ToInternal(amount *big.Int) *big.Int {
	return common.ChainAmountToInternal(amount, config.GetDecimals())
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
