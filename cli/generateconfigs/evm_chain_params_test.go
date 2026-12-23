package cligenerateconfigs

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func newEvmExecuteParams(t *testing.T, args ...string) *evmChainGenerateConfigsParams {
	t.Helper()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "vc.json"), []byte(`{}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "relayer.json"), []byte(`{}`), 0o600))

	p := &evmChainGenerateConfigsParams{}
	cmd := &cobra.Command{}

	p.setFlags(cmd)
	require.NoError(t, cmd.ParseFlags(append([]string{
		"--" + chainIDStringFlag, "nexus",
		"--" + evmChainNodeURLFlag, "http://localhost:8545",
		"--" + evmChainIDFlag, "9070",
		"--" + relayerDataDirFlag, "relayer",
		"--" + outputDirFlag, dir,
		"--" + outputValidatorComponentsFileNameFlag, "vc.json",
		"--" + outputRelayerFileNameFlag, "relayer.json",
	}, args...)))

	return p
}

func readEvmChainConfig(t *testing.T, p *evmChainGenerateConfigsParams) map[string]any {
	t.Helper()

	vc := readJSONFile(t, filepath.Join(p.outputDir, p.outputValidatorComponentsFileName))

	return vc["ethChains"].(map[string]any)[p.chainIDString].(map[string]any)
}

// the batcher binds every EVM batch to this chain id, so it must be set explicitly.
func TestEvmChainParams_EVMChainID(t *testing.T) {
	t.Parallel()

	t.Run("written to the eth chain config", func(t *testing.T) {
		t.Parallel()

		p := newEvmExecuteParams(t)

		require.NoError(t, p.validateFlags())

		_, err := p.Execute(nil)
		require.NoError(t, err)
		require.Equal(t, float64(9070), readEvmChainConfig(t, p)["evmChainId"])
	})

	t.Run("zero is rejected", func(t *testing.T) {
		t.Parallel()

		p := newEvmExecuteParams(t, "--"+evmChainIDFlag, "0")

		require.ErrorContains(t, p.validateFlags(), evmChainIDFlag)
	})

	t.Run("missing is rejected", func(t *testing.T) {
		t.Parallel()

		p := &evmChainGenerateConfigsParams{}
		cmd := &cobra.Command{}

		p.setFlags(cmd)
		require.NoError(t, cmd.ParseFlags([]string{
			"--" + chainIDStringFlag, "nexus",
			"--" + evmChainNodeURLFlag, "http://localhost:8545",
			"--" + relayerDataDirFlag, "relayer",
		}))

		require.ErrorContains(t, p.validateFlags(), evmChainIDFlag)
	})
}

func TestEvmChainParams_NoBatchPeriodPercent(t *testing.T) {
	t.Parallel()

	t.Run("default when flag is not set", func(t *testing.T) {
		t.Parallel()

		p := newEvmExecuteParams(t)

		require.NoError(t, p.validateFlags())

		_, err := p.Execute(nil)
		require.NoError(t, err)
		require.Equal(t, defaultEvmNoBatchPeriodPercent, readEvmChainConfig(t, p)["noBatchPeriodPercent"])
	})

	for _, value := range []string{"0", "0.1", "0.49"} {
		t.Run("valid "+value, func(t *testing.T) {
			t.Parallel()

			p := newEvmExecuteParams(t, "--"+evmNoBatchPeriodPercentFlag, value)

			require.NoError(t, p.validateFlags())

			_, err := p.Execute(nil)
			require.NoError(t, err)
			require.Equal(t, p.evmNoBatchPeriodPercent, readEvmChainConfig(t, p)["noBatchPeriodPercent"])
		})
	}

	for _, value := range []float64{-0.1, math.NaN()} {
		t.Run(fmt.Sprintf("invalid %v", value), func(t *testing.T) {
			t.Parallel()

			p := newEvmExecuteParams(t)
			p.evmNoBatchPeriodPercent = value

			require.ErrorContains(t, p.validateFlags(), evmNoBatchPeriodPercentFlag)
		})
	}
}

func TestEvmChainParams_Decimals(t *testing.T) {
	t.Parallel()

	t.Run("default is written as 18", func(t *testing.T) {
		t.Parallel()

		p := newEvmExecuteParams(t)

		require.NoError(t, p.validateFlags())

		_, err := p.Execute(nil)
		require.NoError(t, err)
		require.Equal(t, float64(18), readEvmChainConfig(t, p)["decimals"])
	})

	t.Run("six decimals with amounts in chain units", func(t *testing.T) {
		t.Parallel()

		p := newEvmExecuteParams(t,
			"--"+evmDecimalsFlag, "6",
			"--"+evmChainMinFeeForBridgingFlag, "1000000",
			"--"+evmChainFeeAddrBridgingFlag, "1000000",
		)

		require.NoError(t, p.validateFlags())

		_, err := p.Execute(nil)
		require.NoError(t, err)

		config := readEvmChainConfig(t, p)
		require.Equal(t, float64(6), config["decimals"])
		require.Equal(t, float64(1000000), config["minFeeForBridging"])
		require.Equal(t, float64(1000000), config["feeAddressBridgingAmount"])
	})

	for _, value := range []string{"0", "19"} {
		t.Run("out of range "+value, func(t *testing.T) {
			t.Parallel()

			p := newEvmExecuteParams(t, "--"+evmDecimalsFlag, value)

			require.ErrorContains(t, p.validateFlags(), evmDecimalsFlag)
		})
	}

	for _, flag := range []string{evmChainMinFeeForBridgingFlag, evmChainFeeAddrBridgingFlag} {
		t.Run("six decimals with default "+flag, func(t *testing.T) {
			t.Parallel()

			args := []string{
				"--" + evmDecimalsFlag, "6",
				"--" + evmChainMinFeeForBridgingFlag, "1000000",
				"--" + evmChainFeeAddrBridgingFlag, "1000000",
			}

			// drop the flag so it keeps its 18-decimal default
			for i := 0; i < len(args); i += 2 {
				if args[i] == "--"+flag {
					args = append(args[:i], args[i+2:]...)

					break
				}
			}

			p := newEvmExecuteParams(t, args...)

			require.ErrorContains(t, p.validateFlags(), "must be set in the chain's units")
		})
	}
}

func TestEvmChainParams_CheckReceivers(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		args     []string
		expected bool
	}{
		{args: nil, expected: false},
		{args: []string{"--" + evmCheckReceiversFlag}, expected: true},
	} {
		t.Run(fmt.Sprintf("%v", tc.args), func(t *testing.T) {
			t.Parallel()

			p := newEvmExecuteParams(t, tc.args...)

			require.NoError(t, p.validateFlags())

			_, err := p.Execute(nil)
			require.NoError(t, err)
			require.Equal(t, tc.expected, readEvmChainConfig(t, p)["checkReceivers"])
		})
	}
}

func TestEvmChainParams_RelayerFeeTokenGas(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		args     []string
		expected bool
	}{
		{args: nil, expected: false},
		{args: []string{"--" + evmRelayerFeeTokenGasFlag}, expected: true},
	} {
		t.Run(fmt.Sprintf("%v", tc.args), func(t *testing.T) {
			t.Parallel()

			p := newEvmExecuteParams(t, tc.args...)

			require.NoError(t, p.validateFlags())

			_, err := p.Execute(nil)
			require.NoError(t, err)

			relayerConfig := readJSONFile(t, filepath.Join(p.outputDir, p.outputRelayerFileName))
			chainSpecific := relayerConfig["chains"].(map[string]any)[p.chainIDString].(map[string]any)["config"]

			require.Equal(t, tc.expected, chainSpecific.(map[string]any)["feeTokenGas"])
		})
	}
}
