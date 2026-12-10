package common

import (
	"slices"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
)

type ChainIDNum = uint8

const (
	ChainTypeCardano = iota
	ChainTypeEVM
	ChainTypeSolana
	// ChainTypeBitcoin must match ChainTypesLib.BITCOIN in apex-bridge-smartcontracts.
	ChainTypeBitcoin

	ChainTypeCardanoStr = "cardano"
	ChainTypeEVMStr     = "evm"
	ChainTypeSolanaStr  = "solana"
	ChainTypeBitcoinStr = "bitcoin"

	// Used for tests only
	ChainIDStrPrime    = "prime"
	ChainIDStrVector   = "vector"
	ChainIDStrCardano  = "cardano"
	ChainIDStrNexus    = "nexus"
	ChainIDStrPolygon  = "polygon"
	ChainIDStrEthereum = "ethereum"
	ChainIDStrKatana   = "katana"
	ChainIDStrSei      = "sei"
	ChainIDStrArbitrum = "arbitrum"
	ChainIDStrScroll   = "scroll"
	ChainIDStrUnichain = "unichain"
	ChainIDStrSolana   = "solana"
	ChainIDStrBitcoin  = "bitcoin"

	// Used for tests only
	ChainIDIntPrime    = ChainIDNum(1)
	ChainIDIntVector   = ChainIDNum(2)
	ChainIDIntNexus    = ChainIDNum(3)
	ChainIDIntCardano  = ChainIDNum(4)
	ChainIDIntPolygon  = ChainIDNum(5)
	ChainIDIntEthereum = ChainIDNum(6)
	ChainIDIntKatana   = ChainIDNum(7)
	ChainIDIntSei      = ChainIDNum(8)
	ChainIDIntArbitrum = ChainIDNum(9)
	ChainIDIntScroll   = ChainIDNum(10)
	ChainIDIntUnichain = ChainIDNum(11)
	ChainIDIntSolana   = ChainIDNum(12)
	ChainIDIntBitcoin  = ChainIDNum(13)
)

type ChainIDConverter struct {
	StrToInt      map[string]ChainIDNum
	IntToStr      map[ChainIDNum]string
	CardanoChains []string
	EvmChains     []string
	BitcoinChains []string
	// BitcoinNetworks maps a Bitcoin chain id to its network (address prefixes).
	BitcoinNetworks map[string]btccommon.Network
}

func (c *ChainIDConverter) ToChainIDNum(chainIDStr string) ChainIDNum {
	return c.StrToInt[chainIDStr]
}

func (c *ChainIDConverter) ToChainIDStr(chainIDNum ChainIDNum) string {
	return c.IntToStr[chainIDNum]
}

func (c *ChainIDConverter) IsExistingChainID(chainIDStr string) bool {
	_, ok := c.StrToInt[chainIDStr]

	return ok
}

func (c *ChainIDConverter) IsCardanoChainID(chainIDStr string) bool {
	return slices.Contains(c.CardanoChains, chainIDStr)
}

func (c *ChainIDConverter) IsEVMChainID(chainIDStr string) bool {
	return slices.Contains(c.EvmChains, chainIDStr)
}

func (c *ChainIDConverter) IsSolanaChainID(chainIDStr string) bool {
	return ChainIDStrSolana == chainIDStr
}

// IsBitcoinChainID reports whether chainIDStr is registered with chain type "bitcoin".
// Unlike IsSolanaChainID it is driven by the chain id configuration, not a fixed id string,
// so one deployment can register several Bitcoin networks under their own ids.
func (c *ChainIDConverter) IsBitcoinChainID(chainIDStr string) bool {
	return slices.Contains(c.BitcoinChains, chainIDStr)
}
