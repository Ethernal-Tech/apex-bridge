package successtxprocessors

import (
	"fmt"
	"math/big"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	btcutils "github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/utils"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
	"github.com/hashicorp/go-hclog"
)

var _ core.BitcoinTxSuccessProcessor = (*HotWalletIncrementProcessor)(nil)

type HotWalletIncrementProcessor struct {
	logger hclog.Logger
}

func NewBitcoinHotWalletIncrementProcessor(logger hclog.Logger) *HotWalletIncrementProcessor {
	return &HotWalletIncrementProcessor{
		logger: logger.Named("bitcoin_hot_wallet_increment_processor"),
	}
}

func (*HotWalletIncrementProcessor) GetType() common.BridgingTxType {
	return common.TxTypeHotWalletFund
}

func (p *HotWalletIncrementProcessor) PreValidate(tx *core.BitcoinTx, appConfig *oCore.AppConfig) error {
	if err := p.validate(tx, appConfig); err != nil {
		return fmt.Errorf("validation failed for tx: %v, err: %w", tx, err)
	}

	return nil
}

func (p *HotWalletIncrementProcessor) ValidateAndAddClaim(
	claims *oCore.BridgeClaims, tx *core.BitcoinTx, appConfig *oCore.AppConfig,
) error {
	p.logger.Debug("Validating relevant tx", "txHash", common.BitcoinTxHashBytesToString(tx.TxID[:]))

	if err := p.validate(tx, appConfig); err != nil {
		return fmt.Errorf("validation failed for tx: %v, err: %w", tx, err)
	}

	claims.HotWalletIncrementClaims = append(claims.HotWalletIncrementClaims, oCore.HotWalletIncrementClaim{
		ChainId:       appConfig.ChainIDConverter.ToChainIDNum(tx.OriginChainID),
		Amount:        tx.Value,
		AmountWrapped: big.NewInt(0),
		TxHash:        tx.TxID[:],
	})

	p.logger.Info("Added HotWalletIncrementClaim",
		"chain", tx.OriginChainID, "Amount", tx.Value, "Increment", true)

	return nil
}

func (*HotWalletIncrementProcessor) validate(tx *core.BitcoinTx, appConfig *oCore.AppConfig) error {
	if appConfig.BitcoinChains[tx.OriginChainID] == nil {
		return fmt.Errorf("origin chain not registered: %v", tx.OriginChainID)
	}

	if len(tx.Metadata) != 0 {
		return fmt.Errorf("metadata should be empty")
	}

	if tx.Value == nil || tx.Value.Sign() <= 0 {
		return fmt.Errorf("tx value is zero or not set")
	}

	// dust deposits are not worth a claim: a fund is at least the configured minimum
	minSats, err := btcutils.MinHotWalletIncrementSats(appConfig.BitcoinChains[tx.OriginChainID])
	if err != nil {
		return err
	}

	minWei, err := common.SatsToWei(minSats)
	if err != nil {
		return err
	}

	if tx.Value.Cmp(minWei) < 0 {
		return fmt.Errorf("tx value %v is below the minimum hot wallet increment %v", tx.Value, minWei)
	}

	return nil
}
