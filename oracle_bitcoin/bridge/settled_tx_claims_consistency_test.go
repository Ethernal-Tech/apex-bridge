package bridge

import (
	"context"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	failedtxprocessors "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/processor/tx_processors/failed"
	successtxprocessors "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/processor/tx_processors/success"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

// keyOf is the vote key the way the contract computes it, from the claim struct of the generated
// binding that the processors fill: keccak256(abi.encode(tag, claim)).
func keyOf(t *testing.T, tag string, claim any) [32]byte {
	t.Helper()

	stringType, err := abi.NewType("string", "", nil)
	require.NoError(t, err)

	tupleType, err := abi.NewType("tuple", "", []abi.ArgumentMarshaling{
		{Name: "deprecatedObservedTransactionHash", Type: "bytes32"},
		{Name: "batchNonceId", Type: "uint64"},
		{Name: "chainId", Type: "uint8"},
		{Name: "observedTransactionHash", Type: "bytes"},
	})
	require.NoError(t, err)

	packed, err := abi.Arguments{{Type: stringType}, {Type: tupleType}}.Pack(tag, claim)
	require.NoError(t, err)

	var key [32]byte

	copy(key[:], crypto.Keccak256(packed))

	return key
}

// recordingVotes answers with a quorum for exactly one key and records the keys it was asked for.
type recordingVotes struct {
	fakeVotes
	approve [32]byte
}

func (r *recordingVotes) NumberOfVotes(ctx context.Context, h [32]byte) (uint8, error) {
	r.asked = append(r.asked, h)

	if h == r.approve {
		return 3, nil
	}

	return 0, nil
}

// AD-1309: the verifier asks for the votes of the claims the real batch processors submit: for a batch
// executed claim the txid of the tx that settled the batch, for a failed batch claim the txid of the
// batch tx b (not of the cancel).
func TestVerifierMatchesTheClaimsOfTheProcessors(t *testing.T) {
	t.Parallel()

	cfg := testutil.NewTestAppConfig(t, testutil.NewTestAddresses(t))
	chainNum := cfg.ChainIDConverter.ToChainIDNum(common.ChainIDStrBitcoin)

	settlingTx, batchTx := core.Hash{0xaa, 1}, core.Hash{0xbb, 2}

	newTx := func(txType common.BridgingTxType) *core.BitcoinTx {
		md, err := core.MarshalBtcMetadata(core.BatchExecutedBtcMetadata{BridgingTxType: txType, BatchNonceID: 9})
		require.NoError(t, err)

		return &core.BitcoinTx{
			OriginChainID: common.ChainIDStrBitcoin, TxID: settlingTx, InnerActionHash: batchTx, Metadata: md,
		}
	}

	t.Run("executed", func(t *testing.T) {
		t.Parallel()

		claims := &oCore.BridgeClaims{}
		p := successtxprocessors.NewBitcoinBatchExecutedProcessor(hclog.NewNullLogger())
		require.NoError(t, p.ValidateAndAddClaim(claims, newTx(p.GetType()), cfg))
		require.Len(t, claims.BatchExecutedClaims, 1)

		claim := claims.BatchExecutedClaims[0]
		require.Equal(t, settlingTx[:], claim.ObservedTransactionHash)

		votes := &recordingVotes{fakeVotes: fakeVotes{quorum: 3}, approve: keyOf(t, "BEC", claim)}
		ok, err := NewClaimVotesVerifier(t.Context(), votes, cfg.ChainIDConverter).
			VerifySettledTx(common.ChainIDStrBitcoin, 9, false, settlingTx)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, chainNum, claim.ChainId)
	})

	t.Run("failed", func(t *testing.T) {
		t.Parallel()

		claims := &oCore.BridgeClaims{}
		p := failedtxprocessors.NewBitcoinBatchExecutionFailedProcessor(hclog.NewNullLogger())
		require.NoError(t, p.ValidateAndAddClaim(claims, newTx(p.GetType()), cfg))
		require.Len(t, claims.BatchExecutionFailedClaims, 1)

		claim := claims.BatchExecutionFailedClaims[0]
		require.Equal(t, batchTx[:], claim.ObservedTransactionHash, "the claim carries the txid of b, not of the cancel")

		votes := &recordingVotes{fakeVotes: fakeVotes{quorum: 3}, approve: keyOf(t, "BEFC", claim)}
		verifier := NewClaimVotesVerifier(t.Context(), votes, cfg.ChainIDConverter)

		ok, err := verifier.VerifySettledTx(common.ChainIDStrBitcoin, 9, true, batchTx)
		require.NoError(t, err)
		require.True(t, ok)

		// the txid of the cancel itself has no votes
		ok, err = verifier.VerifySettledTx(common.ChainIDStrBitcoin, 9, true, settlingTx)
		require.NoError(t, err)
		require.False(t, ok)
	})
}
