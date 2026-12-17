package eth

import (
	"context"
	"fmt"
	"strings"

	ethtxhelper "github.com/Ethernal-Tech/apex-bridge/eth/txhelper"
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

// IClaimVotesReader reads the claim votes of the bridge contracts.
type IClaimVotesReader interface {
	// NumberOfVotes is ClaimsHelper.numberOfVotes(claimHash).
	NumberOfVotes(ctx context.Context, claimHash [32]byte) (uint8, error)
	// Quorum is Validators.getQuorumNumberOfValidators().
	Quorum(ctx context.Context) (uint8, error)
}

type ClaimVotesReaderImpl struct {
	claimsHelper ethcommon.Address
	validators   ethcommon.Address
	ethHelper    *EthHelperWrapper
}

var _ IClaimVotesReader = (*ClaimVotesReaderImpl)(nil)

func NewClaimVotesReader(claimsHelperAddr, validatorsAddr string, ethHelper *EthHelperWrapper) *ClaimVotesReaderImpl {
	return &ClaimVotesReaderImpl{
		claimsHelper: ethcommon.HexToAddress(claimsHelperAddr),
		validators:   ethcommon.HexToAddress(validatorsAddr),
		ethHelper:    ethHelper,
	}
}

func (r *ClaimVotesReaderImpl) NumberOfVotes(ctx context.Context, claimHash [32]byte) (uint8, error) {
	return r.callUint8(ctx, r.claimsHelper, numberOfVotesABI, "numberOfVotes", claimHash)
}

func (r *ClaimVotesReaderImpl) Quorum(ctx context.Context) (uint8, error) {
	return r.callUint8(ctx, r.validators, quorumABI, "getQuorumNumberOfValidators")
}

func (r *ClaimVotesReaderImpl) callUint8(
	ctx context.Context, addr ethcommon.Address, abiJSON, method string, args ...any,
) (uint8, error) {
	parsed, err := abi.JSON(strings.NewReader(abiJSON))
	if err != nil {
		return 0, fmt.Errorf("failed to parse the abi of %s: %w", method, err)
	}

	var helper ethtxhelper.IEthTxHelper

	if helper, err = r.ethHelper.GetEthHelper(); err != nil {
		return 0, fmt.Errorf("error while GetEthHelper: %w", err)
	}

	client := helper.GetClient()
	contract := bind.NewBoundContract(addr, parsed, client, client, client)

	var out []any

	if err := contract.Call(&bind.CallOpts{Context: ctx}, &out, method, args...); err != nil {
		return 0, fmt.Errorf("error while %s: %w", method, r.ethHelper.ProcessError(err))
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
