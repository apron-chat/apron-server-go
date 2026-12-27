package server

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/coder/websocket"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/internal/core"
)

// LinkState is the state of the connection to a mirror that DialLink keeps
// open, which its onState is told of at each change.
type LinkState struct {
	// Mirror is the mirror's address, normalized.
	Mirror string
	// Connected is set once the connection is open and signed in as the
	// link, until it ends.
	Connected bool
	// Err is, without Connected, why the latest connection failed or
	// ended, such as the mirror's error reply to the sign-in, an
	// *apron.Error; and Retry how long DialLink waits before it dials
	// again.
	Err   error
	Retry time.Duration
}

// Waits between a link's connections that DialLink opens, which a test
// shortens: the first wait, the longest, and how long a connection stays
// open for the next wait to be the first again.
var (
	linkRetryFirst = time.Second
	linkRetryMax   = time.Minute
	linkRetryReset = time.Minute
)

// linkHandshake bounds a link connection's sign-in.
const linkHandshake = 30 * time.Second

// A DialOption changes how DialLink opens a link's connections.
type DialOption func(*dialOptions)

type dialOptions struct {
	url, from string
	signIn    func(*Conn) error
}

// DialURL has DialLink dial url in place of the mirror's address, such as
// behind a proxy, or in a test; the link is still the address's.
func DialURL(url string) DialOption { return func(o *dialOptions) { o.url = url } }

// DialFrom has DialLink state address as this server's own in its
// sign-in, in place of Config.Address.
func DialFrom(address string) DialOption { return func(o *dialOptions) { o.from = address } }

// DialSignIn has signIn sign each connection in as the mirror's link, in
// place of the Server's own link (Config.Links): for a backend that keeps
// its links itself, such as with accounts. signIn runs once the
// connection's server frame is queued, before any frame is read, as the
// backend's OnConnect does before; its error closes the connection, which
// DialLink dials again later.
func DialSignIn(signIn func(*Conn) error) DialOption {
	return func(o *dialOptions) { o.signIn = signIn }
}

// errLinkEnded is the Err of a link's connection that ended once open.
var errLinkEnded = errors.New("apron: the link's connection ended")

// DialLink opens the connection of a mirror's link from this side, the
// owner's, of trusted federation (shazow/apron recipes/trusted_federation.md,
// "Link connections"), and keeps it open until ctx ends, which it returns.
// invite is the mirror's invite, such as its /remote accept gave, in
// either form of a link (apron.ParseLink), with the mirror's address as
// server and the link's token, and no room: a room's invite is the
// owner's, for a mirror to connect with.
//
// DialLink opens a WebSocket to the mirror's address, reads its server
// frame, and signs in with the token and this server's own address,
// Config.Address, which it needs unless DialFrom states another, in
// ext.remote.server. Once the mirror
// answers, the roles swap: DialLink serves the connection as any network
// connection that the backend admits (OnConnect), with this server's
// server frame first, already signed in as the mirror's link, as a mirror
// that signed in with a token of Config.Links would be. So the link's
// member and remote users are the same whichever server connects, and
// Config.Links is not needed for links that this server dials alone.
//
// When a connection fails or ends, DialLink dials again, after a wait
// that grows from a second to a minute, also after the mirror refused
// the sign-in, as a mirror may take the token later. onState, if set, is
// told each change, on DialLink's goroutine. DialLink fails at once for
// an invite it cannot use, and returns apron.ErrClosed once the Server
// shuts down.
func (s *Server) DialLink(ctx context.Context, invite string, onState func(LinkState), opts ...DialOption) error {
	s.made()
	o := dialOptions{from: s.config.Address}
	for _, opt := range opts {
		opt(&o)
	}
	if o.from != "" {
		from, err := apron.NormalizeAddress(o.from)
		if err != nil {
			return err
		}
		o.from = from
	}
	mirror, token, err := parseLinkInvite(invite, o.from)
	if err != nil {
		return err
	}
	if o.url == "" {
		o.url = mirror
	}
	if o.signIn == nil {
		o.signIn = func(c *Conn) error {
			_, err := s.attachLink(c, mirror)
			return err
		}
	}
	notify := func(state LinkState) {
		if onState != nil {
			state.Mirror = mirror
			onState(state)
		}
	}
	wait := linkRetryFirst
	for {
		started := time.Now()
		err := s.dialLinkOnce(ctx, o, token, func() { notify(LinkState{Connected: true}) })
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Since(started) >= linkRetryReset {
			wait = linkRetryFirst
		}
		notify(LinkState{Err: err, Retry: wait})
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-s.shutdown:
			timer.Stop()
			return apron.ErrClosed
		case <-timer.C:
		}
		wait = min(2*wait, linkRetryMax)
	}
}

// parseLinkInvite reads a mirror's invite for DialLink: the mirror's
// address, normalized, and the token.
func parseLinkInvite(invite, from string) (mirror, token string, err error) {
	if from == "" {
		return "", "", errors.New("apron: DialLink needs Config.Address, this server's own address, which the link's sign-in states")
	}
	l, err := apron.ParseLink(invite)
	switch {
	case err != nil:
		return "", "", err
	case l.Server == "" || l.Token == "":
		return "", "", errors.New("apron: the invite has no server, or no token")
	case l.Room != "":
		return "", "", errors.New("apron: the invite names a room, which an owner's invite does: a mirror connects with it, and an owner dials a mirror's invite, without room")
	}
	if mirror, err = apron.NormalizeAddress(l.Server); err != nil {
		return "", "", err
	}
	if u, _ := url.Parse(mirror); u.Scheme != "ws" && u.Scheme != "wss" {
		return "", "", fmt.Errorf("apron: the invite's server %q is no ws: or wss: address", mirror)
	}
	if mirror == from {
		return "", "", errors.New("apron: the invite's server is this server's own address")
	}
	// The mirror's host is in its users' user_ids here.
	if _, err := apron.RemoteUserID("x", mirror); err != nil {
		return "", "", err
	}
	return mirror, l.Token, nil
}

// dialLinkOnce opens one connection to the mirror, signs in, calls
// connected, and serves it until it ends.
func (s *Server) dialLinkOnce(ctx context.Context, o dialOptions, token string, connected func()) error {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return apron.ErrClosed
	}
	handshake, cancel := context.WithTimeout(ctx, linkHandshake)
	defer cancel()
	ws, _, err := websocket.Dial(handshake, o.url, nil)
	if err != nil {
		return err
	}
	ws.SetReadLimit(s.ReadLimit())
	t := core.WebSocket{Conn: ws}
	if err := linkSignIn(handshake, t, token, o.from); err != nil {
		_ = ws.Close(websocket.StatusNormalClosure, "")
		return err
	}
	cancel()
	signedIn := false
	s.serveTransport(ctx, OwnedFrames(t), nil, nil, func(c *Conn) error {
		if err := o.signIn(c); err != nil {
			return err
		}
		signedIn = true
		connected()
		return nil
	})
	if !signedIn {
		return errors.New("apron: the link's connection closed before it was served")
	}
	return errLinkEnded
}

// linkAuthID is the id of the auth a link's connection that this server
// opened signs in with.
const linkAuthID = "link"

// linkSignIn is the sign-in on a link's connection that this server
// opened, up to the swap: it reads the mirror's server frame, sends auth
// with the token and this server's address, and reads the mirror's
// result, which is to sign this server in.
func linkSignIn(ctx context.Context, t core.WebSocket, token, address string) error {
	payload, err := t.Read(ctx)
	if err != nil {
		return err
	}
	if h, err := apron.Frame(payload).Head(); err != nil || h.Method != "server" {
		return errors.New("apron: the mirror sent no server frame first")
	}
	auth, err := json.Marshal(map[string]any{"method": "auth", "id": linkAuthID, "params": apron.AuthParams{
		Scheme: "token", Token: token,
		Ext: apron.Ext{}.With(apron.RemoteExt, apron.Remote{Server: address}),
	}})
	if err != nil {
		return err
	}
	if err := t.Write(ctx, auth); err != nil {
		return err
	}
	for {
		payload, err := t.Read(ctx)
		if err != nil {
			return err
		}
		h, err := apron.Frame(payload).Head()
		if err != nil {
			return err
		}
		var id string
		if h.Method != "" || json.Unmarshal(h.ID, &id) != nil || id != linkAuthID {
			// The mirror sends nothing else before its result; an error
			// about the connection as a whole has no id.
			if h.Method == "" && len(h.Error) > 0 && len(h.ID) == 0 {
				return replyError(h.Error)
			}
			continue
		}
		if len(h.Error) > 0 {
			return replyError(h.Error)
		}
		var result apron.AuthResult
		if err := json.Unmarshal(h.Result, &result); err != nil {
			return err
		}
		if result.You.UserID == "" {
			return errors.New("apron: the mirror's auth result signed nobody in")
		}
		return nil
	}
}

// replyError decodes an error reply's error.
func replyError(raw []byte) error {
	e := new(apron.Error)
	if err := json.Unmarshal(raw, e); err != nil {
		return err
	}
	return e
}
