package cligenerateconfigs

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gagliardetto/solana-go"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func newSolanaExecuteParams(t *testing.T, args ...string) *solanaChainGenerateConfigsParams {
	t.Helper()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "vc.json"), []byte(`{}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "relayer.json"), []byte(`{}`), 0o600))

	p := &solanaChainGenerateConfigsParams{}
	cmd := &cobra.Command{}

	p.setFlags(cmd)
	require.NoError(t, cmd.ParseFlags(append([]string{
		"--" + chainIDStringFlag, "solana",
		"--" + solanaChainNodeURLFlag, "http://localhost:8899",
		"--" + solanaChainTrackedProgramFlag, solana.NewWallet().PublicKey().String(),
		"--" + treasuryAddressFlag, solana.NewWallet().PublicKey().String(),
		"--" + relayerDataDirFlag, "relayer",
		"--" + outputDirFlag, dir,
		"--" + outputValidatorComponentsFileNameFlag, "vc.json",
		"--" + outputRelayerFileNameFlag, "relayer.json",
	}, args...)))

	return p
}

func TestSolanaChainParams_ConfirmationTimeout(t *testing.T) {
	t.Parallel()

	confirmationTimeout := func(t *testing.T, p *solanaChainGenerateConfigsParams) time.Duration {
		t.Helper()

		vc := readJSONFile(t, filepath.Join(p.outputDir, p.outputValidatorComponentsFileName))
		chain := vc["solanaChains"].(map[string]any)[p.chainIDString].(map[string]any)

		return time.Duration(chain["confirmationTimeout"].(float64))
	}

	t.Run("default is one minute", func(t *testing.T) {
		t.Parallel()

		p := newSolanaExecuteParams(t)
		require.NoError(t, p.validateFlags())

		_, err := p.Execute(nil)
		require.NoError(t, err)
		require.Equal(t, time.Minute, confirmationTimeout(t, p))
	})

	t.Run("flag is in milliseconds", func(t *testing.T) {
		t.Parallel()

		p := newSolanaExecuteParams(t, "--"+solanaConfirmationTimeoutFlag, "90000")
		require.NoError(t, p.validateFlags())

		_, err := p.Execute(nil)
		require.NoError(t, err)
		require.Equal(t, 90*time.Second, confirmationTimeout(t, p))
	})

	for _, value := range []string{"0", "-1"} {
		t.Run("invalid "+value, func(t *testing.T) {
			t.Parallel()

			p := newSolanaExecuteParams(t, "--"+solanaConfirmationTimeoutFlag, value)
			require.ErrorContains(t, p.validateFlags(), solanaConfirmationTimeoutFlag)
		})
	}
}
