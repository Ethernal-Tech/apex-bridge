package clibitcoin

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	btccommon "github.com/Ethernal-Tech/bitcoin-infrastructure/common"
	btcwallet "github.com/Ethernal-Tech/bitcoin-infrastructure/wallet"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	ethcommon "github.com/ethereum/go-ethereum/common"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/contractbinding"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	ethtxhelper "github.com/Ethernal-Tech/apex-bridge/eth/txhelper"
)

// RegisteredChain is what Blade holds about a registered chain.
type RegisteredChain struct {
	ChainType       uint8
	AddressMultisig string
	AddressFeePayer string
}

// ChainReader reads a chain from Blade. The contract implements it; tests use a fake.
type ChainReader interface {
	// ValidatorsChainData returns the keys the validators registered for the chain.
	ValidatorsChainData(ctx context.Context, chainID uint8) ([]eth.ValidatorChainData, error)
	// RegisteredChain returns the registered chain, false when the chain is not registered.
	RegisteredChain(ctx context.Context, chainID uint8) (RegisteredChain, bool, error)
}

type contractReader struct {
	contract *contractbinding.BridgeContract
}

// NewContractReader reads the Bridge contract on Blade.
func NewContractReader(bridgeURL string, bridgeAddr ethcommon.Address) (ChainReader, error) {
	txHelper, err := ethtxhelper.NewEThTxHelper(ethtxhelper.WithNodeURL(bridgeURL))
	if err != nil {
		return nil, err
	}

	contract, err := contractbinding.NewBridgeContract(bridgeAddr, txHelper.GetClient())
	if err != nil {
		return nil, err
	}

	return &contractReader{contract: contract}, nil
}

func (r *contractReader) ValidatorsChainData(ctx context.Context, chainID uint8) ([]eth.ValidatorChainData, error) {
	return r.contract.GetValidatorsChainData(&bind.CallOpts{Context: ctx}, chainID)
}

func (r *contractReader) RegisteredChain(ctx context.Context, chainID uint8) (RegisteredChain, bool, error) {
	chains, err := r.contract.GetAllRegisteredChains(&bind.CallOpts{Context: ctx})
	if err != nil {
		return RegisteredChain{}, false, err
	}

	for _, c := range chains {
		if c.Id == chainID {
			return RegisteredChain{
				ChainType: c.ChainType, AddressMultisig: c.AddressMultisig, AddressFeePayer: c.AddressFeePayer,
			}, true, nil
		}
	}

	return RegisteredChain{}, false, nil
}

// BridgeAddresses are the addresses of a Bitcoin chain derived from the validator keys on Blade,
// next to the ones registered there.
type BridgeAddresses struct {
	ChainID    string
	Network    btccommon.Network
	Validators int
	Threshold  int
	// Bridge and Fee are derived with bitcointx.DeriveBridgeScripts, the code the batcher uses.
	Bridge string
	Fee    string
	// RegisteredBridge and RegisteredFee are the addresses stored on Blade (set-additional-data);
	// empty when not set yet.
	RegisteredBridge string
	RegisteredFee    string
}

// ResolveBridgeAddresses derives the bridging and the fee address of a Bitcoin chain from the
// keys the validators registered, and reads the addresses stored on Blade.
func ResolveBridgeAddresses(
	ctx context.Context, reader ChainReader, converter *common.ChainIDConverter, chainID string,
) (*BridgeAddresses, error) {
	if !converter.IsBitcoinChainID(chainID) {
		return nil, fmt.Errorf("chain %q is not a bitcoin chain in the chain IDs config", chainID)
	}

	network, ok := converter.BitcoinNetworks[chainID]
	if !ok {
		return nil, fmt.Errorf("no bitcoin network for chain %q in the chain IDs config", chainID)
	}

	chainNum := converter.ToChainIDNum(chainID)

	registered, found, err := reader.RegisteredChain(ctx, chainNum)
	if err != nil {
		return nil, fmt.Errorf("read registered chain: %w", err)
	}

	if !found {
		return nil, fmt.Errorf("chain %s is not registered on Blade", chainID)
	}

	if registered.ChainType != common.ChainTypeBitcoin {
		return nil, fmt.Errorf("chain %s is registered on Blade with chain type %d, not bitcoin (%d)",
			chainID, registered.ChainType, common.ChainTypeBitcoin)
	}

	validators, err := reader.ValidatorsChainData(ctx, chainNum)
	if err != nil {
		return nil, fmt.Errorf("read validators chain data: %w", err)
	}

	scripts, err := bitcointx.DeriveBridgeScripts(validators)
	if err != nil {
		return nil, err
	}

	bridge, fee, err := scripts.Addresses(network)
	if err != nil {
		return nil, err
	}

	return &BridgeAddresses{
		ChainID:          chainID,
		Network:          network,
		Validators:       len(validators),
		Threshold:        btcwallet.Threshold(len(validators)),
		Bridge:           bridge,
		Fee:              fee,
		RegisteredBridge: registered.AddressMultisig,
		RegisteredFee:    registered.AddressFeePayer,
	}, nil
}

// RequireConsistent returns an error when an address stored on Blade is set and differs from the
// derived one. An address that is not set yet is fine: it is what set-additional-data fills in.
func (a *BridgeAddresses) RequireConsistent() error {
	var errs []error

	if a.RegisteredBridge != "" && !a.SameAddress(a.RegisteredBridge, a.Bridge) {
		errs = append(errs, fmt.Errorf("bridging address on Blade is %s but the validator keys give %s",
			a.RegisteredBridge, a.Bridge))
	}

	if a.RegisteredFee != "" && !a.SameAddress(a.RegisteredFee, a.Fee) {
		errs = append(errs, fmt.Errorf("fee address on Blade is %s but the validator keys give %s",
			a.RegisteredFee, a.Fee))
	}

	return errors.Join(errs...)
}

// SameAddress compares two addresses by the script they pay to, so that the case of a bech32
// address does not matter. An address that does not decode on the network is never the same.
func (a *BridgeAddresses) SameAddress(x, y string) bool {
	sx, err := btcwallet.PkScriptFromAddress(x, a.Network)
	if err != nil {
		return false
	}

	sy, err := btcwallet.PkScriptFromAddress(y, a.Network)

	return err == nil && bytes.Equal(sx, sy)
}
