package aprond

import (
	"cmp"
	"crypto/sha256"
	"strings"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/aprond/internal/devices"
	"github.com/apron-chat/apron-server-go/aprond/internal/invitations"
	"github.com/apron-chat/apron-server-go/aprond/internal/sessions"
	"github.com/apron-chat/apron-server-go/aprond/internal/webhook"
)

// session is a bearer token's sign-in (§3.2), which a sessions.Table
// keeps: the account it resumes, bound to the frontend origin that signed
// in, or, for a token from a code (§4.12.4), to no origin (AnyOrigin), and
// the credential the sign-in proved, if any (account.go).
type session = sessions.Session[*userState]

// signInWith is what a connection signs in with, which it keeps so that
// revoking it closes the connection (signInAsLocked): with issue, a new
// session token, which resumes from its origin, or with anyOrigin from any;
// token, a session token it resumes, whose key is session; or the key of a
// device token, or of a service token, which with manage may manage its
// account. minted is a device token just minted for a new account under
// device, which the result carries (authenticateInvitationLocked). A guest
// signs in with none.
type signInWith struct {
	issue, anyOrigin, manage bool
	token, minted            string
	session, device, service [32]byte
}

// signInAsLocked signs the connection in as user, as every auth that signs
// one in does (§3.2): it refuses an account the allowlist does not admit
// before anything changes (§3.2.2), keeps what the connection signs in
// with, replies with user as you and any session token, then sends what
// follows (switchUserLocked), and does what follows every sign-in
// (signedInLocked). joinDefault joins a new identity to the default room.
func (s *Server) signInAsLocked(c *client, reply server.Reply[apron.AuthResult], user *userState, with signInWith, joinDefault bool) *Error {
	if user.IsRemote() {
		// No scheme or token names a remote user, which nothing proves;
		// this holds should one ever do.
		return Denied("Nobody signs in as a remote user")
	}
	if err := s.admitLocked(user); err != nil {
		return err
	}
	// A sign-in that proved a credential notes it after (provedLocked). A
	// device token the connection signed in with stays its own through a
	// session's, so that replacing that token still closes it.
	c.credential = ""
	if scheme, err := parseString(authParams(reply), "scheme", optional); err == nil {
		c.method = signInMethod(clientString(scheme, maxAgentRunes), with)
	}
	switch {
	case with.issue:
		s.sessions.Delete(c.token)
		with.token, c.token = s.sessions.Issue(user, c.origin, with.anyOrigin, time.Now())
	case with.token != "":
		// Each resume renews the session for a full lifetime, so an active
		// user is never forced back through a ceremony. The token itself is
		// not rotated, since several tabs may share one persisted token:
		// the result carries the presented token, which clients keep as the
		// latest.
		session, _ := s.sessions.Get(with.session)
		session.Expires = time.Now().Add(sessions.Lifetime)
		s.sessions.Put(with.session, session)
		c.token, c.credential = with.session, session.Credential
	default:
		c.token, c.device = [32]byte{}, with.device
	}
	c.setService(with.service, with.manage)
	s.switchUserLocked(c, reply, user, cmp.Or(with.token, with.minted), c.user != user, joinDefault)
	s.signedInLocked(c, user)
	return nil
}

// signedInLocked follows every sign-in: on c, once it has its result and
// what follows (signInAsLocked), a bot's session's included
// (connectSession), and with c nil outside any connection
// (schemeCore.Issue). It is where the server acts on who signed in, beyond
// whether user may: it computes what user sees again (viewChangedLocked),
// and sends c a server frame of its view, when that changed
// (refreshFrameLocked). Each does nothing when nothing changed.
func (s *Server) signedInLocked(c *client, user *userState) {
	s.viewChangedLocked(user)
	if c != nil {
		s.refreshFrameLocked(c, user)
	}
}

// parseRequested parses the name and user_id that an auth request may request
// for a new account.
func parseRequested(reply server.Reply[apron.AuthResult]) (name, requested string, err *Error) {
	d := authParams(reply).Decoder()
	name = d.String("name", optional)
	requested = d.String("user_id", optional)
	if err := paramError(d.Err()); err != nil {
		return "", "", err
	}
	return name, requested, nil
}

// authenticateToken resumes a sign-in through the protocol's token scheme
// (§3.2), signs in with a device token (devices.go), makes an account with
// an invitation (Appendix B.3, invitations.go), or approves a proposal with
// its temporary token (§4.11.2). Called holding s.mu.
func (s *Server) authenticateToken(c *client, reply server.Reply[apron.AuthResult]) *Error {
	// Any token auth ends the schemes' pending work on the connection, such
	// as a passkey ceremony, whether or not it signs in.
	c.authStates = nil
	now := time.Now()
	d := authParams(reply).Decoder()
	token := d.String("token", required)
	if d.Err() == nil && token == "" {
		d.Fail(invalidParams("token must be a non-empty string"))
	}
	if err := paramError(d.Err()); err != nil {
		return err
	}
	if strings.HasPrefix(token, devices.Prefix) {
		return s.authenticateDeviceLocked(c, reply, token)
	}
	if strings.HasPrefix(token, invitations.TokenPrefix) {
		return s.authenticateInvitationLocked(c, reply, token)
	}
	if strings.HasPrefix(token, serviceTokenPrefix) {
		return s.authenticateServiceLocked(c, reply, token)
	}
	if strings.HasPrefix(token, webhook.TokenPrefix) {
		return s.authenticateWebhookLocked(c, reply, token)
	}
	s.sessions.Prune(now)
	key := sha256.Sum256([]byte(token))
	session, ok := s.sessions.Get(key)
	if !ok || !session.AnyOrigin && session.Origin != c.origin || !now.Before(session.Expires) {
		// A temporary token approves its proposal with this scheme too, as
		// a client presents the token of a link that isn't its own
		// (§4.11.2), with the proposal's state or without (§4.11.3).
		state, err := parseString(authParams(reply), "state", optional)
		if err != nil {
			return err
		}
		if s.mayApproveLocked(c, token, state) {
			name, requested, err := parseRequested(reply)
			if err != nil {
				return err
			}
			return s.approveLocked(c, reply, token, state, name, requested)
		}
		return &Error{Code: CodeDenied, Message: "Session expired; sign in again"}
	}
	return s.signInAsLocked(c, reply, session.User, signInWith{session: key, token: token}, false)
}
