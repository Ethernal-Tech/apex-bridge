package oracle

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/testutil"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	cDatabaseaccess "github.com/Ethernal-Tech/apex-bridge/oracle_common/database_access"
	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	indexerdb "github.com/Ethernal-Tech/bitcoin-infrastructure/indexer/db/bbolt"
	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"
)

const (
	testClaimsHelper = "0x00000000000000000000000000000000000000c1"
	testValidators   = "0x00000000000000000000000000000000000000c2"
)

type votesStub struct {
	votesErr   error
	quorum     uint8
	quorumErr  error
	validators int
}

func (v votesStub) NumberOfVotes(context.Context, [32]byte) (uint8, error) { return 0, v.votesErr }
func (v votesStub) Quorum(context.Context) (uint8, error)                  { return v.quorum, v.quorumErr }
func (v votesStub) ValidatorsCount(context.Context, uint8) (int, error)    { return v.validators, nil }

func newConfig(t *testing.T) *oCore.AppConfig {
	t.Helper()

	return testutil.NewTestAppConfig(t, testutil.NewTestAddresses(t))
}

// AD-1309: the oracle starts without the claim votes reader only when the operator opts out, never
// on mainnet.
func TestNewSettledTxVerifierStartup(t *testing.T) {
	t.Parallel()

	logger := hclog.NewNullLogger()

	t.Run("no reader and no opt-out is refused", func(t *testing.T) {
		t.Parallel()

		_, err := newSettledTxVerifier(t.Context(), newConfig(t), nil, logger)
		require.ErrorContains(t, err, "claimsHelperAddress")
	})

	t.Run("the opt-out starts it unverified, with a warning", func(t *testing.T) {
		t.Parallel()

		cfg := newConfig(t)
		cfg.Bridge.AllowUnverifiedOlderBatches = true

		v, err := newSettledTxVerifier(t.Context(), cfg, nil, logger)
		require.NoError(t, err)
		require.Nil(t, v)
	})

	t.Run("the opt-out is ignored on mainnet", func(t *testing.T) {
		t.Parallel()

		cfg := newConfig(t)
		cfg.Bridge.AllowUnverifiedOlderBatches = true
		cfg.ChainIDConverter.BitcoinNetworks[common.ChainIDStrBitcoin] = btccommon.NetworkMainnet

		_, err := newSettledTxVerifier(t.Context(), cfg, nil, logger)
		require.ErrorContains(t, err, "mainnet")
	})

	t.Run("addresses set but no reader is refused, even with the opt-out", func(t *testing.T) {
		t.Parallel()

		cfg := newConfig(t)
		cfg.Bridge.AllowUnverifiedOlderBatches = true
		cfg.Bridge.ClaimsHelperAddress, cfg.Bridge.ValidatorsAddress = testClaimsHelper, testValidators

		_, err := newSettledTxVerifier(t.Context(), cfg, nil, logger)
		require.ErrorContains(t, err, "no claim votes reader")
	})

	t.Run("a reader with a quorum that matches the validators starts", func(t *testing.T) {
		t.Parallel()

		v, err := newSettledTxVerifier(t.Context(), newConfig(t), votesStub{quorum: 4, validators: 5}, logger)
		require.NoError(t, err)
		require.NotNil(t, v)
	})

	t.Run("a reader whose quorum does not match the validators is refused", func(t *testing.T) {
		t.Parallel()

		_, err := newSettledTxVerifier(t.Context(), newConfig(t), votesStub{quorum: 3, validators: 5}, logger)
		require.ErrorContains(t, err, "wrong validatorsAddress")
	})

	t.Run("a reader that cannot be probed is refused", func(t *testing.T) {
		t.Parallel()

		_, err := newSettledTxVerifier(t.Context(), newConfig(t),
			votesStub{quorumErr: errors.New("no contract")}, logger)
		require.ErrorContains(t, err, "quorum")
	})

	t.Run("no validator data to compare with is refused without the opt-out", func(t *testing.T) {
		t.Parallel()

		_, err := newSettledTxVerifier(t.Context(), newConfig(t), votesStub{quorum: 2}, logger)
		require.ErrorContains(t, err, "no validators")
	})

	t.Run("no validator data to compare with starts with the opt-out on a test network", func(t *testing.T) {
		t.Parallel()

		cfg := newConfig(t)
		cfg.Bridge.AllowUnverifiedOlderBatches = true

		v, err := newSettledTxVerifier(t.Context(), cfg, votesStub{quorum: 2}, logger)
		require.NoError(t, err)
		require.NotNil(t, v)

		cfg.ChainIDConverter.BitcoinNetworks[common.ChainIDStrBitcoin] = btccommon.NetworkMainnet
		_, err = newSettledTxVerifier(t.Context(), cfg, votesStub{quorum: 2}, logger)
		require.Error(t, err)
	})

	// AD-1309 (round 2): the mainnet guard fails closed
	t.Run("a chain whose network is unknown counts as mainnet", func(t *testing.T) {
		t.Parallel()

		cfg := newConfig(t)
		cfg.Bridge.AllowUnverifiedOlderBatches = true
		delete(cfg.ChainIDConverter.BitcoinNetworks, common.ChainIDStrBitcoin)

		_, err := newSettledTxVerifier(t.Context(), cfg, nil, logger)
		require.ErrorContains(t, err, "mainnet")
	})

	t.Run("an invalid address is refused", func(t *testing.T) {
		t.Parallel()

		for name, addrs := range map[string][2]string{
			"one only":     {testClaimsHelper, ""},
			"not hex":      {"nothex", testValidators},
			"zero address": {testClaimsHelper, "0x0000000000000000000000000000000000000000"},
		} {
			cfg := newConfig(t)
			cfg.Bridge.ClaimsHelperAddress, cfg.Bridge.ValidatorsAddress = addrs[0], addrs[1]

			_, err := newSettledTxVerifier(t.Context(), cfg, votesStub{quorum: 1}, logger)
			require.Error(t, err, name)
		}
	})
}

func TestNewBitcoinOracleRefusesWithoutClaimVotes(t *testing.T) {
	t.Parallel()

	cfg := newConfig(t)
	dir := t.TempDir()

	boltDB, err := cDatabaseaccess.NewDatabase(filepath.Join(dir, "oracle.db"), cfg)
	require.NoError(t, err)

	t.Cleanup(func() { _ = boltDB.Close() })

	indexerDbs := map[string]indexer.Database{}

	for chainID := range cfg.BitcoinChains {
		db, err := indexerdb.NewDatabase(filepath.Join(dir, chainID+".db"))
		require.NoError(t, err)

		t.Cleanup(func() { _ = db.Close() })

		indexerDbs[chainID] = db
	}

	_, err = NewBitcoinOracle(t.Context(), boltDB, common.NewTypeRegister(), cfg, nil, nil, nil,
		hclog.NewNullLogger(), indexerDbs, &common.BridgingRequestStateUpdaterMock{ReturnNil: true})
	require.ErrorContains(t, err, "claimsHelperAddress")

	o, err := NewBitcoinOracle(t.Context(), boltDB, common.NewTypeRegister(), cfg, nil, nil, nil,
		hclog.NewNullLogger(), indexerDbs, &common.BridgingRequestStateUpdaterMock{ReturnNil: true},
		WithClaimVotes(votesStub{quorum: 4, validators: 5}))
	require.NoError(t, err)
	require.NoError(t, o.Dispose())
}

// AD-1309 (Codex round 1): the verifier the oracle builds is pinned to the quorum read at startup.
func TestNewSettledTxVerifierPinsTheQuorum(t *testing.T) {
	t.Parallel()

	votes := &pinnableVotes{quorum: 4, validators: 5}

	v, err := newSettledTxVerifier(t.Context(), newConfig(t), votes, hclog.NewNullLogger())
	require.NoError(t, err)

	votes.quorum = 3

	_, err = v.VerifySettledTx(common.ChainIDStrBitcoin, 1, false, [32]byte{1})
	require.ErrorIs(t, err, core.ErrValidatorSetChanged)
}

type pinnableVotes struct {
	quorum     uint8
	validators int
}

func (v *pinnableVotes) NumberOfVotes(context.Context, [32]byte) (uint8, error) { return 4, nil }
func (v *pinnableVotes) Quorum(context.Context) (uint8, error)                  { return v.quorum, nil }
func (v *pinnableVotes) ValidatorsCount(context.Context, uint8) (int, error) {
	return v.validators, nil
}

// AD-1309 (Codex round 2): the claims helper address is probed at startup.
func TestNewSettledTxVerifierProbesTheClaimsHelper(t *testing.T) {
	t.Parallel()

	_, err := newSettledTxVerifier(t.Context(), newConfig(t),
		votesStub{quorum: 4, validators: 5, votesErr: errors.New("no contract")}, hclog.NewNullLogger())
	require.ErrorContains(t, err, "claims helper")
}

// AD-1309 (Codex round 2): the opt-out is for every non-mainnet network, never mainnet.
func TestNewSettledTxVerifierOptOutNetworks(t *testing.T) {
	t.Parallel()

	for network, ok := range map[btccommon.Network]bool{
		btccommon.NetworkRegtest: true, btccommon.NetworkSignet: true, btccommon.NetworkTestnet4: true,
		btccommon.NetworkMainnet: false,
	} {
		cfg := newConfig(t)
		cfg.Bridge.AllowUnverifiedOlderBatches = true
		cfg.ChainIDConverter.BitcoinNetworks[common.ChainIDStrBitcoin] = network

		_, err := newSettledTxVerifier(t.Context(), cfg, nil, hclog.NewNullLogger())
		if ok {
			require.NoError(t, err, network)
		} else {
			require.ErrorContains(t, err, "mainnet", network)
		}
	}
}
