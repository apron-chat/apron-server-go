package apron

import (
	"context"
	"encoding/json/jsontext"
)

// Conn is a client's connection to an Apron server, signed in: a network
// one (client.Conn), or one in the same program as its server
// (server.Local). Packages bot and feed, and whatever else speaks as a
// client, take any Conn, which a Dialer opens. It is the client's side of
// a connection, not the server's (server.Conn).
type Conn interface {
	// Call sends a request with params, any value that encodes as a JSON
	// object, and returns its result, or its error reply as an *Error.
	// Once the connection has ended, its error wraps ErrClosed, or tells
	// why it ended.
	Call(ctx context.Context, method string, params any) (jsontext.Value, error)
	// Notify sends a notification, such as activity (§4.6), which gets no
	// reply.
	Notify(ctx context.Context, method string, params any) error
	// Identity is who the connection is signed in as: the user it asked
	// for, or the one the server made it, such as by a rename since, or
	// the zero User before it signs in, as UserID's "" tells. It is
	// shared, and read only, as server.Conn.Identity's is.
	Identity() User
	// UserID is the connection's user_id, "" before it signs in.
	UserID() string
	// Done is closed once the connection has ended.
	Done() <-chan struct{}
	// Close ends the connection.
	Close() error
}

// A Dialer opens a Conn, signed in, and hands each frame the server sends
// it but the replies to Call, which go to Call, to onFrame: in order, on a
// goroutine of the connection's own, from the server frame on. onFrame
// may be nil, for a caller that reads no frames, and may be called before
// the Dialer returns: it waits until it has, so a reply to Call must never
// wait behind the frames onFrame has yet to take. An error that wraps
// ErrClosed says that no connection will open again, such as on a server
// that shut down, or with a token that was revoked: a caller that opens
// connections again, such as a bot, then stops.
//
// On a server.Server in the same program, a Dialer opens a Local
// connection:
//
//	func(_ context.Context, onFrame func(apron.Frame)) (apron.Conn, error) {
//		return srv.Local(server.LocalOptions{User: echo, OnFrame: onFrame})
//	}
//
// On any Apron server over the network, it dials one with package
// [github.com/apron-chat/apron-server-go/apron/client]:
//
//	func(ctx context.Context, onFrame func(apron.Frame)) (apron.Conn, error) {
//		return client.Dial(ctx, url, auth, client.OnFrame(onFrame))
//	}
type Dialer func(ctx context.Context, onFrame func(Frame)) (Conn, error)
