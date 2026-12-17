package core

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateClaimVotesAddresses(t *testing.T) {
	t.Parallel()

	const (
		a    = "0x00000000000000000000000000000000000000c1"
		b    = "0x00000000000000000000000000000000000000c2"
		zero = "0x0000000000000000000000000000000000000000"
	)

	tests := []struct {
		name         string
		helper, vals string
		set          bool
		errContains  string
	}{
		{name: "neither", set: false},
		{name: "both", helper: a, vals: b, set: true},
		{name: "only the helper", helper: a, errContains: "go together"},
		{name: "only the validators", vals: b, errContains: "go together"},
		{name: "not hex", helper: "xyz", vals: b, errContains: "not a hex address"},
		{name: "zero helper", helper: zero, vals: b, errContains: "zero address"},
		{name: "zero validators", helper: a, vals: zero, errContains: "zero address"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			set, err := BridgeConfig{ClaimsHelperAddress: tc.helper, ValidatorsAddress: tc.vals}.
				ValidateClaimVotesAddresses()

			if tc.errContains != "" {
				require.ErrorContains(t, err, tc.errContains)

				return
			}

			require.NoError(t, err)
			require.Equal(t, tc.set, set)
		})
	}
}
