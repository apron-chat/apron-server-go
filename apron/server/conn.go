package server

import (
	"context"
	"iter"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/internal/core"
)

// Conn is one client connection. Its methods are safe for concurrent use.
type Conn struct {
	server  *Server
	rt      *core.Conn
	remote  net.Addr
	request *http.Request
	local   bool
	ctx     context.Context
	cancel  context.CancelFunc
	// behind is set once the network connection fell behind, which is
	// counted then (Stats.FellBehind).
	behind atomic.Bool

	// user is the connection's identity, nil before it signs in, and data
	// the backend's value: each replaced, never changed, and read without
	// a lock, as Broadcast and PublishUser read every connection's.
	user atomic.Pointer[apron.User]
	data atomic.Pointer[any]
	// link is the mirror's link that the connection signed in as
	// (Config.Links), nil for any other.
	link atomic.Pointer[link]
	// tee, set on a link's member alone, are the connections that the
	// frames sent to it go to in its place, as they are queued: the
	// link's connections, which so get a request's records before its
	// result, as any member does (link.go).
	tee atomic.Pointer[[]*Conn]

	mu sync.Mutex
	// info is the last server frame the connection was sent, or is about
	// to be; replaced is set once SendServerFrame has replaced it, so that
	// the frame a connection opens with, made before, does not (opened).
	info     apron.ServerInfo
	replaced bool
	// scope is the connection's deduplication scope (SetDedupScope).
	scope string
	// holding is set while the connection opens, and while auth runs:
	// notifications queued meanwhile wait in held until its server frame,
	// or auth's result, is queued (§3.1, §3.2.2).
	holding bool
	held    [][]apron.Frame
}

// Pending is an outcome not decided yet, such as a change being stored,
// which HoldUntil holds a connection's frames for: Done is closed once it
// is decided, and Err is then nil when it succeeded.
type Pending interface {
	Done() <-chan struct{}
	Err() error
}

// Identity returns who the connection is signed in as, or the zero User
// before it signs in, as UserID's "" tells. The user is shared with the connection, never changed once set: the
// caller reads it, and changes a Clone of it (apron.User.Clone). Every
// connection type's Identity, Local's, client.Conn's, and
// bot.Bot's, follows this rule, which a test binary checks (package
// sharecheck).
func (c *Conn) Identity() apron.User {
	if user := c.user.Load(); user != nil {
		return *user
	}
	return apron.User{}
}

// UserID returns the connection's user_id, or "" before it signs in.
func (c *Conn) UserID() string {
	if user := c.user.Load(); user != nil {
		return user.UserID
	}
	return ""
}

// SetIdentity changes the connection's identity, as after a sign-in or a
// rename, to a copy of u. It sends nothing: the backend tells clients with
// a user notification (§3.3.3), but for a Local connection's identity
// changed in OnConnect, which the Server tells it of (Server.Local).
func (c *Conn) SetIdentity(u apron.User) {
	u = u.Clone()
	c.setUser(&u)
}

// SignOut leaves the connection without an identity: its requests are
// denied until it signs in again. It clears its deduplication scope too
// (SetDedupScope).
func (c *Conn) SignOut() {
	c.mu.Lock()
	c.setUser(nil)
	c.scope = ""
	c.mu.Unlock()
}

// SetDedupScope sets the connection's deduplication scope, "" until it is
// set, and again after SignOut; SetIdentity leaves it as it is. A duplicate of
// a request (§1.2) gets the original's outcome without its handler
// running, so the requests of one user's connections are each other's
// duplicates only within one scope: a backend whose connections of one
// user may do different things, such as one signed in with a restricted
// token, which its handlers refuse what another connection of the user
// may do, gives each kind of connection its own scope as it signs it in.
// A retry from another scope then runs again, its handler's checks and
// all, rather than get what a connection allowed more did.
func (c *Conn) SetDedupScope(scope string) {
	c.mu.Lock()
	c.scope = scope
	c.mu.Unlock()
}

// dedupScope returns the connection's user_id, "" before it signs in, and
// its deduplication scope.
func (c *Conn) dedupScope() (userID, scope string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.UserID(), c.scope
}

// Data returns the value the backend keeps with the connection, which it
// reads with a type assertion, such as c.Data().(*session).
func (c *Conn) Data() any {
	if data := c.data.Load(); data != nil {
		return *data
	}
	return nil
}

// SetData keeps a value with the connection, such as the backend's own
// object for its user.
func (c *Conn) SetData(v any) {
	c.data.Store(&v)
}

// ServerInfo returns the server frame the connection was last sent. It
// may be shared with other connections (SendServerFrame): the caller does
// not change it, its slices and Ext neither.
func (c *Conn) ServerInfo() apron.ServerInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.info
}

// SendServerInfo sends the connection a new server frame, which replaces
// the last (§3.1), such as after a sign-in reveals more of the server.
// Server fills it in as it does Backend.ServerInfo's. Unlike
// Backend.ServerInfo, it may be called while the backend holds its own
// locks. It encodes the frame for
// this connection: to send one frame to many, make it once with
// Server.NewServerFrame, and SendServerFrame it to each. Notify with a
// ServerInfo does the same.
func (c *Conn) SendServerInfo(info apron.ServerInfo) bool {
	frame, err := c.server.NewServerFrame(info)
	if err != nil {
		c.server.logger().Error("apron: encoding the server frame", "error", err)
		return false
	}
	return c.SendServerFrame(frame)
}

// ServerFrame is a server frame (§3.1) filled in and encoded once
// (Server.NewServerFrame), which Conn.SendServerFrame sends to any number
// of the Server's connections. It exists because a change to what many
// connections are told of the server, such as its title or what an
// extension advertises, sends each of them the same frame, and
// SendServerInfo, which fills in and encodes the frame it is given, would
// encode it once for each connection, where PROFILING.md has a fan-out
// encode once and send to many. Its zero value is no frame.
type ServerFrame struct {
	info  apron.ServerInfo
	frame apron.Frame
}

// NewServerFrame fills info in as SendServerInfo does, with the protocol
// version, the ping interval, and the capabilities of the methods s
// handles, and encodes it, for SendServerFrame to send to s's
// connections.
func (s *Server) NewServerFrame(info apron.ServerInfo) (ServerFrame, error) {
	info = s.complete(info)
	frame, err := apron.Encode(info)
	if err != nil {
		return ServerFrame{}, err
	}
	return ServerFrame{info: info, frame: frame}, nil
}

// Info is the frame as it was filled in, which ServerInfo returns for each
// connection it is sent to: shared with them, so the caller does not
// change it, its slices and Ext neither.
func (f ServerFrame) Info() apron.ServerInfo { return f.info }

// SendServerFrame sends the connection a server frame made already
// (Server.NewServerFrame), as SendServerInfo does, without encoding it
// again: every connection it is sent to shares its bytes, so it costs each
// no more than Send. It reports false when the connection is closed, or
// for the zero ServerFrame, which sends nothing.
func (c *Conn) SendServerFrame(f ServerFrame) bool {
	if f.frame == nil {
		return false
	}
	c.mu.Lock()
	c.info, c.replaced = f.info, true
	c.mu.Unlock()
	return c.Send(f.frame)
}

// opened records info as the server frame the connection opens with,
// unless SendServerFrame replaced it while the connection was held,
// opening: that one's frame is queued after (release), so it is the last.
func (c *Conn) opened(info apron.ServerInfo) {
	c.mu.Lock()
	if !c.replaced {
		c.info = info
	}
	c.mu.Unlock()
}

// Closing reports whether the connection is closing or closed: its last
// frame is queued, and the frames it sent after are dropped.
func (c *Conn) Closing() bool { return c.rt.Closing() }

// RemoteAddr is the client's address, or nil when the transport has none.
func (c *Conn) RemoteAddr() net.Addr { return c.remote }

// HTTPRequest is the HTTP request that opened the connection, or nil, as
// for a Local connection or a transport served without one.
func (c *Conn) HTTPRequest() *http.Request { return c.request }

// Local reports whether the connection is in process (Server.Local): one
// the program opened itself, such as a bot's, signed in from the start as
// its LocalOptions.User, where any other signs in with auth. A Local
// connection has no HTTPRequest or RemoteAddr, but nor may one served with
// ServeTransport, such as a test's, so Local is what tells them apart, as
// in OnConnect.
func (c *Conn) Local() bool { return c.local }

// Context is canceled when the connection ends.
func (c *Conn) Context() context.Context { return c.ctx }

// Done is closed when the connection ends.
func (c *Conn) Done() <-chan struct{} { return c.rt.Done() }

// Notify queues a notification to this connection, such as a Message, a
// UserUpdate, or a StatusUpdate: Encode, then Send. It reports false when
// the connection is closed, or the notification cannot be encoded, which
// is logged. Like Send, it never blocks. To send one notification to many
// connections, Encode it once, and Broadcast or Send the Frame. A
// ServerInfo goes to SendServerInfo, which fills it in and keeps it as
// the connection's ServerInfo.
func (c *Conn) Notify(n apron.Notification) bool {
	if info, ok := n.(apron.ServerInfo); ok {
		return c.SendServerInfo(info)
	}
	frame, err := apron.Encode(n)
	if err != nil {
		c.server.logger().Error("apron: encoding a notification", "error", err)
		return false
	}
	return c.Send(frame)
}

// Send queues encoded frames, such as one Encode made once for many
// connections, to be written one after another, with no other frame
// between them, such as a room's state and the cursors that complete it;
// they take one place in the queue (Config.OutgoingQueue). It reports
// false when the connection is closed.
//
// Send never blocks, and calls nothing of the backend's: a client whose
// queue is full is too slow to keep up, and is disconnected. So a backend
// that keeps its state under a lock sends while it holds it, which is what
// keeps every connection's frames in the order of the changes they
// describe (§1); one that sends after it lets go of the lock lets two
// senders' frames cross, such as two messages whose log_ids arrive out of
// order.
func (c *Conn) Send(frames ...apron.Frame) bool {
	if len(frames) == 0 {
		return true
	}
	c.mu.Lock()
	if c.holding {
		// A copy, so that frames, the caller's, stays the caller's: Send
		// of one frame allocates nothing.
		c.held = append(c.held, slices.Clone(frames))
		c.mu.Unlock()
		return true
	}
	c.mu.Unlock()
	return c.enqueue(frames)
}

// BroadcastTo sends one frame to each connection of conns, as Send does to
// each, such as a room's members from the backend's own lists, as
// Broadcast sends one to those its filter picks. It queues the frame to
// every connection before it wakes their writers, so that a backend that
// sends while it holds its lock holds it for less. Like Send, it never
// blocks.
//
//	s.BroadcastTo(frame, maps.Keys(room.members))
func (s *Server) BroadcastTo(frame apron.Frame, conns iter.Seq[*Conn]) {
	var w waker
	defer w.wake()
	for c := range conns {
		c.sendDeferred(frame, &w)
	}
}

// sendDeferred queues a frame as Send does, but leaves its writer to be
// woken (core.Conn.SendFrameDeferred), by w.
func (c *Conn) sendDeferred(frame apron.Frame, w *waker) {
	c.mu.Lock()
	if c.holding {
		c.held = append(c.held, []apron.Frame{frame})
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	if tee := c.tee.Load(); tee != nil {
		// A link's member: its frames go to the link's connections.
		if !c.rt.Closing() {
			for _, to := range *tee {
				to.sendDeferred(frame, w)
			}
		}
		return
	}
	if _, wake := c.rt.SendFrameDeferred(frame); wake {
		w.add(c.rt)
	}
}

// enqueue queues frames as one batch.
func (c *Conn) enqueue(frames []apron.Frame) bool {
	if tee := c.tee.Load(); tee != nil {
		if c.rt.Closing() {
			return false
		}
		for _, to := range *tee {
			to.Send(frames...)
		}
		return true
	}
	if len(frames) == 1 {
		return c.rt.SendFrame(frames[0])
	}
	return c.rt.Send(framesOf(frames)...)
}

// HoldUntil holds every frame queued after it until p is done, so that a
// reply queued after a change is made durable in the background, such as a
// new account's, is sent only once it is. If p then has an error, the
// frames after it are never sent: the connection is sent Config.HoldFailed
// and closed. A hold placed while auth runs holds its result too. HoldUntil
// reports false when the connection is closed or fell behind.
func (c *Conn) HoldUntil(p Pending) bool {
	if tee := c.tee.Load(); tee != nil {
		for _, to := range *tee {
			to.HoldUntil(p)
		}
	}
	return c.rt.Fence(p)
}

// hold queues notifications aside until release.
func (c *Conn) hold() {
	c.mu.Lock()
	c.holding = true
	c.mu.Unlock()
}

// release queues the notifications held since hold, after what is already
// queued, or, with discard, drops them.
func (c *Conn) release(discard bool) {
	c.mu.Lock()
	held := c.held
	c.held, c.holding = nil, false
	// Queued under mu, so that a Send that finds holding cleared comes after.
	for _, frames := range held {
		if discard || !c.enqueue(frames) {
			break
		}
	}
	c.mu.Unlock()
}

// Close ends the connection at once.
func (c *Conn) Close() { c.rt.Stop() }

// CloseWithError sends an error about the connection as a whole, after the
// frames already queued, then closes it (§1.1). A nil e is sent as an
// internal error, as the frame must carry one.
func (c *Conn) CloseWithError(e *apron.Error) {
	if e == nil {
		e = internalError()
	}
	payload, err := core.Marshal(&core.ReplyFrame{Error: e})
	if err != nil {
		return
	}
	c.rt.SendLast(payload)
}

// ClosePolicy sends an error about the connection as a whole (§1.1), as
// CloseWithError does, and closes a WebSocket with status 1008, policy
// violation, and e's message as the reason, cut to fit a close frame: for
// a connection the server closes as its policy says, such as one whose
// user it no longer lets in.
func (c *Conn) ClosePolicy(e *apron.Error) {
	if e == nil {
		e = internalError()
	}
	payload, err := core.Marshal(&core.ReplyFrame{Error: e})
	if err != nil {
		return
	}
	c.rt.SendLastClosing(payload, policyViolation, closeReason(e.Message))
}

// policyViolation is the WebSocket close status 1008 (RFC 6455 §7.4.1).
const policyViolation = 1008

// closeReason is text cut, at a character, to the 123 bytes a close
// frame's reason holds.
func closeReason(text string) string {
	const most = 123
	if len(text) <= most {
		return text
	}
	cut := most
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}

func (c *Conn) pong() { c.rt.Pong() }
