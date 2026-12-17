package core

// SettledTxVerifier tells whether the bridge settled a batch with a given tx: the validators agreed,
// by a quorum of claims, that this very tx executed (or failed) the batch. It is the only check of
// the txid of an older batch, whose record the bridge API does not give.
type SettledTxVerifier interface {
	// VerifySettledTx reports whether a quorum of the validators claimed txID as the execution of
	// batch batchID (isCancel false: BatchExecutedClaim) or as its failure (isCancel true:
	// BatchExecutionFailedClaim). An error means the bridge could not be asked: the caller must not
	// accept the tx then.
	VerifySettledTx(chainID string, batchID uint64, isCancel bool, txID Hash) (bool, error)
}
