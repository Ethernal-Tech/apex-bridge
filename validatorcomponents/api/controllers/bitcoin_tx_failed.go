package controllers

import (
	"errors"
	"fmt"

	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/api/utils"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
	"github.com/btcsuite/btcd/wire/v2"
)

// BitcoinConflictSource tells what the validator knows about the inputs of a deposit that is not in
// the confirmed view and about the transactions that spend them.
type BitcoinConflictSource interface {
	// DepositInputs returns the outpoints the deposit spends; empty when the validator has never
	// seen the deposit (a transaction that was replaced before the validator saw it).
	DepositInputs(txid indexer.Hash) ([]indexer.Outpoint, error)
	// ConfirmedSpender returns the transaction of the confirmed view (at the chain's confirmation
	// depth) that spends the outpoint; nil when no confirmed transaction does.
	ConfirmedSpender(outpoint indexer.Outpoint) (*indexer.Tx, error)
}

// BitcoinChainAPI is what the API reads of one Bitcoin chain.
type BitcoinChainAPI struct {
	// DB is the confirmed view of the chain's indexer.
	DB indexer.StorageHandler
	// BridgeScripts are the pkScripts of the bridging addresses of the chain.
	BridgeScripts [][]byte
	// Conflicts is optional. Without it the API cannot tell whether a deposit the bridge does not
	// know and the indexer has not confirmed failed, and answers 501 (never false): nothing in the stores of this
	// process records the inputs of an unconfirmed deposit, nor a confirmed spend of them that does not
	// touch the bridge. Follow-up: AD-1310 (a production conflict source).
	Conflicts BitcoinConflictSource
}

// ErrBitcoinFailureDetectionUnavailable is returned for a Bitcoin deposit that is neither known to the
// bridge nor confirmed when the chain has no conflict source: whether it failed cannot be told.
var ErrBitcoinFailureDetectionUnavailable = errors.New(
	"bitcoin failure detection not available yet (AD-1310)")

// hasBitcoinTxFailed is the Bitcoin "tx failed" rule (the ttl of the other chains is not used):
//
//   - the deposit is known to the oracle (it has a bridging request state) or is in the confirmed
//     view of the indexer: not failed;
//   - the deposit is not seen: pending, so not failed, however long ago it was sent (with a conflict
//     source; see above);
//   - failed when any input of the deposit is spent by a confirmed transaction other than the
//     deposit that is not a valid bridging replacement, so the deposit can never confirm. This needs
//     a conflict source; without one the answer is ErrBitcoinFailureDetectionUnavailable, never false;
//   - an input spent by a confirmed transaction that has a bridge output and a valid SKY payload is a
//     full-RBF replacement of the deposit that bridges anyway: not failed. The request then lives
//     under the txid of the replacement, and the link from the old txid to it needs the oracle's
//     state, which does not exist yet, so the old txid is reported as not failed and nothing is linked.
func (c *OracleStateControllerImpl) hasBitcoinTxFailed(chainID, txHash string) (bool, error) {
	chain, ok := c.bitcoinChains[chainID]
	if !ok || chain == nil || chain.DB == nil {
		return false, fmt.Errorf("couldn't find indexer db")
	}

	txid, err := utils.ParseBitcoinTxID(txHash)
	if err != nil {
		return false, err
	}

	state, err := c.bridgingRequestStateManager.Get(chainID, txid[:])
	if err != nil {
		return false, fmt.Errorf("failed to get bridging request state. err: %w", err)
	}

	if state != nil {
		return false, nil
	}

	confirmed, err := chain.DB.GetTx(txid)

	switch {
	case err == nil && confirmed != nil:
		return false, nil
	case err != nil && !errors.Is(err, indexer.ErrNotFound):
		return false, fmt.Errorf("couldn't fetch indexer tx. err: %w", err)
	}

	return chain.anyInputConflicted(txid)
}

// anyInputConflicted reports whether the deposit can never confirm: one of its inputs is spent by a
// confirmed transaction that is neither the deposit nor a valid bridging replacement (a bridge output
// with a valid SKY note). One such input is enough, as a transaction cannot confirm once any input is
// spent elsewhere. Without a conflict source the question cannot be answered.
func (b *BitcoinChainAPI) anyInputConflicted(txid indexer.Hash) (bool, error) {
	if b.Conflicts == nil {
		return false, ErrBitcoinFailureDetectionUnavailable
	}

	inputs, err := b.Conflicts.DepositInputs(txid)
	if err != nil {
		return false, fmt.Errorf("couldn't fetch the deposit inputs. err: %w", err)
	}

	for _, input := range inputs {
		spender, err := b.Conflicts.ConfirmedSpender(input)
		if err != nil {
			return false, fmt.Errorf("couldn't fetch the spender of %s. err: %w", input, err)
		}

		// an unspent input, or a spend that is not confirmed yet, does not conflict (yet)
		if spender == nil || spender.TxID == txid {
			continue
		}

		if !b.bridgesWithNote(spender) {
			return true, nil
		}
	}

	return false, nil
}

// bridgesWithNote reports whether tx pays a bridge address with a valid SKY note.
func (b *BitcoinChainAPI) bridgesWithNote(tx *indexer.Tx) bool {
	msg := wire.NewMsgTx(wire.TxVersion)

	for _, in := range tx.Inputs {
		hash := in.TxID
		msg.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&hash, in.Vout), nil, nil))
	}

	for _, out := range tx.Outputs {
		msg.AddTxOut(wire.NewTxOut(out.Value, out.PkScript))
	}

	_, err := sendtx.ParseDeposit(msg, b.BridgeScripts, nil)

	return err == nil
}
