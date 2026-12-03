package server

import (
	"encoding/json/jsontext"
	"slices"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/internal/core"
)

// Keeping outcomes past a restart. The Server keeps each user's latest
// outcomes in memory (§1.2), which a restart forgets. A backend that
// keeps some of them in its own store, such as those of another server's
// requests, which it resends after either end restarts, reads them with
// Result, as the handler answered, and answers a resend with Replay,
// which a request of the same Fingerprint is.

// Fingerprint identifies what the request asks for, its method and its
// params, however they are written: two requests of the same Fingerprint
// are the same operation, as the deduplication of §1.2 compares them.
func (r *Request) Fingerprint() [32]byte {
	return core.Fingerprint(r.Method, r.params)
}

// Result is the result the request was answered with, encoded as it was
// sent, once it was answered with one, and not with an error: what Replay
// answers a resend with, a copy.
func (r *Request) Result() (jsontext.Value, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.replied || r.outcome.err != nil || r.outcome.result == nil {
		return nil, false
	}
	return slices.Clone(r.outcome.result), true
}

// Replay answers the request with result, one that Result gave of an
// earlier request of the same Fingerprint, which the backend kept: the
// request is a resend, which it answers so without running it again. It is
// the request's outcome for deduplication, as a reply is. It returns
// ErrReplied when the request has its reply.
func (r *Request) Replay(result jsontext.Value) error {
	if !result.IsValid() || result.Kind() != '{' {
		return apron.InvalidParams("a replayed result is a JSON object")
	}
	return r.send(func() any { return result }, func() (any, error) { return result, nil }, nil, nil)
}
