package cligenerateconfigs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

const (
	testClaimsHelperAddr = "0x00000000000000000000000000000000000000c1"
	testValidatorsAddr   = "0x00000000000000000000000000000000000000c2"
)

type bridgeJSON struct {
	Bridge struct {
		ClaimsHelperAddress         string `json:"claimsHelperAddress"`
		ValidatorsAddress           string `json:"validatorsAddress"`
		AllowUnverifiedOlderBatches bool   `json:"allowUnverifiedOlderBatches"`
	} `json:"bridge"`
}

// AD-1309: both generate-configs flows take the claim votes addresses and the dev opt-out.
func TestGenerateConfigsClaimVotesFlags(t *testing.T) {
	t.Parallel()

	type flow struct {
		name  string
		setup func(cmd *cobra.Command) (validate func() error, execute func() error)
	}

	base := func(dir string, extra ...string) []string {
		return append([]string{
			"--" + bridgeNodeURLFlag, "http://localhost:8545",
			"--" + bridgeSCAddressFlag, "0x00000000000000000000000000000000000000b1",
			"--" + validatorConfigFlag, "vc.json",
			"--" + apiKeysFlag, "key",
			"--" + outputDirFlag, dir,
		}, extra...)
	}

	flows := []flow{
		{"reactor", func(cmd *cobra.Command) (func() error, func() error) {
			p := &generateConfigsParams{}
			p.setFlags(cmd)

			return p.validateFlags, func() error {
				_, err := p.Execute(nil)

				return err
			}
		}},
		{"skyline", func(cmd *cobra.Command) (func() error, func() error) {
			p := &skylineGenerateConfigsParams{}
			p.setFlags(cmd)

			return p.validateFlags, func() error {
				_, err := p.Execute(nil)

				return err
			}
		}},
	}

	for _, fl := range flows {
		t.Run(fl.name, func(t *testing.T) {
			t.Parallel()

			run := func(args ...string) (string, error) {
				dir := t.TempDir()
				cmd := &cobra.Command{}
				validate, execute := fl.setup(cmd)

				require.NoError(t, cmd.ParseFlags(base(dir, args...)))

				if err := validate(); err != nil {
					return dir, err
				}

				return dir, execute()
			}

			read := func(dir string) bridgeJSON {
				entries, err := os.ReadDir(dir)
				require.NoError(t, err)

				for _, e := range entries {
					data, err := os.ReadFile(filepath.Join(dir, e.Name()))
					require.NoError(t, err)

					var out bridgeJSON
					if json.Unmarshal(data, &out) == nil && out.Bridge.ValidatorsAddress != "" {
						return out
					}
				}

				return bridgeJSON{}
			}

			dir, err := run("--"+claimsHelperAddressFlag, testClaimsHelperAddr,
				"--"+validatorsAddressFlag, testValidatorsAddr)
			require.NoError(t, err)

			got := read(dir)
			require.Equal(t, testClaimsHelperAddr, got.Bridge.ClaimsHelperAddress)
			require.Equal(t, testValidatorsAddr, got.Bridge.ValidatorsAddress)
			require.False(t, got.Bridge.AllowUnverifiedOlderBatches)

			// neither is fine
			_, err = run("--" + allowUnverifiedOlderBatchesFlag)
			require.NoError(t, err)

			_, err = run("--"+claimsHelperAddressFlag, testClaimsHelperAddr)
			require.ErrorContains(t, err, "go together")

			_, err = run("--"+claimsHelperAddressFlag, "nothex", "--"+validatorsAddressFlag, testValidatorsAddr)
			require.ErrorContains(t, err, "hex address")

			_, err = run("--"+claimsHelperAddressFlag, testClaimsHelperAddr,
				"--"+validatorsAddressFlag, "0x0000000000000000000000000000000000000000")
			require.ErrorContains(t, err, "zero address")
		})
	}
}
