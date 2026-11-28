// Package testhook lets package aprontest make requests that are on no
// connection, and see what their handlers send, and read what a Server
// keeps for deduplication, and see what package sharecheck catches,
// without package apron/server exporting what only tests need. Package apron/server sets its functions as it is
// initialized; it cannot import aprontest, nor aprontest its internals, so
// the requests are passed as any.
package testhook

import (
	"encoding/json/jsontext"
	"sync/atomic"
)

// Recorder gets what is sent to a request made by NewRequest.
type Recorder interface {
	// Record is called once, with the request's reply: sent is the value
	// the handler gave Reply.Send, raw the result object
	// as it would be written, or err the error reply, and then the frames
	// sent after it.
	Record(sent any, raw jsontext.Value, err error, then [][]byte)
}

var (
	// NewRequest returns a *server.Request of method, whose params are
	// params, an object, on no connection: what is sent to it goes to rec.
	NewRequest func(method string, params jsontext.Value, rec Recorder) (any, error)
	// RecorderOf returns the Recorder of a *server.Request made by
	// NewRequest, or nil.
	RecorderOf func(r any) Recorder
	// InitReply makes *reply, a *server.Reply[T] of any T, the Reply of the
	// *server.Request r, with what Send does for r's method and T, as the
	// Server makes a handler's.
	InitReply func(reply, r any)
	// DedupUsage reports what the *server.Server server keeps for
	// deduplication: of how many users, how many requests, and what they
	// cost.
	DedupUsage func(server any) (users, requests, bytes int)
	// SharedChanged, if set, gets what package sharecheck would panic
	// with, for a test that changes a shared value on purpose.
	SharedChanged func(msg string)
	// SharecheckPaused, while set, turns package sharecheck's checks off
	// in a test binary, for a test that measures allocations as a program
	// makes them (package internal/allocs).
	SharecheckPaused atomic.Bool
)
