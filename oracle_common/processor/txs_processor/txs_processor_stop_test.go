package txsprocessor

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	"github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

// claimingState builds one bridging request claim on every pass.
type claimingState struct {
	persisted atomic.Int32
}

func (s *claimingState) GetChainType() string { return common.ChainTypeEVMStr }
func (s *claimingState) Reset()               {}
func (s *claimingState) ProcessSavedEvents()  {}

func (s *claimingState) RunChecks(claims *core.BridgeClaims, _ string, maxClaimsToGroup int, _ uint8) {
	if claims.CanAddMore(maxClaimsToGroup) && len(claims.BridgingRequestClaims) == 0 {
		claims.BridgingRequestClaims = append(claims.BridgingRequestClaims, core.BridgingRequestClaim{})
	}
}

func (s *claimingState) ProcessSubmitClaimsEvents(*core.SubmitClaimsEvents, *core.BridgeClaims) {}

func (s *claimingState) UpdateBridgingRequestStates(*core.BridgeClaims, common.BridgingRequestStateUpdater) {
}

func (s *claimingState) PersistNew() { s.persisted.Add(1) }

type countingClaimsSubmitter struct {
	calls atomic.Int32
}

func (s *countingClaimsSubmitter) SubmitClaims(*core.BridgeClaims, *eth.SubmitOpts) (*types.Receipt, error) {
	s.calls.Add(1)

	return &types.Receipt{}, nil
}

func newStopTestProcessor(ctx context.Context) (*TxsProcessorImpl, *claimingState, *countingClaimsSubmitter) {
	appConfig := &core.AppConfig{
		EthChains:        map[string]*core.EthChainConfig{common.ChainIDStrNexus: {ChainID: common.ChainIDStrNexus}},
		BridgingSettings: core.BridgingSettings{MaxBridgingClaimsToGroup: 5},
	}
	state := &claimingState{}
	submitter := &countingClaimsSubmitter{}

	return NewTxsProcessorImpl(ctx, appConfig, state, nil, submitter,
		&common.BridgingRequestStateUpdaterMock{ReturnNil: true}, hclog.NewNullLogger()), state, submitter
}

// AD-1307: a txs processor whose context is cancelled while it builds claims submits nothing and
// persists nothing of that pass (the txs are processed again on the next start); with a live
// context the same pass submits.
func TestTxsProcessorSubmitsNoClaimsAfterTheContextIsCancelled(t *testing.T) {
	t.Parallel()

	t.Run("live context submits", func(t *testing.T) {
		t.Parallel()

		p, state, submitter := newStopTestProcessor(t.Context())

		p.processAllStartingWithChain(common.ChainIDStrNexus)
		require.Equal(t, int32(1), submitter.calls.Load())
		require.Equal(t, int32(2), state.persisted.Load())
	})

	t.Run("cancelled context submits nothing", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		p, state, submitter := newStopTestProcessor(ctx)

		p.processAllStartingWithChain(common.ChainIDStrNexus)
		require.Zero(t, submitter.calls.Load())
		require.Equal(t, int32(1), state.persisted.Load(), "only the saved events of earlier passes are persisted")
	})
}

// checkingState builds no claims; it records the writes of a pass.
type checkingState struct {
	claimingState
	updates atomic.Int32
}

func (s *checkingState) RunChecks(*core.BridgeClaims, string, int, uint8) {}

func (s *checkingState) UpdateBridgingRequestStates(*core.BridgeClaims, common.BridgingRequestStateUpdater) {
	s.updates.Add(1)
}

// AD-1307 (Codex review): a pass with no claims that the stop overtook persists nothing of its
// checks (a tx marked invalid, a row moved) and updates no request state; with a live context the
// same pass is persisted.
func TestTxsProcessorPersistsNoClaimlessPassAfterTheContextIsCancelled(t *testing.T) {
	t.Parallel()

	newProcessor := func(ctx context.Context) (*TxsProcessorImpl, *checkingState, *countingClaimsSubmitter) {
		p, _, submitter := newStopTestProcessor(ctx)
		state := &checkingState{}
		p.stateProcessor = state

		return p, state, submitter
	}

	t.Run("live context persists", func(t *testing.T) {
		t.Parallel()

		p, state, submitter := newProcessor(t.Context())

		p.processAllStartingWithChain(common.ChainIDStrNexus)
		require.Zero(t, submitter.calls.Load())
		require.Equal(t, int32(1), state.updates.Load())
		require.Equal(t, int32(2), state.persisted.Load())
	})

	t.Run("cancelled context persists nothing", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		p, state, submitter := newProcessor(ctx)

		p.processAllStartingWithChain(common.ChainIDStrNexus)
		require.Zero(t, submitter.calls.Load())
		require.Zero(t, state.updates.Load(), "no request state is updated")
		require.Equal(t, int32(1), state.persisted.Load(), "only the saved events of earlier passes are persisted")
	})
}
