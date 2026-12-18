package controllers

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"

	apiCore "github.com/Ethernal-Tech/apex-bridge/api/core"
	apiUtils "github.com/Ethernal-Tech/apex-bridge/api/utils"
	"github.com/Ethernal-Tech/apex-bridge/common"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/api/model/response"
	"github.com/hashicorp/go-hclog"
)

type BridgingAddressControllerImpl struct {
	bridgingAddressesCoordinator common.BridgingAddressesCoordinator
	bridgingAddressManager       common.BridgingAddressesManager
	chainIDConverter             common.ChainIDConverter
	oracleConfig                 *oCore.AppConfig
	logger                       hclog.Logger
}

var _ apiCore.APIController = (*BridgingAddressControllerImpl)(nil)

func NewBridgingAddressController(
	bridgingAddressesCoordinator common.BridgingAddressesCoordinator,
	bridgingAddressManager common.BridgingAddressesManager,
	chainIDConverter common.ChainIDConverter,
	oracleConfig *oCore.AppConfig,
	logger hclog.Logger,
) *BridgingAddressControllerImpl {
	return &BridgingAddressControllerImpl{
		bridgingAddressesCoordinator: bridgingAddressesCoordinator,
		bridgingAddressManager:       bridgingAddressManager,
		chainIDConverter:             chainIDConverter,
		oracleConfig:                 oracleConfig,
		logger:                       logger,
	}
}

func (*BridgingAddressControllerImpl) GetPathPrefix() string {
	return "BridgingAddress"
}

func (c *BridgingAddressControllerImpl) GetEndpoints() []*apiCore.APIEndpoint {
	return []*apiCore.APIEndpoint{
		{Path: "GetAddressToBridgeTo", Method: http.MethodGet, Handler: c.getBridgingAddressToBridgeTo, APIKeyAuth: true},
		{Path: "GetAllAddresses", Method: http.MethodGet, Handler: c.getAllBridgingAddresses, APIKeyAuth: true},
	}
}

func (c *BridgingAddressControllerImpl) getBridgingAddressToBridgeTo(w http.ResponseWriter, r *http.Request) {
	queryValues := r.URL.Query()
	c.logger.Debug("getBridgingAddress request", "query values", queryValues, "url", r.URL)

	chainIDArr, exists := queryValues["chainId"]
	if !exists || len(chainIDArr) == 0 {
		apiUtils.WriteErrorResponse(
			w, r, http.StatusBadRequest,
			errors.New("chainId missing from query"), c.logger)

		return
	}

	containsNativeTokensArr, exists := queryValues["containsNativeTokens"]
	if !exists || len(containsNativeTokensArr) == 0 {
		apiUtils.WriteErrorResponse(
			w, r, http.StatusBadRequest,
			errors.New("containsNativeTokens missing from query"), c.logger)

		return
	}

	containsNativeTokens, err := strconv.ParseBool(containsNativeTokensArr[0])
	if err != nil {
		apiUtils.WriteErrorResponse(
			w, r, http.StatusBadRequest,
			fmt.Errorf("invalid containsNativeTokens value: %w", err), c.logger)

		return
	}

	chainIDStr := chainIDArr[0]
	chainID := c.chainIDConverter.ToChainIDNum(chainIDStr)

	var bridgingAddress common.AddressAndAmount

	if c.chainIDConverter.IsBitcoinChainID(chainIDStr) {
		// a Bitcoin chain has one bridging address, the bech32m one of the validators' bridge script
		bridgingAddress, err = c.getBitcoinBridgingAddress(chainID)
	} else {
		bridgingAddress, err = c.bridgingAddressesCoordinator.GetAddressToBridgeTo(chainID, containsNativeTokens)
	}

	if err != nil {
		apiUtils.WriteErrorResponse(
			w, r, http.StatusBadRequest,
			fmt.Errorf("get address from bridging address coordinator: %w", err), c.logger)

		return
	}

	apiUtils.WriteResponse(w, r, http.StatusOK, response.NewBridgingAddressResponse(
		chainIDStr, bridgingAddress), c.logger)
}

func (c *BridgingAddressControllerImpl) getBitcoinBridgingAddress(
	chainID common.ChainIDNum,
) (common.AddressAndAmount, error) {
	addresses := c.bridgingAddressManager.GetAllPaymentAddresses(chainID)
	if len(addresses) == 0 {
		return common.AddressAndAmount{}, errors.New("no bridging address for the bitcoin chain")
	}

	return common.AddressAndAmount{Address: addresses[0], AddressIndex: 0}, nil
}

func (c *BridgingAddressControllerImpl) getAllBridgingAddresses(w http.ResponseWriter, r *http.Request) {
	queryValues := r.URL.Query()
	c.logger.Debug("getAllBridgingAddresses request", "query values", queryValues, "url", r.URL)

	chainIDArr, exists := queryValues["chainId"]
	if !exists || len(chainIDArr) == 0 {
		apiUtils.WriteErrorResponse(
			w, r, http.StatusBadRequest,
			errors.New("chainId missing from query"), c.logger)

		return
	}

	chainIDStr := chainIDArr[0]
	chainID := c.chainIDConverter.ToChainIDNum(chainIDStr)

	var bridgingAddresses []string

	switch {
	case c.chainIDConverter.IsCardanoChainID(chainIDStr):
		bridgingAddresses = c.bridgingAddressManager.GetAllPaymentAddresses(chainID)
	case c.chainIDConverter.IsBitcoinChainID(chainIDStr):
		bridgingAddresses = c.bridgingAddressManager.GetAllPaymentAddresses(chainID)
	case c.chainIDConverter.IsEVMChainID(chainIDStr):
		if cfg, ok := c.oracleConfig.EthChains[chainIDStr]; ok {
			bridgingAddresses = []string{cfg.BridgingAddresses.BridgingAddress}
		}
	case c.chainIDConverter.IsSolanaChainID(chainIDStr):
		if cfg, ok := c.oracleConfig.SolanaChains[chainIDStr]; ok {
			bridgingAddresses = []string{cfg.TrackedProgram}
		}
	}

	apiUtils.WriteResponse(w, r, http.StatusOK, response.NewAllBridgingAddressesResponse(
		bridgingAddresses), c.logger)
}
