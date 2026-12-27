// Package authn is the boundary between the server and its sign-in schemes
// (PROTOCOL.md §3.2): passkeys, email, and external sign-in. A scheme proves
// who a connection is, on the connection or on a page of its own; the
// server owns everything that follows from that: accounts and their
// identities, bearer tokens, email proposals (§4.11), the allowlist, and
// roles.
//
// A Scheme sees an auth request as a copy (Request), never the server's
// state, and runs outside the server's lock. It answers with a Result:
//   - a *Reply, which authenticates nothing, such as a WebAuthn challenge;
//   - an *Approve, which presents a proposal's temporary token, which the
//     server checks;
//   - a *SignIn, which signs in to the account of a subject it proved; or
//   - an *Add, which adds a subject it proved to the connection's account.
//
// A scheme proves only subjects: the server names the identity with the
// scheme's own Name, so no scheme can prove another's identities, and it
// normalizes what a Proof requests for an account (its name, user_id, and
// roles) as it does a client's.
//
// Lock order: the server calls Proof.Commit holding its own lock, so
// Commit may take the scheme's locks, and the scheme must never call the
// server (Conn, Core) while holding a lock that Commit takes.
package authn

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

// Identity is an account's identity of one scheme: who someone is, in the
// scheme's terms. An account has at most one identity of each scheme, and
// an identity at most one account.
type Identity struct {
	// Scheme is the auth scheme that proves it, such as "email".
	Scheme string
	// Subject names the identity within its scheme: an address, a
	// passkey's user handle, or an external provider's subject.
	Subject string
}

// String writes the identity as scheme:subject.
func (i Identity) String() string { return i.Scheme + ":" + i.Subject }

// Account is the account a connection is signed in as, as a scheme sees it:
// a copy.
type Account struct {
	UserID string
	Name   string
	// Guest is a connection signed in as a guest, which no identity proves.
	Guest bool
	// Identities are the account's subjects, by scheme.
	Identities map[string]string
}

// Scheme proves identities for one auth scheme.
type Scheme interface {
	// Name is the scheme, as auth requests and the server frame name it,
	// and as its identities' Scheme.
	Name() string
	// Label names the scheme's identities in refusals, such as "email
	// address".
	Label() string
	// Auth answers an auth request of the scheme. A refusal is an *Error.
	Auth(ctx context.Context, r *Request) (Result, error)
}

// Binder is a Scheme that uses the server outside its auth requests, such
// as for its sign-in pages. The server binds it once, as it adds
// the scheme, before any request.
type Binder interface {
	Bind(core Core)
}

// Restorer is a Scheme that keeps data with the identities it proves, such
// as passkey credentials: the server stores what Proof.Commit returns with
// the account, and hands it back once the server's schemes are all added,
// before any request.
type Restorer interface {
	Restore(subject string, record jsontext.Value) error
}

// Router is a Scheme that serves HTTP routes, such as a sign-in page.
type Router interface {
	Routes(mux *http.ServeMux)
}

// Request is one auth request, as a scheme sees it.
type Request struct {
	// Params are the request's params: a copy.
	Params map[string]jsontext.Value
	// Name and UserID are what the request asks for a new account, as the
	// server keeps them: the name normalized, and the user_id one that
	// could be a user_id, or empty.
	Name, UserID string
	// Account is who the connection is signed in as; nil when it is not.
	Account *Account
	// Origin is the connection's Origin header; BaseURL the base of the
	// URLs it gets, such as https://chat.example; ClientKey its client
	// address, for rate limits.
	Origin, BaseURL, ClientKey string
	Now                        time.Time
	// State is the scheme's state for the connection, such as a pending
	// WebAuthn ceremony, which the connection's sign-in to another account
	// clears. Only the connection's own requests use it, one at a time.
	State *State
	// Conn is the server's side of the request's connection.
	Conn Conn
	// Invitation is the invitation the request presents, on a connection
	// that is not signed in, as the server checked it: valid and unused. A
	// scheme may make a new account with it (SignIn.Invitation) where it
	// otherwise needs one to add to, such as a passkey registration. Nil
	// when the request presents none.
	Invitation *Invitation
	// SignUp is the server's sign-up policy, which a scheme consults where
	// it would make a new account without an invitation.
	SignUp SignUp
}

// SignUp is the server's sign-up policy (PROTOCOL.md §3.2), as a scheme
// sees it: whether anyone may make an account without an invitation, and
// why not.
type SignUp struct {
	// Open reports that anyone may, as where anyone may sign in as a
	// guest. A scheme may then make a new account without an invitation
	// where it otherwise needs a guest's to add to, such as a passkey
	// registration on a connection that is not signed in (SignIn.Create):
	// signing in as a guest first would add a round trip, and no
	// protection. Where it is not open, an identity that names someone,
	// such as an email address, may still make an account, which the
	// server decides (Conn.CanProve, Core.Admits).
	Open bool
	// Refusal says why a new account needs an invitation where sign-up is
	// not open, for a scheme to refuse one in, asked only as it refuses
	// one; nil, or empty, the scheme refuses in its own words.
	Refusal func() string
}

// Invitation is an invitation to make one account, as a scheme sees it.
type Invitation struct {
	// ID names the invitation; it is not the token that presents it.
	ID string
	// Name and UserID are what the invitation suggests for the account.
	Name, UserID string
}

// State holds a scheme's value for one connection.
type State struct{ value any }

// Load returns the value, nil for none.
func (s *State) Load() any { return s.value }

// Store sets the value.
func (s *State) Store(value any) { s.value = value }

// Conn is what the server offers a scheme for one request's connection.
// Proposals (§4.11.1) are the connection's: a new one replaces any it has,
// and on a signed-in connection, guests included, a proposal adds its
// identity to the connection's account rather than signing in with it.
// The connection's proposals share one budget, whatever their scheme.
type Conn interface {
	// ProposeCode proposes what the scheme proved already, such as an
	// email address, whose temporary tokens prove it once delivered.
	ProposeCode(p CodeProposal) (Tokens, error)
	// CanProve reports whether proving subject would sign in or add it:
	// whether an email code is worth mailing.
	CanProve(subject string) bool
}

// Core is what the server offers a scheme outside its requests, such as
// for its pages.
type Core interface {
	// BaseURL is the base of the server's URLs for a request to one of the
	// scheme's routes, as a connection's (Request.BaseURL): Config.PublicURL,
	// or the scheme and host the request arrived on.
	BaseURL(r *http.Request) string
	// ClientKey is the client address of a request to one of the scheme's
	// routes, for rate limits, as a connection's (Request.ClientKey).
	ClientKey(r *http.Request) string
	// Title is the server's display name (§3.1), empty for none.
	Title() string
	// Lookup returns the account that has the scheme's identity subject.
	Lookup(subject string) (Account, bool)
	// Admits reports whether proving subject could sign in: to its
	// account, or, with create, to a new one.
	Admits(subject string, create bool) bool
	// Consented reports whether the account of the scheme's identity
	// subject allowed an app at redirect before (oauth.Request.RememberedRedirect),
	// so a sign-in page may skip asking it again.
	Consented(subject, redirect string) bool
	// Consent remembers that the account of subject allowed an app at
	// redirect, with the account's other data, until it signs out everywhere.
	Consent(subject, redirect string)
	// Issue signs in to the account of an identity a page proved, making
	// one for an identity that has none with create, outside any
	// connection, and returns a bearer token for scheme "token" (§3.2.1)
	// that resumes from any origin, as a token from a code does (§4.12.4).
	// A refusal is an *Error.
	Issue(proof Proof, create bool) (token string, err error)
	// Go runs fn on its own goroutine, which the server's shutdown waits
	// for. Once the server is shutting down, it runs nothing and reports
	// false.
	Go(fn func(ctx context.Context)) bool
	// Logger logs for the scheme.
	Logger() *slog.Logger
}

// CodeProposal is a proposal of what the scheme proved already.
type CodeProposal struct {
	// Proof is what approving it proves. Approving a sign-in makes an
	// account for an identity that has none.
	Proof Proof
	// State is the client's, returned in the link (§4.11.1).
	State string
	// LinkPage is the server's page that a link opens, empty for no link.
	LinkPage string
}

// Tokens are a proposal's temporary tokens (§4.11.2).
type Tokens struct {
	// Code is the short token to type, which works only on the proposing
	// connection, or with the proposal's state.
	Code string
	// Link opens the proposal's link page with the long token, which
	// works on any connection that may approve it; empty without one.
	Link string
	// Server is the server's WebSocket URL that the proposal came in on,
	// as Link's server gives it; empty when it is not known.
	Server  string
	Expires time.Time
	// Add reports a proposal to add an identity to an account.
	Add bool
}

// Proof is what a scheme proved: one of its subjects.
type Proof struct {
	// Subject names the identity within the scheme; never empty.
	Subject string
	// Name and UserID suggest a new account's display name and user_id,
	// for a sign-in that makes one, or a guest's that an Add makes an
	// account.
	Name, UserID string
	// Roles are the server roles the identity grants its account, as of
	// this proof, replacing those it granted before.
	Roles []string
	// Credential names, within the identity, the credential that proved
	// it, such as a passkey's ID, so the server can end the sessions it
	// made when the credential is removed; empty for none.
	Credential string
	// Commit, if set, is called once the server has checked the proof and
	// before it changes anything; it returns the record the server keeps
	// with the identity (Restorer), nil for none, or refuses. The server
	// calls it holding its lock, so it must not block.
	Commit func() (jsontext.Value, error)
}

// Credential is one of an identity's credentials, such as a passkey.
type Credential struct {
	// ID names the credential within its identity.
	ID string
	// Name is what its owner calls it, if anything.
	Name              string
	Created, LastUsed time.Time
}

// Credentials is a Scheme whose identities each hold credentials their
// owner manages, such as passkeys. The server calls its methods holding its
// lock, as it does Proof.Commit, and keeps the record they return with the
// identity.
type Credentials interface {
	// Credentials lists the identity's credentials.
	Credentials(subject string) []Credential
	// RenameCredential names one of the identity's credentials.
	RenameCredential(subject, id, name string) (record jsontext.Value, err error)
	// RemoveCredential removes one of the identity's credentials. When it
	// was the last, the record is nil, and the identity proves nothing.
	RemoveCredential(subject, id string) (record jsontext.Value, err error)
}

// Result is a scheme's answer: *Reply, *Approve, *SignIn, or *Add.
type Result interface{ result() }

// Reply answers the request with a result, and authenticates nothing.
type Reply struct{ Result any }

// Approve approves a proposal with its temporary token, and the
// proposal's state when the approval carries one (§4.11.3).
type Approve struct{ Token, State string }

// SignIn signs the connection in to the account of the identity proven.
type SignIn struct {
	Proof
	// Create makes an account for an identity no account has; otherwise
	// such an identity is refused.
	Create bool
	// Invitation, the ID of the request's Invitation, makes the account
	// with that invitation, which the server uses up in the same change:
	// the identity must be one no account has. Empty for none.
	Invitation string
	// AnyOrigin makes the result's token resume from any origin, or none,
	// as a token from a code does (§4.12.4); otherwise it resumes only
	// from the connection's Origin, as one from a ceremony in the client
	// does (§4.10).
	AnyOrigin bool
}

// Add adds the identity proven to the connection's account, a guest's
// included, which then is an account.
type Add struct {
	Proof
	// Session replies with a bearer token, as a sign-in does; otherwise
	// the reply is {"you": …}.
	Session bool
	// AnyOrigin makes that token resume from any origin, as SignIn's.
	AnyOrigin bool
}

func (*Reply) result()   {}
func (*Approve) result() {}
func (*SignIn) result()  {}
func (*Add) result()     {}

// Error codes (PROTOCOL.md §1.1), as the server replies them.
const (
	CodeUnsupported   = -32601
	CodeInvalidParams = -32602
	CodeInternalError = -32603
	CodeDenied        = -32001
	CodeRetryAfter    = -32002
	CodeTooLarge      = -32003
)

// Error is a refusal, which the server replies as a protocol error.
type Error struct {
	Code    int
	Message string
	Data    any
}

func (e *Error) Error() string { return fmt.Sprintf("authn error %d: %s", e.Code, e.Message) }

// Denied is a CodeDenied error.
func Denied(message string) *Error { return &Error{Code: CodeDenied, Message: message} }

// InvalidParams is a CodeInvalidParams error, formatted.
func InvalidParams(format string, args ...any) *Error {
	return &Error{Code: CodeInvalidParams, Message: fmt.Sprintf(format, args...)}
}

// TooLarge is a CodeTooLarge error.
func TooLarge(message string) *Error { return &Error{Code: CodeTooLarge, Message: message} }

// Internal is a CodeInternalError error.
func Internal(message string) *Error { return &Error{Code: CodeInternalError, Message: message} }

// RetryAfter is a CodeRetryAfter error suggesting wait, in whole seconds.
func RetryAfter(message string, wait time.Duration) *Error {
	return &Error{Code: CodeRetryAfter, Message: message, Data: map[string]any{"retry_after": Seconds(wait)}}
}

// Seconds rounds a wait up to whole seconds, at least one.
func Seconds(wait time.Duration) int64 {
	return max(1, int64((wait+time.Second-1)/time.Second))
}

// String parses a string param; a missing required one, or one that is
// not a string, is CodeInvalidParams.
func String(params map[string]jsontext.Value, name string, required bool) (string, *Error) {
	raw, ok := params[name]
	if !ok {
		if required {
			return "", InvalidParams("Missing %s", name)
		}
		return "", nil
	}
	var value string
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &value) != nil {
		return "", InvalidParams("%s must be a string", name)
	}
	return value, nil
}
