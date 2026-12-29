package aprond

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/aprond/internal/livetext"
	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
)

// Errors of Sessions, which Session.Err reports and their requests return.
var (
	// ErrSessionClosed is returned by the requests of a Session that Close
	// closed.
	ErrSessionClosed = errors.New("apron: session closed")
	// ErrFellBehind is why the server closed a Session whose OnFrame fell
	// too far behind its frames, as it disconnects a client that does not
	// read.
	ErrFellBehind = server.ErrFellBehind
	// ErrReentrant is returned by a request a Session is asked to send
	// while the request it is sending waits on the caller, such as from a
	// filter or command that the session's own message runs: the session
	// sends one request at a time. Send it with another Session
	// (Actor.Connect), or as the Actor, whose requests each take a
	// connection of their own.
	ErrReentrant = server.ErrReentrant
)

// Actor is a user an extension acts as: its own bot (Registrar.Bot), a
// remote user of one of its links (Link.User), or a person's account
// that granted the link to act as it (Link.Actor). Its requests (Post,
// Edit, Delete, React, Typing, Join, History, Call, SetProfile,
// StreamAppend, and StreamTerminal) are its user's, with the same
// checks, limits, delivery, and push as a client's of that user, and go
// through its principal's pool of connections, the extension's for a
// bot and the link's otherwise, each request on one of its own while it
// runs, which are sent none of the user's frames (principal.go): an
// Actor holds no connection of its own until it opens one, a Session
// (Connect, Conn), which gets them. Its requests run in parallel, up to
// 16 of the pool's at once, beyond which they wait with their contexts,
// as does a request nested in the handling of others more than 16 deep.
// What a link's Actor writes is marked with the remote server's address
// (ext:remote), as Link says, and is in the link's rooms alone. An Actor
// is safe for concurrent use.
type Actor struct {
	s *Server
	// pool is the principal's that acts as the user: the extension's, or
	// one of its links'.
	pool   *actingPool
	userID string
	// applies is set for a link's Actor that applies the remote server's
	// records as a person, a guest, or a bot here (Link.ApplyAs).
	applies bool

	mu      sync.Mutex
	session *Session
}

// Bot is an account an extension owns and speaks through: it holds the
// "bot" role (§3.3.4), and is never a person's or another extension's. It
// is an Actor, whose requests are the bot's, with what only the
// extension's own account has besides: its service tokens (IssueToken).
// A Bot is safe for concurrent use.
type Bot struct {
	*Actor
}

// BotOptions configure a Bot.
type BotOptions struct {
	// Name is the bot's display name when its account is made.
	Name string
	// Scope, if set, limits the bot to some rooms (Server.SetScope), from
	// this start on: it sees no other, and leaves those it was in. A new
	// bot joins the default room only if the scope lists it. Nil keeps the
	// scope the bot had, if any; lift it with Host.ClearScope.
	Scope *RoomScope
}

// Bot makes the extension's bot with this user_id, or signs in the one it
// made at an earlier start, and connects it, with a Session of its own
// (Conn), which shows it present. A new bot joins the default
// room. The user_id follows the rules for requested ones (§3.3), and is
// refused if a person, or another extension's bot, ever had it; a user_id
// that Config.Roles grants roles to is the bot's to take, with those roles.
func (r *Registrar) Bot(userID string, options BotOptions) (*Bot, error) {
	if r.done.Load() {
		panic(fmt.Sprintf("apron: extension %s made a bot after Init", r.name))
	}
	s := r.s
	if !requestable(userID) {
		return nil, fmt.Errorf("apron: %q is no user_id a bot can have", userID)
	}
	s.mu.Lock()
	u := s.users.Get(userID)
	switch {
	case u != nil && u.OwnedBy(r.acting.principal.id()) && u.Bot:
	case u != nil && u.Owned():
		s.unlock()
		return nil, fmt.Errorf("apron: user_id %q is %s's", userID, u.Owner)
	case u != nil:
		s.unlock()
		return nil, fmt.Errorf("apron: user_id %q belongs to someone who is not a bot", userID)
	default:
		if !s.ids.ClaimGranted(userID, s.roomNamedLocked) {
			s.unlock()
			return nil, fmt.Errorf("apron: user_id %q was used by someone else", userID)
		}
		u = s.newAccountLocked(newAccount{userID: userID, name: options.Name, owner: r.acting.principal.id(), bot: true})
		// Its scope goes first, so that one without the default room does
		// not join it.
		s.setScopeLocked(u, newRoomScope(options.Scope))
		s.joinDefaultRoomLocked(u)
	}
	if options.Scope != nil {
		s.setScopeLocked(u, newRoomScope(options.Scope))
	}
	s.unlock()
	b := &Bot{Actor: r.acting.actor(userID)}
	if _, err := b.conn(); err != nil {
		return nil, err
	}
	return b, nil
}

// UserID is the user_id of the user the Actor acts as.
func (a *Actor) UserID() string { return a.userID }

// send sends a request as the Actor's user (withUser).
func (a *Actor) send(ctx context.Context, method string, params any) (jsontext.Value, error) {
	var result jsontext.Value
	err := a.withUser(ctx, func(send sender, _ *principalConn) error {
		var err error
		result, err = send(ctx, method, params)
		return err
	})
	return result, err
}

// withUser runs fn, which sends requests as the Actor's user with send,
// on a principal connection of its pool's (actingPool.with), p, once the
// principal may still act as the user, which the server checks again as
// it serves each request (actingClient): the error of one it may not is
// ErrMayNotAct's, such as ErrNotDelegated once the grant is revoked.
func (a *Actor) withUser(ctx context.Context, fn func(send sender, p *principalConn) error) error {
	s := a.s
	s.mu.RLock()
	_, err := a.delegationLocked(s.users.Get(a.userID))
	s.mu.RUnlock()
	if err != nil {
		return err
	}
	return a.pool.with(ctx, func(p *principalConn) error {
		return fn(func(ctx context.Context, method string, params any) (jsontext.Value, error) {
			if a.applies {
				ctx = context.WithValue(ctx, applyKey{}, true)
			}
			return p.callAs(ctx, a.userID, method, params)
		}, p)
	})
}

// delegationLocked is the delegation the Actor acts as u by: its
// principal's (mayActAsLocked), or, for one that applies a link's
// records, applyAsLocked's.
func (a *Actor) delegationLocked(u *userState) (delegation, error) {
	if a.applies {
		return a.s.applyAsLocked(a.pool.principal, u)
	}
	return a.s.mayActAsLocked(a.pool.principal, u)
}

// conn returns the Actor's own Session, made again if it was closed.
func (a *Actor) conn() (*Session, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.session != nil {
		select {
		case <-a.session.Done():
		default:
			return a.session, nil
		}
	}
	session, err := a.Connect(SessionOptions{})
	if err != nil {
		return nil, err
	}
	a.session = session
	return session, nil
}

// Conn is a connection of the Actor's own in package apron/server's
// terms (Session.Conn), opened at the first call, as Connect opens one,
// and again if the server closed it. An extension needs it only for what
// the Actor's own methods do not cover, with package apron's params and
// results, and the frames its user gets: such as a message request with
// an apron.MessageParams, or a bot of package apron/bot, for which it is
// an apron.Conn. A bot's is open from Registrar.Bot on.
func (a *Actor) Conn() (*server.Local, error) {
	session, err := a.conn()
	if err != nil {
		return nil, err
	}
	return session.conn, nil
}

// Call sends a request (PROTOCOL.md §1) as the Actor's user, and returns
// its result, or its error as an *Error.
func (a *Actor) Call(ctx context.Context, method string, params any) (jsontext.Value, error) {
	return a.send(ctx, method, params)
}

// Post posts a message as the Actor's user (Session.Post). A post of a
// link's Actor that names a remote message with an ID (WithRemote) that
// the link's index has already (Link.Find) posts nothing: it returns the
// message posted before, as the remote network's resends of a message,
// and a bridge's after a crash, are the same message, also once it moved
// out of the link's rooms; but for one in another of the link's rooms
// than its remote room's, which the post copies (replayLocked). One that
// another user posted is refused.
func (a *Actor) Post(ctx context.Context, roomID, text string, options ...PostOption) (apron.LogID, error) {
	return post(ctx, a.send, a.s, a.pool.host.name, roomID, text, options)
}

// Edit saves the message id as the Actor's user with the new text
// (§4.4): its room, the message it replies to, its format, mentions,
// embeds, and ext stay as they are, but for what options set, which
// may add uploads (WithUpload), and name the remote message's new room
// or ID (WithRemote). The rules are the user's: only its author saves
// it. A bridge edits the message of a remote one that Link.Find finds,
// and drops an edit of one it does not, which is never posted as new.
// The edit of a message that has ext.remote keeps it, and one of a
// message that has none, such as what a person wrote here, stays the
// person's own, never a copy.
func (a *Actor) Edit(ctx context.Context, id apron.LogID, text string, options ...PostOption) error {
	current, err := a.current(id)
	if err != nil {
		return err
	}
	p := newPost(current.RoomID, text, a.pool.host.name)
	p.edit = id
	if current.Body != nil {
		p.params.Body = current.Body.Body
		p.params.Body.Text = text
	}
	mentions := p.params.Body.Mentions
	p.params.Body.Mentions = nil
	if current.ReplyTo != nil {
		p.params.ReplyTo = apron.MessageRef{MessageID: logIDOf(current.ReplyTo.MessageID)}
	}
	for _, option := range options {
		option.applyPost(p)
	}
	if p.params.Body.Mentions == nil {
		p.params.Body.Mentions = mentions
	}
	if err := p.check(); err != nil {
		return err
	}
	_, err = p.send(ctx, a.send, a.s)
	return err
}

// current is the message id's current snapshot, as the Actor's user sees
// it.
func (a *Actor) current(id apron.LogID) (*roomlog.Message, error) {
	s := a.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	m := s.visibleMessageLocked(s.users.Get(a.userID), id.String())
	if m == nil {
		return nil, invalidParams("Unknown message %q", id.String())
	}
	return m.Current(), nil
}

// Delete deletes the message id as the Actor's user (§4.4), which only
// its author may: its tombstone has no ext, ext.remote neither, but the
// link's message index keeps it, so Link.Find still finds it. A bridge
// deletes the message of a remote one that Link.Find finds, and drops a
// deletion of one it does not.
func (a *Actor) Delete(ctx context.Context, id apron.LogID) error {
	current, err := a.current(id)
	if err != nil {
		return err
	}
	_, err = a.send(ctx, "message", editRequest{MessageID: id, RoomID: current.RoomID, Deleted: true})
	return err
}

// React adds emoji to the Actor's user's reactions to the message id
// (§4.7), or with on false, takes it away, and leaves its other
// reactions as they are. A reactions request replaces the user's whole
// set, so React sends the server the change alone, in-process, which it
// applies to the set it stores, under its lock: no reaction the user
// makes meanwhile is lost, by another of the extension's calls, another
// link's, or a connection of the person's own. A change that leaves the
// set as it is logs nothing.
func (a *Actor) React(ctx context.Context, id apron.LogID, emoji string, on bool) error {
	ctx = context.WithValue(ctx, reactDeltaKey{}, on)
	_, err := a.send(ctx, "reactions", map[string]any{"message_id": id, "emojis": []string{emoji}})
	return err
}

// reactDeltaKey is the context key of a reactions request that changes
// one emoji of the user's set, rather than replacing it (Actor.React):
// its value is true to add the request's one emoji, false to take it
// away. Only an in-process caller sets it.
type reactDeltaKey struct{}

// reactDelta reports whether the request whose context ctx is changes
// one emoji of the set, and whether it adds it.
func reactDelta(ctx context.Context) (on, ok bool) {
	if ctx == nil {
		return false, false
	}
	on, ok = ctx.Value(reactDeltaKey{}).(bool)
	return on, ok
}

// Typing shows the Actor's user typing in the room for d, rounded up to
// whole seconds, or with d 0, stops (§4.6), as an activity notification
// of the user's: it gets no reply, so a room the user may not type in
// shows nothing, but a link's act outside its rooms is refused.
func (a *Actor) Typing(ctx context.Context, roomID string, d time.Duration) error {
	s := a.s
	s.mu.RLock()
	u := s.users.Get(a.userID)
	if roomID == "" {
		roomID = s.defaultRoomLocked(u).ID()
	}
	act, err := s.mayActAsLocked(a.pool.principal, u)
	if err == nil && act.link() != "" {
		if refused := s.inScopeLocked(act, u, roomID, LinkIn); refused != nil {
			err = refused
		}
	}
	s.mu.RUnlock()
	if err != nil {
		return err
	}
	typing := apron.TypingFor(d)
	return a.pool.with(ctx, func(p *principalConn) error {
		err := p.conn.NotifyAs(ctx, a.userID, "activity", map[string]any{"room_id": roomID, "typing": typing.Seconds})
		if errors.Is(err, apron.ErrClosed) {
			err = ErrServerClosed
		}
		return err
	})
}

// Join joins a room as the Actor's user (Session.Join).
func (a *Actor) Join(ctx context.Context, roomID string) error {
	return join(ctx, a.send, roomID)
}

// History reads a room's messages as the Actor's user may
// (Session.History).
func (a *Actor) History(ctx context.Context, roomID string, options HistoryOptions) ([]apron.Message, error) {
	return history(ctx, a.send, roomID, options)
}

// SetProfile changes the Actor's user's profile with a `me` request
// (§3.3): a field the params set replaces the current value, one they
// leave out stays, and an empty value clears it. A bridge keeps a remote
// user's name and avatar in step with the remote network's with it. The
// Actor of a person's account is denied: the person's profile is theirs
// to change.
func (a *Actor) SetProfile(ctx context.Context, params apron.MeParams) error {
	_, err := a.send(ctx, "me", params)
	return err
}

// StreamAppend streams text into a message as the Actor's user
// (Session.StreamAppend).
func (a *Actor) StreamAppend(ctx context.Context, roomID, opening string, options ...StreamOption) (*LiveWriter, error) {
	return a.stream(ctx, roomID, "/embed-append", opening, options)
}

// StreamTerminal streams a terminal as the Actor's user
// (Session.StreamTerminal).
func (a *Actor) StreamTerminal(ctx context.Context, roomID, title string, options ...StreamOption) (*LiveWriter, error) {
	return a.stream(ctx, roomID, "/embed-terminal", title, options)
}

func (a *Actor) stream(ctx context.Context, roomID, command, args string, options []StreamOption) (*LiveWriter, error) {
	var w *LiveWriter
	err := a.withUser(ctx, func(send sender, p *principalConn) error {
		var err error
		w, err = stream(ctx, send, p.c, a.pool.host.name, roomID, command, args, options)
		return err
	})
	return w, err
}

// Session is an in-process connection of an Actor's own (Actor.Connect),
// signed in as its user, which the server checks the principal may act
// as, as it does each request of the Actor's. It speaks the protocol
// (PROTOCOL.md) as a WebSocket client does, and gets the frames a client
// would. Its methods, Post, Join, History, Call, and the streams, take
// aprond's options and give package apron's message_ids (apron.LogID) and
// messages (apron.Message). It sends one request at a time, in order; its
// methods are safe to call from any goroutine.
type Session struct {
	s     *Server
	actor *Actor
	c     *client
	conn  *server.Local
	// done is closed once the server has forgotten the connection, with
	// err set.
	done  chan struct{}
	errMu sync.Mutex
	err   error
}

// SessionOptions configure a Session.
type SessionOptions struct {
	// OnFrame receives the session's notifications, in order, on a
	// goroutine of the session's own: the frames that a client receives,
	// such as messages in the rooms its user joined and room_update. nil
	// drops them. A handler that falls far behind closes the session with
	// ErrFellBehind, as a client that does not read is disconnected.
	OnFrame func(frame jsontext.Value)
}

// sessionFrameQueue bounds the notifications waiting for OnFrame.
const sessionFrameQueue = 1024

// Connect opens a connection of the Actor's own, signed in as its user,
// such as one that reads the user's frames with OnFrame, which Close
// ends: the way to see what the user would see. The Actor's own requests
// do not need one (Actor). A link's does not show its user present
// (§4.5).
func (a *Actor) Connect(options SessionOptions) (*Session, error) {
	s := a.s
	c := &client{server: s}
	session := &Session{s: s, actor: a, c: c, done: make(chan struct{})}
	c.session = session
	local := server.LocalOptions{
		User:  apron.User{UserID: a.userID},
		Data:  c,
		Queue: max(s.config.OutgoingQueue, sessionFrameQueue),
	}
	if options.OnFrame != nil {
		local.OnFrame = func(frame apron.Frame) { options.OnFrame(jsontext.Value(frame)) }
	}
	// srv opens the connection as a network one, calling backend.connected
	// (connectSession) and ServerInfo, which take s.mu, so it is opened without
	// it.
	conn, err := s.srv.Local(local)
	switch {
	case errors.Is(err, apron.ErrClosed):
		return nil, ErrServerClosed
	case err != nil:
		return nil, err
	}
	session.conn = conn
	return session, nil
}

// connectSession signs a Session's connection in as its Actor's user, as
// a network connection is signed in by auth, while srv opens it, if the
// Actor's principal may act as that user (mayActAsLocked), with the
// delegation that decides what it may do: frames sent to it meanwhile,
// such as those after a sign-in, go after its server frame.
func (s *Server) connectSession(c *client, wc *server.Conn) error {
	a := c.session.actor
	s.mu.Lock()
	defer s.unlock()
	if s.closed {
		return ErrServerClosed
	}
	u := s.users.Get(a.userID)
	d, err := s.mayActAsLocked(a.pool.principal, u)
	if err != nil {
		return err
	}
	if d.grant == grantDelegated {
		// A connection signed in as the person is sent what they see in
		// every room, beyond the link's rooms (LinkOptions.Rooms).
		return errors.New("apron: a link acts as a person only through its Actor's requests, in its rooms, and opens no connection as them")
	}
	c.conn, c.delegation, c.connectedAt = wc, d, time.Now()
	if scope := d.dedupScope(); scope != "" {
		wc.SetDedupScope(scope)
	}
	c.baseURL = s.sessionBaseURLLocked()
	c.request = s.extContext
	s.clients[c] = struct{}{}
	s.sessionCount++
	s.attachLocked(c, u)
	s.sendAfterAuthLocked(c)
	s.signedInLocked(c, u)
	return nil
}

// forgotten records why the session closed, once the server has forgotten
// its connection (backend.disconnected). Whether it fell behind is read
// from its server.Local when asked (Err), as srv may forget a connection
// that fails to open before Connect has it.
func (b *Session) forgotten(serverClosed bool) {
	if serverClosed {
		b.setErr(ErrServerClosed)
	}
	close(b.done)
}

// setErr records why the session closed, unless it was recorded already.
func (b *Session) setErr(err error) {
	b.errMu.Lock()
	if b.err == nil {
		b.err = err
	}
	b.errMu.Unlock()
}

// sessionBaseURLLocked is the base of the URLs a Session's connection mints:
// Config.PublicURL, else the latest WebSocket connection's when it is on a
// loopback host, as in development.
func (s *Server) sessionBaseURLLocked() string {
	if base, err := s.streamBaseURLLocked(); err == nil {
		return base
	}
	return "http://localhost"
}

// streamBaseURLLocked is the base of a Session's live text URLs, which
// people open. Without Config.PublicURL a session has no request to take
// the server's address from: the latest WebSocket connection's is used
// only on a loopback host, as one from elsewhere names whatever host its
// client said.
func (s *Server) streamBaseURLLocked() (string, error) {
	if s.config.PublicURL != "" {
		return s.config.PublicURL, nil
	}
	if parsed, err := url.Parse(s.seenBaseURL); err == nil && parsed.Host != "" {
		host := parsed.Hostname()
		if ip := net.ParseIP(host); host == "localhost" || (ip != nil && ip.IsLoopback()) {
			return s.seenBaseURL, nil
		}
	}
	return "", errors.New("apron: an Actor's live text needs Config.PublicURL (aprond --public-url), the address people open it at")
}

// UserID is the user_id of the user the session is signed in as.
func (b *Session) UserID() string { return b.actor.userID }

// Conn is the session's connection in package apron/server's terms, as
// Actor.Conn is the Actor's: for what the session's own methods do not cover,
// with package apron's params and results. Its errors are apron/server's:
// a refusal as a *apron.Error, which is an *Error, and apron.ErrClosed
// once the session is closed, where the session's own methods return
// Err's. auth is refused: a session stays signed in as its user.
func (b *Session) Conn() *server.Local { return b.conn }

// Done is closed once the session is closed, by Close or by the server.
func (b *Session) Done() <-chan struct{} { return b.done }

// Err reports why the session closed, once Done is closed:
// ErrSessionClosed after Close, ErrServerClosed at shutdown, ErrFellBehind,
// or nil while it is open.
func (b *Session) Err() error {
	select {
	case <-b.done:
	default:
		b.errMu.Lock()
		defer b.errMu.Unlock()
		return b.err
	}
	b.closing()
	b.errMu.Lock()
	defer b.errMu.Unlock()
	return b.err
}

// closing records why the session is closing, unless that was recorded
// already: it fell behind, or else it was closed.
func (b *Session) closing() {
	if errors.Is(b.conn.Err(), server.ErrFellBehind) {
		b.setErr(ErrFellBehind)
	}
	b.setErr(ErrSessionClosed)
}

// Close ends the session and waits until the server forgot it. The
// Actor's user stays.
func (b *Session) Close() error {
	b.closing()
	_ = b.conn.Close()
	<-b.done
	return nil
}

func (b *Session) closedErr() error {
	if errors.Is(b.conn.Err(), server.ErrFellBehind) {
		return ErrFellBehind
	}
	if err := b.Err(); err != nil {
		return err
	}
	return ErrSessionClosed
}

// Call sends a request (PROTOCOL.md §1) and returns its result, or its
// error as an *Error. params is any value that encodes as a JSON object,
// or nil. auth is refused: a session stays signed in as its user.
func (b *Session) Call(ctx context.Context, method string, params any) (jsontext.Value, error) {
	if method == "auth" {
		return nil, errors.New("apron: a session is signed in as its user")
	}
	return b.send(ctx, method, params)
}

// send sends a request on the session's connection.
func (b *Session) send(ctx context.Context, method string, params any) (jsontext.Value, error) {
	result, err := b.conn.Call(ctx, method, params)
	return result, b.requestErr(err)
}

// sender sends a request as an Actor's user, and returns its result, or
// its error as the Actor's or the Session's: Actor.send, Session.send.
type sender func(ctx context.Context, method string, params any) (jsontext.Value, error)

// requestErr is the error of a request: why the session closed, once it
// has.
func (b *Session) requestErr(err error) error {
	if errors.Is(err, apron.ErrClosed) || errors.Is(err, server.ErrFellBehind) {
		return b.closedErr()
	}
	return err
}

// postRequest is a message a Session posts, as options set it: the params
// of a new message, or of a command that streams live text.
type postRequest struct {
	params    apron.MessageParams
	extension string
	// extErr is the error of an ext value, or an embed, that is not JSON,
	// and replyErr of a reply_to that is no message_id.
	extErr, replyErr error
	// edit is the message an edit saves (Actor.Edit), 0 for a new one;
	// uploads are the files to write into the message's new upload
	// embeds, in order (WithUpload); noPush posts without a push
	// (WithoutPush).
	edit    apron.LogID
	uploads []upload
	noPush  bool
}

// upload is a file to write into a message's upload embed (WithUpload).
type upload struct {
	contentType string
	r           io.Reader
}

// editRequest is a save of an existing message (§4.4), as a request
// sends it.
type editRequest struct {
	MessageID apron.LogID      `json:"message_id"`
	RoomID    string           `json:"room_id"`
	Deleted   bool             `json:"deleted,omitzero"`
	Body      apron.Body       `json:"body,omitzero"`
	ReplyTo   apron.MessageRef `json:"reply_to,omitzero"`
	Ext       apron.Ext        `json:"ext,omitempty"`
}

// send sends the post, or the edit, with send, and then writes its
// uploads in-process, as a client PUTs each to its write URL (§4.8.4),
// to the server s.
func (p *postRequest) send(ctx context.Context, send sender, s *Server) (apron.LogID, error) {
	if p.noPush {
		ctx = context.WithValue(ctx, noPushKey{}, true)
	}
	var params any = p.params
	if p.edit != 0 {
		params = editRequest{MessageID: p.edit, RoomID: p.params.RoomID, Body: p.params.Body, ReplyTo: p.params.ReplyTo, Ext: p.params.Ext}
	}
	result, err := callResult[apron.MessageResult](ctx, send, "message", params)
	if err != nil {
		return 0, err
	}
	writes := slices.DeleteFunc(result.Embeds, func(w apron.EmbedWrite) bool { return w.Kind != "upload" })
	if len(writes) != len(p.uploads) {
		return result.MessageID, errors.New("apron: the server reserved no write for each upload")
	}
	for i, w := range writes {
		_, token, ok := strings.Cut(w.WriteURL, writePath)
		if !ok {
			return result.MessageID, errors.New("apron: the server returned no write URL")
		}
		if err := s.writeInProcess(ctx, token, p.uploads[i].contentType, p.uploads[i].r); err != nil {
			return result.MessageID, err
		}
	}
	return result.MessageID, nil
}

// check returns the error of a request that is not sent: one whose ext
// does not encode, or that the server refuses for its room_id, which it
// reads first, or its reply_to, with the server's errors. The room_id ""
// is refused, rather than left out for the default room.
func (p *postRequest) check() error {
	switch {
	case p.extErr != nil:
		return p.extErr
	case !apron.ValidID(p.params.RoomID):
		return InvalidParams("room_id must be an ID: not empty, without whitespace or control characters")
	}
	return p.replyErr
}

// PostOption sets a field of a message a Session posts.
type PostOption interface{ applyPost(p *postRequest) }

// StreamOption sets a field of the message live text is posted in.
type StreamOption interface{ applyStream(p *postRequest) }

// ReplyOption is an option of both posts and streams.
type ReplyOption interface {
	PostOption
	StreamOption
}

type postFunc func(p *postRequest)

func (f postFunc) applyPost(p *postRequest) { f(p) }

type replyTo apron.LogID

func (r replyTo) applyPost(p *postRequest) {
	// The server's own errors for a reply_to that names no message_id.
	switch id := apron.LogID(r); {
	case id < 0:
		p.replyErr = InvalidParams("reply_to.message_id must be a positive decimal string")
	case id > apron.MaxLogID:
		p.replyErr = InvalidParams("reply_to.message_id must be below 2^53")
	case id != 0:
		p.params.ReplyTo = apron.MessageRef{MessageID: id}
	}
}

func (r replyTo) applyStream(p *postRequest) { r.applyPost(p) }

// ReplyTo makes the message a reply to messageID (§3.5.4); 0 leaves it no
// reply.
func ReplyTo(messageID apron.LogID) ReplyOption { return replyTo(messageID) }

// Markdown renders the message's text as Markdown (§3.5.2).
func Markdown() PostOption {
	return postFunc(func(p *postRequest) { p.params.Body.Format = apron.Markdown })
}

// Mention mentions users (§3.5.5), whom the text names as @user_id.
func Mention(userIDs ...string) PostOption {
	return postFunc(func(p *postRequest) {
		p.params.Body.Mentions = append(p.params.Body.Mentions, userIDs...)
	})
}

// WithExt writes value under the extension's name in the message's ext
// (§4.13), such as a bridge's own data about the message it relays.
func WithExt(value any) PostOption {
	return postFunc(func(p *postRequest) {
		encoded, err := apron.Marshal(value)
		if err != nil {
			p.extErr = err
			return
		}
		if p.params.Ext == nil {
			p.params.Ext = make(apron.Ext)
		}
		p.params.Ext[p.extension] = encoded
	})
}

// WithRemote names the message's original on the remote server, which a
// link's Actor posts a copy of (ext:remote): its room there, such as an
// IRC channel, and its ID there, if it has one, where it was copied from,
// the link's remote server, also for a user it relays from another (whose
// ext.remote has via). The server stamps them in the message's
// ext.remote, with the server, and via, which it sets itself, so that no
// extension claims another server's messages: on a copy that a person's
// account posts, beside no user_id, and on a remote user's message,
// beside its user_id. The link's index keys the message by the link, the
// room, and the ID (Link.Find). Only a link's Actor writes them: the
// server drops remote from everyone else's writes, and ignores
// remote.Server, Via, and UserID here.
func WithRemote(origin remote.Ext) ReplyOption { return withRemote(origin) }

type withRemote remote.Ext

func (r withRemote) applyPost(p *postRequest) {
	origin := remote.Ext{RoomID: r.RoomID, MessageID: r.MessageID, At: r.At}
	if origin.Equal(remote.Ext{}) {
		return
	}
	p.params.Ext = p.params.Ext.With(remote.Key, origin)
}

func (r withRemote) applyStream(p *postRequest) { r.applyPost(p) }

// Post posts a message with text to the room and returns its message_id.
func (b *Session) Post(ctx context.Context, roomID, text string, options ...PostOption) (apron.LogID, error) {
	return post(ctx, b.send, b.s, b.actor.pool.host.name, roomID, text, options)
}

// post posts a message with text to the room with send, on the server s,
// whose WithExt writes under extension's name.
func post(ctx context.Context, send sender, s *Server, extension, roomID, text string, options []PostOption) (apron.LogID, error) {
	p := newPost(roomID, text, extension)
	for _, option := range options {
		option.applyPost(p)
	}
	if err := p.check(); err != nil {
		return 0, err
	}
	return p.send(ctx, send, s)
}

// WithUpload attaches a file to the message, an upload embed (§4.8.4)
// with title, if not "", whose content is what r reads, of contentType,
// or sniffed from it for "": the post's in-process equivalent of a
// client's PUT to the embed's write URL, which the server checks as it
// checks that, against the same limits (Config.MaxUploadBytes,
// MaxMessageUploadBytes, MaxUploadStorageBytes). The post returns once
// each file is written, or with the error of one that was not, too large
// or otherwise, which leaves the message with a failed upload. A bridge
// re-hosts a file posted on its network with it. A message with an
// upload needs no text. Edit may add uploads too.
func WithUpload(title, contentType string, r io.Reader) PostOption {
	return postFunc(func(p *postRequest) {
		embed := map[string]any{"kind": "upload"}
		if title != "" {
			embed["title"] = title
		}
		raw, _ := apron.Marshal(embed)
		p.params.Body.Embeds = append(p.params.Body.Embeds, raw)
		p.uploads = append(p.uploads, upload{contentType: contentType, r: r})
	})
}

// WithEmbed adds embed, an embed object (§4.8), such as an iframe or an
// html embed, to the message's embeds, after its others. The server reads
// it as a client's (§4.8.2): it drops og, and makes an upload, append, or
// terminal embed a write, which Post does not make: post a file with
// WithUpload, and live text with StreamAppend or StreamTerminal. A link's
// Actor in a room the link mirrors (LinkRoom.Hosted) writes a copy of
// the owner's message, whose embeds the server keeps as given, og, an
// upload's url, and a terminal's output included, each with an embed_id
// of its own, and which carries no pending upload or live text.
func WithEmbed(embed any) PostOption {
	return postFunc(func(p *postRequest) {
		encoded, err := apron.Marshal(embed)
		if err != nil {
			p.extErr = err
			return
		}
		p.params.Body.Embeds = append(p.params.Body.Embeds, encoded)
	})
}

// WithoutPush posts the message without push notifications (§4.9), such
// as one an extension backfills, which a network kept while the bridge
// was down: it is a new message in every other way, which counts as
// unread. Only an in-process caller asks so.
func WithoutPush() PostOption {
	return postFunc(func(p *postRequest) { p.noPush = true })
}

// newPost starts a message with text to the room, whose WithExt writes
// under extension's name.
func newPost(roomID, text, extension string) *postRequest {
	return &postRequest{params: apron.MessageParams{RoomID: roomID, Body: apron.Body{Text: text}}, extension: extension}
}

// Join joins the room (§4.2.2).
func (b *Session) Join(ctx context.Context, roomID string) error {
	return join(ctx, b.send, roomID)
}

func join(ctx context.Context, send sender, roomID string) error {
	_, err := send(ctx, "room_join", apron.RoomJoinParams{RoomID: roomID})
	return err
}

// HistoryOptions bound a History page (§4.3): records after After, before
// Before, at most Limit (0 for the server's default page).
type HistoryOptions struct {
	After, Before apron.LogID
	Limit         int
}

// History returns the room's message records in a page of its log, oldest
// first, as the session's user may read them (§4.3). A message edited within the page
// has a record for each snapshot. A history request on Conn reads the
// page in package apron's terms, with its other records and bounds.
func (b *Session) History(ctx context.Context, roomID string, options HistoryOptions) ([]apron.Message, error) {
	return history(ctx, b.send, roomID, options)
}

func history(ctx context.Context, send sender, roomID string, options HistoryOptions) ([]apron.Message, error) {
	params := apron.HistoryParams{RoomID: roomID, Limit: max(options.Limit, 0)}
	if options.After > 0 {
		params.After = apron.At(options.After)
	}
	if options.Before > 0 {
		params.Before = apron.At(options.Before)
	}
	page, err := callResult[apron.HistoryResult](ctx, send, "history", params)
	if err != nil {
		return nil, err
	}
	return page.Messages, nil
}

// StreamAppend posts a message to the room that starts with opening
// (Markdown) and grows as text is written to the returned LiveWriter
// (§4.8.5), as /embed-append does. The message is posted at the first
// Write; Close ends the text, which then becomes part of the message. Once
// the text ended otherwise, such as at Config.LiveTextMaxBytes, Write
// returns ErrLiveTextEnded. Live text needs Config.PublicURL, the address
// people open it at, except on a loopback host in development.
func (b *Session) StreamAppend(ctx context.Context, roomID, opening string, options ...StreamOption) (*LiveWriter, error) {
	return stream(ctx, b.send, b.c, b.actor.pool.host.name, roomID, "/embed-append", opening, options)
}

// StreamTerminal posts a terminal with this title to the room, an 80×40
// view of what is written to the returned LiveWriter (§4.8.6), as
// /embed-terminal does. Write a program's output to it, and Close it when
// the program ends. It needs Config.PublicURL as StreamAppend does.
func (b *Session) StreamTerminal(ctx context.Context, roomID, title string, options ...StreamOption) (*LiveWriter, error) {
	return stream(ctx, b.send, b.c, b.actor.pool.host.name, roomID, "/embed-terminal", title, options)
}

// stream runs command, with args, in the room with send, on the
// connection of c, whose base URL the live text's URLs take, and whose
// WithExt writes under extension's name.
func stream(ctx context.Context, send sender, c *client, extension, roomID, command, args string, options []StreamOption) (*LiveWriter, error) {
	p := newPost(roomID, strings.TrimSpace(command+" "+args), extension)
	for _, option := range options {
		option.applyStream(p)
	}
	s := c.server
	s.mu.Lock()
	base, err := s.streamBaseURLLocked()
	if err == nil {
		c.baseURL = base
	}
	s.unlock()
	if err != nil {
		return nil, err
	}
	if err := p.check(); err != nil {
		return nil, err
	}
	result, err := callResult[apron.CommandResult](ctx, send, "command", apron.CommandParams(p.params))
	if err != nil {
		return nil, err
	}
	if len(result.Embeds) != 1 {
		return nil, errors.New("apron: the server returned no write URL")
	}
	_, token, ok := strings.Cut(result.Embeds[0].WriteURL, writePath)
	if !ok {
		return nil, errors.New("apron: the server returned no write URL")
	}
	return &LiveWriter{s: s, token: token}, nil
}

// ErrLiveTextEnded is returned by Write to live text that ended: it reached
// a limit (Config.LiveTextMaxBytes, LiveTextMaxDuration), its message was
// saved without it, or its user lost access to the room or was signed out,
// which keeps what it wrote. Close it still.
var ErrLiveTextEnded = errors.New("apron: the live text ended")

// LiveWriter writes live text into a message, in-process (§4.8.3). It is
// an io.WriteCloser, which one goroutine writes to at a time; close it when
// the text is done, or it stays live until Config.LiveTextMaxDuration.
type LiveWriter struct {
	s     *Server
	token string

	mu     sync.Mutex
	e      *embedState
	live   *livetext.Text
	err    error
	closed bool
}

// startLocked admits the writer at its first Write, which posts its
// message (§4.8.5), within Config.UploadStartTimeout of the stream's start.
// It is called holding w.mu.
func (w *LiveWriter) startLocked() error {
	if w.e != nil || w.err != nil {
		return w.err
	}
	s := w.s
	s.mu.Lock()
	defer s.unlock()
	e := s.embeds.Write(w.token)
	if e == nil || e.removed || e.Finished || e.live == nil {
		w.err = errors.New("apron: the live text's write expired; write within Config.UploadStartTimeout of starting it")
		return w.err
	}
	if status, message := s.startWriterLocked(e); status != 0 {
		w.err = errors.New("apron: " + message)
		return w.err
	}
	w.e, w.live = e, e.live
	return nil
}

// MessageID is the message the text is in, once the first Write posted
// it, and 0 before.
func (w *LiveWriter) MessageID() apron.LogID {
	w.mu.Lock()
	e := w.e
	w.mu.Unlock()
	if e == nil {
		return 0
	}
	w.s.mu.RLock()
	defer w.s.mu.RUnlock()
	return logIDOf(e.MessageID)
}

// Write adds p to the text. Once the text ended, by Close or otherwise,
// such as at a limit, it returns ErrLiveTextEnded, and writing again does
// not change that: stop writing, and Close the writer still.
func (w *LiveWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	err := w.startLocked()
	live, closed := w.live, w.closed
	w.mu.Unlock()
	switch {
	case err != nil:
		return 0, err
	case closed:
		return 0, ErrLiveTextEnded
	case !live.Write(p):
		return 0, ErrLiveTextEnded
	}
	return len(p), nil
}

// Close ends the text and publishes its message's final snapshot. Live
// text that was never written to posts nothing.
func (w *LiveWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.e == nil || w.closed {
		return w.err
	}
	w.closed = true
	s := w.s
	s.mu.Lock()
	defer s.unlock()
	w.e.writing = false
	if !w.e.removed {
		s.finishLiveLocked(w.e)
	}
	return nil
}

// callResult sends a request with send, and decodes its result.
func callResult[T any](ctx context.Context, send sender, method string, params any) (T, error) {
	var result T
	raw, err := send(ctx, method, params)
	if err != nil {
		return result, err
	}
	err = json.Unmarshal(raw, &result)
	return result, err
}
