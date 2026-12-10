package cliregisterchain

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"

	bitcointx "github.com/Ethernal-Tech/apex-bridge/bitcoin"
	cardanotx "github.com/Ethernal-Tech/apex-bridge/cardano"
	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/contractbinding"
	"github.com/Ethernal-Tech/apex-bridge/eth"
	ethtxhelper "github.com/Ethernal-Tech/apex-bridge/eth/txhelper"
	solanatx "github.com/Ethernal-Tech/apex-bridge/solana"
	infracommon "github.com/Ethernal-Tech/cardano-infrastructure/common"
	"github.com/Ethernal-Tech/cardano-infrastructure/secrets"
	"github.com/Ethernal-Tech/cardano-infrastructure/wallet"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/spf13/cobra"
)

const (
	messageToSign   = "Hello world of apex-bridge:"
	defaultGasLimit = 5_242_880

	validatorDataDirFlag          = "validator-data-dir"
	validatorConfigFlag           = "validator-config"
	chainIDsConfigFlag            = "chain-ids-config"
	bridgeURLFlag                 = "bridge-url"
	bridgeSCAddrFlag              = "bridge-addr"
	chainIDFlag                   = "chain"
	chainTypeFlag                 = "type"
	initialTokenSupplyFlag        = "token-supply"
	initialWrappedTokenSupplyFlag = "wrapped-token-supply"

	validatorDataDirFlagDesc          = "(mandatory validator-config not specified) Path to bridge chain data directory when using local secrets manager" //nolint:lll
	validatorConfigFlagDesc           = "(mandatory validator-data not specified) Path to to bridge chain secrets manager config file"                    //nolint:lll
	chainIDsConfigFlagDesc            = "path to the chain IDs config file"
	chainIDFlagDesc                   = "chain ID (prime, vector, etc)"
	chainTypeFlagDesc                 = "chain type (0 is Cardano, 1 is EVM, 2 is Solana, 3 is Bitcoin)"
	bridgeURLFlagDesc                 = "bridge node url"
	bridgeSCAddrFlagDesc              = "bridge smart contract address"
	initialTokenSupplyFlagDesc        = "initial token supply for the chain"
	initialWrappedTokenSupplyFlagDesc = "initial wrapped token supply for the chain"
)

type registerChainParams struct {
	validatorDataDir          string
	validatorConfig           string
	bridgeURL                 string
	bridgeSCAddr              string
	chainID                   string
	chainType                 uint8
	initialTokenSupply        string
	initialWrappedTokenSupply string
	chainIDsConfig            string

	ethTxHelper ethtxhelper.IEthTxHelper
}

func (ip *registerChainParams) validateFlags() error {
	if ip.chainID == "" {
		return fmt.Errorf("--%s flag not specified", chainIDFlag)
	}

	ip.chainID = strings.ToLower(ip.chainID)

	if ip.chainIDsConfig == "" {
		return fmt.Errorf("--%s flag not specified", chainIDsConfigFlag)
	}

	if _, err := os.Stat(ip.chainIDsConfig); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("config file does not exist: %s", ip.chainIDsConfig)
		}

		return fmt.Errorf("failed to check config file: %s. err: %w", ip.chainIDsConfig, err)
	}

	// for known chain IDs, chainType is already known
	switch ip.chainID {
	case common.ChainIDStrPrime, common.ChainIDStrVector:
		ip.chainType = common.ChainTypeCardano
	case common.ChainIDStrNexus:
		ip.chainType = common.ChainTypeEVM
	case common.ChainIDStrBitcoin:
		ip.chainType = common.ChainTypeBitcoin
	}

	if !common.IsValidHTTPURL(ip.bridgeURL) {
		return fmt.Errorf("invalid bridge node url: %s", ip.bridgeURL)
	}

	if ip.validatorDataDir == "" && ip.validatorConfig == "" {
		return fmt.Errorf("specify at least one of: %s, %s", validatorDataDirFlag, validatorConfigFlag)
	}

	addrDecoded, err := common.DecodeHex(ip.bridgeSCAddr)
	if err != nil || len(addrDecoded) == 0 || len(addrDecoded) > 20 {
		return fmt.Errorf("invalid bridge smart contract address: %s", ip.bridgeSCAddr)
	}

	ethTxHelper, err := ethtxhelper.NewEThTxHelper(ethtxhelper.WithNodeURL(ip.bridgeURL))
	if err != nil {
		return fmt.Errorf("failed to connect to the bridge node: %w", err)
	}

	if err := validateSupplies(ip.initialTokenSupply, ip.initialWrappedTokenSupply); err != nil {
		return err
	}

	ip.ethTxHelper = ethTxHelper

	return nil
}

func (ip *registerChainParams) setFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(
		&ip.validatorDataDir,
		validatorDataDirFlag,
		"",
		validatorDataDirFlagDesc,
	)

	cmd.Flags().StringVar(
		&ip.validatorConfig,
		validatorConfigFlag,
		"",
		validatorConfigFlagDesc,
	)

	cmd.Flags().StringVar(
		&ip.initialTokenSupply,
		initialTokenSupplyFlag,
		"",
		initialTokenSupplyFlagDesc,
	)

	cmd.Flags().StringVar(
		&ip.initialWrappedTokenSupply,
		initialWrappedTokenSupplyFlag,
		"0",
		initialWrappedTokenSupplyFlagDesc,
	)

	cmd.Flags().StringVar(
		&ip.bridgeURL,
		bridgeURLFlag,
		"",
		bridgeURLFlagDesc,
	)

	cmd.Flags().StringVar(
		&ip.bridgeSCAddr,
		bridgeSCAddrFlag,
		"",
		bridgeSCAddrFlagDesc,
	)

	cmd.Flags().StringVar(
		&ip.chainID,
		chainIDFlag,
		"",
		chainIDFlagDesc,
	)

	cmd.Flags().Uint8Var(
		&ip.chainType,
		chainTypeFlag,
		0,
		chainTypeFlagDesc,
	)

	cmd.Flags().StringVar(
		&ip.chainIDsConfig,
		chainIDsConfigFlag,
		"",
		chainIDsConfigFlagDesc,
	)

	cmd.MarkFlagsMutuallyExclusive(validatorDataDirFlag, validatorConfigFlag)
}

func (ip *registerChainParams) Execute(outputter common.OutputFormatter) (common.ICommandResult, error) {
	var (
		validatorChainData              eth.ValidatorChainData
		signatureMultisig, signatureFee []byte
		ctx                             = context.Background()
	)

	secretsManager, err := common.GetSecretsManager(ip.validatorDataDir, ip.validatorConfig, true)
	if err != nil {
		return nil, fmt.Errorf("failed to create secrets manager: %w", err)
	}

	walletEth, err := ethtxhelper.NewEthTxWalletFromSecretManager(secretsManager)
	if err != nil {
		return nil, fmt.Errorf("failed to load blade wallet: %w", err)
	}

	messageHash, err := common.Keccak256(
		append([]byte(messageToSign), walletEth.GetAddress().Bytes()...))
	if err != nil {
		return nil, fmt.Errorf("failed to create message hash: %w", err)
	}

	chainIDsConfig, err := common.LoadChainIDsConfig(ip.chainIDsConfig, "")
	if err != nil {
		return nil, fmt.Errorf("failed to load chain IDs config: %w", err)
	}

	chainIDConverter := chainIDsConfig.ToChainIDConverter()

	switch ip.chainType {
	case common.ChainTypeCardano:
		walletCardano, err := cardanotx.LoadWallet(secretsManager, ip.chainID)
		if err != nil {
			return nil, fmt.Errorf("failed to load cardano wallet: %w", err)
		}

		validatorChainData.Key[0] = new(big.Int).SetBytes(walletCardano.MultiSig.VerificationKey)
		validatorChainData.Key[1] = new(big.Int).SetBytes(walletCardano.Fee.VerificationKey)
		validatorChainData.Key[2] = new(big.Int).SetBytes(walletCardano.MultiSig.StakeVerificationKey)
		validatorChainData.Key[3] = new(big.Int).SetBytes(walletCardano.Fee.StakeVerificationKey)

		signatureMultisig, err = signMessageByWallet(walletCardano.MultiSig, messageHash)
		if err != nil {
			return nil, fmt.Errorf("failed to create multisig signature: %w", err)
		}

		signatureFee, err = signMessageByWallet(walletCardano.Fee, messageHash)
		if err != nil {
			return nil, fmt.Errorf("failed to create fee signature: %w", err)
		}

	case common.ChainTypeEVM:
		privateKey, err := eth.GetBatcherEVMPrivateKey(secretsManager, ip.chainID)
		if err != nil {
			return nil, fmt.Errorf("failed to load eth wallet: %w", err)
		}

		bigInts := privateKey.PublicKey().ToBigInt()
		validatorChainData.Key[0] = bigInts[0]
		validatorChainData.Key[1] = bigInts[1]
		validatorChainData.Key[2] = bigInts[2]
		validatorChainData.Key[3] = bigInts[3]

		sign, err := privateKey.Sign(messageHash, eth.BN256Domain)
		if err != nil {
			return nil, fmt.Errorf("failed to create signature: %w", err)
		}

		signatureMultisig, err = sign.Marshal()
		if err != nil {
			return nil, fmt.Errorf("failed to create serialized signature: %w", err)
		}
	case common.ChainTypeSolana:
		privateKey, err := solanatx.LoadBatcherSolanaPrivateKey(secretsManager, ip.chainID)
		if err != nil {
			return nil, fmt.Errorf("failed to load solana wallet: %w", err)
		}

		// Solana uses Ed25519: only key[0] holds the 32-byte public key as uint256.
		// The contract's isSolanaSignatureValid uses validatorChainData.key[0] only.
		pubKeyBytes := privateKey.PublicKey().Bytes()
		validatorChainData.Key[0] = new(big.Int).SetBytes(pubKeyBytes)
		validatorChainData.Key[1] = big.NewInt(0)
		validatorChainData.Key[2] = big.NewInt(0)
		validatorChainData.Key[3] = big.NewInt(0)

		sign, err := privateKey.Sign(messageHash)
		if err != nil {
			return nil, fmt.Errorf("failed to create signature: %w", err)
		}

		// Ed25519 signature is 64 bytes; Solana validation does not use keyFeeSignature.
		signatureMultisig = sign[:]
		signatureFee = nil
	case common.ChainTypeBitcoin:
		if !chainIDConverter.IsBitcoinChainID(ip.chainID) {
			return nil, fmt.Errorf("chain %s is not a bitcoin chain in the chain IDs config", ip.chainID)
		}

		validatorChainData, signatureMultisig, signatureFee, err = bitcoinChainData(
			secretsManager, ip.chainID, messageHash)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("chain type does not exist: %d", ip.chainType)
	}

	initialTokenSupply, _ := new(big.Int).SetString(ip.initialTokenSupply, 0)
	initialWrappedTokenSupply, _ := new(big.Int).SetString(ip.initialWrappedTokenSupply, 0)

	// create and send register chain tx
	transaction, err := infracommon.ExecuteWithRetry(ctx, func(ctx context.Context) (*types.Transaction, error) {
		contract, err := contractbinding.NewBridgeContract(
			common.HexToAddress(ip.bridgeSCAddr), ip.ethTxHelper.GetClient())
		if err != nil {
			return nil, fmt.Errorf("failed to connect to bridge smart contract: %w", err)
		}

		return ip.ethTxHelper.SendTx(
			ctx,
			walletEth,
			bind.TransactOpts{
				GasLimit: defaultGasLimit,
			},
			func(txOpts *bind.TransactOpts) (*types.Transaction, error) {
				return contract.RegisterChainGovernance(
					txOpts,
					chainIDConverter.ToChainIDNum(ip.chainID),
					ip.chainType,
					initialTokenSupply,
					initialWrappedTokenSupply,
					validatorChainData,
					signatureMultisig,
					signatureFee)
			})
	})
	if err != nil {
		return nil, err
	}

	_, _ = outputter.Write([]byte(fmt.Sprintf("transaction has been submitted: %s", transaction.Hash())))
	outputter.WriteOutput()

	receipt, err := ip.ethTxHelper.WaitForReceipt(ctx, transaction.Hash().String())
	if err != nil {
		return nil, err
	} else if receipt.Status != types.ReceiptStatusSuccessful {
		return nil, fmt.Errorf("transaction receipt status is unsuccessful, receipt: %+v", receipt)
	}

	return &CmdResult{
		chainID:   ip.chainID,
		blockHash: receipt.BlockHash.String(),
	}, nil
}

func signMessageByWallet(w *wallet.Wallet, msg []byte) ([]byte, error) {
	return wallet.SignMessage(w.SigningKey, w.VerificationKey, msg)
}

// bitcoinChainData loads the batcher wallet of the bitcoin chain and returns the chain data and
// the two proofs of possession for the contract. Key[0] is the x-only multisig (payment) key and
// Key[1] the x-only fee key, Key[2] and Key[3] are unused. Each proof is a BIP340 signature over
// TaggedHash("Skyline/BTC/PoP", messageHash), which is what the bitcoin precompile checks for
// Registration._validateSignatures (messageHash is the same 32 bytes as for Cardano).
func bitcoinChainData(
	secretsManager secrets.SecretsManager, chainID string, messageHash []byte,
) (data eth.ValidatorChainData, signature, signatureFee []byte, err error) {
	btcWallet, err := bitcointx.LoadBatcherBitcoinWallet(secretsManager, chainID)
	if err != nil {
		return data, nil, nil, fmt.Errorf("failed to load bitcoin wallet: %w", err)
	}

	multisigKey, feeKey := btcWallet.MultiSig.PublicKey(), btcWallet.Fee.PublicKey()

	data.Key[0] = new(big.Int).SetBytes(multisigKey.Bytes())
	data.Key[1] = new(big.Int).SetBytes(feeKey.Bytes())
	data.Key[2] = big.NewInt(0)
	data.Key[3] = big.NewInt(0)

	signature, err = btcWallet.MultiSig.SignPoP(messageHash)
	if err != nil {
		return data, nil, nil, fmt.Errorf("failed to create multisig signature: %w", err)
	}

	signatureFee, err = btcWallet.Fee.SignPoP(messageHash)
	if err != nil {
		return data, nil, nil, fmt.Errorf("failed to create fee signature: %w", err)
	}

	return data, signature, signatureFee, nil
}

// validateSupplies checks the initial supplies. The token supply is checked as before (it is
// parsed, any sign passes); the wrapped token supply must not be negative, a rule that applies to
// every chain type.
func validateSupplies(tokenSupply, wrappedTokenSupply string) error {
	if _, ok := new(big.Int).SetString(tokenSupply, 0); !ok {
		return errors.New("invalid initial token supply")
	}

	if v, ok := new(big.Int).SetString(wrappedTokenSupply, 0); !ok || v.Sign() < 0 {
		return errors.New("invalid initial wrapped token supply")
	}

	return nil
}
