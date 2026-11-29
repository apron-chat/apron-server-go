package server

import (
	"errors"

	"github.com/apron-chat/apron-server-go/apron"
)

// internalError is what a client is told about an error that is not an
// *Error: nothing, as its text may be about the server's internals.
func internalError() *apron.Error {
	return &apron.Error{Code: apron.CodeInternalError, Message: "Internal server error"}
}

// asError returns err as an *apron.Error, or nil and false when it is not
// one.
func asError(err error) (*apron.Error, bool) {
	if e, ok := errors.AsType[*apron.Error](err); ok && e != nil {
		return e, true
	}
	return nil, false
}
