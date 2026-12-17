package core

// SettledTxVerifier tells whether the bridge settled a batch with a given claim: the validators agreed,
// by a quorum of claims, on the txid the claim carries. It is the only check of the txid of an older
// batch, whose record the bridge API does not give.
type SettledTxVerifier interface {
	// VerifySettledTx reports whether a quorum of the validators claimed observedTxID for batch
	// batchID: isCancel false is the BatchExecutedClaim, whose txid is the tx that executed the batch;
	// isCancel true is the BatchExecutionFailedClaim, whose txid is the one of the BATCH tx b, not of
	// the cancel that settled it (the batch processors of the oracle build them so). An error means
	// the bridge could not be asked: the caller must not accept the tx then.
	VerifySettledTx(chainID string, batchID uint64, isCancel bool, observedTxID Hash) (bool, error)
}

// SettledRecordLookup reads the expected tx (with the record of the batch) the oracle stored for a
// batch it saw settle. The database of the oracle implements it; nil when the oracle has none.
type SettledRecordLookup interface {
	GetSettledExpectedTx(chainID string, batchID uint64) (*BridgeExpectedBitcoinTx, error)
}
