package aprond

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/aprond/internal/embeds"
)

// Error codes (PROTOCOL.md §1.1). Extensions return them in an *Error to
// refuse a request, a command, or a message. They are package apron's.
const (
	CodeParseError     = apron.CodeParseError
	CodeInvalidRequest = apron.CodeInvalidRequest
	// CodeUnsupported is a method or scheme the server does not offer.
	CodeUnsupported = apron.CodeUnsupported
	// CodeInvalidParams is a request that names something that does not
	// exist, or whose params are malformed.
	CodeInvalidParams = apron.CodeInvalidParams
	CodeInternalError = apron.CodeInternalError
	// CodeDenied is a request the sender may not make.
	CodeDenied = apron.CodeDenied
	// CodeRetryAfter is a request refused for now; Data carries
	// retry_after, in seconds (see RetryAfter).
	CodeRetryAfter = apron.CodeRetryAfter
	// CodeTooLarge is a request over a size limit.
	CodeTooLarge = apron.CodeTooLarge
)

// The errors of each code, for errors.Is, package apron's (apron.ErrDenied
// and the others): errors.Is(err, aprond.ErrDenied) for an error that is,
// or wraps, an error/denied, whatever its message.
var (
	ErrUnsupported   = apron.ErrUnsupported
	ErrInvalidParams = apron.ErrInvalidParams
	ErrInternalError = apron.ErrInternalError
	ErrDenied        = apron.ErrDenied
	ErrRetryAfter    = apron.ErrRetryAfter
	ErrTooLarge      = apron.ErrTooLarge
)

// Error is a protocol error reply (PROTOCOL.md §1.1): package apron's, so
// that code written for either package refuses requests the same way. An
// extension needs nothing of package apron to use it: it refuses with the
// constructors below, or an Error with one of the Code constants.
//
//	type Error struct {
//		Code    int    // one of the Code constants
//		Message string // shown to people as is
//		Data    any    // details for clients, such as retry_after, or nil
//	}
//
// Message says what happened, or what to do, in a sentence. An extension
// returns an *Error from a command, method, or filter to refuse it with
// its code; any other error is logged, and the client told only of an
// internal error.
type Error = apron.Error

// Denied is a CodeDenied error with message: the sender may not do this.
func Denied(message string) *Error { return apron.Denied(message) }

// InvalidParams is a CodeInvalidParams error with message: the request
// names something that does not exist, or its params are malformed.
func InvalidParams(message string) *Error { return apron.InvalidParams(message) }

// Unsupported is a CodeUnsupported error with message: the server does not
// offer this.
func Unsupported(message string) *Error { return apron.Unsupported(message) }

// RetryAfter is a CodeRetryAfter error with message that asks the client to
// wait, in Data's retry_after: whole seconds, rounded up, and at least one.
func RetryAfter(message string, wait time.Duration) *Error { return apron.RetryAfter(message, wait) }

// TooLarge is a CodeTooLarge error with message: the request is over a
// size limit.
func TooLarge(message string) *Error { return apron.TooLarge(message) }

// embedObject is an embed object as the server edits one (embeds.Object).
type embedObject = embeds.Object

// decodeEmbed reads an embed object, nil for a value that is no object.
func decodeEmbed(raw jsontext.Value) embedObject { return embeds.DecodeObject(raw) }

// cloneBody is a copy of b that shares nothing with it.
func cloneBody(b apron.Body) apron.Body {
	b.Mentions = slices.Clone(b.Mentions)
	if b.Embeds != nil {
		embeds := make([]jsontext.Value, len(b.Embeds))
		for i, embed := range b.Embeds {
			embeds[i] = slices.Clone(embed)
		}
		b.Embeds = embeds
	}
	b.Unknown = slices.Clone(b.Unknown)
	return b
}

// soleUpload is the one embed of body, when it has one and it is an
// upload, as /avatar, /emoji add, and /server avatar take.
func soleUpload(body *apron.Body) (embedObject, bool) {
	if len(body.Embeds) != 1 {
		return nil, false
	}
	embed := decodeEmbed(body.Embeds[0])
	return embed, embed.Text("kind") == "upload"
}

// embedOf reads the embed_id and kind of an embed object, "" for either
// that is not a string.
func embedOf(raw jsontext.Value) embedRef {
	embed := decodeEmbed(raw)
	return embedRef{EmbedID: embed.Text("embed_id"), Kind: embed.Text("kind")}
}

// embedRef is what the server reads of an embed object in a snapshot.
type embedRef struct {
	EmbedID string
	Kind    string
}

func invalidParams(format string, args ...any) *Error {
	return &Error{Code: CodeInvalidParams, Message: fmt.Sprintf(format, args...)}
}

// paramError is the error of a server.Decoder, which is an *Error whenever it is not nil, as an *Error:
// nil stays a nil *Error.
func paramError(err error) *Error {
	if err == nil {
		return nil
	}
	if e, ok := errors.AsType[*Error](err); ok {
		return e
	}
	return internalError()
}

// Whether a param read with parseString or a server.Decoder may be left out.
const (
	required = server.Required
	optional = server.Optional
)

// parseString reads one string param, for a request that reads only it;
// one that reads more reads them with a server.Decoder.
func parseString(params server.Fields, name string, p server.Requirement) (string, *Error) {
	d := params.Decoder()
	value := d.String(name, p)
	return value, paramError(d.Err())
}

// validID reports whether id can be a room_id or user_id (§2.4): one that is
// not empty and has no whitespace or control characters.
func validID(id string) bool { return apron.ValidID(id) }

// extObject is an ext object (§4.12) keyed by extension name, each value
// kept as the JSON it arrived as, so a merge or a store keeps it byte for
// byte, numbers beyond 2^53 included.
type extObject = apron.Ext

// mergeExt merges a write's ext into the kept one, one level deep (§4.12):
// each key the write carries replaces the kept value, a key whose value is
// empty is removed, and keys the write leaves out stay. null is an ordinary
// value, and an empty write changes nothing. The result is a new object, or
// nil when no key is left; kept is not modified.
func mergeExt(kept, write extObject) extObject { return apron.MergeExt(kept, write) }

// serverExtKeys are the ext keys (§4.13) that only the server writes, on
// the users, messages, and rooms it sets them on: remote (ext:remote),
// which says where a remote user, or a link's copy, is from (link.go).
// clientExt drops them from every request's write, an Actor's included:
// the server stamps a link's remote itself, from what the request named
// (remoteOf).
var serverExtKeys = []string{remote.Key}

// clientExt is the ext that a request writes (§4.13), without the keys that
// only the server writes (serverExtKeys). They are dropped, not refused: a
// request's write of one is ignored, as ext:remote's recipe has the server
// ignore remote in requests, so the key keeps the value the server set. A
// client that saves back the ext it was sent, which clients need not parse
// (§4.13), still saves. A write that carries none of them is returned as
// is, and one that does is copied: the request's own is still read as it
// arrived (remoteOf). What an extension writes in the server, as with
// Draft.SetExt, is no request's, and is not filtered.
func clientExt(write extObject) extObject {
	for _, key := range serverExtKeys {
		if _, ok := write[key]; ok {
			filtered := maps.Clone(write)
			for _, key := range serverExtKeys {
				delete(filtered, key)
			}
			return filtered
		}
	}
	return write
}

// encodedSize is the size of a value encoded as JSON.
func encodedSize(value any) int {
	return len(encodeJSON(value))
}
