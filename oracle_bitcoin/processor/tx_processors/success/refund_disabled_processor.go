package successtxprocessors

import (
	"fmt"

	"github.com/Ethernal-Tech/apex-bridge/common"
	"github.com/Ethernal-Tech/apex-bridge/oracle_bitcoin/core"
	oCore "github.com/Ethernal-Tech/apex-bridge/oracle_common/core"
)

var _ core.BitcoinTxSuccessRefundProcessor = (*RefundDisabledProcessorImpl)(nil)

type RefundDisabledProcessorImpl struct{}

func NewRefundDisabledProcessor() *RefundDisabledProcessorImpl {
	return &RefundDisabledProcessorImpl{}
}

func (*RefundDisabledProcessorImpl) GetType() common.BridgingTxType {
	return common.TxTypeRefundRequest
}

func (*RefundDisabledProcessorImpl) PreValidate(tx *core.BitcoinTx, appConfig *oCore.AppConfig) error {
	return nil
}

func (*RefundDisabledProcessorImpl) HandleBridgingProcessorPreValidate(
	tx *core.BitcoinTx, appConfig *oCore.AppConfig) error {
	return nil
}

func (*RefundDisabledProcessorImpl) HandleBridgingProcessorError(
	claims *oCore.BridgeClaims, tx *core.BitcoinTx, appConfig *oCore.AppConfig,
	err error, errContext string,
) error {
	return fmt.Errorf("%s. tx: %v, err: %w", errContext, tx, err)
}

func (*RefundDisabledProcessorImpl) ValidateAndAddClaim(
	claims *oCore.BridgeClaims, tx *core.BitcoinTx, appConfig *oCore.AppConfig,
) error {
	return fmt.Errorf("refund is not enabled")
}
