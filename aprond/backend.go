package aprond

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"slices"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/server"
)

// The server speaks the protocol through package apron/server, as any
// server built on it does: apron/server carries the connections, frames,
// sign-in order, and deduplication, and backend answers for the Server, as
// its Backend and each of its handlers. Each handler renders its result as
// package apron's type for it, and sends it with its Reply while it holds
// s.mu where the result describes state, so that apron's types make the
// bytes of every result. The Server's own methods beyond the protocol's,
// such as ext:account's, are methods of the server.Server (registerOp),
// which reply with any result.

// backend is the Server as apron/server's Backend and handlers, kept
// unexported so that apron/server's interfaces are not part of the
// Server's API.
type backend struct{ s *Server }

// newSrv makes the Server's server.Server, and registers its operations.
func (s *Server) newSrv() {
	config := s.config
	b := backend{s}
	patterns := server.OriginPatterns(slices.Concat(config.OriginPatterns, config.ClientOrigins)...)
	s.srv = server.New(b, server.Config{
		Messages:  b,
		Edits:     b,
		Commands:  b,
		Profiles:  b,
		Rooms:     b,
		History:   b,
		Status:    b,
		Reactions: b,
		Activity:  b,

		OnConnect:        b.connected,
		OnDisconnect:     b.disconnected,
		RefreshDuplicate: b.refresh,
		// Every scheme goes through to Auth, which knows the server's own
		// rules, such as a service token's sign-in where no scheme offers
		// tokens.
		CheckScheme: func(context.Context, *server.Conn, apron.AuthParams) error { return nil },
		CheckOrigin: func(r *http.Request) bool {
			// Native apps' passkey origins (§4.10) open WebSockets too.
			return config.AllowAnyOrigin || patterns(r) || s.nativeOrigin(r.Header.Get("Origin"))
		},

		ReadLimit:      config.ReadLimit,
		OutgoingQueue:  config.OutgoingQueue,
		WriteTimeout:   config.WriteTimeout,
		PingInterval:   config.PingInterval,
		PingTimeout:    config.PingTimeout,
		MaxConnections: config.MaxConnections,
		DedupSize:      maxDedupEntries,
		Logger:         s.logger,
		HoldFailed:     internalError(),
		ShutdownError:  &Error{Code: CodeRetryAfter, Message: "Server is shutting down; reconnect shortly", Data: map[string]any{"retry_after": 5}},
	})
	for name, op := range s.ops {
		s.registerOp(name, op)
	}
}

// registerOp makes an operation a method of the server.Server.
func (s *Server) registerOp(name string, op operation) {
	s.srv.Handle(name, server.Handler{
		Capability: methodCapabilities[name],
		NoDedup:    readOnlyOps[name],
		Serve: func(ctx context.Context, wc *server.Conn, r *server.Request, reply server.Reply[any]) error {
			return backend{s}.serve(ctx, wc, r, name, func(c *client) *Error { return op(s, c, r, reply) })
		},
	})
}

// serve runs a handler of the request r, nil for a notification, of a
// method for the client it is served as, with the request's context as
// the one extension code it runs gets (Host): the connection's client,
// or, for a request of an extension's principal connection, which acts
// as a user it names (server.Request.As), a client of that user's
// (actingClient). No other connection acts as another user. A
// connection a webhook call's token signed in runs only the methods the
// token allows (§4.9.4).
func (b backend) serve(ctx context.Context, wc *server.Conn, r *server.Request, method string, handle func(c *client) *Error) error {
	return b.serveIn(ctx, wc, r, method, nil, 0, handle)
}

// serveIn is serve for a method that acts in rooms, each of rooms and the
// room of the message messageID names, if any: on a connection a call's
// token signed in, only in the rooms the account joined and those the
// call listed (§4.9.4, grantRoomRefusal).
func (b backend) serveIn(ctx context.Context, wc *server.Conn, r *server.Request, method string, rooms []string, messageID apron.LogID, handle func(c *client) *Error) error {
	c, ok := wc.Data().(*client)
	if !ok {
		return internalError()
	}
	if b.s.grantRefuses(c, method) {
		return grantRefusal(method)
	}
	if err := b.s.grantRoomRefusal(c, method, rooms, messageID); err != nil {
		return err
	}
	as := server.As(ctx)
	if r != nil {
		as = r.As()
	}
	switch {
	case c.principal && r == nil && as == "":
		// A notification, such as activity, of no user.
		return nil
	case c.principal:
		acting, err := b.s.actingClient(ctx, c, as)
		if err != nil {
			return err
		}
		if r != nil && acting.delegation.link() != "" {
			if err := b.s.linkScope(acting, r); err != nil {
				return err
			}
		}
		if err := handle(acting); err != nil {
			return err
		}
		if r != nil && acting.delegation.grant == grantHosted {
			b.s.mu.Lock()
			b.s.completeLocked(acting.delegation, acting.user, r.Method, r.Fields())
			b.s.unlock()
		}
		return nil
	case as != "":
		return Denied("Only an extension's own connection acts as another user")
	case r != nil && c.delegation.link() != "":
		// A Session a link opened as its remote user.
		if err := b.s.linkScope(c, r); err != nil {
			return err
		}
	case r != nil && c.user != nil && c.user.Link != "":
		// A link's account, which acts as a remote user it names
		// (ext:remote), or else as itself.
		acting, err := b.s.linkActing(ctx, c, r)
		if err != nil {
			return err
		}
		if acting != nil {
			// A resend of a write answered before a restart is answered
			// so again (sent.go).
			replayed, err := b.s.replaySent(c.user.Link, r)
			if err != nil {
				return err
			}
			if replayed {
				return nil
			}
			if err := b.s.linkScope(acting, r); err != nil {
				return err
			}
			if sentMethods[r.Method] {
				acting.sending = &sending{link: c.user.Link, r: r}
			}
			if err := handle(acting); err != nil {
				return err
			}
			if acting.sending != nil {
				b.s.mu.Lock()
				b.s.keepSentLocked(acting.sending)
				b.s.unlock()
			}
			return nil
		}
		if method == "room_set" {
			return Denied("A link makes and saves threads as its remote users (ext.remote.user_id), and nothing as itself")
		}
	}
	previous := c.request
	c.request = ctx
	defer func() { c.request = previous }()
	if err := handle(c); err != nil {
		return err
	}
	return nil
}

// connected keeps a new WebSocket's client, or signs a Session's in, whose
// client its Bot made (Bot.Connect).
func (b backend) connected(_ context.Context, wc *server.Conn) error {
	s := b.s
	if c, ok := wc.Data().(*client); ok && c.session != nil {
		return s.connectSession(c, wc)
	} else if ok && c.principal {
		return s.connectPrincipal(c, wc)
	}
	r := wc.HTTPRequest()
	c := &client{server: s, conn: wc, connectedAt: time.Now()}
	if _, ok := wc.RemoteAddr().(answerAddr); ok {
		// A webhook call's answer runs its frames on a connection of its
		// own (webhook.go).
		c.answer = true
	}
	if r != nil {
		c.origin = r.Header.Get("Origin")
		c.userAgent = clientString(r.Header.Get("User-Agent"), maxUserAgentRunes)
		c.clientKey = clientKey(s.clientIP(r))
		c.baseURL = s.baseURL(r)
		c.address = s.connectionAddress(r)
	}
	c.request = wc.Context()
	wc.SetData(c)
	s.mu.Lock()
	defer s.unlock()
	if s.closed {
		return ErrServerClosed
	}
	s.clients[c] = struct{}{}
	if c.answer {
		c.baseURL = s.sessionBaseURLLocked()
	} else {
		s.seenBaseURL = c.baseURL
	}
	return nil
}

// disconnected forgets a closed connection, network or session.
func (b backend) disconnected(wc *server.Conn) {
	c, ok := wc.Data().(*client)
	if !ok {
		return
	}
	s := b.s
	s.mu.Lock()
	_, known := s.clients[c]
	if known {
		delete(s.clients, c)
		s.detachLocked(c)
		if c.session != nil {
			s.sessionCount--
		}
	}
	closed := s.closed
	s.unlock()
	// A session's Close waits for this, so it is told without s.mu.
	if known && c.session != nil {
		c.session.forgotten(closed)
	}
}

// ServerInfo is the server frame of a new connection.
func (b backend) ServerInfo(_ context.Context, wc *server.Conn) apron.ServerInfo {
	s := b.s
	c, ok := wc.Data().(*client)
	s.mu.Lock()
	defer s.unlock()
	if !ok {
		return s.serverParams(frameView{})
	}
	c.sentView = s.frameViewLocked(c.baseURL, c.user)
	return s.serverParams(c.sentView)
}

// Auth signs a connection in. authenticate sends its result with reply
// while it holds s.mu, which signs the connection in, and makes it the
// identity's in the same hold (attachLocked), so that every notification
// it sends after the result reaches the connection. The schemes read
// params of their own, such as a ceremony's, from the request's.
func (b backend) Auth(ctx context.Context, wc *server.Conn, _ apron.AuthParams, reply server.Reply[apron.AuthResult]) error {
	return b.serve(ctx, wc, reply.Request(), "auth", func(c *client) *Error { return b.s.authenticate(c, reply) })
}

// refresh brings a duplicate's result up to date (§1.2): `me` answers with
// the current profile, and a message or command result lists only the write
// URLs that are still unused. Other results name what the request made,
// which does not change.
func (b backend) refresh(_ context.Context, wc *server.Conn, method string, result jsontext.Value) any {
	s := b.s
	c, ok := wc.Data().(*client)
	if !ok {
		return result
	}
	s.mu.Lock()
	defer s.unlock()
	u := c.user
	if u == nil {
		return result
	}
	switch method {
	case "me":
		return u.you() // Sent as me's result, {"you": ...}.
	case "message":
		var current apron.MessageResult
		if json.Unmarshal(result, &current) != nil || current.Embeds == nil {
			return result
		}
		current.Embeds = s.unusedWritesLocked(current.Embeds)
		return current
	case "command":
		var current apron.CommandResult
		if json.Unmarshal(result, &current) != nil || current.Embeds == nil {
			return result
		}
		current.Embeds = s.unusedWritesLocked(current.Embeds)
		return current
	}
	return result
}

// unusedWritesLocked returns the writes of a result that are still unused:
// those whose write has not started, of an embed not removed (§4.8.3).
func (s *Server) unusedWritesLocked(writes []apron.EmbedWrite) []apron.EmbedWrite {
	var unused []apron.EmbedWrite
	for _, w := range writes {
		if e := s.embeds.Get(w.EmbedID); e != nil && !e.started && !e.removed && s.embeds.Write(e.token) == e {
			unused = append(unused, w)
		}
	}
	return unused
}

// Rooms (§4.2).

func (b backend) RoomJoin(ctx context.Context, wc *server.Conn, p apron.RoomJoinParams, reply server.Reply[apron.OK]) error {
	return b.serve(ctx, wc, reply.Request(), "room_join", func(c *client) *Error { return b.s.joinRoom(c, p, reply) })
}

func (b backend) RoomLeave(ctx context.Context, wc *server.Conn, p apron.RoomLeaveParams, reply server.Reply[apron.OK]) error {
	return b.serveIn(ctx, wc, reply.Request(), "room_leave", []string{p.RoomID}, 0, func(c *client) *Error { return b.s.leaveRoom(c, p, reply) })
}

func (b backend) RoomList(ctx context.Context, wc *server.Conn, p apron.RoomListParams, reply server.Reply[apron.RoomListResult]) error {
	return b.serve(ctx, wc, reply.Request(), "room_list", func(c *client) *Error { return b.s.listRooms(c, p, reply) })
}

func (b backend) RoomSet(ctx context.Context, wc *server.Conn, p apron.RoomSetParams, reply server.Reply[apron.RoomSetResult]) error {
	return b.serve(ctx, wc, reply.Request(), "room_set", func(c *client) *Error {
		if room := cmp.Or(p.RoomID, p.ParentRoomID); room != "" {
			if result, taken, err := b.s.takeOver(c, reply.Request().ID, &Write{Method: "room_set", Rooms: []string{room}, Room: p}, 0); taken {
				if err != nil {
					return err
				}
				_ = reply.Send(apron.RoomSetResult{RoomID: result.RoomID})
				return nil
			}
		}
		if c.delegation.link() != "" {
			if err := b.s.linkRoomSetRefusal(&p); err != nil {
				return err
			}
		}
		return b.s.setRoom(c, p, reply)
	})
}

// History (§4.3).

func (b backend) History(ctx context.Context, wc *server.Conn, p apron.HistoryParams, reply server.Reply[apron.HistoryResult]) error {
	var rooms []string
	if p.RoomID != "" {
		rooms = []string{p.RoomID}
	}
	return b.serveIn(ctx, wc, reply.Request(), "history", rooms, 0, func(c *client) *Error { return b.s.history(c, p, reply) })
}

// Profiles (§3.3.2).

// Me changes the user's profile. updateProfile sends the user's complete
// object while it holds s.mu, which makes it the connection's user.
func (b backend) Me(ctx context.Context, wc *server.Conn, p apron.MeParams, reply server.Reply[apron.CurrentUser]) error {
	return b.serve(ctx, wc, reply.Request(), "me", func(c *client) *Error { return b.s.updateProfile(c, p, reply) })
}

// Status (§4.5).

func (b backend) Status(ctx context.Context, wc *server.Conn, p apron.StatusParams, reply server.Reply[apron.OK]) error {
	return b.serve(ctx, wc, reply.Request(), "status", func(c *client) *Error { return b.s.status(c, p, reply) })
}

// Activity (§4.6): a notification, which gets no reply.

func (b backend) Activity(ctx context.Context, wc *server.Conn, p apron.ActivityParams) {
	_ = b.serveIn(ctx, wc, nil, "activity", []string{cmp.Or(p.RoomID, defaultRoomID)}, 0, func(c *client) *Error { return b.s.activity(c, p) })
}

// Reactions (§4.7).

func (b backend) Reactions(ctx context.Context, wc *server.Conn, p apron.ReactionsParams, reply server.Reply[apron.OK]) error {
	return b.serveIn(ctx, wc, reply.Request(), "reactions", nil, p.MessageID, func(c *client) *Error {
		if _, taken, err := b.s.takeOver(c, reply.Request().ID, &Write{Method: "reactions", Reactions: p}, p.MessageID); taken {
			if err != nil {
				return err
			}
			_ = reply.Send(apron.OK{})
			return nil
		}
		return b.s.react(c, p, reply)
	})
}

// Messages (§3.5, §4.4) and commands (§4.1).

// Message saves a new message, as a save without a message_id.
func (b backend) Message(ctx context.Context, wc *server.Conn, p apron.MessageParams, reply server.Reply[apron.MessageResult]) error {
	return b.Edit(ctx, wc, apron.EditParams{RoomID: p.RoomID, Body: p.Body, ReplyTo: p.ReplyTo, Ext: p.Ext}, reply)
}

// Edit saves an existing message: an edit, a move, or a deletion, as
// saveMessage handles new ones.
func (b backend) Edit(ctx context.Context, wc *server.Conn, p apron.EditParams, reply server.Reply[apron.MessageResult]) error {
	return b.serveIn(ctx, wc, reply.Request(), "message", []string{cmp.Or(p.RoomID, defaultRoomID)}, p.MessageID, func(c *client) *Error {
		w := &Write{Method: "message", Rooms: []string{cmp.Or(p.RoomID, defaultRoomID)}, Message: p}
		if result, taken, err := b.s.takeOver(c, reply.Request().ID, w, p.MessageID); taken {
			if err != nil {
				return err
			}
			_ = reply.Send(apron.MessageResult{MessageID: result.MessageID})
			return nil
		}
		return b.s.saveMessage(c, p, reply)
	})
}

// Command runs a command, which replies with its typed Reply.
func (b backend) Command(ctx context.Context, wc *server.Conn, p apron.CommandParams, reply server.Reply[apron.CommandResult]) error {
	return b.serve(ctx, wc, reply.Request(), "command", func(c *client) *Error { return b.s.command(c, p, reply) })
}
