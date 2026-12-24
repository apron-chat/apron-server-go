package aprond

import (
	"errors"
	"fmt"
	"slices"
)

// Delegation: who may act as a user. A principal acts as users other
// than itself, its subjects. It is an extension today, which acts as its
// bots itself, and through each of its links (Link) as the remote users
// that link owns, and the people who granted it; and, in the rooms a
// link mirrors (LinkRoom.Hosted), it applies the remote server's records
// of what the people here wrote there, as they did, and no more
// (Link.ApplyAs, apply.go). A link with an
// account (Link.Account), which a remote Apron server signs in as
// (recipes/trusted_federation.md), acts as its remote users from the
// network too, with ext.remote.user_id, which the acting path
// (backend.serveIn, linkActing) resolves as it resolves an extension's
// in-process requests, as the link's principal. mayActAsLocked is the only
// place that decides, for each request an Actor sends, each Session it
// opens, and each request a link's account sends as a remote user, but
// those of an ApplyAs Actor, which applyAsLocked and appliedLocked decide.
//
// What an act may do follows from the delegation it is made by, and only
// from that, in delegation's methods: acting as anyone but itself, the
// principal may not manage the account, keeps a deduplication scope of
// its own, and does not show the user present, and what a link writes is
// marked with the remote server's address (ext:remote, remoteOf);
// acting by a person's grant, it leaves their profile and status to
// them, while an owner keeps its remote users' profiles.

// principalKind is what kind of principal acts as users.
type principalKind uint8

const (
	// principalNone is no principal: a person or a guest acting as
	// themself.
	principalNone principalKind = iota
	// principalExtension is an extension, acting as its bots, or through
	// one of its links (principal.server) as that link's subjects.
	principalExtension
)

// principal is who acts as users: kind, name, and the address of the
// remote server of the link it acts through, normalized, "" when it acts
// as itself, as an extension acts as its bots. Two principals of one
// extension with different links are told apart by server alone; they
// share the extension's ID (id), which owns its users, and its system
// identity on the engine.
type principal struct {
	kind   principalKind
	name   string
	server string
}

// extensionPrincipal is the extension named name, acting as itself.
func extensionPrincipal(name string) principal {
	return principal{kind: principalExtension, name: name}
}

// id is the principal's ID, which its users name as their owner
// (users.User.Owner), and its connections' identity on the engine: a
// system identity under the prefix PROTOCOL.md reserves (Appendix A.3),
// such as ~ext:irc-bridge, which no user can take.
func (p principal) id() string {
	if p.kind == principalNone {
		return ""
	}
	return principalIDPrefix + p.name
}

// grant says why a principal may act as a user (mayActAsLocked).
type grant uint8

const (
	// grantSelf is no delegation: a connection acting as its own user, or
	// an extension acting as its bot, the account it speaks through.
	grantSelf grant = iota
	// grantOwner is a link acting as a remote user it owns (Link.User).
	grantOwner
	// grantDelegated is a link acting as a person's account, which the
	// person, and the operator, let it.
	grantDelegated
	// grantHosted is a link applying, as a person, a guest, or a bot, in
	// the rooms it mirrors (LinkRoom.Hosted), where the remote server is
	// the authority, its records of their writes there: completing a
	// write the server took over, which it granted the link, or deleting
	// a copy of theirs (Link.ApplyAs, appliedLocked).
	grantHosted
)

// delegation is how a connection, or a request, acts as its user: the
// principal that acts, none for a person's own connection, and grant why
// it may. The zero delegation is a person acting as themself.
type delegation struct {
	principal principal
	grant     grant
}

// delegated reports whether the act is by delegation: a principal acting
// as another user than its bot.
func (d delegation) delegated() bool { return d.grant != grantSelf }

// link is the address of the remote server whose link acts by the
// delegation, "" for an act of the user's own or a bot's: what the act
// writes is marked with it (remoteOf).
func (d delegation) link() string {
	if !d.delegated() {
		return ""
	}
	return d.principal.server
}

// manages reports whether the act may manage the user's account: call
// account.*, run /invite-device or /delegate, and register for push,
// each of which would outlive the delegation, or give away what it does
// not grant.
func (d delegation) manages() bool { return !d.delegated() }

// invites reports whether the act may make an invite code (/invite-code),
// which goes on signing people up after it: a user's own act, a bot's, or
// a link's as a remote user it owns, but not a link's by a person's grant,
// which the code would outlast once they revoke it, as a push
// registration would (manages).
func (d delegation) invites() bool { return d.grant == grantSelf || d.grant == grantOwner }

// present reports whether the act shows its user present (§4.5): a
// delegate acts for someone who may well be away.
func (d delegation) present() bool { return !d.delegated() }

// changesProfile reports whether the act may change the user's profile
// and status (`me`, `status`): an owner keeps its remote users', such as
// a name in step with the remote network's, but a person's are theirs to
// change.
func (d delegation) changesProfile() bool { return d.grant == grantSelf || d.grant == grantOwner }

// dedupScope is the deduplication scope (server.Conn.SetDedupScope) of a
// connection that acts by the delegation: one of the principal's own, as
// it may do less than its user's own connections may, so that their
// requests are no duplicates of each other's. Requests that act as
// another user on the principal's connection are scoped by the engine
// (server.Local.CallAs).
func (d delegation) dedupScope() string {
	if !d.delegated() {
		return ""
	}
	return "via " + d.principal.id()
}

// delegateRefusal refuses what an act by delegation may not do
// (delegation.manages, changesProfile).
func delegateRefusal() *Error {
	return &Error{Code: CodeDenied, Message: "An extension acting as this account may not manage it"}
}

// Errors of acting as users (Link.Actor, Link.User, an Actor's requests),
// each of which is ErrMayNotAct: errors.Is tells it from other errors,
// such as a closed server's.
var (
	// ErrMayNotAct is the error of a user a principal may not act as: one
	// it does not own, which did not grant it, such as a guest, another
	// extension's bot or remote user, a remote user it forgot, or no user
	// at all.
	ErrMayNotAct = errors.New("apron: the extension may not act as this user")
	// ErrDelegationDisabled is the error of a person's account, which an
	// extension that Config.Delegation does not list may not act as.
	ErrDelegationDisabled = fmt.Errorf("%w: the operator does not let this extension act as people (Config.Delegation, aprond --delegation)", ErrMayNotAct)
	// ErrNotDelegated is the error of a person's account that has not
	// granted the link to act as it, or revoked that.
	ErrNotDelegated = fmt.Errorf("%w: the account has not granted this link to act as it", ErrMayNotAct)
)

// mayActAsLocked decides whether the principal p may act as u, and by
// which delegation: an extension as its bots, and through a link as the
// link's remote users, by ownership, and else as a person's account by
// their grant (delegatedLocked). It refuses with an error that is
// ErrMayNotAct, or one of its variants, ErrDelegationDisabled and
// ErrNotDelegated.
func (s *Server) mayActAsLocked(p principal, u *userState) (delegation, error) {
	switch {
	case p.kind == principalNone:
		return delegation{}, fmt.Errorf("%w: no principal", ErrMayNotAct)
	case u == nil || u.retired || u.Forgotten:
		return delegation{}, fmt.Errorf("%w: no such user", ErrMayNotAct)
	case u.OwnedBy(p.id()) && u.Bot && p.server == "":
		return delegation{principal: p, grant: grantSelf}, nil
	case u.OwnedBy(p.id()) && u.IsRemote() && u.Remote.Link() == p.server:
		return delegation{principal: p, grant: grantOwner}, nil
	case u.Owned():
		return delegation{}, fmt.Errorf("%w: %s is %s's", ErrMayNotAct, u.id, u.Owner)
	}
	if err := s.delegatedLocked(p, u); err != nil {
		return delegation{}, err
	}
	return delegation{principal: p, grant: grantDelegated}, nil
}

// hostsLocked reports whether the link at address mirrors a room
// (LinkRoom.Hosted), in which it applies the remote server's records as
// the people here (Link.ApplyAs).
func (s *Server) hostsLocked(address string) bool {
	l := s.links[address]
	return address != "" && l != nil && l.hostsLocked()
}

// delegationsLocked reports whether the operator lets the extension named
// name act as people (Config.Delegation).
func (s *Server) delegationsLocked(name string) bool {
	return slices.Contains(s.config.Delegation, name)
}

// delegatedLocked refuses p a person's account u, which it does not own:
// unless p is a link, which the operator lets act as people, u is a
// person's account, which granted that link, and which may sign in.
func (s *Server) delegatedLocked(p principal, u *userState) error {
	switch {
	case p.server == "":
		return fmt.Errorf("%w: an extension acts as people only through a link (Host.Remote)", ErrMayNotAct)
	case !s.delegationsLocked(p.name):
		return ErrDelegationDisabled
	case !u.Account():
		return fmt.Errorf("%w: %s is a guest", ErrMayNotAct, u.id)
	case u.Delegations[p.server].Principal != p.id():
		return ErrNotDelegated
	case !s.admittedLocked(u):
		return fmt.Errorf("%w: %s may not sign in to this server", ErrMayNotAct, u.id)
	}
	return nil
}
