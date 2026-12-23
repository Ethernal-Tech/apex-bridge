package controllers

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"

	apiCore "github.com/Ethernal-Tech/apex-bridge/api/core"
	apiUtils "github.com/Ethernal-Tech/apex-bridge/api/utils"
	"github.com/Ethernal-Tech/apex-bridge/common"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	processorSol "github.com/Ethernal-Tech/apex-bridge/oracle_solana/processor/txs_processor"
	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/api/model/response"
	utils "github.com/Ethernal-Tech/apex-bridge/validatorcomponents/api/utils"
	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/core"
	vcUtils "github.com/Ethernal-Tech/apex-bridge/validatorcomponents/utils"
	eventTrackerStore "github.com/Ethernal-Tech/blockchain-event-tracker/store"
	"github.com/Ethernal-Tech/cardano-infrastructure/indexer"
	cardanowallet "github.com/Ethernal-Tech/cardano-infrastructure/wallet"
	solanaTrackerStore "github.com/Ethernal-Tech/solana-infrastructure/tracker/store"
	"github.com/hashicorp/go-hclog"
)

type OracleStateControllerImpl struct {
	appConfig                   *core.AppConfig
	bridgingRequestStateManager core.BridgingRequestStateManager
	cardanoIndexerDBs           map[string]indexer.Database
	ethIndexerDBs               map[string]eventTrackerStore.EventTrackerStore
	solanaIndexerDBs            map[string]solanaTrackerStore.StorageHandler
	bitcoinChains               map[string]*BitcoinChainAPI
	adressesMap                 map[string][]string
	logger                      hclog.Logger
}

var _ apiCore.APIController = (*OracleStateControllerImpl)(nil)

func NewOracleStateController(
	appConfig *core.AppConfig,
	bridgingRequestStateManager core.BridgingRequestStateManager,
	cardanoIndexerDBs map[string]indexer.Database,
	ethIndexerDBs map[string]eventTrackerStore.EventTrackerStore,
	solanaIndexerDBs map[string]solanaTrackerStore.StorageHandler,
	bitcoinChains map[string]*BitcoinChainAPI,
	adressesMap map[string][]string,
	logger hclog.Logger,
) *OracleStateControllerImpl {
	return &OracleStateControllerImpl{
		appConfig:                   appConfig,
		bridgingRequestStateManager: bridgingRequestStateManager,
		cardanoIndexerDBs:           cardanoIndexerDBs,
		ethIndexerDBs:               ethIndexerDBs,
		solanaIndexerDBs:            solanaIndexerDBs,
		bitcoinChains:               bitcoinChains,
		adressesMap:                 adressesMap,
		logger:                      logger,
	}
}

func (*OracleStateControllerImpl) GetPathPrefix() string {
	return "OracleState"
}

func (c *OracleStateControllerImpl) GetEndpoints() []*apiCore.APIEndpoint {
	return []*apiCore.APIEndpoint{
		{Path: "Get", Method: http.MethodGet, Handler: c.getState, APIKeyAuth: true},
		{Path: "GetHasTxFailed", Method: http.MethodGet, Handler: c.getHasTxFailed, APIKeyAuth: true},
	}
}

// @Summary Get unspent transaction outputs of bridging addresses on specific chain
// @Description Returns all unspent transaction outputs of bridging addresses for the given chain ID. Each UTXO includes the address it belongs to, along with amount and other relevant data.
// @Tags OracleState
// @Produce json
// @Param chainId query string true "Chain ID"
// @Success 200 {object} response.OracleStateResponse "OK - Returns Oracle state."
// @Failure 400 {object} response.ErrorResponse "Bad Request – chainId is missing from the query or invalid, or the transaction outputs could not be retrieved."
// @Failure 401 {object} response.ErrorResponse "Unauthorized – API key missing or invalid."
// @Security ApiKeyAuth
// @Router /OracleState/Get [get]
func (c *OracleStateControllerImpl) getState(w http.ResponseWriter, r *http.Request) {
	queryValues := r.URL.Query()

	chainIDArr, exists := queryValues["chainId"]
	if !exists || len(chainIDArr) == 0 {
		apiUtils.WriteErrorResponse(
			w, r, http.StatusBadRequest,
			errors.New("chainId missing from query"), c.logger)

		return
	}

	chainID := chainIDArr[0]

	db, existsDB := c.cardanoIndexerDBs[chainID]
	addresses, existsAddrs := c.adressesMap[chainID]

	if !existsDB || !existsAddrs {
		apiUtils.WriteErrorResponse(
			w, r, http.StatusBadRequest,
			fmt.Errorf("invalid chainID: %s", chainID), c.logger)

		return
	}

	latestBlockPoint, err := db.GetLatestBlockPoint()
	if err != nil {
		apiUtils.WriteErrorResponse(
			w, r, http.StatusBadRequest,
			fmt.Errorf("get latest point: %w", err), c.logger)

		return
	}

	addressesUtxos := make([][]*indexer.TxInputOutput, len(addresses))
	count := 0

	for i, addr := range addresses {
		utxos, err := db.GetAllTxOutputs(addr, true)
		if err != nil {
			apiUtils.WriteErrorResponse(
				w, r, http.StatusBadRequest,
				fmt.Errorf("get all tx outputs: %w", err), c.logger)

			return
		}

		addressesUtxos[i] = utxos
		count += len(utxos)
	}

	outputUtxos := make([]oCore.CardanoChainConfigUtxo, 0, count)

	for _, utxos := range addressesUtxos {
		for _, inp := range utxos {
			utxo := oCore.CardanoChainConfigUtxo{
				Hash:    inp.Input.Hash,
				Index:   inp.Input.Index,
				Address: inp.Output.Address,
				Amount:  inp.Output.Amount,
				Slot:    inp.Output.Slot,
				Tokens:  make([]cardanowallet.TokenAmount, 0, len(inp.Output.Tokens)),
			}
			for _, token := range inp.Output.Tokens {
				utxo.Tokens = append(utxo.Tokens, cardanowallet.TokenAmount{
					Token: cardanowallet.Token{
						PolicyID: token.PolicyID,
						Name:     token.Name,
					},
					Amount: token.Amount,
				})
			}

			outputUtxos = append(outputUtxos, utxo)
		}
	}

	apiUtils.WriteResponse(w, r, http.StatusOK, response.NewOracleStateResponse(
		chainID, outputUtxos, latestBlockPoint.BlockSlot, latestBlockPoint.BlockHash), c.logger)
}

// @Summary Get transaction failure status
// @Description Returns whether the transaction failed. On Cardano, EVM and Solana a transaction is considered failed if it is not found on Oracle and if its TTL has expired. On Bitcoin the ttl is ignored: a deposit is failed when a confirmed transaction that is not a valid bridging replacement spent one of its inputs. A deposit that is known to the bridge, confirmed, still waiting or never seen is not failed. Neither is one replaced by a confirmed transaction that pays the bridge with a valid SKY note; replacedBy is the hash of that transaction when it carries the same request. A deposit that was replaced before this endpoint was first asked about it is reported as not failed.
// @Tags OracleState
// @Produce json
// @Param chainId query string true "Source chain ID"
// @Param txHash query string true "Source transaction hash"
// @Param ttl query string true "Transaction TTL"
// @Success 200 {object} response.HasTxFailedResponse "OK - Returns transaction failure status."
// @Failure 400 {object} response.ErrorResponse "Bad Request – One or more query parameters are missing or invalid, or the transaction could not be retrieved."
// @Failure 401 {object} response.ErrorResponse "Unauthorized – API key missing or invalid."
// @Failure 501 {object} response.ErrorResponse "Not Implemented – Bitcoin failure detection is not available now for a transaction that is neither known to the bridge nor confirmed."
// @Security ApiKeyAuth
// @Router /OracleState/GetHasTxFailed [get]
func (c *OracleStateControllerImpl) getHasTxFailed(w http.ResponseWriter, r *http.Request) {
	queryValues := r.URL.Query()

	chainIDArr, exists := queryValues["chainId"]
	if !exists || len(chainIDArr) == 0 {
		apiUtils.WriteErrorResponse(
			w, r, http.StatusBadRequest,
			errors.New("chainId missing from query"), c.logger)

		return
	}

	chainID := chainIDArr[0]

	txHashArr, exists := queryValues["txHash"]
	if !exists || len(txHashArr) == 0 {
		apiUtils.WriteErrorResponse(
			w, r, http.StatusBadRequest,
			errors.New("txHash missing from query"), c.logger)

		return
	}

	txHash := strings.TrimPrefix(txHashArr[0], "0x")

	ttlArr, exists := queryValues["ttl"]
	if !exists || len(ttlArr) == 0 {
		apiUtils.WriteErrorResponse(
			w, r, http.StatusBadRequest,
			errors.New("ttl missing from query"), c.logger)

		return
	}

	ttl, ok := new(big.Int).SetString(ttlArr[0], 10)
	if !ok {
		apiUtils.WriteErrorResponse(
			w, r, http.StatusBadRequest,
			errors.New("ttl invalid"), c.logger)

		return
	}

	hasFailed, replacedBy, err := c.hasTxFailed(chainID, txHash, ttl)
	if errors.Is(err, ErrBitcoinFailureDetectionUnavailable) {
		apiUtils.WriteErrorResponse(w, r, http.StatusNotImplemented, err, c.logger)

		return
	}

	if err != nil {
		apiUtils.WriteErrorResponse(
			w, r, http.StatusBadRequest,
			fmt.Errorf("hasTxFailed err: %w", err), c.logger)

		return
	}

	apiUtils.WriteResponse(w, r, http.StatusOK, response.HasTxFailedResponse{
		Failed: hasFailed, ReplacedBy: replacedBy,
	}, c.logger)
}

func (c *OracleStateControllerImpl) hasTxFailed(
	chainID string, txHash string, ttl *big.Int,
) (failed bool, replacedBy string, err error) {
	cardanoConfig, ethConfig, solanaConfig, bitcoinConfig := vcUtils.GetChainConfig(c.appConfig, chainID)
	if cardanoConfig == nil && ethConfig == nil && solanaConfig == nil && bitcoinConfig == nil {
		return true, "", fmt.Errorf("invalid chainID: %s", chainID)
	}

	if bitcoinConfig != nil {
		// the ttl is not used: a Bitcoin deposit has no expiry, it is failed only by a confirmed conflict
		return c.hasBitcoinTxFailed(chainID, txHash)
	}

	findTxFunc := c.findCardanoTx
	passedTTLFunc := c.passedCardanoTTL

	if ethConfig != nil {
		findTxFunc = c.findEthTx
		passedTTLFunc = c.passedEthTTL
	}

	if solanaConfig != nil {
		findTxFunc = c.findSolanaTx
		passedTTLFunc = c.passedSolanaTTL
	}

	var foundTx, passedTTL bool

	foundTx, err = findTxFunc(chainID, txHash)
	if err != nil {
		c.logger.Error("Failed to find tx with error", err)
	}

	if !foundTx {
		passedTTL, err = passedTTLFunc(chainID, ttl)
		if err != nil {
			c.logger.Warn("Failed to check TTL with error", err)
		}
	}

	return !foundTx && passedTTL, "", nil
}

func (c *OracleStateControllerImpl) passedEthTTL(chainID string, ttl *big.Int) (bool, error) {
	db, existsDB := c.ethIndexerDBs[chainID]
	if !existsDB {
		return false, fmt.Errorf("couldn't find indexer db")
	}

	block, err := db.GetLastProcessedBlock()
	if err != nil {
		return false, fmt.Errorf("couldn't fetch indexer latest block point. err: %w", err)
	}

	return new(big.Int).SetUint64(block).Cmp(ttl) == 1, nil
}

func (c *OracleStateControllerImpl) findEthTx(chainID string, txHash string) (bool, error) {
	state, err := c.findBridgingRequestState(chainID, txHash)
	if err != nil {
		return false, fmt.Errorf("failed to find bridging request state. err: %w", err)
	}

	return state != nil, nil
}

func (c *OracleStateControllerImpl) findSolanaTx(chainID string, txHash string) (bool, error) {
	db, existsDB := c.solanaIndexerDBs[chainID]
	if !existsDB {
		return false, fmt.Errorf("couldn't find indexer db")
	}

	unprocessed, err := db.GetAllUnprocessedTransactions()
	if err != nil {
		return false, fmt.Errorf("couldn't fetch indexer txs: %w", err)
	}

	sig, err := utils.ParseSolanaTxHash(txHash)
	if err != nil {
		return false, err
	}

	for _, s := range unprocessed {
		if s.TxSignature.Equals(sig) {
			return true, nil
		}
	}

	state, err := c.bridgingRequestStateManager.Get(chainID, sig[:])
	if err != nil {
		return false, fmt.Errorf("failed to get bridging request state. err: %w", err)
	}

	return state != nil, nil
}

func (c *OracleStateControllerImpl) passedSolanaTTL(chainID string, ttl *big.Int) (bool, error) {
	db, existsDB := c.solanaIndexerDBs[chainID]
	if !existsDB {
		return false, fmt.Errorf("couldn't find indexer db")
	}

	blockNumber, err := db.GetLatestFinalizedBlockNumber()
	if err != nil {
		return false, fmt.Errorf("couldn't fetch indexer latest block point. err: %w", err)
	}

	ttlWithInsurance := new(big.Int).Add(ttl, big.NewInt(processorSol.TTLInsuranceOffset))

	return new(big.Int).SetUint64(blockNumber).Cmp(ttlWithInsurance) == 1, nil
}

func (c *OracleStateControllerImpl) passedCardanoTTL(chainID string, ttl *big.Int) (bool, error) {
	db, existsDB := c.cardanoIndexerDBs[chainID]
	if !existsDB {
		return false, fmt.Errorf("couldn't find indexer db")
	}

	block, err := db.GetLatestBlockPoint()
	if err != nil {
		return false, fmt.Errorf("couldn't fetch indexer latest block point. err: %w", err)
	}

	return new(big.Int).SetUint64(block.BlockSlot).Cmp(ttl) == 1, nil
}

func (c *OracleStateControllerImpl) findCardanoTx(chainID string, txHash string) (bool, error) {
	db, existsDB := c.cardanoIndexerDBs[chainID]
	if !existsDB {
		return false, fmt.Errorf("couldn't find indexer db")
	}

	indexerTxs, err := db.GetUnprocessedConfirmedTxs(0)
	if err != nil {
		return false, fmt.Errorf("couldn't fetch indexer txs. err: %w", err)
	}

	for _, tx := range indexerTxs {
		hashStr := hex.EncodeToString(tx.Hash[:])
		if txHash == hashStr {
			return true, nil
		}
	}

	state, err := c.findBridgingRequestState(chainID, txHash)
	if err != nil {
		return false, fmt.Errorf("failed to find bridging request state. err: %w", err)
	}

	return state != nil, nil
}

func (c *OracleStateControllerImpl) findBridgingRequestState(
	chainID string, txHash string,
) (*common.BridgingRequestState, error) {
	hashBytes, err := hex.DecodeString(txHash)
	if err != nil {
		return nil, fmt.Errorf("failed to decode txHash string. err: %w", err)
	}

	if len(hashBytes) != common.HashSize {
		return nil, fmt.Errorf("txHash invalid length. len: %d", len(hashBytes))
	}

	state, err := c.bridgingRequestStateManager.Get(chainID, hashBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to get bridging request state. err: %w", err)
	}

	return state, nil
}
