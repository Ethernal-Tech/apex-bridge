package controllers

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/Ethernal-Tech/apex-bridge/validatorcomponents/api/utils"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/indexer"
	"github.com/Ethernal-Tech/bitcoin-infrastructure/sendtx"
	"github.com/btcsuite/btcd/wire/v2"
)

// BitcoinDeposit is an unconfirmed deposit and what the confirmed view has against it.
type BitcoinDeposit struct {
	Tx *indexer.Tx
	// Spenders are the other transactions of the confirmed view (at the chain's confirmation depth)
	// that spend an input of the deposit.
	Spenders []*indexer.Tx
}

// BitcoinConflictSource tells what the validator knows about a deposit that is not in the confirmed
// view.
type BitcoinConflictSource interface {
	// Deposit returns nil when the validator has never seen the deposit (a transaction that was
	// replaced before the validator was asked about it, or that does not pay the bridge).
	Deposit(txid indexer.Hash) (*BitcoinDeposit, error)
}

// BitcoinChainAPI is what the API reads of one Bitcoin chain.
type BitcoinChainAPI struct {
	// DB is the confirmed view of the chain's indexer.
	DB indexer.StorageHandler
	// BridgeScripts are the pkScripts of the bridging addresses of the chain.
	BridgeScripts [][]byte
	// Conflicts is optional. Without it the API cannot tell whether a deposit the bridge does not
	// know and the indexer has not confirmed failed, and answers 501 (never false).
	Conflicts BitcoinConflictSource
}

// ErrBitcoinFailureDetectionUnavailable is returned for a Bitcoin deposit that is neither known to the
// bridge nor confirmed when the chain has no conflict source or the source cannot answer now: whether
// the deposit failed cannot be told.
var ErrBitcoinFailureDetectionUnavailable = errors.New("bitcoin failure detection is not available")

// hasBitcoinTxFailed is the Bitcoin "tx failed" rule (the ttl of the other chains is not used):
//
//   - the deposit is known to the oracle (it has a bridging request state) or is in the confirmed
//     view of the indexer: not failed;
//   - the deposit is not seen, or nothing confirmed spends its inputs: pending, so not failed, however
//     long ago it was sent;
//   - failed when any input of the deposit is spent by a confirmed transaction other than the
//     deposit that is not a valid bridging replacement, so the deposit can never confirm;
//   - an input spent by a confirmed transaction that has a bridge output and a valid SKY note is a
//     full-RBF replacement of the deposit that bridges anyway: not failed. The request then lives
//     under the txid of the replacement, which is returned when it carries the same note.
//
// The last three need a conflict source; without one the answer is
// ErrBitcoinFailureDetectionUnavailable, never false.
func (c *OracleStateControllerImpl) hasBitcoinTxFailed(
	chainID, txHash string,
) (failed bool, replacedBy string, err error) {
	chain, ok := c.bitcoinChains[chainID]
	if !ok || chain == nil || chain.DB == nil {
		return false, "", fmt.Errorf("couldn't find indexer db")
	}

	txid, err := utils.ParseBitcoinTxID(txHash)
	if err != nil {
		return false, "", err
	}

	state, err := c.bridgingRequestStateManager.Get(chainID, txid[:])
	if err != nil {
		return false, "", fmt.Errorf("failed to get bridging request state. err: %w", err)
	}

	if state != nil {
		return false, "", nil
	}

	confirmed, err := chain.DB.GetTx(txid)

	switch {
	case err == nil && confirmed != nil:
		return false, "", nil
	case err != nil && !errors.Is(err, indexer.ErrNotFound):
		return false, "", fmt.Errorf("couldn't fetch indexer tx. err: %w", err)
	}

	return chain.conflict(txid)
}

// conflict reports whether the deposit can never confirm: one of its inputs is spent by a confirmed
// transaction that is neither the deposit nor a valid bridging replacement (a bridge output with a
// valid SKY note). One such input is enough, as a transaction cannot confirm once any input is spent
// elsewhere. replacedBy is the txid of a replacement with the note of the deposit.
func (b *BitcoinChainAPI) conflict(txid indexer.Hash) (failed bool, replacedBy string, err error) {
	if b.Conflicts == nil {
		return false, "", ErrBitcoinFailureDetectionUnavailable
	}

	deposit, err := b.Conflicts.Deposit(txid)
	if err != nil {
		return false, "", fmt.Errorf("couldn't fetch the deposit. err: %w", err)
	}

	if deposit == nil {
		return false, "", nil
	}

	for _, spender := range deposit.Spenders {
		if spender.TxID == txid {
			continue
		}

		if !b.bridgesWithNote(spender) {
			return true, "", nil
		}

		if note := notePayload(deposit.Tx); note != nil && bytes.Equal(note, notePayload(spender)) {
			replacedBy = spender.TxID.String()
		}
	}

	return false, replacedBy, nil
}

// notePayload returns the payload of the SKY note of tx, nil when it has none.
func notePayload(tx *indexer.Tx) []byte {
	for _, out := range tx.Outputs {
		if !sendtx.IsNoteCandidate(out.PkScript) {
			continue
		}

		if payload, err := sendtx.ExtractNotePayload(out.PkScript); err == nil {
			return payload
		}
	}

	return nil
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
