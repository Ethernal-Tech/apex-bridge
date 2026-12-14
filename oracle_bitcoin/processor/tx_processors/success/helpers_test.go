package successtxprocessors

import (
	"github.com/Ethernal-Tech/apex-bridge/common"
	solanatx "github.com/Ethernal-Tech/apex-bridge/solana"
)

func solanaChainConfig() solanatx.SolanaChainConfig {
	return solanatx.SolanaChainConfig{
		Tokens: map[uint16]common.Token{
			8: {ChainSpecific: "lovelace", LockUnlock: true},
			9: {ChainSpecific: "wBTC", IsWrappedCurrency: true},
		},
	}
}
