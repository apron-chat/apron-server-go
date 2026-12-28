package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/internal/core"
	"github.com/apron-chat/apron-server-go/apron/sharecheck"
)

// Errors of a Local connection.
var (
	// ErrFellBehind ends a Local connection whose OnFrame did not keep up.
	ErrFellBehind = errors.New("apron: the connection's frame handler fell behind")
	// ErrReentrant is a call made from inside the handling of another call
	// on the same Local connection, which would wait for itself.
	ErrReentrant = errors.New("apron: the connection is waiting on this call; use another connection")
	// ErrNotRequest is a Call of a method clients send only as a
	// notification, such as ping or activity, which is never answered; send
	// it with Notify.
	ErrNotRequest = errors.New("apron: the method is a notification, which gets no reply; use Notify")
)

// LocalOptions configure a Local connection.
type LocalOptions struct {
	// User is who the connection asks to be: it is signed in as User from
	// the start, unless OnConnect makes it another user (see Local).
	User apron.User
	// Data is the backend's value for the connection (Conn.SetData), set
	// before OnConnect is called, such as the backend's own record of the
	// connection, which OnConnect then tells from a network one's.
	Data any
	// OnFrame, if set, gets each frame sent to the connection but the
	// replies to Call, which go to Call, in order, on a goroutine of the
	// connection's own: the server frame first, then notifications and
	// connection errors. Without it, they are dropped. A frame is shared
	// with every connection it was sent to, read only: OnFrame changes a
	// copy, which a test binary checks (package sharecheck).
	//
	// OnFrame may Call, and wait for the reply: a reply goes straight to
	// its Call, never through OnFrame's queue, so it is not held up by
	// the frames OnFrame has yet to take, and the wait cannot be for
	// itself. Those frames, the ones sent while it waits, such as the
	// notifications its own request causes, wait in the queue meanwhile,
	// and count toward Queue.
	OnFrame func(apron.Frame)
	// Queue bounds the frames waiting to be written to the connection, and
	// those waiting for OnFrame; 1024 by default. An OnFrame that lets more
	// pile up ends the connection with ErrFellBehind.
	Queue int
}

// Local is an in-process connection to a Server: a client in the same
// program, such as a bot, a bridge, or a test, whose requests take the same
// path as a network client's, deduplication and all.
//
// It is signed in from the start, as LocalOptions.User, without Auth, and
// otherwise opens as a network connection does: the Server calls OnConnect
// for it, with Conn.Local true, then ServerInfo, whose server frame is its
// first frame, and OnDisconnect when it ends, or when OnConnect refuses
// it. The frames the backend sends it while OnConnect and ServerInfo run are
// sent after the server frame, so a backend that keeps its connections
// under its own lock adds a Local one, and sends it what a sign-in would,
// in OnConnect, as for a network connection in Auth. Server.Local calls
// them in the caller's goroutine and returns their outcome, such as
// OnConnect's error, so the backend does not open a Local connection while
// it holds a lock they take: that waits forever, and is logged once it has
// waited 10 seconds. It does not count toward MaxConnections.
//
// Its caller says who it is, but the backend has the last word: OnConnect
// may make the connection another user (Conn.SetIdentity), such as one with a
// user_id of the backend's own, or the name it asked for normalized, as a
// network client's auth result may differ from what it asked for. The
// connection is then sent a user notification right after its server
// frame, before anything else, {"you": patch}, the patch of the user it
// asked for (User.Patch, §3.3.3), as a network client learns who it is
// from its auth result; and Conn().Identity() is who it is. OnConnect may not
// sign it out: a Local connection opens signed in.
type Local struct {
	s      *Server
	c      *Conn
	prefix string
	nextID atomic.Uint64
	// turn holds a token while a call is processed: a connection's frames
	// are processed one at a time.
	turn chan struct{}
	// pending are the calls waiting for their replies, by the number of
	// their ids.
	pendingMu sync.Mutex
	pending   map[uint64]chan localReply
	// replies are the channels Call waits for its reply on, which one that
	// took its reply gives back: the connection's own, as a channel is of
	// the goroutines that made it (testing/synctest).
	replies sync.Pool
	frames  chan apron.Frame

	closed    chan struct{}
	closeOnce sync.Once
	errMu     sync.Mutex
	err       error
}

// localOpenStall is how long Server.Local waits for OnConnect and ServerInfo
// before it logs that it does.
const localOpenStall = 10 * time.Second

type localReply struct {
	result jsontext.Value
	err    *apron.Error
}

// inFlight is the context key of a call being handled on a Local
// connection, whose value is its callContext.
type inFlight struct{ l *Local }

// callContext is the context of a call being handled on a Local
// connection, its caller's with the call in it: running is set while its
// handler runs. It is one allocation, where context.WithValue and the
// flag were two.
type callContext struct {
	context.Context
	l       *Local
	running atomic.Bool
}

func (c *callContext) Value(key any) any {
	if key == (inFlight{c.l}) {
		return c
	}
	return c.Context.Value(key)
}

// Local opens an in-process connection, and returns once its server frame
// is queued. An error of OnConnect is returned as it is, and apron.ErrClosed when
// the Server is shut down.
func (s *Server) Local(options LocalOptions) (*Local, error) {
	s.made()
	if !apron.ValidID(options.User.UserID) {
		return nil, errors.New("apron: a Local connection needs a user")
	}
	queue := orDefault(options.Queue, 1024)
	l := &Local{s: s, prefix: rand.Text()[:12] + "-", turn: make(chan struct{}, 1), pending: map[uint64]chan localReply{}, closed: make(chan struct{})}
	if options.OnFrame != nil {
		l.frames = make(chan apron.Frame, queue)
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := s.newConn(ctx, cancel, localWriter{l}, queue, func() { l.shut(ErrFellBehind) })
	l.c = c
	c.local = true
	c.SetIdentity(options.User)
	c.SetData(options.Data)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		cancel()
		return nil, apron.ErrClosed
	}
	s.serving.Add(1)
	s.mu.Unlock()

	if onFrame := options.OnFrame; onFrame != nil {
		s.serving.Go(func() {
			if sharecheck.Enabled() {
				var log sharecheck.Log
				onFrame = l.checkedOnFrame(onFrame, &log)
				defer log.Check()
			}
			for {
				select {
				case frame := <-l.frames:
					onFrame(frame)
				case <-l.closed:
					// What was queued before the end, such as an error
					// about the connection, is still OnFrame's, but for
					// an OnFrame that fell behind.
					for !errors.Is(l.Err(), ErrFellBehind) {
						select {
						case frame := <-l.frames:
							onFrame(frame)
							continue
						default:
						}
						break
					}
					return
				}
			}
		})
	}
	// In process, there is no transport to ping.
	c.rt.Start(false)
	// A caller that holds a lock OnConnect or ServerInfo takes waits for
	// itself forever, which no runtime check tells, so the wait is logged.
	stall := localOpenStall
	stalled := time.AfterFunc(stall, func() {
		s.logger().Warn("apron: Server.Local is still waiting for OnConnect and Hello; does its caller hold a lock they take?", "user_id", options.User.UserID, "waited", stall)
	})
	err := s.openLocal(ctx, c, options.User)
	stalled.Stop()
	if err != nil {
		s.serving.Done()
		return nil, err
	}
	// ctx ends as the connection stops (newConn): no goroutine waits for
	// it meanwhile, so that an idle Local, such as a linked server's
	// user's, keeps none.
	context.AfterFunc(ctx, func() {
		defer s.serving.Done()
		l.shut(apron.ErrClosed)
		s.mu.Lock()
		s.forgetConn(c)
		s.mu.Unlock()
		s.disconnected(c)
	})
	return l, nil
}

// *Local is the in-process apron.Conn (Dialer).
var _ apron.Conn = (*Local)(nil)

// Dialer returns an apron.Dialer that opens a Local connection to s with
// options, and the frame handler of its caller, such as a bot (package
// apron/bot) or a feed (package apron/feed), as its OnFrame, in place of
// options.OnFrame: a bot in the same program as its server starts with
//
//	echo, err := bot.Start(srv.Dialer(server.LocalOptions{User: apron.User{UserID: "echo", Name: "Echo"}}), bot.Options{...})
//
// rather than with a func of its own that calls Local, which would return
// a nil *Local as a non-nil apron.Conn when Local fails. Each dial opens a
// new connection with the same options: the first, and each the caller
// opens again after the server ended the one before. Once the Server is
// shut down, a dial returns apron.ErrClosed, and a bot stops dialing; a
// dial whose ctx is done opens nothing.
func (s *Server) Dialer(options LocalOptions) apron.Dialer {
	s.made()
	return func(ctx context.Context, onFrame func(apron.Frame)) (apron.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dialed := options
		dialed.OnFrame = onFrame
		l, err := s.Local(dialed)
		if err != nil {
			// A nil *Local is no nil apron.Conn.
			return nil, err
		}
		return l, nil
	}
}

// openLocal opens a Local connection as a network one opens (ServeTransport):
// OnConnect, then the server frame, and the user notification of the user
// OnConnect made it, if another than asked, which go before anything the
// backend sends meanwhile. A connection that does not open is closed, and
// OnDisconnect called for it, once OnConnect was.
func (s *Server) openLocal(ctx context.Context, c *Conn, asked apron.User) error {
	c.hold()
	fail := func(err error) error {
		c.release(true)
		c.Close()
		s.disconnected(c)
		return err
	}
	if connect := s.config.OnConnect; connect != nil {
		if err := connect(ctx, c); err != nil {
			return fail(err)
		}
	}
	user := c.Identity()
	if !apron.ValidID(user.UserID) {
		return fail(errors.New("apron: OnConnect left a Local connection without a user"))
	}
	info := s.complete(s.backend.ServerInfo(ctx, c))
	frames := make([]apron.Frame, 1, 2)
	frame, err := apron.Encode(info)
	if err != nil {
		s.logger().Error("apron: encoding the server frame", "error", err)
	}
	frames[0] = frame
	if you, changed := user.Patch(asked); changed && err == nil {
		if frame, err = apron.Encode(userFrame{You: &you}); err != nil {
			s.logger().Error("apron: encoding a Local connection's user", "error", err)
		}
		frames = append(frames, frame)
	}
	s.mu.Lock()
	if err == nil && s.closed {
		err = apron.ErrClosed
	}
	if err != nil {
		s.mu.Unlock()
		return fail(err)
	}
	s.addConn(c)
	s.mu.Unlock()
	c.opened(info)
	c.enqueue(frames)
	c.release(false)
	return nil
}

// Conn is the connection, for the backend.
func (l *Local) Conn() *Conn { return l.c }

// Identity is who the connection is signed in as, shared (Conn.Identity):
// the user it asked for, or the one OnConnect made it, or since, such as
// by a rename. A Local connection is signed in from the start.
func (l *Local) Identity() apron.User { return l.c.Identity() }

// UserID is the connection's user_id, "" when it is not signed in.
func (l *Local) UserID() string { return l.c.UserID() }

// Done is closed when the connection ends, once Err has the reason.
func (l *Local) Done() <-chan struct{} { return l.closed }

// Err returns why the connection ended, such as ErrFellBehind, or nil while
// it is open.
func (l *Local) Err() error {
	l.errMu.Lock()
	defer l.errMu.Unlock()
	return l.err
}

// Close ends the connection. It returns nil, or, when the connection had
// ended already, why, as Err does: apron.ErrClosed after an earlier Close or the
// Server's Shutdown, or ErrFellBehind. OnDisconnect may still be running
// when it returns: Done is closed as the connection ends, before it.
func (l *Local) Close() error {
	err := l.Err()
	l.c.Close()
	return err
}

func (l *Local) shut(err error) {
	l.errMu.Lock()
	if l.err == nil {
		l.err = err
		if err == ErrFellBehind {
			l.s.stats.fellBehind.Add(1)
		}
	}
	l.errMu.Unlock()
	l.closeOnce.Do(func() { close(l.closed) })
}

// Call sends a request and returns its result, or its error reply as an
// *Error. The request is handled in the caller's goroutine, with ctx as its
// context, and Call waits for its reply, also one answered later
// (Reply.Later), which the next Call on the connection does not wait for. A
// call made from inside the handler of another on the same connection is
// ErrReentrant, and one of a method that is only ever a notification, which
// would wait for a reply forever, is ErrNotRequest.
func (l *Local) Call(ctx context.Context, method string, params any) (jsontext.Value, error) {
	return l.callNumbered(ctx, l.nextID.Add(1), sender{}, method, params)
}

// CallAs sends a request that acts as the user userID, as Call sends one
// of the connection's own user: the backend reads userID from the
// request (Request.As), decides whether the connection's user may act as
// that user, and serves it as that user if so, such as an extension's
// connection posting as each of the users it acts as, rather than
// holding a connection for each. Only an in-process caller names the
// user so: a request from the network never acts as another user. auth
// is refused, as it signs the connection itself in.
//
// The request is that user's for deduplication (§1.2), within a scope of
// the connection's user's own: a resend with the same id as the same user
// gets the original's outcome, and neither the user's own requests, nor
// those acting as another user, share it. A me result does not become
// the connection's identity (Conn.Identity), which stays its own.
//
// CallAs is ordered with the connection's other requests as Call is: one
// at a time, so a CallAs from inside the handling of another request on
// the connection is ErrReentrant.
func (l *Local) CallAs(ctx context.Context, userID, method string, params any) (jsontext.Value, error) {
	if !apron.ValidID(userID) {
		return nil, errors.New("apron: CallAs needs a user_id")
	}
	return l.callNumbered(ctx, l.nextID.Add(1), sender{as: userID}, method, params)
}

// relay sends a link's request of id as Call sends one, deduplicated by
// id rather than its own (link.serve).
func (l *Local) relay(ctx context.Context, id, method string, params jsontext.Value) (jsontext.Value, error) {
	return l.callNumbered(ctx, l.nextID.Add(1), sender{dedupID: id}, method, params)
}

// callNumbered sends the connection's request number n, which its id
// says.
func (l *Local) callNumbered(ctx context.Context, n uint64, from sender, method string, params any) (jsontext.Value, error) {
	if l.notificationOnly(method) {
		return nil, ErrNotRequest
	}
	id := l.prefix + strconv.FormatUint(n, 10)
	reply, _ := l.replies.Get().(chan localReply)
	if reply == nil {
		reply = make(chan localReply, 1)
	}
	l.pendingMu.Lock()
	l.pending[n] = reply
	l.pendingMu.Unlock()
	if err := l.process(ctx, method, id, params, from); err != nil {
		l.abandonCall(n, reply)
		return nil, err
	}
	select {
	case r := <-reply:
		// receive took the call from pending before it sent the reply.
		l.replies.Put(reply)
		if r.err != nil {
			return nil, r.err
		}
		return r.result, nil
	case <-l.closed:
		l.abandonCall(n, reply)
		return nil, l.Err()
	case <-ctx.Done():
		l.abandonCall(n, reply)
		return nil, ctx.Err()
	}
}

// abandonCall forgets a call that does not wait for its reply. Its channel
// goes back to the pool only when no reply can come on it: receive took
// it from pending, and sends on it, unless abandonCall took it first.
func (l *Local) abandonCall(n uint64, reply chan localReply) {
	l.pendingMu.Lock()
	_, waiting := l.pending[n]
	delete(l.pending, n)
	l.pendingMu.Unlock()
	if waiting {
		l.replies.Put(reply)
	}
}

// Notify sends a notification, such as activity, and returns once it is
// handled, in the caller's goroutine with ctx as its context, as Call does
// a request. Nothing answers a notification: a method that is not one, or
// params that are not valid, are ignored (§1.1).
func (l *Local) Notify(ctx context.Context, method string, params any) error {
	return l.process(ctx, method, "", params, sender{})
}

// NotifyAs sends a notification that acts as the user userID, as Notify
// sends one of the connection's own user, and CallAs a request: its
// handler reads userID from its context (As), decides whether the
// connection's user may act as that user, and applies it as that user if
// so, such as an extension's connection relaying typing (§4.6) for each
// of the users it acts as. Only an in-process caller names the user so: a
// notification from the network never acts as another user, and As is
// "" for it. A handler that does not read As applies the notification
// as the connection's own user, so As grants nothing by itself.
func (l *Local) NotifyAs(ctx context.Context, userID, method string, params any) error {
	if !apron.ValidID(userID) {
		return errors.New("apron: NotifyAs needs a user_id")
	}
	return l.process(ctx, method, "", params, sender{as: userID})
}

// notificationOnly reports whether a method is only ever handled as a
// notification (§1.1): ping, and the methods registered as notifications.
func (l *Local) notificationOnly(method string) bool {
	if core.NotificationOnly[method] {
		return true
	}
	m, found := l.s.method(method)
	return found && m.notify != nil
}

// process sends a frame, a request with id or else a notification, from
// from, and handles it once the connection's frame before it is done.
func (l *Local) process(ctx context.Context, method, id string, params any, from sender) error {
	if call, _ := ctx.Value(inFlight{l}).(*callContext); call != nil && call.running.Load() {
		return ErrReentrant
	}
	frame := core.RequestFrame{Method: method, Params: params}
	if id != "" {
		frame.ID = &id
	}
	payload, err := core.Marshal(&frame)
	if err != nil {
		return err
	}
	select {
	case l.turn <- struct{}{}:
	case <-l.closed:
		return l.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-l.turn }()
	select {
	case <-l.closed:
		return l.Err()
	default:
	}
	// A call from the work of a reply answered later, once the handler
	// has returned, is no reentrant one.
	call := &callContext{Context: ctx, l: l}
	call.running.Store(true)
	defer call.running.Store(false)
	l.s.processFrame(call, l.c, payload, from)
	return nil
}

// receive takes a frame written to the connection: a reply goes to its
// Call, and anything else to OnFrame.
func (l *Local) receive(payload []byte) error {
	if isNotification(payload) {
		return l.toOnFrame(payload)
	}
	if id, r, ok := l.parseReply(payload); ok {
		l.answer(id, r)
		return nil
	}
	var frame struct {
		ID     *string        `json:"id"`
		Method string         `json:"method"`
		Result jsontext.Value `json:"result"`
		Error  *apron.Error   `json:"error"`
	}
	if err := json.Unmarshal(payload, &frame); err != nil {
		return err
	}
	if frame.ID != nil && frame.Method == "" {
		l.answer([]byte(*frame.ID), localReply{frame.Result, frame.Error})
		return nil
	}
	return l.toOnFrame(payload)
}

// answer hands a reply to the call waiting for it, if one is: a call of
// the connection's, whose id is its prefix and a number.
func (l *Local) answer(id []byte, r localReply) {
	digits, ours := bytes.CutPrefix(id, []byte(l.prefix))
	n, err := strconv.ParseUint(string(digits), 10, 64)
	if !ours || err != nil {
		return
	}
	l.pendingMu.Lock()
	waiting := l.pending[n]
	delete(l.pending, n)
	l.pendingMu.Unlock()
	if waiting != nil {
		waiting <- r
	}
}

// parseReply reads a reply as the Server writes one, in place
// (core.ParseReply), its result part of the reply, which is the request's
// own; it reports false for any other frame, which receive decodes as
// before.
func (l *Local) parseReply(payload []byte) (id []byte, r localReply, ok bool) {
	id, result, rawError, ok := core.ParseReply(payload)
	if !ok {
		return nil, localReply{}, false
	}
	r.result = result
	if rawError != nil && json.Unmarshal(rawError, &r.err) != nil {
		return nil, localReply{}, false
	}
	return id, r, true
}

// toOnFrame queues a frame that is no reply for OnFrame, if there is one.
func (l *Local) toOnFrame(payload []byte) error {
	if l.frames == nil {
		return nil
	}
	select {
	case l.frames <- apron.Frame(payload):
		return nil
	default:
		l.shut(ErrFellBehind)
		return ErrFellBehind
	}
}

// notificationPrefix begins every notification the Server encodes
// (apron.Encode), whose members are in the order of their names.
const notificationPrefix = `{"method":"`

// isNotification reports, without decoding it, whether a frame is valid
// JSON whose first member is a method that is not empty, as every
// notification the Server encodes is: no reply, which has no method, as
// decoding it would tell.
func isNotification(payload []byte) bool {
	return len(payload) > len(notificationPrefix) && string(payload[:len(notificationPrefix)]) == notificationPrefix &&
		payload[len(notificationPrefix)] != '"' && jsontext.Value(payload).IsValid()
}

// localWriter is a Local connection's transport.
type localWriter struct{ l *Local }

func (w localWriter) Write(_ context.Context, frame []byte) error { return w.l.receive(frame) }
func (localWriter) Ping(context.Context) error                    { return nil }
func (w localWriter) Close() error {
	w.l.shut(apron.ErrClosed)
	return nil
}
