package core

import (
	"math/big"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/stretchr/testify/require"
)

func TestUnprocessedTxKey(t *testing.T) {
	t.Parallel()

	id := Hash{0xde, 0xad}
	key := ToUnprocessedTxKey(3, 0x0102, id)

	require.Len(t, key, 1+8+32)
	require.Equal(t, byte(3), key[0])
	require.Equal(t, []byte{0, 0, 0, 0, 0, 0, 1, 2}, key[1:9])
	require.Equal(t, id[:], key[9:])

	tx := &BitcoinTx{Priority: 3, Height: 0x0102, TxID: id}
	require.Equal(t, key, tx.UnprocessedDBKey())

	// the lower height sorts first within a priority
	require.Less(t, string(ToUnprocessedTxKey(1, 5, id)), string(ToUnprocessedTxKey(1, 6, id)))
}

func TestMetadataRoundTrip(t *testing.T) {
	t.Parallel()

	in := BridgingRequestBtcMetadata{
		BridgingTxType:     common.BridgingTxTypeBridgingRequest,
		DestinationChainID: common.ChainIDStrNexus,
		SenderAddr:         "bcrt1qsender",
		Transactions:       []BridgingRequestBtcMetadataTransaction{{Address: "0x1", Amount: big.NewInt(5), TokenID: 1}},
		BridgingFee:        big.NewInt(1),
		OperationFee:       big.NewInt(2),
	}

	data, err := MarshalBtcMetadata(in)
	require.NoError(t, err)

	out, err := UnmarshalBtcMetadata[BridgingRequestBtcMetadata](data)
	require.NoError(t, err)
	require.Equal(t, in, *out)

	_, err = UnmarshalBtcMetadata[BridgingRequestBtcMetadata](nil)
	require.Error(t, err)
	_, err = UnmarshalBtcMetadata[BridgingRequestBtcMetadata]([]byte("null"))
	require.Error(t, err)
}

func TestProcessedAndExpectedKeys(t *testing.T) {
	t.Parallel()

	tx := &BitcoinTx{OriginChainID: common.ChainIDStrBitcoin, TxID: Hash{1}, InnerActionHash: Hash{2}}
	processed := tx.ToProcessedBitcoinTx(true)

	require.True(t, processed.IsInvalid)
	require.True(t, processed.HasInnerActionTxHash())
	require.Equal(t, tx.ToBitcoinTxKey(), processed.ToBitcoinTxKey())
	require.False(t, (&BitcoinTx{}).ToProcessedBitcoinTx(false).HasInnerActionTxHash())
}
