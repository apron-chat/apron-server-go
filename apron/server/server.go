package server

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/internal/core"
)

// Server serves the protocol for a Backend, and the handlers of its
// Config. New makes one, with its configuration, which is fixed from
// then on: a Server has no settings to change after, so none is ever set
// too late. Methods (Handle, HandleNotification) may be registered at any
// time, such as an extension's own as it is added: one registered while
// the Server serves is served from then on.
type Server struct {
	backend Backend
	config  Config
	// links are the mirrors' links (Config.Links), by the mirror's address.
	links sync.Map

	checkOnce sync.Once
	mu        sync.Mutex
	// registered are the methods registered with Handle and
	// HandleNotification, under mu, and methods every method the Server
	// serves, its handlers', with those registered in their place, and
	// their capabilities: a table replaced, not changed, as a method is
	// registered, which a request reads without a lock.
	registered map[string]method
	methods    atomic.Pointer[methodTable]
	// holdFailed is the frame of Config.HoldFailed.
	holdFailed []byte
	conns      map[*Conn]struct{}
	// connList is conns as a slice, for Broadcast and PublishUser to walk,
	// made again after conns changes (nil then), rather than for each
	// broadcast; it is never changed once made.
	connList []*Conn
	network  int
	// stats counts what Stats reports (stats.go).
	stats    counters
	closed   bool
	dedup    *dedup
	serving  sync.WaitGroup
	shutdown chan struct{}
}

// Config is what a Server serves with besides its Backend: the handlers
// of the protocol's requests, the hooks of a connection's life, and the
// limits of its transport. New takes a copy; the zero Config serves
// auth alone, with every limit its default.
type Config struct {
	// The handlers of the protocol's requests: each that is set adds its
	// requests, with their params checked, and its capability in the server
	// frame (§3.1). Messages and Profiles are the core's, which every
	// server needs, and the Server warns as it starts serving without
	// either; the others are capabilities. Messages and Edits share the
	// message request.
	Messages  MessageHandler  // message (§3.5.1), core
	Profiles  ProfileHandler  // me (§3.3.2), core
	Edits     EditHandler     // message with message_id, capability edit (§4.4)
	Commands  CommandHandler  // command, capability command (§4.1)
	Rooms     RoomHandler     // room_*, capability rooms (§4.2)
	History   HistoryHandler  // history, capability history (§4.3)
	Status    StatusHandler   // status, capability status (§4.5)
	Reactions ReactionHandler // reactions, capability reactions (§4.7)
	Activity  ActivityHandler // activity, capability activity (§4.6)

	// OnlyRoom, if set, is the room_id of the one room the backend has,
	// such as a gateway's to a chat system of one room, and must be a
	// valid ID (apron.ValidID): the Server refuses a request to its
	// handlers that names another room as one that does not exist, with
	// invalid_params (§1.1), before the handler sees it, so the backend
	// checks no room_id itself. A request without room_id is for the
	// default room (§3.5.1), the one room, and passes: the backend makes
	// OnlyRoom its default room, the room_id of the messages it sends.
	//
	// It checks the room_id of message, whether a new message's room or
	// an edit's destination; of command, history, status, room_join, and
	// room_leave; of room_list, or else its parent_room_id, which room_id
	// overrides (§4.2.1); and of room_set, or else, for a new room, its
	// parent_room_id. An activity notification about another room is
	// ignored, as a notification is never answered (§1.1). What names a
	// message rather than a room is the backend's to check, as only it
	// knows its messages: reactions, an edit's message_id, and reply_to;
	// and so are a room_set that makes a top-level room, which names none,
	// and the methods registered with Handle, even one that takes a Config
	// handler's place.
	// It composes with ReadOnlyRooms: a room_join, room_leave, or room_set
	// of another room is invalid_params, and one of the one room is
	// ReadOnlyRooms' unsupported.
	OnlyRoom string

	// OnConnect, if set, is told of a new connection before its server
	// frame is made, with ctx the connection's context, such as to keep
	// the backend's own state for it (Conn.SetData). A Local connection
	// (Conn.Local) is signed in already, as the user its caller asked for,
	// and has its LocalOptions.Data; OnConnect may make it another user
	// (Conn.SetIdentity), such as one with a user_id of the backend's own,
	// which the Server tells the connection of (Server.Local). An error
	// closes the connection: a network client is sent an *Error first,
	// after the server frame, and Server.Local returns it. OnDisconnect
	// follows, even then.
	OnConnect func(ctx context.Context, c *Conn) error
	// OnDisconnect, if set, is told once when a connection ends, signed in
	// or not, network or Local: every connection the Server told OnConnect
	// of, or would have had it been set, even one OnConnect refused, so
	// that it undoes what OnConnect did, all of it or part, in one place.
	// The only connections it is not told of are those refused before
	// that, at capacity (MaxConnections) or as the Server shuts down, of
	// which the backend heard nothing but ServerInfo. For a Local connection,
	// it has returned when Server.Local returns OnConnect's error.
	OnDisconnect func(c *Conn)
	// RefreshDuplicate, if set, brings the result of a request up to date
	// for a duplicate of it (§1.2), which gets the original's outcome as
	// the state is now, such as the user's current profile for a repeated
	// me. It returns result as it was, or the result as the method's
	// handler sends it: for me a CurrentUser, which the Server sends as
	// me's result, {"you": ...}, as Reply.Send does; any other value for me
	// is a bug, which the Server logs, and the duplicate gets the original.
	// Without it, a duplicate gets the original result as it was.
	RefreshDuplicate func(ctx context.Context, c *Conn, method string, result jsontext.Value) any
	// CheckScheme, if set, decides which auth schemes a connection may use,
	// such as one the server frame does not list for everyone. Without it,
	// the schemes are those of the frame's Auth and Signup: any other
	// scheme is unsupported, even one PROTOCOL.md does not define (§3.2).
	CheckScheme func(ctx context.Context, c *Conn, p apron.AuthParams) error
	// CheckOrigin decides whether a WebSocket may open, by the request that
	// opens it, such as by its Origin header, as OriginPatterns does; nil
	// accepts only the server's own origin, and requests without one.
	CheckOrigin func(r *http.Request) bool

	// ReadLimit bounds a frame from a client, in bytes; 256 KiB by default
	// (§1).
	ReadLimit int64
	// OutgoingQueue bounds the batches waiting to be written to one
	// connection; a client that lets more pile up is disconnected. 128 by
	// default.
	OutgoingQueue int
	// WriteTimeout bounds writing one frame; PingInterval and PingTimeout
	// pace the transport's pings, and the liveness ping the server frame
	// asks of clients (§1).
	WriteTimeout time.Duration
	PingInterval time.Duration
	PingTimeout  time.Duration
	// MaxConnections bounds the open network connections, not Local ones;
	// 0 is unlimited. A connection over it is refused before the Backend
	// hears of it, but for its server frame (ServerInfo, without OnConnect or
	// OnDisconnect): it is sent that, then error retry_after (§1.1), and
	// closed.
	MaxConnections int
	// DedupSize is how many request ids are kept for deduplication (§1.2)
	// for each user, of the latest DedupUsers users; 1024 and 4096 by
	// default. A negative DedupSize keeps none.
	DedupSize  int
	DedupUsers int
	// DedupBytes bounds what the requests kept for each user cost, and
	// DedupTotalBytes what those of every user cost together: their ids,
	// params, and encoded results, and an estimate of the memory each takes
	// besides; 1 MiB and 64 MiB by default. Over DedupBytes, the user's
	// oldest requests are forgotten first, and over DedupTotalBytes, those
	// of the users least recently active. A result too large to fit is not
	// kept: a retry of it runs again.
	DedupBytes      int
	DedupTotalBytes int
	// Logger logs what goes wrong; slog.Default() when nil.
	Logger *slog.Logger
	// ClientAddr returns the address of the client that opened a WebSocket,
	// such as one a trusted reverse proxy names in a header, or nil for none.
	// By default it is the request's RemoteAddr: behind a proxy, every client
	// then has the proxy's address, which a backend that bans by address
	// would ban together.
	ClientAddr func(r *http.Request) net.Addr
	// ShutdownError, if set, is sent to each open connection on Shutdown,
	// after the frames already queued, such as error/retry_after to have
	// clients come back shortly; without it, connections close at once.
	ShutdownError *apron.Error
	// HoldFailed is sent in place of the frames held for a Pending that
	// failed (Conn.HoldUntil), before the connection closes;
	// error/internal_error by default.
	HoldFailed *apron.Error
	// Browser, if set, answers a GET or HEAD that is no WebSocket
	// handshake, such as a browser that opens the server's address: it
	// returns where to send it (302 Found), or "" to refuse it with 426
	// Upgrade Required, as without Browser. BrowserLink returns one that
	// sends it to Apron's link page, which offers apps to open the server
	// in.
	Browser func(r *http.Request) string
	// Links, if set, makes the Server the owner of trusted federation
	// (shazow/apron recipes/trusted_federation.md) for the mirrors it
	// names: a network connection whose auth has the token scheme, and a
	// token that Links returns a mirror's address for, signs in as that
	// mirror's link, before CheckScheme and Auth see it.
	//
	// stated is the address the mirror stated as its own in the auth's
	// ext.remote.server, normalized (apron.NormalizeAddress), "" for none;
	// the Server refuses an auth that states one that is no address, or
	// this server's own Address. Links returns the address the token's
	// link is bound to: for a token of an invite that made no link yet,
	// such as a new /remote invite's, it binds the link to stated, and
	// returns stated; for one bound already, the address it is bound to.
	// Whether one invite makes a link for each address it is used with, or
	// refuses all but the first, is the backend's policy: the link is
	// identified by its token and its address. A mirror that states an
	// address is that address's link or none: the Server refuses a mirror
	// that Links returns for an auth that stated another.
	//
	// The Server serves the link on Local connections that the backend
	// admits as any other (OnConnect): the link's member, named after the
	// mirror's host, whose frames the link is sent, and the requests that
	// act as a remote user (ext.remote.user_id) on that user's own, opened
	// as the user <user_id>@<mirror host> on its first, with the Ext
	// {"remote": {"server", "user_id"}}. A backend keeps a Local
	// connection's Ext in the user objects it makes of it, so that the
	// mirror knows its own users in the records. With OnlyRoom, a remote
	// user's room_leave ends its connection, and the link's own ends the
	// link, as a mirror that revokes does. As accounts do, the link's
	// member and its remote users stay while no connection of the link is
	// open, and the mirror reads what it missed with history; the member's
	// end, as when the backend removes it, ends the link's connections and
	// its remote users'.
	// DialLink opens a connection of a link from this side.
	Links func(ctx context.Context, token, stated string) (mirror string, ok bool)
	// Address is this server's own address (§1) as other servers reach
	// it, such as wss://chat.example/ws, which a link's connection that
	// this server opens states (DialLink), and which no mirror may state
	// as its own (Links). A server with an Address or Links advertises
	// ext:remote.
	Address string
}

// New returns a Server for backend, which serves with config. It
// calls nothing of the backend's, so a backend and its Server, which refer
// to each other, are made in this order: the backend, then its Server,
// kept in the backend for its handlers to send with, then what opens
// connections (see the package documentation). It panics without a
// backend, or with a Config.OnlyRoom that is not a valid room_id.
func New(backend Backend, config Config) *Server {
	if backend == nil {
		panic("apron: New without a Backend")
	}
	if config.OnlyRoom != "" && !apron.ValidID(config.OnlyRoom) {
		panic("apron: Config.OnlyRoom is not a valid room_id: " + strconv.Quote(config.OnlyRoom))
	}
	if config.Address != "" {
		address, err := apron.NormalizeAddress(config.Address)
		if err != nil {
			panic("apron: Config.Address: " + err.Error())
		}
		config.Address = address
	}
	perUser := config.DedupSize
	if perUser == 0 {
		perUser = 1024
	}
	dedup := newDedup(perUser, orDefault(config.DedupUsers, 4096),
		orDefault(config.DedupBytes, 1<<20), orDefault(config.DedupTotalBytes, 64<<20))
	s := &Server{
		backend:    backend,
		config:     config,
		registered: make(map[string]method),
		conns:      make(map[*Conn]struct{}),
		dedup:      dedup,
		shutdown:   make(chan struct{}),
	}
	s.methods.Store(newMethodTable(s.builtins()))
	e := config.HoldFailed
	if e == nil {
		e = internalError()
	}
	s.holdFailed, _ = core.Marshal(&core.ReplyFrame{Error: e})
	return s
}

// methodTable is every method a Server serves, and their capabilities, by
// the methods' names.
type methodTable struct {
	methods      map[string]method
	capabilities []string
}

func newMethodTable(methods map[string]method) *methodTable {
	t := &methodTable{methods: methods}
	for _, name := range slices.Sorted(maps.Keys(methods)) {
		if capability := methods[name].capability; capability != "" && !slices.Contains(t.capabilities, capability) {
			t.capabilities = append(t.capabilities, capability)
		}
	}
	return t
}

// made panics for a Server that New did not make, such as a zero
// one, which has no Backend to serve.
func (s *Server) made() {
	if s.backend == nil {
		panic("apron: a Server is made with New")
	}
}

// reservedMethods are handled by the Server itself.
var reservedMethods = map[string]string{
	"auth": "auth is the Backend's",
	"ping": "ping is answered by the Server",
}

// Handle registers a request method, such as an extension's own, which
// takes the place of a Config handler's for the same name: Handle("message",
// h) handles every message request, edits included, so the server frame
// lists capability edit only when h.Capability says so. It panics for a
// name the Server handles itself (auth, ping), a notification (activity;
// see HandleNotification), a name registered already, or a Handler without
// Serve. A method registered once the Server serves is served from then on,
// and its capability is in the server frames sent after.
func (s *Server) Handle(name string, h Handler) {
	if h.Serve == nil {
		panic("apron: Handle " + strconv.Quote(name) + " without Serve")
	}
	if core.NotificationOnly[name] {
		panic("apron: Handle " + strconv.Quote(name) + ": it is a notification; use HandleNotification")
	}
	s.register(name, method{capability: h.Capability, noDedup: h.NoDedup, serve: func(ctx context.Context, c *Conn, r *Request) error {
		return h.Serve(ctx, c, r, replyFor[any](r, nil))
	}})
}

// HandleNotification registers a notification method a client sends, which
// takes the place of a Config handler's for the same name, as Handle does a
// request method. It panics for a name the Server handles itself (auth,
// ping), a name registered already, or a NotificationHandler without Serve.
// Local.Call refuses a notification method with ErrNotRequest.
func (s *Server) HandleNotification(name string, h NotificationHandler) {
	if h.Serve == nil {
		panic("apron: HandleNotification " + strconv.Quote(name) + " without Serve")
	}
	s.register(name, method{capability: h.Capability, notify: h.Serve})
}

func (s *Server) register(name string, m method) {
	s.made()
	if why, reserved := reservedMethods[name]; reserved {
		panic("apron: cannot register " + name + ": " + why)
	}
	if name == "" {
		panic("apron: cannot register a method without a name")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, twice := s.registered[name]; twice {
		panic("apron: method " + strconv.Quote(name) + " registered twice")
	}
	s.registered[name] = m
	methods := maps.Clone(s.methods.Load().methods)
	methods[name] = m
	s.methods.Store(newMethodTable(methods))
}

func (s *Server) logger() *slog.Logger {
	if s.config.Logger != nil {
		return s.config.Logger
	}
	return slog.Default()
}

func orDefault[T int | int64 | time.Duration](v, d T) T {
	if v <= 0 {
		return d
	}
	return v
}

// ReadLimit is the most bytes a frame from a client may have
// (Config.ReadLimit), such as for a Transport that bounds its frames
// (LineTransport).
func (s *Server) ReadLimit() int64 { return orDefault(s.config.ReadLimit, 256<<10) }

func (s *Server) outgoingQueue() int { return orDefault(s.config.OutgoingQueue, 128) }
func (s *Server) writeTimeout() time.Duration {
	return orDefault(s.config.WriteTimeout, 10*time.Second)
}
func (s *Server) pingInterval() time.Duration {
	return orDefault(s.config.PingInterval, 30*time.Second)
}
func (s *Server) pingTimeout() time.Duration { return orDefault(s.config.PingTimeout, 10*time.Second) }

// ServeHTTP accepts a WebSocket and serves it until it closes.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.made()
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		http.Error(w, "server is shutting down", http.StatusServiceUnavailable)
		return
	}
	if browser := s.config.Browser; browser != nil && (r.Method == http.MethodGet || r.Method == http.MethodHead) && !isHandshake(r) {
		if to := browser(r); to != "" {
			// Where it goes can depend on the Host the request came with.
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, to, http.StatusFound)
			return
		}
	}
	options := &websocket.AcceptOptions{}
	if check := s.config.CheckOrigin; check != nil {
		if !check(r) {
			http.Error(w, fmt.Sprintf("request Origin %q is not authorized for Host %q", r.Header.Get("Origin"), r.Host), http.StatusForbidden)
			return
		}
		options.InsecureSkipVerify = true
	}
	ws, err := websocket.Accept(w, r, options)
	if err != nil {
		return
	}
	ws.SetReadLimit(s.ReadLimit())
	var remote net.Addr
	if s.config.ClientAddr != nil {
		remote = s.config.ClientAddr(r)
	} else if addr, err := net.ResolveTCPAddr("tcp", r.RemoteAddr); err == nil {
		remote = addr
	}
	s.ServeTransport(r.Context(), OwnedFrames(core.WebSocket{Conn: ws}), remote, r)
}

// ServeTransport serves a connection on any transport until it closes.
// remote and r describe the client, and may be nil.
func (s *Server) ServeTransport(ctx context.Context, t Transport, remote net.Addr, r *http.Request) {
	s.serveTransport(ctx, t, remote, r, nil)
}

// serveTransport is ServeTransport, which, with opened, has opened sign
// the connection in once its server frame is queued, before any frame is
// read, such as a link's connection that this server opened (DialLink);
// an error of opened's closes it.
func (s *Server) serveTransport(ctx context.Context, t Transport, remote net.Addr, r *http.Request, opened func(*Conn) error) {
	s.made()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = t.Close()
		return
	}
	s.serving.Add(1)
	s.mu.Unlock()
	defer s.serving.Done()

	s.checkOnce.Do(func() {
		s.logger().Debug("apron: serving", "capabilities", s.capabilities())
		if _, ok := s.method("message"); !ok {
			s.logger().Warn("apron: the server takes no messages, which every server should (§3.6): set Config.Messages, or Handle message")
		} else if _, ok := s.method("me"); !ok {
			s.logger().Warn("apron: the server answers no me, which clients count on to change a user's profile (§3.3.2): set Config.Profiles, or Handle me")
		}
	})
	ctx, cancel := context.WithCancel(ctx)
	c := s.newConn(ctx, cancel, t, s.outgoingQueue(), nil)
	c.remote, c.request = remote, r
	inner := t
	if owned, ok := t.(ownedFrames); ok {
		inner = owned.Transport
	}
	if ws, ok := inner.(core.WebSocket); ok {
		c.readLimit = ws.Conn.SetReadLimit
	}
	c.rt.Start(true)

	// Capacity is checked first, so that a connection refused for it costs
	// the backend nothing but its server frame, which every connection is
	// sent first (§3.1).
	s.mu.Lock()
	switch {
	case s.closed:
		s.mu.Unlock()
		c.Close()
		return
	case s.config.MaxConnections > 0 && s.network >= s.config.MaxConnections:
		s.stats.refused++
		s.mu.Unlock()
		info := s.complete(s.backend.ServerInfo(ctx, c))
		c.opened(info)
		if frame, err := apron.Encode(info); err == nil {
			c.rt.SendFrame(frame)
		}
		// An error about the connection as a whole omits id (§1.1).
		c.CloseWithError(apron.RetryAfter("Server at capacity; try again shortly", 30*time.Second))
		s.waitClosed(c)
		return
	}
	s.network++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.network--
		s.mu.Unlock()
	}()

	// What the backend sends the connection once OnConnect has told it of
	// the connection, such as a new server frame (Conn.SendServerInfo), waits
	// until its server frame is queued, which goes first (§3.1).
	c.hold()
	if connect := s.config.OnConnect; connect != nil {
		if err := connect(ctx, c); err != nil {
			c.release(true)
			if e, ok := asError(err); ok {
				info := s.complete(s.backend.ServerInfo(ctx, c))
				c.opened(info)
				if frame, err := apron.Encode(info); err == nil {
					c.rt.SendFrame(frame)
				}
				c.CloseWithError(e)
				s.waitClosed(c)
			} else {
				c.Close()
			}
			s.disconnected(c)
			return
		}
	}
	info := s.complete(s.backend.ServerInfo(ctx, c))
	frame, err := apron.Encode(info)
	if err != nil {
		s.logger().Error("apron: encoding the server frame", "error", err)
		c.release(true)
		c.Close()
		s.disconnected(c)
		return
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		c.release(true)
		c.Close()
		s.disconnected(c)
		return
	}
	s.addConn(c)
	s.mu.Unlock()
	defer func() {
		c.Close()
		s.mu.Lock()
		s.forgetConn(c)
		s.mu.Unlock()
		s.disconnected(c)
	}()

	// The server frame goes first, before any frame is read (§3.1), then
	// what the backend sent meanwhile.
	c.opened(info)
	c.rt.SendFrame(frame)
	c.release(false)
	if opened != nil {
		if err := opened(c); err != nil {
			s.logger().Warn("apron: a connection that this server opened did not sign in", "error", err)
			return
		}
	}
	// Frames are processed in order, each to completion before the next,
	// which makes auth a barrier (§3.2.2), by a worker of the connection's
	// own; the reader goes on reading meanwhile, which keeps the
	// transport's pings answered while the backend works. Frames read
	// before the client closed the connection are still processed, so that
	// a request sent just before, such as a sign-out's, takes effect.
	read := func() ([]byte, error) {
		frame, err := t.Read(ctx)
		return bytes.Clone(frame), err
	}
	if _, owned := t.(ownedFrames); owned {
		read = func() ([]byte, error) { return t.Read(ctx) }
	}
	c.rt.Serve(read, func(payload []byte) { s.processFrame(ctx, c, payload, "") }, cancel)
}

func (s *Server) newConn(ctx context.Context, cancel context.CancelFunc, w core.Writer, queue int, fellBehind func()) *Conn {
	c := &Conn{server: s, ctx: ctx, cancel: cancel}
	c.rt = core.NewConn(w, core.Options{
		Queue:        queue,
		WriteTimeout: s.writeTimeout(),
		PingInterval: s.pingInterval(),
		PingTimeout:  s.pingTimeout(),
		FenceFailed:  s.holdFailed,
		OnStop:       cancel,
		OnFellBehind: func() {
			if fellBehind != nil {
				fellBehind()
				return
			}
			c.fellBehind()
			s.logger().Warn("apron: closing a connection that fell behind", "remote", c.remote)
		},
	})
	return c
}

// waitClosed waits for a connection that was sent its last frame to close.
func (s *Server) waitClosed(c *Conn) {
	select {
	case <-c.Done():
	case <-s.shutdown:
		c.Close()
	}
}

func (s *Server) disconnected(c *Conn) {
	if l := c.link.Load(); l != nil {
		l.detach(c)
	}
	if disconnect := s.config.OnDisconnect; disconnect != nil {
		disconnect(c)
	}
	checkIdentity(c.user.Load(), true)
}

// complete fills in what Server owns of a server frame: the protocol
// version, the ping interval, and the capabilities of the methods it
// handles.
func (s *Server) complete(info apron.ServerInfo) apron.ServerInfo {
	info.Apron = apron.Version
	info.Ping = max(1, int(s.pingInterval()/time.Second))
	info.Capabilities = slices.Clone(info.Capabilities)
	for _, capability := range s.capabilities() {
		if !slices.Contains(info.Capabilities, capability) {
			info.Capabilities = append(info.Capabilities, capability)
		}
	}
	// A server with links has remote users, which ext:remote shows.
	if (s.config.Links != nil || s.config.Address != "") && !slices.Contains(info.Capabilities, "ext:"+apron.RemoteExt) {
		info.Capabilities = append(info.Capabilities, "ext:"+apron.RemoteExt)
	}
	if !slices.Contains(info.Capabilities, "status") {
		info.Status = nil // Only servers with capability status send it (§4.5.1).
	}
	return info
}

// capabilities are those of the methods the Server handles, by the methods'
// names, which the caller does not change.
func (s *Server) capabilities() []string { return s.methods.Load().capabilities }

// openConns returns the open connections, Local ones included, which the
// caller does not change.
func (s *Server) openConns() []*Conn {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.connList == nil && len(s.conns) > 0 {
		s.connList = make([]*Conn, 0, len(s.conns))
		for c := range s.conns {
			s.connList = append(s.connList, c)
		}
	}
	return s.connList
}

// addConn adds an open connection, with s.mu held.
func (s *Server) addConn(c *Conn) {
	s.conns[c] = struct{}{}
	s.connList = nil
	s.stats.opened++
	if c.local {
		s.stats.local++
	}
}

// forgetConn forgets a connection that ended, with s.mu held.
func (s *Server) forgetConn(c *Conn) {
	if _, open := s.conns[c]; open && c.local {
		s.stats.local--
	}
	delete(s.conns, c)
	s.connList = nil
}

// Broadcast sends a frame to every signed-in connection for which to
// returns true, or every one when to is nil, but a mirror's link, which is
// sent its member's frames (Config.Links). Like Conn.Send, it never
// blocks, and is meant to be called while the backend holds the lock of
// the change the frame describes, so that every connection gets such
// frames in the order of the changes. to is called in the caller's
// goroutine, so it may read what that lock guards.
//
// Broadcast walks every open connection, and calls to on each: a frame
// for a room's members, among many connections, costs every connection.
// A backend that keeps each room's members sends to them with
// BroadcastTo, which walks only those.
func (s *Server) Broadcast(frame apron.Frame, to func(*Conn) bool) {
	var w waker
	defer w.wake()
	for _, c := range s.openConns() {
		if c.UserID() != "" && c.link.Load() == nil && (to == nil || to(c)) {
			c.sendDeferred(frame, &w)
		}
	}
}

// A waker wakes the writers of the connections a broadcast queued frames
// to (core.Conn.SendFrameDeferred), once it has queued them all, and on a
// goroutine of its own when they are many: so that what a broadcast does
// while its caller holds its lock, as a backend's does, is queue the
// frames, and not wake each writer too, which costs more than queuing.
// The order of each connection's frames is fixed as they are queued.
type waker struct{ conns *[]*core.Conn }

// wakeInline is the most writers a waker wakes itself, rather than on a
// goroutine of its own, which costs about as much as waking a few.
const wakeInline = 8

var wakeLists = sync.Pool{New: func() any { return new([]*core.Conn) }}

func (w *waker) add(c *core.Conn) {
	if c == nil {
		return
	}
	if w.conns == nil {
		w.conns = wakeLists.Get().(*[]*core.Conn)
	}
	*w.conns = append(*w.conns, c)
}

// wake wakes the writers, also when what queued the frames panicked, as a
// filter may: a writer left waiting would never write them.
func (w *waker) wake() {
	conns := w.conns
	if conns == nil {
		return
	}
	w.conns = nil
	wakeAll := func() {
		for i, c := range *conns {
			c.Wake()
			(*conns)[i] = nil
		}
		*conns = (*conns)[:0]
		wakeLists.Put(conns)
	}
	if len(*conns) <= wakeInline {
		wakeAll()
		return
	}
	go wakeAll()
}

// ForgetUser forgets the requests kept for a user's deduplication (§1.2),
// so that what they cost is freed, as for a user_id that is retired for
// good, such as a guest's whose last connection ended. A Server keeps a
// user's requests across reconnects, as a client retries across them, and
// until requests of more recent users push them out (Config.DedupUsers,
// Config.DedupTotalBytes), as it cannot tell which users are gone for
// good. A request still running when its user is forgotten is answered,
// and its duplicates still get its outcome; a request with its id after
// it runs again. It may be called while the backend holds its own locks.
func (s *Server) ForgetUser(userID string) {
	s.made()
	s.dedup.forgetUser(userID)
}

// Shutdown stops accepting connections, closes the open ones, and waits for
// them to finish, or for ctx.
func (s *Server) Shutdown(ctx context.Context) error {
	s.made()
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.shutdown)
	}
	conns := make([]*Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		if s.config.ShutdownError != nil {
			c.CloseWithError(s.config.ShutdownError)
		} else {
			c.Close()
		}
	}
	done := make(chan struct{})
	go func() {
		s.serving.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		for _, c := range conns {
			c.Close()
		}
		return ctx.Err()
	}
}
