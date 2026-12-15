package clibitcoin

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/provider"
	"github.com/spf13/cobra"
)

// ResolveSecret returns a secret given on the command line: a literal, env:<VARIABLE>, or the
// content of a file. The file must not be readable by group or others. The value is never put in
// an error. literalFlag and fileFlag only name the flags in messages.
func ResolveSecret(literalFlag, literal, fileFlag, file string) (string, error) {
	switch {
	case literal != "" && file != "":
		return "", fmt.Errorf("specify only one of --%s or --%s", literalFlag, fileFlag)
	case file != "":
		return readSecretFile(fileFlag, file)
	case strings.HasPrefix(literal, nodeAuthEnvPrefix):
		name := strings.TrimPrefix(literal, nodeAuthEnvPrefix)

		value := strings.TrimSpace(os.Getenv(name))
		if name == "" || value == "" {
			return "", fmt.Errorf("--%s: environment variable %q is empty or not set", literalFlag, name)
		}

		return value, nil
	default:
		return literal, nil
	}
}

func readSecretFile(flag, path string) (string, error) {
	path = filepath.Clean(path)

	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("--%s: %w", flag, err)
	}

	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("--%s: %s is not a regular file", flag, path)
	}

	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("--%s: %s is readable by group or others (mode %o), use chmod 600",
			flag, path, info.Mode().Perm())
	}

	content, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("--%s: %w", flag, err)
	}

	return strings.TrimSpace(string(content)), nil
}

// KeyFlags is the bitcoin private key given on the command line.
type KeyFlags struct {
	// Key is 64 hex characters or env:<VARIABLE>.
	Key string
	// KeyFile is a file with the key; it must be mode 0600 or tighter.
	KeyFile string

	keyFlag, fileFlag string
}

// RegisterFlags adds the key flag under the given name and <name>-file. The key flag can be one
// the command has already, then pass register=false for it.
func (k *KeyFlags) RegisterFlags(cmd *cobra.Command, keyFlag string, registerKey bool) {
	k.keyFlag, k.fileFlag = keyFlag, keyFlag+"-file"

	if registerKey {
		cmd.Flags().StringVar(&k.Key, keyFlag, "", "bitcoin private key (64 hex characters) or env:<VARIABLE>")
	}

	cmd.Flags().StringVar(&k.KeyFile, k.fileFlag, "", "file with the bitcoin private key (mode 600)")
}

// Set tells whether a key source was given.
func (k *KeyFlags) Set() bool { return k.Key != "" || k.KeyFile != "" }

// Signer resolves the key and builds the signer. keyFlag names the flag in messages when the
// flags were not registered here.
func (k *KeyFlags) Signer(addressType string, network btccommon.Network) (*Signer, error) {
	keyFlag, fileFlag := k.keyFlag, k.fileFlag
	if keyFlag == "" {
		keyFlag, fileFlag = privateKeyFlag, privateKeyFlag+"-file"
	}

	raw, err := ResolveSecret(keyFlag, k.Key, fileFlag, k.KeyFile)
	if err != nil {
		return nil, err
	}

	if raw == "" {
		return nil, fmt.Errorf("flag --%s not specified", keyFlag)
	}

	typ, err := ParseAddressType(addressType)
	if err != nil {
		return nil, fmt.Errorf("--%s: %w", addressTypeFlag, err)
	}

	signer, err := NewSigner(raw, typ, network)
	if err != nil {
		return nil, fmt.Errorf("--%s: %w", keyFlag, err)
	}

	return signer, nil
}

// FeeFlags are the fee settings of a transaction the CLI broadcasts.
type FeeFlags struct {
	FeeRate    float64
	MaxFeeRate float64
	Force      bool
}

// RegisterFlags adds --btc-fee-rate, --btc-max-fee-rate and --force.
func (f *FeeFlags) RegisterFlags(cmd *cobra.Command) {
	cmd.Flags().Float64Var(&f.FeeRate, feeRateFlag, 0, "bitcoin fee rate in sat/vB (0 = node estimate)")
	cmd.Flags().Float64Var(&f.MaxFeeRate, maxFeeRateFlag, DefaultMaxFeeRateSatPerVB,
		"highest bitcoin fee rate in sat/vB the transaction may pay, estimated or given")
	cmd.Flags().BoolVar(&f.Force, forceFlag, false,
		fmt.Sprintf("send even when the network fee is more than %d%% of the amount "+
			"(small test deposits near the minimum usually need it)", maxFeePercent))
}

// Validate checks the rates.
func (f *FeeFlags) Validate() error {
	for flag, v := range map[string]float64{feeRateFlag: f.FeeRate, maxFeeRateFlag: f.MaxFeeRate} {
		if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("--%s must be a number that is not negative", flag)
		}
	}

	if f.MaxFeeRate == 0 {
		return fmt.Errorf("--%s must be greater than 0", maxFeeRateFlag)
	}

	if f.FeeRate > f.MaxFeeRate {
		return fmt.Errorf("--%s %v is above --%s %v", feeRateFlag, f.FeeRate, maxFeeRateFlag, f.MaxFeeRate)
	}

	return nil
}

// Options turns the flags into send options; log is told the fee before the broadcast.
func (f *FeeFlags) Options(log func(string)) SendOptions {
	return SendOptions{
		FeeRate: provider.FeeRate(f.FeeRate), MaxFeeRate: provider.FeeRate(f.MaxFeeRate), Force: f.Force, Log: log,
	}
}
