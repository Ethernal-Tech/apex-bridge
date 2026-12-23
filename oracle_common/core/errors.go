package core

import "errors"

// ErrTransientValidation marks a validation that could not finish, for example because a
// destination chain RPC did not respond. The tx is neither refunded nor marked invalid; it stays
// unprocessed and is validated again on a later tick.
var ErrTransientValidation = errors.New("transient validation error")
