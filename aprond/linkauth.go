package aprond

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"errors"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/server"
)

// Link sign-ins. Either server of a link of trusted federation may open
// the link's connection (shazow/apron recipes/trusted_federation.md, "Link
// connections"), and signs in with the link's token, which either server
// made, in an invite, stating its own address in the auth's
// ext.remote.server. A token of a link's account that this server issued
// or adopted (Bot.AdoptToken) signs in as that account, and only for its
// address. Any other is the extension's that answers link sign-ins
// (Registrar.LinkAuth): an invite's, at its first sign-in, or an owner's,
// connecting to this server as its mirror.

// LinkAuthFunc answers a token auth that states an address as its signer's
// own (ext.remote.server), with a token that signs nobody in here: a
// server's sign-in with the token of a link of trusted federation, whose
// invite an extension made. It runs outside the server's lock, before the
// sign-in, with stated normalized (apron.NormalizeAddress), and returns:
//
//   - an error, which the auth answers with, such as Denied for a token it
//     does not know;
//   - neither a swap nor an error once the token signs in, such as a
//     token that it adopted for a link's account (Bot.AdoptToken), as an
//     owner does at an invite's first sign-in: the auth then signs in with
//     it;
//   - a swap, for an owner's connection to this server, its mirror: the
//     auth answers with the owner as this server knows it, with its host
//     as user_id and name, and its address in ext.remote.server, and swap
//     is then handed the connection turned around (server.Conn.Swap), on
//     which this server is the owner's client, such as with package
//     apron/client's Open. swap runs on a goroutine of its own, as
//     extension work (Host.Go), and is to return once it is done with the
//     Transport, which it closes.
type LinkAuthFunc func(ctx context.Context, token, stated string) (swap func(t server.Transport), err error)

// LinkAuth has fn answer the link sign-ins that sign nobody in here
// (LinkAuthFunc). One extension answers them.
func (r *Registrar) LinkAuth(fn LinkAuthFunc) {
	r.register("a link sign-in handler", func() error {
		switch {
		case fn == nil:
			return errors.New("LinkAuth needs a function")
		case r.s.linkAuth != nil:
			return errors.New("another extension answers link sign-ins (LinkAuth)")
		}
		r.s.linkAuth, r.s.linkAuthHost = fn, r.Host
		return nil
	})
}

// NewLinkToken makes a new token for a link's invite: random, and unlike
// any other token of the server's.
func NewLinkToken() string {
	secret := make([]byte, 32)
	rand.Read(secret)
	return linkTokenPrefix + base64.RawURLEncoding.EncodeToString(secret)
}

// linkTokenPrefix starts the tokens NewLinkToken makes, which sign in as
// service tokens once adopted: one that does not, such as a revoked
// one, is refused as a service token is.
const linkTokenPrefix = "apron_link_"

// statedAddress is the address a token auth states as its signer's own,
// ext.remote.server, normalized, or "" for none or one that is no
// address.
func statedAddress(fields server.Fields) string {
	raw, ok := fields.Get("ext")
	if !ok {
		return ""
	}
	var ext apron.Ext
	if json.Unmarshal(raw, &ext) != nil {
		return ""
	}
	remote, ok := ext.Remote()
	if !ok || remote.Server == "" {
		return ""
	}
	address, err := apron.NormalizeAddress(remote.Server)
	if err != nil {
		return ""
	}
	return address
}

// authenticateLink runs the extension's LinkAuth for a token auth that
// states an address with a token that signs nobody in here, before the
// auth's own, and reports whether it answered the auth: with an error, or
// as an owner's connection, turned around.
func (s *Server) authenticateLink(c *client, reply server.Reply[apron.AuthResult]) (*Error, bool) {
	fn, h := s.linkAuth, s.linkAuthHost
	if fn == nil {
		return nil, false
	}
	fields := authParams(reply)
	scheme, _ := parseString(fields, "scheme", optional)
	token, _ := parseString(fields, "token", optional)
	stated := statedAddress(fields)
	if scheme != "token" || token == "" || stated == "" {
		return nil, false
	}
	s.mu.RLock()
	known := s.services.Get(sha256.Sum256([]byte(token))) != nil
	signedIn := c.user != nil
	s.mu.RUnlock()
	if known {
		return nil, false
	}
	swap, err := fn(s.requestContext(c), token, stated)
	switch {
	case err != nil:
		return h.protocolError(err), true
	case swap == nil:
		return nil, false
	case signedIn:
		return Denied("A connection signed in is no other server's link connection"), true
	}
	t := c.conn.Swap()
	host := apron.IDHost(stated)
	you := apron.User{UserID: host, Name: host, Ext: apron.Ext{}.With(apron.RemoteExt, apron.Remote{Server: stated})}
	_ = reply.Send(apron.AuthResult{You: apron.CurrentUser{User: you}})
	if !h.Go(func(context.Context) { swap(t) }) {
		_ = t.Close()
	}
	return nil, true
}

// linkAddressError refuses a sign-in with a token of a link's account,
// bound to the address bound, that states another address as its
// signer's: the link is identified by its token and its address.
func linkAddressError(bound, stated string) *Error {
	if stated == "" || stated == bound {
		return nil
	}
	return Denied("This token is the link of another server")
}
