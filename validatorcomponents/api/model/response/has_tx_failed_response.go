package response

type HasTxFailedResponse struct {
	// true if the transaction failed, false otherwise
	Failed bool `json:"failed"`
	// Bitcoin only: hash of the confirmed transaction that replaced this one and carries the same bridging
	// request, which is tracked under that hash
	ReplacedBy string `json:"replacedBy,omitempty"`
} // @name HasTxFailedResponse
