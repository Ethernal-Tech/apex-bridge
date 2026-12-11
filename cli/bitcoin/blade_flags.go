package clibitcoin

import (
	"context"
	"fmt"
	"os"

	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"

	"github.com/Ethernal-Tech/apex-bridge/common"
)

const (
	bridgeNodeURLFlag  = "bridge-url"
	bridgeSCAddrFlag   = "bridge-addr"
	chainIDFlag        = "chain"
	chainIDsConfigFlag = "chain-ids-config"
	privateKeyFlag     = "key"
	addressTypeFlag    = "address-type"
	feeRateFlag        = "btc-fee-rate"
	maxFeeRateFlag     = "btc-max-fee-rate"
	forceFlag          = "force"
	amountFlag         = "amount"

	// DefaultBridgeSCAddress is the address of the Bridge contract on Blade.
	DefaultBridgeSCAddress = "0xABEF000000000000000000000000000000000000"
)

// BladeFlags says which Bitcoin chain to look at and where Blade is.
type BladeFlags struct {
	BridgeNodeURL  string
	BridgeSCAddr   string
	ChainID        string
	ChainIDsConfig string

	Converter *common.ChainIDConverter
	// NewReader opens the reader of Blade; tests replace it.
	NewReader func(url string, addr ethcommon.Address) (ChainReader, error)
}

// RegisterFlags adds the flags to the command.
func (b *BladeFlags) RegisterFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&b.BridgeNodeURL, bridgeNodeURLFlag, "", "node URL of the bridge chain (Blade)")
	cmd.Flags().StringVar(&b.BridgeSCAddr, bridgeSCAddrFlag, DefaultBridgeSCAddress, "bridge smart contract address")
	cmd.Flags().StringVar(&b.ChainID, chainIDFlag, common.ChainIDStrBitcoin, "bitcoin chain ID as in the chain IDs config")
	cmd.Flags().StringVar(&b.ChainIDsConfig, chainIDsConfigFlag, "", "path to the chain IDs config file")
}

// RegisterConnectionFlags adds only --bridge-url and --bridge-addr, for a command that has its own
// chain and chain IDs config flags (the chain and converter are then set by the command).
func (b *BladeFlags) RegisterConnectionFlags(cmd *cobra.Command, urlDesc string) {
	cmd.Flags().StringVar(&b.BridgeNodeURL, bridgeNodeURLFlag, "", urlDesc)
	cmd.Flags().StringVar(&b.BridgeSCAddr, bridgeSCAddrFlag, DefaultBridgeSCAddress, "bridge smart contract address")
}

// IsSet tells whether a Blade url was given.
func (b *BladeFlags) IsSet() bool { return b.BridgeNodeURL != "" }

// ValidateConnection checks --bridge-url and --bridge-addr when the url is given.
func (b *BladeFlags) ValidateConnection() error {
	if !b.IsSet() {
		return nil
	}

	if !common.IsValidHTTPURL(b.BridgeNodeURL) {
		return fmt.Errorf("invalid --%s flag", bridgeNodeURLFlag)
	}

	if !ethcommon.IsHexAddress(b.BridgeSCAddr) {
		return fmt.Errorf("invalid --%s flag", bridgeSCAddrFlag)
	}

	return nil
}

// Validate checks the flags and loads the chain IDs config.
func (b *BladeFlags) Validate() error {
	if !common.IsValidHTTPURL(b.BridgeNodeURL) {
		return fmt.Errorf("invalid --%s flag", bridgeNodeURLFlag)
	}

	if !ethcommon.IsHexAddress(b.BridgeSCAddr) {
		return fmt.Errorf("invalid --%s flag", bridgeSCAddrFlag)
	}

	return b.validateChain()
}

// validateChain loads the chain IDs config and checks that the chain is a bitcoin chain.
func (b *BladeFlags) validateChain() error {
	if b.ChainIDsConfig == "" {
		return fmt.Errorf("--%s flag not specified", chainIDsConfigFlag)
	}

	if _, err := os.Stat(b.ChainIDsConfig); err != nil {
		return fmt.Errorf("chain IDs config %s: %w", b.ChainIDsConfig, err)
	}

	cfg, err := common.LoadChainIDsConfig(b.ChainIDsConfig, "")
	if err != nil {
		return fmt.Errorf("failed to load chain IDs config: %w", err)
	}

	b.Converter = cfg.ToChainIDConverter()

	if !b.Converter.IsBitcoinChainID(b.ChainID) {
		return fmt.Errorf("--%s %q is not a bitcoin chain in the chain IDs config", chainIDFlag, b.ChainID)
	}

	return nil
}

// Resolve derives the addresses of the chain from Blade.
func (b *BladeFlags) Resolve(ctx context.Context) (*BridgeAddresses, error) {
	newReader := b.NewReader
	if newReader == nil {
		newReader = NewContractReader
	}

	reader, err := newReader(b.BridgeNodeURL, ethcommon.HexToAddress(b.BridgeSCAddr))
	if err != nil {
		return nil, err
	}

	return ResolveBridgeAddresses(ctx, reader, b.Converter, b.ChainID)
}
