package bridge

import (
	"context"
	"errors"
	"fmt"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/crypto"
)

const (
	batchExecutedClaimTag        = "BEC"
	batchExecutionFailedClaimTag = "BEFC"
)

// claimTuple is BatchExecutedClaim / BatchExecutionFailedClaim of the contracts (IBridgeStructs).
type claimTuple struct {
	DeprecatedObservedTransactionHash [32]byte
	BatchNonceId                      uint64 //nolint:revive,stylecheck
	ChainId                           uint8  //nolint:revive,stylecheck
	ObservedTransactionHash           []byte
}

// ClaimVotesVerifier verifies a settlement of a batch by the votes of the claim on the bridge:
// ClaimsHelper.numberOfVotes(keccak256(abi.encode("BEC"|"BEFC", claim))) >= quorum. The contracts
// stop counting at the quorum and execute the batch once, so a claim with a quorum of votes is the
// settlement the validators agreed on.
type ClaimVotesVerifier struct {
	ctx       context.Context
	votes     eth.IClaimVotesReader
	converter *common.ChainIDConverter
}

var _ core.SettledTxVerifier = (*ClaimVotesVerifier)(nil)

func NewClaimVotesVerifier(
	ctx context.Context, votes eth.IClaimVotesReader, converter *common.ChainIDConverter,
) *ClaimVotesVerifier {
	return &ClaimVotesVerifier{ctx: ctx, votes: votes, converter: converter}
}

func (v *ClaimVotesVerifier) VerifySettledTx(
	chainID string, batchID uint64, isCancel bool, txID core.Hash,
) (bool, error) {
	key, err := claimHash(isCancel, batchID, v.converter.ToChainIDNum(chainID), txID)
	if err != nil {
		return false, err
	}

	quorum, err := v.votes.Quorum(v.ctx)
	if err != nil {
		return false, fmt.Errorf("failed to get the quorum: %w", err)
	}

	if quorum == 0 {
		return false, errors.New("the bridge reports a quorum of zero")
	}

	votes, err := v.votes.NumberOfVotes(v.ctx, key)
	if err != nil {
		return false, fmt.Errorf("failed to get the votes of the claim: %w", err)
	}

	return votes >= quorum, nil
}

// claimHash is keccak256(abi.encode("BEC"|"BEFC", {0, batchID, chainIDNum, txid})), the key of the
// votes of ClaimsProcessor._submitClaimsBEC / _submitClaimsBEFC. The claim is what the oracle
// submits for a Bitcoin batch: no deprecated hash, and the txid of the confirmed tx.
func claimHash(isCancel bool, batchID uint64, chainIDNum uint8, txID core.Hash) ([32]byte, error) {
	stringType, err := abi.NewType("string", "", nil)
	if err != nil {
		return [32]byte{}, err
	}

	tupleType, err := abi.NewType("tuple", "", []abi.ArgumentMarshaling{
		{Name: "deprecatedObservedTransactionHash", Type: "bytes32"},
		{Name: "batchNonceId", Type: "uint64"},
		{Name: "chainId", Type: "uint8"},
		{Name: "observedTransactionHash", Type: "bytes"},
	})
	if err != nil {
		return [32]byte{}, err
	}

	tag := batchExecutedClaimTag
	if isCancel {
		tag = batchExecutionFailedClaimTag
	}

	packed, err := abi.Arguments{{Type: stringType}, {Type: tupleType}}.Pack(tag, claimTuple{
		BatchNonceId:            batchID,
		ChainId:                 chainIDNum,
		ObservedTransactionHash: txID[:],
	})
	if err != nil {
		return [32]byte{}, fmt.Errorf("failed to encode the claim: %w", err)
	}

	var out [32]byte

	copy(out[:], crypto.Keccak256(packed))

	return out, nil
}

// CheckClaimVotes is the startup check of the claim votes reader: the quorum can be read, and it is
// the quorum of the validators the bridge has for each chain (validators*2/3+1, as
// Validators.getQuorumNumberOfValidators), so a wrong address of the Validators contract is caught.
// A chain the bridge has no validator data of is not compared; it reports whether at least one chain
// was compared.
func CheckClaimVotes(
	ctx context.Context, votes eth.IClaimVotesReader, converter *common.ChainIDConverter, chainIDs []string,
) (bool, error) {
	quorum, err := votes.Quorum(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to read the quorum of the validators contract: %w", err)
	}

	if quorum == 0 {
		return false, errors.New("the validators contract reports a quorum of zero")
	}

	compared := false

	for _, chainID := range chainIDs {
		count, err := votes.ValidatorsCount(ctx, converter.ToChainIDNum(chainID))
		if err != nil {
			return false, fmt.Errorf("failed to read the validators of chain %s: %w", chainID, err)
		}

		if count == 0 {
			continue
		}

		compared = true

		if int(quorum) != count*2/3+1 {
			return false, fmt.Errorf("the quorum of the validators contract is %d, but the bridge has %d validators "+
				"for chain %s (quorum %d): wrong validatorsAddress?", quorum, count, chainID, count*2/3+1)
		}
	}

	return compared, nil
}
