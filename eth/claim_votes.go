package eth

import (
	"context"
	"fmt"
	"strings"

	"github.com/Ethernal-Tech/apex-bridge/contractbinding"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	ethcommon "github.com/ethereum/go-ethereum/common"
)

// The contracts keep the claim votes in ClaimsHelper and the quorum in Validators. The bridge does
// not expose either address, and the generated bindings do not cover these two views, so they are
// called through this minimal ABI (apex-bridge-smartcontracts: ClaimsHelper.numberOfVotes,
// Validators.getQuorumNumberOfValidators).
const (
	numberOfVotesABI = `[{"type":"function","name":"numberOfVotes","stateMutability":"view",` +
		`"inputs":[{"name":"_hash","type":"bytes32"}],"outputs":[{"name":"","type":"uint8"}]}]`
	quorumABI = `[{"type":"function","name":"getQuorumNumberOfValidators","stateMutability":"view",` +
		`"inputs":[],"outputs":[{"name":"_quorum","type":"uint8"}]}]`
)

// the ABIs are constants parsed once; a typo is caught by every call (and the tests)
var (
	numberOfVotesParsedABI, numberOfVotesABIErr = abi.JSON(strings.NewReader(numberOfVotesABI))
	quorumParsedABI, quorumABIErr               = abi.JSON(strings.NewReader(quorumABI))
)

// IClaimVotesReader reads the claim votes of the bridge contracts.
type IClaimVotesReader interface {
	// NumberOfVotes is ClaimsHelper.numberOfVotes(claimHash).
	NumberOfVotes(ctx context.Context, claimHash [32]byte) (uint8, error)
	// Quorum is Validators.getQuorumNumberOfValidators().
	Quorum(ctx context.Context) (uint8, error)
	// ValidatorsCount is the number of validators the bridge has chain data of for the chain
	// (Bridge.getValidatorsChainData); 0 when the bridge has none.
	ValidatorsCount(ctx context.Context, chainID uint8) (int, error)
}

type ClaimVotesReaderImpl struct {
	claimsHelper ethcommon.Address
	validators   ethcommon.Address
	bridge       ethcommon.Address
	ethHelper    *EthHelperWrapper
}

var _ IClaimVotesReader = (*ClaimVotesReaderImpl)(nil)

// NewClaimVotesReader reads the votes from the ClaimsHelper contract and the quorum from the Validators
// contract; the bridge contract tells how many validators there are.
func NewClaimVotesReader(
	bridgeAddr, claimsHelperAddr, validatorsAddr string, ethHelper *EthHelperWrapper,
) *ClaimVotesReaderImpl {
	return &ClaimVotesReaderImpl{
		claimsHelper: ethcommon.HexToAddress(claimsHelperAddr),
		validators:   ethcommon.HexToAddress(validatorsAddr),
		bridge:       ethcommon.HexToAddress(bridgeAddr),
		ethHelper:    ethHelper,
	}
}

func (r *ClaimVotesReaderImpl) ValidatorsCount(ctx context.Context, chainID uint8) (int, error) {
	helper, err := r.ethHelper.GetEthHelper()
	if err != nil {
		return 0, fmt.Errorf("error while GetEthHelper: %w", err)
	}

	contract, err := contractbinding.NewBridgeContract(r.bridge, helper.GetClient())
	if err != nil {
		return 0, fmt.Errorf("error while NewBridgeContract: %w", r.ethHelper.ProcessError(err))
	}

	data, err := contract.GetValidatorsChainData(&bind.CallOpts{Context: ctx}, chainID)
	if err != nil {
		return 0, fmt.Errorf("error while GetValidatorsChainData: %w", r.ethHelper.ProcessError(err))
	}

	return len(data), nil
}

func (r *ClaimVotesReaderImpl) NumberOfVotes(ctx context.Context, claimHash [32]byte) (uint8, error) {
	if numberOfVotesABIErr != nil {
		return 0, numberOfVotesABIErr
	}

	return r.callUint8(ctx, r.claimsHelper, numberOfVotesParsedABI, "numberOfVotes", claimHash)
}

func (r *ClaimVotesReaderImpl) Quorum(ctx context.Context) (uint8, error) {
	if quorumABIErr != nil {
		return 0, quorumABIErr
	}

	return r.callUint8(ctx, r.validators, quorumParsedABI, "getQuorumNumberOfValidators")
}

func (r *ClaimVotesReaderImpl) callUint8(
	ctx context.Context, addr ethcommon.Address, parsed abi.ABI, method string, args ...any,
) (uint8, error) {
	helper, err := r.ethHelper.GetEthHelper()
	if err != nil {
		return 0, fmt.Errorf("error while GetEthHelper: %w", err)
	}

	client := helper.GetClient()

	value, err := callUint8(ctx, client, addr, parsed, method, args...)
	if err != nil {
		return 0, fmt.Errorf("error while %s: %w", method, r.ethHelper.ProcessError(err))
	}

	return value, nil
}

// callUint8 calls a view that returns one uint8 on the contract at addr.
func callUint8(
	ctx context.Context, backend bind.ContractCaller, addr ethcommon.Address, parsed abi.ABI, method string,
	args ...any,
) (uint8, error) {
	contract := bind.NewBoundContract(addr, parsed, backend, nil, nil)

	var out []any

	if err := contract.Call(&bind.CallOpts{Context: ctx}, &out, method, args...); err != nil {
		return 0, err
	}

	if len(out) != 1 {
		return 0, fmt.Errorf("%s returned %d values", method, len(out))
	}

	value, ok := out[0].(uint8)
	if !ok {
		return 0, fmt.Errorf("%s returned an unexpected type %T", method, out[0])
	}

	return value, nil
}
