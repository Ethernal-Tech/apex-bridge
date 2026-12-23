package ethcontracts

import (
	"context"
	"fmt"
	"time"

	ethtxhelper "github.com/Ethernal-Tech/apex-bridge/eth/txhelper"
	infracommon "github.com/Ethernal-Tech/cardano-infrastructure/common"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

const (
	defaultNumRetries      = 10
	defaultRetriesWaitTime = time.Second * 4
)

type IEthContractUtils interface {
	DeployWithProxy(
		ctx context.Context,
		artifact *Artifact,
		proxyArtifact *Artifact,
		constructorArgs []any,
		initParams ...interface{},
	) (ethtxhelper.TxDeployInfo, ethtxhelper.TxDeployInfo, error)
	Upgrade(
		ctx context.Context,
		artifact *Artifact,
		proxyAddr ethcommon.Address,
		initializationData []byte,
	) (*types.Transaction, ethtxhelper.TxDeployInfo, error)
	ExecuteMethod(
		ctx context.Context,
		artifact *Artifact,
		address ethcommon.Address,
		method string,
		args ...interface{},
	) (*types.Transaction, error)
}

type ethContractUtils struct {
	txHelper           ethtxhelper.IEthTxHelper
	wallet             ethtxhelper.IEthTxWallet
	gasLimitMultipiler float64
	deployGasLimit     uint64
	numRetries         int
	retriesWaitTime    time.Duration
}

// NewEthContractUtils creates contract utils. A zero deployGasLimit estimates the gas of every deployment
// and multiplies it by gasLimitMultiplies; contract sizes differ too much between chains for one fixed limit.
func NewEthContractUtils(
	txHelper ethtxhelper.IEthTxHelper, wallet ethtxhelper.IEthTxWallet, gasLimitMultiplies float64,
	deployGasLimit uint64,
) IEthContractUtils {
	return &ethContractUtils{
		txHelper:           txHelper,
		wallet:             wallet,
		gasLimitMultipiler: gasLimitMultiplies,
		deployGasLimit:     deployGasLimit,
		numRetries:         defaultNumRetries,
		retriesWaitTime:    defaultRetriesWaitTime,
	}
}

// DeployWithProxy deploys the implementation with constructorArgs, then a proxy that calls
// initialize(initParams...) on it.
func (ecu *ethContractUtils) DeployWithProxy(
	ctx context.Context,
	artifact *Artifact,
	proxyArtifact *Artifact,
	constructorArgs []any,
	initParams ...interface{},
) (proxyTx ethtxhelper.TxDeployInfo, tx ethtxhelper.TxDeployInfo, err error) {
	tx, err = ecu.deploy(ctx, artifact, constructorArgs...)
	if err != nil {
		return proxyTx, tx, err
	}

	initializationData, err := artifact.Abi.Pack("initialize", initParams...)
	if err != nil {
		return proxyTx, tx, err
	}

	// the proxy constructor calls initialize on the implementation, so its gas can be estimated
	// only once the implementation is on chain
	if ecu.deployGasLimit == 0 {
		if err := ecu.waitForImplementation(ctx, tx.Hash); err != nil {
			return proxyTx, tx, err
		}
	}

	proxyTx, err = ecu.deploy(ctx, proxyArtifact, tx.Address, initializationData)

	return proxyTx, tx, err
}

func (ecu *ethContractUtils) Upgrade(
	ctx context.Context,
	artifact *Artifact,
	proxyAddr ethcommon.Address,
	initializationData []byte,
) (*types.Transaction, ethtxhelper.TxDeployInfo, error) {
	txInfo, err := ecu.deploy(ctx, artifact)
	if err != nil {
		return nil, txInfo, err
	}

	method, args := "upgradeTo", []any{txInfo.Address}
	if _, exists := artifact.Abi.Methods["upgradeTo"]; !exists || len(initializationData) > 0 {
		method, args = "upgradeToAndCall", []any{txInfo.Address, initializationData}
	}

	// the upgrade checks the new implementation, so its gas can be estimated only once it is on chain
	if ecu.deployGasLimit == 0 {
		if err := ecu.waitForImplementation(ctx, txInfo.Hash); err != nil {
			return nil, txInfo, err
		}
	}

	boundContract := bind.NewBoundContract(
		proxyAddr, *artifact.Abi, ecu.txHelper.GetClient(), ecu.txHelper.GetClient(), ecu.txHelper.GetClient())

	tx, err := infracommon.ExecuteWithRetry(ctx, func(ctx context.Context) (*types.Transaction, error) {
		gasLimit := ecu.deployGasLimit

		if gasLimit == 0 {
			estimatedGas, _, err := ecu.txHelper.EstimateGas(
				ctx, ecu.wallet.GetAddress(), proxyAddr, nil, ecu.gasLimitMultipiler, artifact.Abi, method, args...)
			if err != nil {
				return nil, err
			}

			gasLimit = estimatedGas
		}

		return ecu.txHelper.SendTx(ctx, ecu.wallet, bind.TransactOpts{GasLimit: gasLimit},
			func(opts *bind.TransactOpts) (*types.Transaction, error) {
				return boundContract.Transact(opts, method, args...)
			})
	}, infracommon.WithRetryCount(ecu.numRetries), infracommon.WithRetryWaitTime(ecu.retriesWaitTime))
	if err != nil {
		return nil, txInfo, err
	}

	return tx, txInfo, nil
}

func (ecu *ethContractUtils) ExecuteMethod(
	ctx context.Context,
	artifact *Artifact,
	address ethcommon.Address,
	method string,
	args ...interface{},
) (*types.Transaction, error) {
	return infracommon.ExecuteWithRetry(ctx, func(ctx context.Context) (*types.Transaction, error) {
		boundContract := bind.NewBoundContract(
			address, *artifact.Abi, ecu.txHelper.GetClient(), ecu.txHelper.GetClient(), ecu.txHelper.GetClient())

		estimatedGas, _, err := ecu.txHelper.EstimateGas(
			ctx, ecu.wallet.GetAddress(), address, nil, ecu.gasLimitMultipiler, artifact.Abi, method, args...)
		if err != nil {
			return nil, err
		}

		return ecu.txHelper.SendTx(ctx, ecu.wallet, bind.TransactOpts{},
			func(opts *bind.TransactOpts) (*types.Transaction, error) {
				opts.GasLimit = estimatedGas

				return boundContract.Transact(opts, method, args...)
			})
	}, infracommon.WithRetryCount(ecu.numRetries), infracommon.WithRetryWaitTime(ecu.retriesWaitTime))
}

func (ecu *ethContractUtils) deploy(
	ctx context.Context, artifact *Artifact, params ...any,
) (ethtxhelper.TxDeployInfo, error) {
	return infracommon.ExecuteWithRetry(ctx, func(ctx context.Context) (ethtxhelper.TxDeployInfo, error) {
		gasLimit := ecu.deployGasLimit

		if gasLimit == 0 {
			constructorArgs, err := artifact.Abi.Pack("", params...)
			if err != nil {
				return ethtxhelper.TxDeployInfo{}, fmt.Errorf("failed to pack constructor arguments: %w", err)
			}

			estimatedGas, err := ecu.txHelper.GetClient().EstimateGas(ctx, ethereum.CallMsg{
				From: ecu.wallet.GetAddress(),
				Data: append(append([]byte{}, artifact.Bytecode...), constructorArgs...),
			})
			if err != nil {
				return ethtxhelper.TxDeployInfo{}, fmt.Errorf("failed to estimate deployment gas: %w", err)
			}

			gasLimit = uint64(float64(estimatedGas) * ecu.gasLimitMultipiler)
		}

		return ecu.txHelper.Deploy(
			ctx, ecu.wallet, bind.TransactOpts{GasLimit: gasLimit}, *artifact.Abi, artifact.Bytecode, params...)
	}, infracommon.WithRetryCount(ecu.numRetries), infracommon.WithRetryWaitTime(ecu.retriesWaitTime))
}

func (ecu *ethContractUtils) waitForImplementation(ctx context.Context, txHash string) error {
	receipt, err := ecu.txHelper.WaitForReceipt(ctx, txHash)
	if err != nil {
		return fmt.Errorf("failed to wait for implementation %s: %w", txHash, err)
	}

	if receipt.Status != types.ReceiptStatusSuccessful {
		return fmt.Errorf("implementation deployment %s failed", txHash)
	}

	return nil
}
