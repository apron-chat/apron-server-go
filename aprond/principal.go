package aprond

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"sync"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/server"
)

// The acting path. Each principal (delegation.go) holds a small pool of
// in-process connections, its principal connections: an extension one
// for its bots, and one for each of its links. Every request of its
// Actors goes through one of them, naming the user it acts as
// (server.Local.CallAs). The server serves such a request as a client of
// that user's, made for it alone (actingClient), once the principal may
// act as the user (mayActAsLocked): its rules, limits, permissions, and
// authorship are the user's, as for a connection signed in as the user,
// and what the delegation does not allow is refused (delegation). A
// principal connection is no user's own, so it joins no room and is sent
// none of the frames of the users it acts as: a bridge with hundreds of
// remote users in a busy room holds a few connections, which are
// delivered nothing, where a connection for each remote user would be
// delivered each message. An Actor that is to see what its user sees
// opens a Session of its own (Actor.Connect). This is the one acting
// seam: a link's account acting as its remote users from the network,
// with ext.remote.user_id, is resolved in backend.serveIn as these
// requests are (linkActing), on the account's own connection.
//
// The pool (actingPool.with) lends a connection to each request while it
// runs, so that the principal's requests run in parallel, as a
// connection handles one at a time: one that waits, such as on a slow
// filter, holds up no other, and a request that an extension's filter or
// command sends while it runs for another of its requests takes a
// connection of its own. A connection opens when a request finds none
// idle, up to principalPoolSize, and stays open, idle, for the next: the
// pool holds as many as the principal's requests at once have needed. At
// the cap, a request waits for one with its context, as does one nested
// deeper than the cap.
//
// Each connection is signed in for the engine as the extension's system
// identity, ~ext:<name> (principal.id), whichever of its links it acts
// through: a user_id under the prefix PROTOCOL.md reserves for system
// identities (Appendix A.3), which no user can take, and which has no
// user here, no records, presence, or user object, so it is the author of
// nothing. A request of theirs that names no user is refused. A request's
// deduplication (§1.2) is the acting user's in a scope of that identity,
// whichever connection carries it.

// principalIDPrefix starts an extension's system identity.
const principalIDPrefix = "~ext:"

// principalPoolSize bounds a principal's connections, and so its Actors'
// requests that run at once.
const principalPoolSize = 16

// actingPool is what a principal keeps for acting as users, an
// extension's (Host) or a link's (Link): its Actors, one of each user it
// acts as (actor), which a revocation or a Forget evicts (forget), and
// its pool of principal connections: slots holds a token for each
// connection lent, and idle those open and not lent.
type actingPool struct {
	s         *Server
	host      *Host
	principal principal

	mu     sync.Mutex
	actors map[string]*Actor
	idle   []*principalConn
	slots  chan struct{}
}

func newActingPool(h *Host, p principal) *actingPool {
	return &actingPool{s: h.s, host: h, principal: p, slots: make(chan struct{}, principalPoolSize)}
}

// actor is the pool's Actor of the user userID: the same one each time,
// however often the extension asks for it, until forget evicts it.
func (a *actingPool) actor(userID string) *Actor {
	a.mu.Lock()
	defer a.mu.Unlock()
	actor := a.actors[userID]
	if actor == nil {
		actor = &Actor{s: a.s, pool: a, userID: userID}
		if a.actors == nil {
			a.actors = make(map[string]*Actor)
		}
		a.actors[userID] = actor
	}
	return actor
}

// forget evicts the Actor of the user userID, which the principal may no
// longer act as, so that the pool does not keep the Actors of every user
// it ever acted as. An Actor the extension still holds goes on, and its
// requests are refused.
func (a *actingPool) forget(userID string) {
	a.mu.Lock()
	delete(a.actors, userID)
	a.mu.Unlock()
}

// principalConn is an extension's principal connection: c is the
// server's client of it, which acts as no user, and conn the connection.
type principalConn struct {
	c    *client
	conn *server.Local
}

// callAs sends a request as the user userID on the connection.
func (p *principalConn) callAs(ctx context.Context, userID, method string, params any) (jsontext.Value, error) {
	result, err := p.conn.CallAs(ctx, userID, method, params)
	if errors.Is(err, apron.ErrClosed) {
		// The extension's connections close only as the server does.
		err = ErrServerClosed
	}
	return result, err
}

// with runs fn with a principal connection of the pool's that no other
// request uses meanwhile: an idle one, or a new one, or, with
// principalPoolSize lent, the first one given back, which it waits for
// with ctx.
func (a *actingPool) with(ctx context.Context, fn func(p *principalConn) error) error {
	select {
	case a.slots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-a.slots }()
	p, err := a.take()
	if err != nil {
		return err
	}
	defer a.give(p)
	return fn(p)
}

// take takes an idle principal connection, forgetting those the server
// closed, or else opens one.
func (a *actingPool) take() (*principalConn, error) {
	a.mu.Lock()
	for len(a.idle) > 0 {
		p := a.idle[len(a.idle)-1]
		a.idle = a.idle[:len(a.idle)-1]
		select {
		case <-p.conn.Done():
			continue
		default:
		}
		a.mu.Unlock()
		return p, nil
	}
	a.mu.Unlock()
	s := a.s
	c := &client{server: s, principal: true, delegation: delegation{principal: a.principal}}
	// srv opens the connection as a network one, calling backend.connected
	// (connectPrincipal) and ServerInfo, which take s.mu, so it is opened
	// without it. Frames sent to it, such as its server frame, are
	// dropped: it has no OnFrame.
	conn, err := s.srv.Local(server.LocalOptions{User: apron.User{UserID: a.principal.id(), Name: a.principal.name}, Data: c})
	switch {
	case errors.Is(err, apron.ErrClosed):
		return nil, ErrServerClosed
	case err != nil:
		return nil, err
	}
	return &principalConn{c: c, conn: conn}, nil
}

// give gives a connection back to the pool, idle, unless the server
// closed it.
func (a *actingPool) give(p *principalConn) {
	select {
	case <-p.conn.Done():
		return
	default:
	}
	a.mu.Lock()
	a.idle = append(a.idle, p)
	a.mu.Unlock()
}

// connectPrincipal keeps a principal connection as srv opens it. It is signed in for the engine, and attached to no user here: not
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
// connection signed in as the user is, with the delegation its principal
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
	d, err := s.mayActAsLocked(p.delegation.principal, u)
	if applying(ctx) {
		d, err = s.applyAsLocked(p.delegation.principal, u)
	}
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
