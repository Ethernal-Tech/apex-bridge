package clibridgeadmin

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSetRelayerFeeTokenParams_ValidateFlags(t *testing.T) {
	valid := func() *setRelayerFeeTokenParams {
		return &setRelayerFeeTokenParams{
			chainID:        "tempo",
			nodeURL:        "http://localhost:8545",
			relayerDataDir: "/tmp/relayer",
			feeToken:       "0x20c0000000000000000000006a37da5c996874be",
		}
	}

	require.NoError(t, valid().ValidateFlags())

	for name, tc := range map[string]struct {
		change func(p *setRelayerFeeTokenParams)
		err    string
	}{
		"missing chain":   {func(p *setRelayerFeeTokenParams) { p.chainID = "" }, chainIDFlag},
		"invalid url":     {func(p *setRelayerFeeTokenParams) { p.nodeURL = "localhost" }, nodeURLFlag},
		"missing secrets": {func(p *setRelayerFeeTokenParams) { p.relayerDataDir = "" }, relayerDataDirFlag},
		"invalid token":   {func(p *setRelayerFeeTokenParams) { p.feeToken = "0x12" }, feeTokenFlag},
		"zero token": {func(p *setRelayerFeeTokenParams) {
			p.feeToken = "0x0000000000000000000000000000000000000000"
		}, feeTokenFlag},
	} {
		t.Run(name, func(t *testing.T) {
			p := valid()
			tc.change(p)

			require.ErrorContains(t, p.ValidateFlags(), tc.err)
		})
	}

	t.Run("relayer config instead of data dir", func(t *testing.T) {
		p := valid()
		p.relayerDataDir = ""
		p.relayerConfigPath = "/tmp/relayer.json"

		require.NoError(t, p.ValidateFlags())
	})
}
