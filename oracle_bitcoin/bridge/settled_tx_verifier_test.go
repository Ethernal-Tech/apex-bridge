package bridge

import (
	"context"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	"github.com/stretchr/testify/require"
)

type fakeVotes struct {
	votes     map[[32]byte]uint8
	quorum    uint8
	quorumErr error
	votesErr  error
	asked     [][32]byte
	// validators is what the bridge has per chain number; countErr fails the read
	validators map[uint8]int
	countErr   error
}

func (f *fakeVotes) ValidatorsCount(_ context.Context, chainID uint8) (int, error) {
	return f.validators[chainID], f.countErr
}

func (f *fakeVotes) NumberOfVotes(_ context.Context, h [32]byte) (uint8, error) {
	f.asked = append(f.asked, h)

	return f.votes[h], f.votesErr
}

func (f *fakeVotes) Quorum(context.Context) (uint8, error) { return f.quorum, f.quorumErr }

func testTxID() core.Hash {
	var h core.Hash

	for i := range h {
		h[i] = 0xab
	}

	h[31] = 0x01

	return h
}

// The vectors are keccak256(abi.encode("BEC"|"BEFC", (bytes32(0), 7, 3, txid))) computed with ethers
// (AbiCoder) against the claim structs of apex-bridge-smartcontracts, independent of this code.
func TestClaimHashVectors(t *testing.T) {
	t.Parallel()

	bec, err := claimHash(false, 7, 3, testTxID())
	require.NoError(t, err)
	require.Equal(t, "8bb878631504a0f888bcd92b095714253b13a7ec0d6f8f3e4b9f562707d338db", hex.EncodeToString(bec[:]))

	befc, err := claimHash(true, 7, 3, testTxID())
	require.NoError(t, err)
	require.Equal(t, "4f5307108c12f33422371c60966415efc7967c060427e0073f9a897355e14a36", hex.EncodeToString(befc[:]))
}

func TestClaimVotesVerifier(t *testing.T) {
	t.Parallel()

	converter := testutil.NewTestChainIDConverter()
	num := converter.ToChainIDNum(common.ChainIDStrBitcoin)
	becKey, _ := claimHash(false, 7, num, testTxID())
	befcKey, _ := claimHash(true, 7, num, testTxID())

	verify := func(f *fakeVotes, cancel bool, txID core.Hash) (bool, error) {
		return NewClaimVotesVerifier(t.Context(), f, converter).
			VerifySettledTx(common.ChainIDStrBitcoin, 7, cancel, txID)
	}

	t.Run("quorum of votes is a match", func(t *testing.T) {
		t.Parallel()

		ok, err := verify(&fakeVotes{quorum: 3, votes: map[[32]byte]uint8{becKey: 3}}, false, testTxID())
		require.NoError(t, err)
		require.True(t, ok)
	})

	t.Run("one vote below the quorum is not", func(t *testing.T) {
		t.Parallel()

		ok, err := verify(&fakeVotes{quorum: 3, votes: map[[32]byte]uint8{becKey: 2}}, false, testTxID())
		require.NoError(t, err)
		require.False(t, ok)
	})

	t.Run("a cancel reads the BEFC votes, a batch tx the BEC votes", func(t *testing.T) {
		t.Parallel()

		f := &fakeVotes{quorum: 2, votes: map[[32]byte]uint8{befcKey: 2}}

		ok, err := verify(f, false, testTxID())
		require.NoError(t, err)
		require.False(t, ok)

		ok, err = verify(f, true, testTxID())
		require.NoError(t, err)
		require.True(t, ok)
	})

	t.Run("another txid has no votes", func(t *testing.T) {
		t.Parallel()

		other := testTxID()
		other[0] ^= 0xff

		ok, err := verify(&fakeVotes{quorum: 2, votes: map[[32]byte]uint8{becKey: 2}}, false, other)
		require.NoError(t, err)
		require.False(t, ok)
	})

	t.Run("a contract error is an error, never a match", func(t *testing.T) {
		t.Parallel()

		ok, err := verify(&fakeVotes{quorum: 1, votes: map[[32]byte]uint8{becKey: 1}, votesErr: errors.New("rpc")},
			false, testTxID())
		require.Error(t, err)
		require.False(t, ok)

		ok, err = verify(&fakeVotes{quorum: 1, votes: map[[32]byte]uint8{becKey: 1}, quorumErr: errors.New("rpc")},
			false, testTxID())
		require.Error(t, err)
		require.False(t, ok)
	})

	t.Run("a zero quorum is an error", func(t *testing.T) {
		t.Parallel()

		ok, err := verify(&fakeVotes{quorum: 0, votes: map[[32]byte]uint8{becKey: 0}}, false, testTxID())
		require.Error(t, err)
		require.False(t, ok)
	})
}

// AD-1309 (Codex round 1): the quorum read at startup is the reference; another quorum later is never accepted.
func TestClaimVotesVerifierPinnedQuorum(t *testing.T) {
	t.Parallel()

	converter := testutil.NewTestChainIDConverter()
	key, _ := claimHash(false, 7, converter.ToChainIDNum(common.ChainIDStrBitcoin), testTxID())
	votes := &fakeVotes{quorum: 3, votes: map[[32]byte]uint8{key: 3}}
	verifier := NewClaimVotesVerifier(t.Context(), votes, converter)

	require.NoError(t, verifier.PinQuorum())

	ok, err := verifier.VerifySettledTx(common.ChainIDStrBitcoin, 7, false, testTxID())
	require.NoError(t, err)
	require.True(t, ok)

	// a lower quorum would accept the votes: it must not
	votes.quorum = 2

	ok, err = verifier.VerifySettledTx(common.ChainIDStrBitcoin, 7, false, testTxID())
	require.ErrorIs(t, err, core.ErrValidatorSetChanged)
	require.False(t, ok)

	votes.quorum = 4

	ok, err = verifier.VerifySettledTx(common.ChainIDStrBitcoin, 7, false, testTxID())
	require.ErrorIs(t, err, core.ErrValidatorSetChanged)
	require.False(t, ok)
}
