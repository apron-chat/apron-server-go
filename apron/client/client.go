// Package client is a network client of any Apron server (PROTOCOL.md):
// [Dial] opens a WebSocket to the server's address, reads its server frame
// (§3.1), and signs in (§3.2), as [Connect] and [Conn.Auth] do one at a
// time, or [Conn.AuthEmail] with a code the server emails (§4.11), and
// the [Conn] it returns makes requests, typed ([Conn.Post],
// [Conn.History] and [Conn.HistoryPages], [Conn.RoomList],
// [Conn.RoomJoin], [Conn.RoomLeave], [Conn.Me], [Conn.Command]) or raw
// ([Conn.Call], [Conn.Notify]), and hands every frame the server sends but
// the replies, such as new messages, to its OnFrame. It imports only
// package apron, so that a program that talks to a server imports none of
// one.
//
// A program that posts one message, such as a notice from CI:
//
//	conn, err := client.Dial(ctx, "wss://chat.example/ws", apron.AuthParams{Scheme: "token", Token: token})
//	if err != nil {
//		return err
//	}
//	defer conn.Close()
//	_, err = conn.Post(ctx, apron.MessageParams{RoomID: "general", Body: apron.Body{Text: "Deployed"}})
//
// A Conn is one connection, and it is not opened again: when it ends, Done
// is closed, and its calls fail with an error that wraps apron.ErrClosed.
// Reconnecting is its caller's job, such as a bot's (package apron/bot),
// which opens a Conn with Dial each time its connection ends:
//
//	echo, err := bot.Start(func(ctx context.Context, onFrame func(apron.Frame)) (apron.Conn, error) {
//		return client.Dial(ctx, url, auth, client.OnFrame(onFrame))
//	}, bot.Options{OnMessage: ...})
//
// What a Conn does for its caller:
//
//   - request ids (§1.1) of its own, unique across connections, so that a
//     server that deduplicates by user_id and id (§1.2) never takes a new
//     request for an earlier connection's; Call does not retry, unless
//     HoldBack has it wait out a server's rate limits (§1.1, ext:limits),
//     which retries with the same id;
//   - the replies: each goes straight to its Call, which never waits behind
//     the frames OnFrame has yet to take, so OnFrame may make calls and
//     wait for them;
//   - who it is (User): the auth result's you, kept up to date with the
//     user notifications about itself (§3.3.3) and me results;
//   - the liveness pings a server asks for (server.ping, §1): a Conn sends
//     {"method":"ping"} at that interval, and ends the connection when a
//     ping goes a whole interval without hearing anything back.
package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/internal/core"
	"github.com/apron-chat/apron-server-go/apron/sharecheck"
)

// Errors that end a connection, which its Err then wraps.
var (
	// ErrFellBehind ends a connection whose OnFrame did not keep up: more
	// than 1024 frames waited for it.
	ErrFellBehind = errors.New("client: the connection's frame handler fell behind")
	// ErrUnanswered ends a connection whose server did not answer a ping
	// (§1) within the ping interval, nor sent anything else meanwhile.
	ErrUnanswered = errors.New("client: the server did not answer a ping")
)

const (
	// queue bounds the frames waiting for OnFrame.
	queue = 1024
	// readLimit bounds a frame from the server: well above the 256 KiB a
	// request may be (§1), for results such as a page of history.
	readLimit = 32 << 20
)

// writeTimeout bounds writing one frame; a test shortens it.
var writeTimeout = 10 * time.Second

// An Option configures Dial.
type Option func(*options)

type options struct {
	onFrame    func(apron.Frame)
	header     http.Header
	httpClient *http.Client
	holdBack   time.Duration
}

// OnFrame has f get each frame the server sends the connection but the
// replies to Call, which go to Call: in order, on a goroutine of the
// connection's own, from the server frame on: notifications, such as new
// messages (§3.5), and errors about the connection as a whole (§1.1), but
// not the pongs to the Conn's own pings. f may be called before Dial
// returns. A nil f is no option. Each frame is f's own, read from the
// network for it alone, as are the values its Head reads, which are parts
// of it. An apron.Conn's frames are another's, as a server.Local's are
// shared: code for any apron.Conn reads them only.
//
// f may make calls on the connection and wait for their replies, which
// never wait behind the frames f has yet to take. Those wait for f to
// return meanwhile, which keeps them in order; when more than 1024 do, the
// connection ends with ErrFellBehind. The frames that arrived before the
// connection ended are handed to f after it has ended, unless Close ended
// it.
func OnFrame(f func(apron.Frame)) Option {
	return func(o *options) { o.onFrame = f }
}

// Header adds header to the HTTP request that opens the WebSocket, such
// as an Origin that the server checks, or a cookie.
func Header(header http.Header) Option {
	return func(o *options) { o.header = header }
}

// HTTPClient opens the WebSocket with client rather than
// http.DefaultClient, such as one with a proxy, TLS roots of its own, or a
// transport that dials in memory, and writes the connection's live text
// with it (StreamAppend). Its Timeout, if any, bounds opening the
// WebSocket, not the connection, and each write of live text. A nil client
// is no option.
func HTTPClient(client *http.Client) Option {
	return func(o *options) { o.httpClient = client }
}

// Conn is a connection to an Apron server: signed in, as Dial returns it,
// or not yet, as Connect does. Its methods are safe for concurrent use.
type Conn struct {
	t      transport
	prefix string
	nextID atomic.Uint64
	// frames are the frames waiting for OnFrame, or nil without one;
	// queued counts those put in it, and handed those OnFrame returned
	// from, which a change of tells handedChanged's waiters
	// (CallOrdered).
	frames        chan apron.Frame
	queued        atomic.Uint64
	handed        atomic.Uint64
	handedMu      sync.Mutex
	handedChanged chan struct{}
	// discard is set once the frames still waiting for OnFrame are not to
	// be handed to it.
	discard atomic.Bool
	// heard is set whenever a frame arrives, for the liveness pings.
	heard atomic.Bool
	// greeted is closed once the first server frame arrives.
	greeted chan struct{}
	// done is closed once the connection ends, with err set.
	done chan struct{}

	// limits are the holds of HoldBack, or nil without it.
	limits *limits
	// httpClient is HTTPClient's, or nil for http.DefaultClient, which
	// writes live text too (StreamAppend).
	httpClient *http.Client

	// wmu is held while a frame is written, which writeTimer bounds:
	// writeDeadline is when the write under way must be done, in Unix
	// nanoseconds, or 0 between writes.
	wmu           sync.Mutex
	writeTimer    *time.Timer
	writeDeadline atomic.Int64

	mu    sync.Mutex
	hello apron.ServerInfo
	// user is who the connection is signed in as, shared (Identity), each
	// replaced, never changed; userPrint is, in a test binary, its print
	// as it was set (package sharecheck).
	user      apron.User
	userPrint sharecheck.Print
	calls     map[string]*pending
	failed    *apron.Error // the latest error about the connection as a whole
	err       error        // why the connection ended, wrapping apron.ErrClosed
	reason    error        // why it ended, as it was told
}

// pending is a request waiting for its reply.
type pending struct {
	method string
	reply  chan reply
}

type reply struct {
	result jsontext.Value
	err    *apron.Error
	// queued is how many frames had been queued for OnFrame when the
	// reply arrived.
	queued uint64
}

// Dial connects to the Apron server at url, its address, such as
// wss://chat.example/ws, and signs in with auth (§3.2), such as
// {Scheme: "token", Token: ...} or {Scheme: "guest", Name: "CI"}; it
// returns the connection once the auth result has signed it in. ctx bounds
// connecting and signing in, not the connection. It is Connect, then
// Conn.Auth.
//
// An error reply to auth, such as error/denied for a token that was
// revoked, is returned as an *apron.Error, after which a client does not
// sign in again on its own (§1.1); a bot's Dialer that stops on it returns
// it wrapped with apron.ErrClosed. Dial's other errors never wrap
// apron.ErrClosed, even when the server closed the connection, such as
// one at capacity (error/retry_after, which is returned): a bot opens it
// again later.
func Dial(ctx context.Context, url string, auth apron.AuthParams, opts ...Option) (*Conn, error) {
	c, err := Connect(ctx, url, opts...)
	if err != nil {
		return nil, err
	}
	result, err := c.Auth(ctx, auth)
	if err == nil && result.You.UserID == "" {
		err = errors.New("client: auth signed nobody in")
	}
	if err != nil {
		if errors.Is(err, apron.ErrClosed) {
			err = c.dialError()
		}
		c.abandon()
		return nil, err
	}
	return c, nil
}

// Connect connects to the Apron server at url, as Dial does, and returns
// the connection once its server frame has arrived (§3.1), without signing
// in: ServerInfo says which schemes the server offers, for a client that picks
// one, or that only reads the server frame, and Auth signs in. Until it
// does, the server denies other requests (§3.2.2), and User is the zero
// User. ctx bounds connecting, not the connection. Its errors never wrap
// apron.ErrClosed, as Dial's do not.
func Connect(ctx context.Context, url string, opts ...Option) (*Conn, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	ws, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: o.header, HTTPClient: o.httpClient})
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(readLimit)
	return open(ctx, wsTransport{ws}, o)
}

// Transport carries whole frames both ways for a Conn that Open runs on a
// connection open already, such as one a server's Swap turned around
// (package apron/server). Package apron/server's Transport is one.
type Transport interface {
	// Read returns the next frame from the server, a slice the Conn keeps.
	Read(ctx context.Context) ([]byte, error)
	// Write sends one frame to the server.
	Write(ctx context.Context, frame []byte) error
	// Close ends the transport at once.
	Close() error
}

// Open runs a Conn on a connection open already, rather than one it opens
// itself as Connect does, such as a mirror's of trusted federation, where
// the owner of the rooms connected, signed in, and then serves the
// connection (shazow/apron recipes/trusted_federation.md, "Link
// connections"): it returns the Conn once the server frame has arrived
// (§3.1), as Connect does. The connection may be signed in already, as
// such a mirror's is, without an auth of the Conn's own: its User is then
// the zero User, until a me result names it. HTTPClient and Header do not
// apply. ctx bounds the wait for the server frame, not the connection.
func Open(ctx context.Context, t Transport, opts ...Option) (*Conn, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	return open(ctx, frameTransport{t}, o)
}

// transport is what a Conn reads and writes on: a WebSocket it opened, or
// a Transport.
type transport interface {
	read() ([]byte, error)
	write(frame []byte) error
	// close ends the connection with a closing handshake, if it has one;
	// closeNow at once.
	close()
	closeNow()
}

// wsTransport is a WebSocket a Conn opened.
type wsTransport struct{ ws *websocket.Conn }

func (t wsTransport) read() ([]byte, error) {
	_, payload, err := core.ReadMessage(context.Background(), t.ws)
	return payload, err
}

func (t wsTransport) write(frame []byte) error {
	return t.ws.Write(context.Background(), websocket.MessageText, frame)
}

func (t wsTransport) close()    { _ = t.ws.Close(websocket.StatusNormalClosure, "") }
func (t wsTransport) closeNow() { _ = t.ws.CloseNow() }

// frameTransport is a Transport Open was given.
type frameTransport struct{ t Transport }

func (t frameTransport) read() ([]byte, error)    { return t.t.Read(context.Background()) }
func (t frameTransport) write(frame []byte) error { return t.t.Write(context.Background(), frame) }
func (t frameTransport) close()                   { _ = t.t.Close() }
func (t frameTransport) closeNow()                { _ = t.t.Close() }

// open runs a Conn on t, and returns it once the server frame has arrived.
func open(ctx context.Context, t transport, o options) (*Conn, error) {
	c := &Conn{
		t:       t,
		prefix:  rand.Text()[:12] + "-",
		greeted: make(chan struct{}),
		done:    make(chan struct{}),
		calls:   map[string]*pending{},

		httpClient: o.httpClient,
	}
	c.writeTimer = time.AfterFunc(writeTimeout, c.writeExpired)
	c.writeTimer.Stop()
	if o.holdBack > 0 {
		c.limits = &limits{max: o.holdBack}
	}
	if o.onFrame != nil {
		c.frames = make(chan apron.Frame, queue)
		go c.deliver(o.onFrame)
	}
	go c.read()

	// The server frame comes first (§3.1), and says how often to ping.
	select {
	case <-c.greeted:
	case <-c.done:
		return nil, c.dialError()
	case <-ctx.Done():
		c.abandon()
		return nil, ctx.Err()
	}
	go c.keepAlive()
	return c, nil
}

// Auth sends auth (§3.2), and returns its result: with You, the
// connection is signed in as You, which User is from then on, and with
// Token, the token to sign in with next time (§3.2.1); without You, it
// authenticated nothing, such as the begin step of a ceremony. An error
// reply, such as error/unsupported for a scheme the server does not offer
// or error/denied for a token it refused, is an *apron.Error, and changes
// nothing (§3.2.2). A scheme whose fields AuthParams lacks, such as
// webauthn's, is sent with Call.
func (c *Conn) Auth(ctx context.Context, p apron.AuthParams) (apron.AuthResult, error) {
	return call[apron.AuthResult](ctx, c, "auth", p)
}

// AuthEmail signs in with email (§4.11): it proposes signing in as the
// address p.Email, with the scheme "email" whatever p.Scheme is, then
// calls code for the temporary token the server emails, the code to type
// or the token of the email's link, and approves with it, carrying p's
// State, Name, UserID, and Agent, as the proposal does. It returns the
// approval's result: You, and the Token to sign in with next time. On a
// connection signed in, the proposal adds the address to the account
// instead, and the result's You is the account (§4.11.3). A six-digit
// code works on the proposing connection alone, or with the proposal's
// State. code runs once the proposal's result has arrived, with
// AuthEmail's ctx, and its error is returned; an error reply, such as
// error/retry_after for a proposal too soon after another, or
// error/denied for a wrong code, is an *apron.Error.
func (c *Conn) AuthEmail(ctx context.Context, p apron.AuthParams, code func(ctx context.Context) (string, error)) (apron.AuthResult, error) {
	p.Scheme, p.Token = "email", ""
	if _, err := c.Auth(ctx, p); err != nil {
		return apron.AuthResult{}, err
	}
	token, err := code(ctx)
	if err != nil {
		return apron.AuthResult{}, err
	}
	p.Email, p.Token = "", token
	return c.Auth(ctx, p)
}

// abandon ends a connection that Dial does not return, without waiting
// for the server.
func (c *Conn) abandon() {
	c.discard.Store(true)
	c.shut(apron.ErrClosed)
	c.t.closeNow()
}

// dialError is why a connection ended while Dial or Connect opened it,
// without apron.ErrClosed.
func (c *Conn) dialError() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.reason.(*apron.Error); ok {
		return e
	}
	return fmt.Errorf("client: the connection ended before it was open: %v", c.reason)
}

// read reads frames until the connection ends.
func (c *Conn) read() {
	for {
		payload, err := c.t.read()
		if err != nil {
			c.mu.Lock()
			if c.failed != nil {
				// The server said why, before it closed the connection.
				err = c.failed
			}
			c.mu.Unlock()
			c.shut(err)
			c.t.closeNow()
			return
		}
		c.heard.Store(true)
		c.receive(payload)
	}
}

// receive takes a frame from the server: a reply goes to its Call, and
// any other to OnFrame, once the Conn has noted what it says of the
// connection.
func (c *Conn) receive(payload []byte) {
	// The frame is read in one pass, in place, its values parts of it,
	// which is the frame's own (ReadMessage), rather than copied out of it.
	head, err := apron.Frame(payload).Head()
	if err != nil {
		return
	}
	var f struct {
		ID     string
		HasID  bool
		Method string
		Params jsontext.Value
		Result jsontext.Value
		Error  *apron.Error
	}
	f.Method, f.Params, f.Result = head.Method, head.Params, head.Result
	// As decoding the frame into a *string and an *apron.Error does: null
	// is none, and anything else but a string, or an object, refuses the
	// frame.
	if head.ID != nil && head.ID.Kind() != 'n' {
		if raw := head.ID; raw.Kind() == '"' && bytes.IndexByte(raw, '\\') < 0 {
			f.ID = string(raw[1 : len(raw)-1])
		} else {
			var id string
			if json.Unmarshal(raw, &id) != nil {
				return
			}
			f.ID = id
		}
		f.HasID = true
	}
	if head.Error != nil {
		var e *apron.Error
		if json.Unmarshal(head.Error, &e) != nil {
			return
		}
		f.Error = e
	}
	switch {
	case f.HasID && f.Method == "":
		c.answer(f.ID, f.Result, f.Error)
		return
	case f.Method == "pong":
		return
	case f.Method == "server":
		var info apron.ServerInfo
		if json.Unmarshal(f.Params, &info) == nil {
			// Each server frame replaces the one before (§3.1).
			c.mu.Lock()
			c.hello = info
			c.mu.Unlock()
			select {
			case <-c.greeted:
			default:
				close(c.greeted)
			}
		}
	case f.Method == "user":
		var update apron.UserUpdate
		if json.Unmarshal(f.Params, &update) == nil && update.You.UserID != "" {
			c.mu.Lock()
			c.setUserLocked(merge(c.user, update.You))
			c.mu.Unlock()
		}
	case f.Method == "" && !f.HasID && f.Error != nil:
		c.mu.Lock()
		c.failed = f.Error
		c.mu.Unlock()
	}
	if c.frames == nil {
		return
	}
	select {
	case c.frames <- apron.Frame(payload):
		c.queued.Add(1)
	default:
		c.discard.Store(true)
		c.shut(ErrFellBehind)
		c.t.closeNow()
	}
}

// answer hands a reply to the call waiting for it, if one is, once the
// Conn has noted who an auth or me result makes it.
func (c *Conn) answer(id string, result jsontext.Value, e *apron.Error) {
	c.mu.Lock()
	waiting := c.calls[id]
	delete(c.calls, id)
	if waiting != nil && e == nil && (waiting.method == "auth" || waiting.method == "me") {
		// A complete you replaces the user (§3.3.1), before any user
		// notification after it is merged.
		var you struct {
			You apron.CurrentUser `json:"you"`
		}
		// A me result that acted as another user, as one a link sends for
		// a remote user (ext:remote), leaves the connection's.
		if json.Unmarshal(result, &you) == nil && you.You.UserID != "" && (waiting.method == "auth" || you.You.UserID == c.user.UserID) {
			c.setUserLocked(you.You.User)
		}
	}
	c.mu.Unlock()
	if waiting != nil {
		waiting.reply <- reply{result, e, c.queued.Load()}
	}
}

// deliver hands the frames to OnFrame, in order, until the connection
// ends and those that arrived before have been handed too.
func (c *Conn) deliver(onFrame func(apron.Frame)) {
	if sharecheck.Enabled() {
		checked := onFrame
		onFrame = func(frame apron.Frame) {
			checked(frame)
			c.checkIdentity()
		}
		defer c.checkIdentity()
	}
	for {
		var frame apron.Frame
		select {
		case frame = <-c.frames:
		case <-c.done:
			select {
			case frame = <-c.frames:
			default:
				return
			}
		}
		if c.discard.Load() {
			return
		}
		onFrame(frame)
		c.handed.Add(1)
		c.handedMu.Lock()
		if c.handedChanged != nil {
			close(c.handedChanged)
			c.handedChanged = nil
		}
		c.handedMu.Unlock()
	}
}

// waitHanded waits until OnFrame has returned from n frames, the
// connection has ended, or ctx is done.
func (c *Conn) waitHanded(ctx context.Context, n uint64) error {
	for {
		c.handedMu.Lock()
		if c.handed.Load() >= n {
			c.handedMu.Unlock()
			return nil
		}
		if c.handedChanged == nil {
			c.handedChanged = make(chan struct{})
		}
		changed := c.handedChanged
		c.handedMu.Unlock()
		select {
		case <-changed:
		case <-c.done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// setUserLocked replaces the connection's user, with c.mu held, and
// checks, in a test binary, the one it replaces.
func (c *Conn) setUserLocked(u apron.User) {
	if sharecheck.Enabled() {
		sharecheck.Check(c.userPrint, sharecheck.User(c.user), identityShared, identityCopy)
		c.userPrint = sharecheck.User(u)
	}
	c.user = u
}

// What package sharecheck's checks name, and how to copy it.
const (
	identityShared = "a connection's identity (Conn.Identity), its Roles, Ext, or Unknown,"
	identityCopy   = "apron.User.Clone"
)

// checkIdentity checks, in a test binary, that the connection's user is
// as it was set.
func (c *Conn) checkIdentity() {
	c.mu.Lock()
	defer c.mu.Unlock()
	sharecheck.Check(c.userPrint, sharecheck.User(c.user), identityShared, identityCopy)
}

// keepAlive pings the server at the interval its server frame asks for
// (§1), and ends the connection when a ping goes a whole interval without
// anything heard back.
func (c *Conn) keepAlive() {
	pinged := false
	for {
		interval := c.ServerInfo().PingInterval()
		if interval <= 0 {
			return
		}
		select {
		case <-time.After(interval):
		case <-c.done:
			return
		}
		if heard := c.heard.Swap(false); pinged && !heard {
			c.shut(ErrUnanswered)
			c.t.closeNow()
			return
		}
		if c.Notify(context.Background(), "ping", nil) != nil {
			return
		}
		pinged = true
	}
}

// shut ends the connection for reason, unless it has ended, and reports
// whether it did.
func (c *Conn) shut(reason error) bool {
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return false
	}
	c.reason, c.err = reason, apron.ErrClosed
	if reason != apron.ErrClosed {
		c.err = fmt.Errorf("%w: %w", apron.ErrClosed, reason)
	}
	c.mu.Unlock()
	close(c.done)
	return true
}

// merge merges a current user object into the kept one (§3.3.1): each
// field it carries replaces the kept one, a cleared field is cleared, and
// the others stay; its ext merges one level deep (§4.13). An object of
// another user_id is a new identity (§3.3.3), which replaces the kept one.
// mergeField sets *kept, a field of a kept user named name, to carried,
// what a current object carries of it, when that is not empty, or when the
// object clears it.
func mergeField[T comparable](kept *T, carried T, name string, cleared []string) {
	var zero T
	if carried != zero || slices.Contains(cleared, name) {
		*kept = carried
	}
}

func merge(kept apron.User, u apron.CurrentUser) apron.User {
	if u.UserID != kept.UserID {
		return u.User
	}
	mergeField(&kept.Name, u.Name, "name", u.Cleared)
	mergeField(&kept.Avatar, u.Avatar, "avatar", u.Cleared)
	mergeField(&kept.Status, u.Status, "status", u.Cleared)
	mergeField(&kept.Seen, u.Seen, "seen", u.Cleared)
	if len(u.Roles) > 0 || slices.Contains(u.Cleared, "roles") {
		kept.Roles = slices.Clone(u.Roles)
	}
	if len(u.Ext) > 0 {
		kept.Ext = apron.MergeExt(kept.Ext, u.Ext)
	}
	if len(u.Unknown) > 0 {
		kept.Unknown = mergeUnknown(kept.Unknown, u.Unknown)
	}
	return kept
}

// mergeUnknown merges the members of a current object that package apron
// has no field for into the kept ones, as merge does a field.
func mergeUnknown(kept, carried jsontext.Value) jsontext.Value {
	var members, write map[string]jsontext.Value
	if json.Unmarshal(carried, &write) != nil {
		return kept
	}
	if json.Unmarshal(kept, &members) != nil || members == nil {
		members = map[string]jsontext.Value{}
	}
	for name, value := range write {
		// An empty value clears the member, however it was spaced.
		empty := slices.Clone(value)
		_ = empty.Compact()
		switch string(empty) {
		case `""`, `[]`, `{}`:
			delete(members, name)
		default:
			members[name] = value
		}
	}
	if len(members) == 0 {
		return nil
	}
	merged, err := apron.Marshal(members)
	if err != nil {
		return kept
	}
	return merged
}

// Call sends a request with params, any value that encodes as a JSON
// object, or nil for none, and returns its result, or its error reply as
// an *apron.Error; with HoldBack, it waits out error/retry_after first. Once the connection has ended, its error wraps
// apron.ErrClosed, and tells why it ended. When ctx is done before the
// reply, it returns ctx's error; the server may still carry out the
// request.
func (c *Conn) Call(ctx context.Context, method string, params any) (jsontext.Value, error) {
	return c.call(ctx, c.prefix+strconv.FormatUint(c.nextID.Add(1), 10), method, params)
}

// CallID sends a request with id, as Call does with an id of its own: for
// a caller that makes a request's id from one it was given, such as a
// server that sends its users' requests on to another, each as
// <user_id>:<id> (ext:remote), so that one sent again is a duplicate
// there (§1.2). id is not empty, at most 256 bytes, and not one the Conn
// waits for the reply to already; the Conn's own ids start with 12
// random characters and "-", which a caller's do not collide with.
func (c *Conn) CallID(ctx context.Context, id, method string, params any) (jsontext.Value, error) {
	if id == "" || len(id) > core.MaxRequestIDBytes {
		return nil, fmt.Errorf("client: a request id is 1 to %d bytes", core.MaxRequestIDBytes)
	}
	return c.call(ctx, id, method, params)
}

// CallOrdered sends a request as CallID does, with id, or with one of the
// Conn's own for "", and returns its result, or its error, only once
// OnFrame has returned for each frame the server sent before the reply,
// or the connection has ended: as a server sends a request's records
// before its result (§1), a caller that applies what OnFrame hands it
// has then applied them, such as a mirror that answers its user with the
// copy of what the owner wrote (ext:remote). Without OnFrame, it is
// CallID.
func (c *Conn) CallOrdered(ctx context.Context, id, method string, params any) (jsontext.Value, error) {
	if id == "" {
		id = c.prefix + strconv.FormatUint(c.nextID.Add(1), 10)
	}
	if len(id) > core.MaxRequestIDBytes {
		return nil, fmt.Errorf("client: a request id is 1 to %d bytes", core.MaxRequestIDBytes)
	}
	var queued uint64
	result, err := c.callNoting(ctx, id, method, params, &queued)
	if c.frames != nil && (err == nil || !errors.Is(err, apron.ErrClosed) && ctx.Err() == nil) {
		if waitErr := c.waitHanded(ctx, queued); waitErr != nil {
			return nil, waitErr
		}
	}
	return result, err
}

func (c *Conn) call(ctx context.Context, id, method string, params any) (jsontext.Value, error) {
	return c.callNoting(ctx, id, method, params, nil)
}

// callNoting is call, which sets *queued, if not nil, to how many frames
// had been queued for OnFrame when the reply arrived.
func (c *Conn) callNoting(ctx context.Context, id, method string, params any, queued *uint64) (jsontext.Value, error) {
	frame := core.RequestFrame{ID: &id, Method: method}
	var raw jsontext.Value
	if params != nil {
		encoded, err := apron.Marshal(params)
		if err != nil {
			return nil, err
		}
		raw = encoded
		frame.Params = raw
	}
	payload, err := apron.Marshal(&frame)
	if err != nil {
		return nil, err
	}
	once := func() (jsontext.Value, error) { return c.roundTrip(ctx, id, method, payload, queued) }
	if c.limits == nil {
		return once()
	}
	// A retry keeps the request's id, so that a server that carried out
	// the first does not carry it out again (§1.2).
	return c.limits.send(ctx, method, raw, once)
}

// roundTrip sends a request's frame, and waits for its reply.
func (c *Conn) roundTrip(ctx context.Context, id, method string, payload []byte, queued *uint64) (jsontext.Value, error) {
	waiting := &pending{method: method, reply: make(chan reply, 1)}
	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return nil, err
	}
	if _, ok := c.calls[id]; ok {
		c.mu.Unlock()
		return nil, fmt.Errorf("client: a request with id %q waits for its reply already", id)
	}
	c.calls[id] = waiting
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.calls, id)
		c.mu.Unlock()
	}()
	if err := c.write(ctx, payload); err != nil {
		return nil, err
	}
	select {
	case r := <-waiting.reply:
		if queued != nil {
			*queued = r.queued
		}
		return r.result, r.unwrap()
	case <-c.done:
		// A reply that arrived just before the end is still the reply.
		select {
		case r := <-waiting.reply:
			if queued != nil {
				*queued = r.queued
			}
			return r.result, r.unwrap()
		default:
			return nil, c.Err()
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r reply) unwrap() error {
	if r.err != nil {
		return r.err
	}
	return nil
}

// Notify sends a notification, such as activity (§4.6), which gets no
// reply.
func (c *Conn) Notify(ctx context.Context, method string, params any) error {
	payload, err := apron.Marshal(&core.RequestFrame{Method: method, Params: params})
	if err != nil {
		return err
	}
	return c.write(ctx, payload)
}

// write sends a frame. A write is not abandoned when ctx is done, which
// would end the connection, but it is bounded.
func (c *Conn) write(ctx context.Context, payload []byte) error {
	if err := c.Err(); err != nil {
		return err
	}
	// One write at a time, bounded by the connection's write timer rather
	// than a context with a deadline for each, which the WebSocket would
	// also watch with one more timer of its own.
	c.wmu.Lock()
	c.writeDeadline.Store(time.Now().Add(writeTimeout).UnixNano())
	c.writeTimer.Reset(writeTimeout)
	err := c.t.write(payload)
	c.writeDeadline.Store(0)
	c.writeTimer.Stop()
	c.wmu.Unlock()
	if err != nil {
		// A write that fails ends the connection, whose reader then ends
		// too and says why, such as with the error the server sent before
		// it closed (one at capacity, §1.1): that tells more than the
		// write, which may fail first.
		select {
		case <-c.done:
			return c.Err()
		case <-time.After(writeTimeout):
			return err
		}
	}
	return nil
}

// writeExpired runs when the write timer fires: a write still under way
// past its deadline ends the connection, which ends the write; the timer
// firing late, after the write, or as the next one begins, does nothing.
func (c *Conn) writeExpired() {
	if deadline := c.writeDeadline.Load(); deadline != 0 && time.Now().UnixNano() >= deadline {
		c.t.closeNow()
	}
}

// call sends a request on c, and decodes its result.
func call[T any](ctx context.Context, c *Conn, method string, params any) (T, error) {
	var result T
	raw, err := c.Call(ctx, method, params)
	if err != nil {
		return result, err
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return result, fmt.Errorf("client: %s result: %w", method, err)
	}
	return result, nil
}

// Post posts a message (§3.5.1), and returns its result: the new
// message's message_id, unless the body was empty. Its notification, which
// the server sends the connection before the result, goes to OnFrame.
func (c *Conn) Post(ctx context.Context, p apron.MessageParams) (apron.MessageResult, error) {
	return call[apron.MessageResult](ctx, c, "message", p)
}

// History reads a page of a room's log, or of every room the connection
// receives (§4.3).
func (c *Conn) History(ctx context.Context, p apron.HistoryParams) (apron.HistoryResult, error) {
	return call[apron.HistoryResult](ctx, c, "history", p)
}

// HistoryPages pages through a log from p (§4.3.2): it yields the result
// of p, then of each continuation in p's direction (HistoryParams.Next),
// forward from p.After when p has one, and back from p.Before, or the
// newest, when it has not, until a result's more is false. An error ends
// it, yielded with a zero result, as does a loop that stops. Each page is
// one request, sent once the loop has taken the page before.
//
// A page whose effective lower bound (HistoryResult.LowerBound) is past
// the after it asked for lacks the records between them, which the
// server no longer holds: a client that recovers a room checks for it
// (§4.3.5).
func (c *Conn) HistoryPages(ctx context.Context, p apron.HistoryParams) iter.Seq2[apron.HistoryResult, error] {
	return c.pages(ctx, p, c.History)
}

// pages pages through a log from p with read, as HistoryPages does.
func (c *Conn) pages(ctx context.Context, p apron.HistoryParams, read func(context.Context, apron.HistoryParams) (apron.HistoryResult, error)) iter.Seq2[apron.HistoryResult, error] {
	return func(yield func(apron.HistoryResult, error) bool) {
		for {
			page, err := read(ctx, p)
			if err != nil {
				yield(apron.HistoryResult{}, err)
				return
			}
			if !yield(page, nil) {
				return
			}
			next, ok := p.Next(page)
			if !ok {
				return
			}
			p = next
		}
	}
}

// RoomList lists rooms (§4.2.1), as its params filter them.
func (c *Conn) RoomList(ctx context.Context, p apron.RoomListParams) (apron.RoomListResult, error) {
	return call[apron.RoomListResult](ctx, c, "room_list", p)
}

// RoomJoin joins a room (§4.2.2): the user, or with UserID, another user,
// where the server allows it. The room_update that the join causes, which
// lists the room in joined, goes to OnFrame, before the result.
func (c *Conn) RoomJoin(ctx context.Context, p apron.RoomJoinParams) error {
	_, err := c.Call(ctx, "room_join", p)
	return err
}

// RoomLeave leaves a room (§4.2.2), as RoomJoin joins one.
func (c *Conn) RoomLeave(ctx context.Context, p apron.RoomLeaveParams) error {
	_, err := c.Call(ctx, "room_leave", p)
	return err
}

// Me changes the user's profile (§3.3.2), and returns the result's you:
// the complete object, with the fields it carries empty in Cleared, which
// User is from then on.
func (c *Conn) Me(ctx context.Context, p apron.MeParams) (apron.CurrentUser, error) {
	result, err := call[struct {
		You apron.CurrentUser `json:"you"`
	}](ctx, c, "me", p)
	return result.You, err
}

// React sets the user's emoji on a message (§4.7), replacing the set it
// had: none clears it. The reactions notification goes to OnFrame.
func (c *Conn) React(ctx context.Context, p apron.ReactionsParams) error {
	_, err := c.Call(ctx, "reactions", &p)
	return err
}

// Activity sends an activity notification (§4.6): that the user is
// typing, or how far they have read a room, which the server keeps
// across their connections, such as for an agent to mark what it handled.
func (c *Conn) Activity(ctx context.Context, p apron.ActivityParams) error {
	return c.Notify(ctx, "activity", &p)
}

// Command runs a command (§4.1), whose body.text is the command line, such
// as "/nick Ada". Its replies, notices, go to OnFrame, before its result.
func (c *Conn) Command(ctx context.Context, p apron.CommandParams) (apron.CommandResult, error) {
	return call[apron.CommandResult](ctx, c, "command", p)
}

// ServerInfo is the server frame (§3.1): the latest one the server sent, each
// of which replaces the one before. Its Apron is the server's protocol
// version, which may differ from apron.Version.
func (c *Conn) ServerInfo() apron.ServerInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hello
}

// UserID is the connection's user_id, "" before it signs in.
func (c *Conn) UserID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.user.UserID
}

// Identity is who the connection is signed in as, the zero User before it
// signs in, as UserID's "" tells: the auth result's you, as the user notifications to the connection
// (§3.3.3) and me results have changed it since; once the connection has
// ended, who it was. It is shared, and read only, as
// server.Conn.Identity's is.
func (c *Conn) Identity() apron.User {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.user
}

// Done is closed once the connection has ended, with Err set.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Err returns nil while the connection is open, and once it has ended, an
// error that wraps apron.ErrClosed, and why the server ended it, if it
// did: such as its error about the connection (§1.1), an *apron.Error,
// ErrFellBehind, or ErrUnanswered.
func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Close ends the connection, with the WebSocket's closing handshake, and
// OnFrame gets no more frames. It returns nil, or, when the connection had
// ended already, why, as Err does.
func (c *Conn) Close() error {
	c.discard.Store(true)
	ended := c.Err()
	c.shut(apron.ErrClosed)
	c.t.close()
	return ended
}
