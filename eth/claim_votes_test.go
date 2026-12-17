package eth

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

type callerStub struct {
	reply []byte
	err   error
	calls []ethereum.CallMsg
}

func (c *callerStub) CodeAt(context.Context, ethcommon.Address, *big.Int) ([]byte, error) {
	return []byte{1}, nil
}

func (c *callerStub) CallContract(_ context.Context, call ethereum.CallMsg, _ *big.Int) ([]byte, error) {
	c.calls = append(c.calls, call)

	return c.reply, c.err
}

func word(v byte) []byte {
	out := make([]byte, 32)
	out[31] = v

	return out
}

func TestCallUint8(t *testing.T) {
	t.Parallel()

	addr := ethcommon.HexToAddress("0xc1")

	t.Run("numberOfVotes sends its selector and the hash, and decodes the uint8", func(t *testing.T) {
		t.Parallel()

		stub := &callerStub{reply: word(3)}
		hash := [32]byte{1, 2, 3}

		got, err := callUint8(t.Context(), stub, addr, numberOfVotesParsedABI, "numberOfVotes", hash)
		require.NoError(t, err)
		require.Equal(t, uint8(3), got)
		require.Len(t, stub.calls, 1)
		require.Equal(t, addr, *stub.calls[0].To)
		require.Equal(t, crypto.Keccak256([]byte("numberOfVotes(bytes32)"))[:4], stub.calls[0].Data[:4])
		require.Equal(t, hash[:], stub.calls[0].Data[4:])
	})

	t.Run("the quorum call has the selector only", func(t *testing.T) {
		t.Parallel()

		stub := &callerStub{reply: word(4)}

		got, err := callUint8(t.Context(), stub, addr, quorumParsedABI, "getQuorumNumberOfValidators")
		require.NoError(t, err)
		require.Equal(t, uint8(4), got)
		require.Equal(t, crypto.Keccak256([]byte("getQuorumNumberOfValidators()"))[:4], stub.calls[0].Data)
	})

	t.Run("a call error is returned", func(t *testing.T) {
		t.Parallel()

		_, err := callUint8(t.Context(), &callerStub{err: errors.New("rpc")}, addr, quorumParsedABI,
			"getQuorumNumberOfValidators")
		require.ErrorContains(t, err, "rpc")
	})

	t.Run("an empty or short reply is an error", func(t *testing.T) {
		t.Parallel()

		for _, reply := range [][]byte{nil, {1, 2}} {
			_, err := callUint8(t.Context(), &callerStub{reply: reply}, addr, quorumParsedABI,
				"getQuorumNumberOfValidators")
			require.Error(t, err)
		}
	})

	t.Run("the abis parse", func(t *testing.T) {
		t.Parallel()

		require.NoError(t, numberOfVotesABIErr)
		require.NoError(t, quorumABIErr)
	})
}
