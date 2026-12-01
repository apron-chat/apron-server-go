package aprond

import (
	"context"
	"errors"
	"sync"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/server"
)

// The acting path. Each extension holds one in-process connection, its
// principal connection, opened at its Actors' first request, through which
// every request of its Actors goes, each naming the user it acts as
// (server.Local.CallAs). The server serves such a request as a client of
// that user's, made for it alone (actingClient), once the extension may
// act as the user (mayActAsLocked): its rules, limits, permissions, and
// authorship are the user's, as for a connection signed in as the user,
// and what the delegation does not allow is refused (delegation). The
// connection is no user's own, so it is sent none of the frames of the
// users it acts as: a bridge with hundreds of ghosts in a busy room holds
// one connection, which is delivered nothing, where a connection for each
// ghost would be delivered each message. An Actor that is to see what its
// user sees opens a Session of its own (Actor.Connect). A federation link
// acting as its remote users would take the same path from the network.
//
// The connection is signed in for the engine as the extension's system
// identity, ~ext:<name>: a user_id under the prefix PROTOCOL.md reserves
// for system identities (Appendix A.3), which no user can take, and which
// has no user here, no records, presence, or user object, so it is the
// author of nothing. A request of its that names no user is refused.

// principalIDPrefix starts an extension's system identity.
const principalIDPrefix = "~ext:"

// hostActors are what a Host keeps for acting as users, behind a pointer
// so that a Host stays comparable: its Actors, one of each user it acts
// as (Host.actor), and its principal connection, while open.
type hostActors struct {
	mu        sync.Mutex
	actors    map[string]*Actor
	principal *principalConn
}

// principalConn is an extension's principal connection: c is the
// server's client of it, which acts as no user, and conn the connection.
type principalConn struct {
	c    *client
	conn *server.Local
}

// principal returns the extension's principal connection, opened at the
// first call, and again once the server closed it.
func (h *Host) principal() (*principalConn, error) {
	a := h.acting
	a.mu.Lock()
	defer a.mu.Unlock()
	if p := a.principal; p != nil {
		select {
		case <-p.conn.Done():
		default:
			return p, nil
		}
	}
	s := h.s
	c := &client{server: s, principal: true, delegation: delegation{ext: h.name}}
	// srv opens the connection as a network one, calling backend.connected
	// (connectPrincipal) and ServerInfo, which take s.mu, so it is opened
	// without it. Frames sent to it, such as its server frame, are
	// dropped: it has no OnFrame.
	conn, err := s.srv.Local(server.LocalOptions{User: apron.User{UserID: principalIDPrefix + h.name, Name: h.name}, Data: c})
	switch {
	case errors.Is(err, apron.ErrClosed):
		return nil, ErrServerClosed
	case err != nil:
		return nil, err
	}
	a.principal = &principalConn{c: c, conn: conn}
	return a.principal, nil
}

// connectPrincipal keeps an extension's principal connection as srv opens
// it. It is signed in for the engine, and attached to no user here: not
// among the clients that the server frame and its other news go to.
func (s *Server) connectPrincipal(c *client, wc *server.Conn) error {
	s.mu.Lock()
	defer s.unlock()
	if s.closed {
		return ErrServerClosed
	}
	c.conn = wc
	c.baseURL = s.sessionBaseURLLocked()
	c.request = s.extContext
	return nil
}

// actingKey is the context key of the client a request on a principal
// connection is served as (actingClient), for what finds the client of a
// request's connection (clientOf).
type actingKey struct{}

// actingClient is the client a request that p, a principal connection,
// sent as the user userID is served as: a client of the user's, as a
// connection signed in as the user is, with the delegation the extension
// acts as it by (mayActAsLocked), for this request alone. It is attached
// to no user, so it is sent nothing but the request's own reply and
// notices, and does not count toward the user's presence. Its request is
// ctx, which carries it, for the commands that find it (clientOf).
func (s *Server) actingClient(ctx context.Context, p *client, userID string) (*client, *Error) {
	if userID == "" {
		return nil, Denied("An extension's connection acts as a user it names")
	}
	s.mu.RLock()
	u := s.users.Get(userID)
	d, err := s.mayActAsLocked(p.delegation.ext, u)
	baseURL := p.baseURL
	s.mu.RUnlock()
	if err != nil {
		return nil, Denied(err.Error())
	}
	c := &client{server: s, conn: p.conn, user: u, baseURL: baseURL, delegation: d}
	c.request = context.WithValue(ctx, actingKey{}, c)
	return c, nil
}

// clientOf is the client a request on wc is served as: the acting client
// that ctx carries for it, of a request a principal connection sent as a
// user (actingClient), or else wc's own.
func clientOf(ctx context.Context, wc *server.Conn) (*client, *Error) {
	if c, ok := ctx.Value(actingKey{}).(*client); ok && c.conn == wc {
		return c, nil
	}
	c, ok := wc.Data().(*client)
	if !ok || c.principal {
		return nil, internalError()
	}
	return c, nil
}
