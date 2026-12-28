package solanatx

import (
	"encoding/json"
	"fmt"
	"math/big"
	"time"

	"github.com/Ethernal-Tech/apex-bridge/common"
)

// BatchTTLOffset covers the 150 blocks a blockhash stays valid, plus 50 blocks of margin.
// source: https://solana.com/developers/guides/advanced/confirmation#how-does-transaction-expiration-work
const BatchTTLOffset = 200

type SolanaChainConfig struct {
	ConfirmationTimeout                   time.Duration                `json:"confirmationTimeout"`
	TTLNumberInc                          uint64                       `json:"ttlNumberIncrement"`
	SlotRoundingThreshold                 uint64                       `json:"slotRoundingThreshold"`
	NoBatchPeriodPercent                  float64                      `json:"noBatchPeriodPercent"`
	MinFeeForBridging                     *big.Int                     `json:"minFeeForBridging"`
	DestinationChains                     map[string]common.TokenPairs `json:"destChain"`
	Tokens                                map[uint16]common.Token      `json:"tokens"`
	AlwaysTrackCurrencyAndWrappedCurrency bool                         `json:"alwaysTrackCurrencyAndWrappedCurrency"`
	TxProviderEndpoint                    string                       `json:"txProviderEndpoint"`
	ProgramID                             string                       `json:"trackedProgram"`
}

// BatchTTL is how many slots after the slot of its blockhash's block a batch can execute. The batcher
// signs that slot as the batch's expiry slot, which the program enforces. The oracle declares the
// batch failed once the block height grows by BatchTTL past the blockhash's block: the height grows
// by at most one per slot, so by then the expiry slot has passed and the batch can no longer be paid.
func (c *SolanaChainConfig) BatchTTL() uint64 {
	return BatchTTLOffset + c.TTLNumberInc
}

func NewSolanaChainConfig(rawMessage json.RawMessage) (*SolanaChainConfig, error) {
	var solanaChainConfig SolanaChainConfig
	if err := json.Unmarshal(rawMessage, &solanaChainConfig); err != nil {
		return nil, fmt.Errorf("failed to unmarshal Solana configuration: %w", err)
	}

	return &solanaChainConfig, nil
}

func (config SolanaChainConfig) Serialize() ([]byte, error) {
	return json.Marshal(config)
}

func (config SolanaChainConfig) GetTokenID(tokenMint string) (uint16, error) {
	for id, token := range config.Tokens {
		if token.ChainSpecific == tokenMint {
			return id, nil
		}
	}

	return 0, fmt.Errorf("token not found in chain config")
}

func (config SolanaChainConfig) GetTokenMint(tokenID uint16) (string, error) {
	token, ok := config.Tokens[tokenID]
	if !ok {
		return "", fmt.Errorf("token not found in chain config")
	}

	return token.ChainSpecific, nil
}

func (config SolanaChainConfig) GetWrappedTokenID() (uint16, error) {
	for id, token := range config.Tokens {
		if token.IsWrappedCurrency {
			return id, nil
		}
	}

	return 0, fmt.Errorf("wrapped token id not found")
}
