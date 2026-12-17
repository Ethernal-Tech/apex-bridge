package utils

import (
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/gagliardetto/solana-go"
)

func ParseSolanaTxHash(txHash string) (solana.Signature, error) {
	txHash = strings.TrimPrefix(txHash, "0x")
	if sig, err := solana.SignatureFromBase58(txHash); err == nil {
		return sig, nil
	}

	b, err := hex.DecodeString(txHash)
	if err != nil || len(b) != solana.SignatureLength {
		return solana.Signature{}, fmt.Errorf("invalid solana tx hash")
	}

	return solana.SignatureFromBytes(b), nil
}

// ParseBitcoinTxID parses a Bitcoin txid in the display order of Bitcoin Core, block explorers and
// RPC (64 hex characters, an optional 0x prefix) and returns it as the oracle stores it, the wire
// (internal, byte-reversed) order. Anything but exactly 32 bytes of hex is an error.
func ParseBitcoinTxID(txHash string) (chainhash.Hash, error) {
	txHash = strings.TrimPrefix(txHash, "0x")
	if len(txHash) != chainhash.MaxHashStringSize {
		return chainhash.Hash{}, fmt.Errorf("invalid bitcoin txid: %d characters, want %d",
			len(txHash), chainhash.MaxHashStringSize)
	}

	if _, err := hex.DecodeString(txHash); err != nil {
		return chainhash.Hash{}, fmt.Errorf("invalid bitcoin txid: %w", err)
	}

	hash, err := chainhash.NewHashFromStr(txHash)
	if err != nil {
		return chainhash.Hash{}, fmt.Errorf("invalid bitcoin txid: %w", err)
	}

	return *hash, nil
}

// ParseTxHashToBytes returns the key bytes the bridging request state of chainID uses for the
// source tx hash given as a string. The encoding follows the type of the chain.
func ParseTxHashToBytes(
	converter *common.ChainIDConverter, chainID string, txHashStr string,
) ([]byte, error) {
	switch {
	case converter.IsSolanaChainID(chainID):
		sig, err := ParseSolanaTxHash(txHashStr)
		if err != nil {
			return nil, err
		}

		return sig[:], nil
	case converter.IsBitcoinChainID(chainID):
		hash, err := ParseBitcoinTxID(txHashStr)
		if err != nil {
			return nil, err
		}

		return hash[:], nil
	default:
		hash := common.NewHashFromHexString(txHashStr)

		return hash[:], nil
	}
}

// TxHashBytesToString is the inverse of ParseTxHashToBytes: the string of a tx hash that belongs to
// chainID. A Bitcoin txid is shown in display order, which is not the order of its bytes.
func TxHashBytesToString(converter *common.ChainIDConverter, chainID string, hash []byte) string {
	if converter != nil && converter.IsBitcoinChainID(chainID) {
		if s := common.BitcoinTxHashBytesToString(hash); s != "" {
			return s
		}
	}

	return common.TxHashBytesToString(hash)
}
