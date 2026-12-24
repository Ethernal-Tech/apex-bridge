package core

import (
	"encoding/binary"
	"math/big"
	"time"

	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
)

// Hash is a txid or a block hash in the internal (wire) byte order of Bitcoin, the order of
// chainhash.Hash and indexer.Hash. Its display form (Bitcoin Core, explorers) is the byte-reversed
// hex; common.BitcoinTxHashBytesToString converts.
type Hash = [32]byte

type BitcoinUpdateTxsData = oCore.UpdateTxsData[*BitcoinTx, *ProcessedBitcoinTx, *BridgeExpectedBitcoinTx]

// BitcoinTx is a confirmed Bitcoin transaction the oracle has classified.
type BitcoinTx struct {
	OriginChainID  string    `json:"origin_chain_id"`
	Priority       uint8     `json:"priority"`
	SubmitTryCount uint32    `json:"try_count"`
	BatchTryCount  uint32    `json:"bf_count"`
	RefundTryCount uint32    `json:"refund_try_count"`
	LastTimeTried  time.Time `json:"last_time_tried"`

	Height    uint64 `json:"height"`
	BlockHash Hash   `json:"block_hash"`
	TxID      Hash   `json:"tx_id"`
	// Value is what the transaction pays to the bridge address, in wei (see common.SatsToWei).
	Value *big.Int `json:"value"`
	// Runes is the amount of the bridged rune that arrived at the bridge address, in wei (see
	// bitcointx.RunesToWei); nil when none did.
	Runes    *big.Int `json:"runes,omitempty"`
	Metadata []byte   `json:"metadata"`
	// InnerActionHash is the txid of a batch execution; zero for every other transaction.
	InnerActionHash Hash `json:"ia_hash"`
}

var _ oCore.BaseTx = (*BitcoinTx)(nil)

func (b BitcoinTx) GetChainID() string {
	return b.OriginChainID
}

func (b BitcoinTx) GetPriority() uint8 {
	return b.Priority
}

func (b BitcoinTx) GetSubmitTryCount() uint32 {
	return b.SubmitTryCount
}

func (b BitcoinTx) GetTxHash() []byte {
	return b.TxID[:]
}

func (b *BitcoinTx) IncrementBatchTryCount() {
	b.BatchTryCount++
}

func (b *BitcoinTx) IncrementRefundTryCount() {
	b.RefundTryCount++
}

func (b *BitcoinTx) ResetSubmitTryCount() {
	b.SubmitTryCount = 0
}

func (b *BitcoinTx) SetLastTimeTried(lastTimeTried time.Time) {
	b.LastTimeTried = lastTimeTried
}

func (b *BitcoinTx) ToProcessed(isInvalid bool) oCore.BaseProcessedTx {
	return b.ToProcessedBitcoinTx(isInvalid)
}

func (b BitcoinTx) UnprocessedDBKey() []byte {
	return ToUnprocessedTxKey(b.Priority, b.Height, b.TxID)
}

func (b BitcoinTx) ToBitcoinTxKey() []byte {
	return ToBitcoinTxKey(b.OriginChainID, b.TxID[:])
}

func (b BitcoinTx) ToExpectedBitcoinTxKey() []byte {
	return ToBitcoinTxKey(b.OriginChainID, b.InnerActionHash[:])
}

func (b *BitcoinTx) ToProcessedBitcoinTx(isInvalid bool) *ProcessedBitcoinTx {
	return &ProcessedBitcoinTx{
		Height:          b.Height,
		OriginChainID:   b.OriginChainID,
		TxID:            b.TxID,
		Priority:        b.Priority,
		InnerActionHash: b.InnerActionHash,
		IsInvalid:       isInvalid,
	}
}

type ProcessedBitcoinTx struct {
	Height          uint64 `json:"height"`
	OriginChainID   string `json:"origin_chain_id"`
	TxID            Hash   `json:"tx_id"`
	Priority        uint8  `json:"priority"`
	IsInvalid       bool   `json:"is_invalid"`
	InnerActionHash Hash   `json:"ia_hash"`
}

var _ oCore.BaseProcessedTx = (*ProcessedBitcoinTx)(nil)

func (p ProcessedBitcoinTx) GetChainID() string {
	return p.OriginChainID
}

func (p ProcessedBitcoinTx) GetTxHash() []byte {
	return p.TxID[:]
}

func (p ProcessedBitcoinTx) HasInnerActionTxHash() bool {
	return p.InnerActionHash != (Hash{})
}

func (p ProcessedBitcoinTx) GetInnerActionTxHash() []byte {
	return p.InnerActionHash[:]
}

func (p ProcessedBitcoinTx) UnprocessedDBKey() []byte {
	return ToUnprocessedTxKey(p.Priority, p.Height, p.TxID)
}

func (p ProcessedBitcoinTx) GetIsInvalid() bool {
	return p.IsInvalid
}

func (p ProcessedBitcoinTx) ToBitcoinTxKey() []byte {
	return ToBitcoinTxKey(p.OriginChainID, p.TxID[:])
}

// BridgeExpectedBitcoinTx is the batch transaction the bridge contract expects on Bitcoin. Its
// Hash is the txid of the batch, which is known before the batch is signed and broadcast: the
// txid does not cover the witnesses.
type BridgeExpectedBitcoinTx struct {
	ChainID  string `json:"chain_id"`
	Hash     Hash   `json:"hash"`
	Metadata []byte `json:"metadata"`
	// TTL is the earliest height at which the batch may be cancelled: the lock time of cancel_b,
	// H_b + CancelAfterBlocks. It is NOT a height after which the batch has failed, because a
	// Bitcoin transaction never expires. It is informational (logs, the DB key); the oracle fails
	// a batch only when a conflicting cancel is confirmed, never because a height was reached.
	TTL      uint64 `json:"ttl"`
	Priority uint8  `json:"priority"`
	// Record is the compact batch record the bridge confirmed (b, the amount and group of every
	// input, both scripts and cancel_b). The oracle needs it to tell which confirmed tx settles the
	// batch: b, another version of b, cancel_b, or a conflicting spend it must not credit. Empty for
	// an expected tx stored before the record was kept; such a batch is matched by its txid only.
	Record []byte `json:"record,omitempty"`

	IsProcessed bool `json:"is_processed"`
	IsInvalid   bool `json:"is_invalid"`
}

var _ oCore.BaseExpectedTx = (*BridgeExpectedBitcoinTx)(nil)

func (b BridgeExpectedBitcoinTx) DBKey() []byte {
	return b.ToExpectedTxKey()
}

func (b BridgeExpectedBitcoinTx) GetChainID() string {
	return b.ChainID
}

func (b BridgeExpectedBitcoinTx) GetTxHash() []byte {
	return b.Hash[:]
}

func (b BridgeExpectedBitcoinTx) GetPriority() uint8 {
	return b.Priority
}

func (b BridgeExpectedBitcoinTx) GetIsInvalid() bool {
	return b.IsInvalid
}

func (b BridgeExpectedBitcoinTx) GetIsProcessed() bool {
	return b.IsProcessed
}

func (b *BridgeExpectedBitcoinTx) SetProcessed() {
	b.IsProcessed = true
}

func (b *BridgeExpectedBitcoinTx) SetInvalid() {
	b.IsInvalid = true
}

func (b BridgeExpectedBitcoinTx) ToBitcoinTxKey() []byte {
	return ToBitcoinTxKey(b.ChainID, b.Hash[:])
}

func (b BridgeExpectedBitcoinTx) ToExpectedTxKey() []byte {
	bytes := [9]byte{b.Priority}

	binary.BigEndian.PutUint64(bytes[1:], b.TTL)

	return append(bytes[:], b.Hash[:]...)
}

type BridgeClaimsBlockInfo struct {
	ChainID string
	Number  uint64
}

func (bi *BridgeClaimsBlockInfo) EqualWithUnprocessed(tx *BitcoinTx) bool {
	return bi.ChainID == tx.OriginChainID && bi.Number == tx.Height
}

// ToUnprocessedTxKey builds a sortable composite DB key: priority (1B) | height (8B big endian) | txid (32B).
func ToUnprocessedTxKey(priority uint8, height uint64, txID Hash) []byte {
	bytes := [9]byte{priority}

	binary.BigEndian.PutUint64(bytes[1:], height)

	return append(bytes[:], txID[:]...)
}

// ToBitcoinTxKey builds the lookup key chainID || hash.
func ToBitcoinTxKey(originChainID string, hash []byte) []byte {
	return append([]byte(originChainID), hash...)
}
