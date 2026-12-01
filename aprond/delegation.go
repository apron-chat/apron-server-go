package aprond

import (
	"context"
	"fmt"
	"maps"
)

// Delegation: who may act as a user. A principal, which is an extension
// today, acts as a user, its subject, in one of two ways: it owns the
// user (users.User.Owner), its bot or its ghost, or the user granted it
// the right, which is double puppeting (bridge.go). mayActAsLocked is the
// only place that decides, for each request an Actor sends and each
// Session it opens; a later principal, such as a federation link acting
// as its remote users, gets its grant here too.
//
// What an act may do follows from the delegation it is made by, and only
// from that, in delegation's methods: acting as anyone but itself, the
// principal marks what it writes as its own, may not manage the account,
// keeps a deduplication scope of its own, and does not show the user
// present; acting by a person's grant, it leaves their profile and status
// to them, while an owner keeps its users' profiles.

// grant says why a principal may act as a user (mayActAsLocked).
type grant uint8

const (
	// grantSelf is no delegation: a connection acting as its own user, or
	// an extension acting as its bot, the account it speaks through.
	grantSelf grant = iota
	// grantOwner is an extension acting as a user it owns that is not its
	// bot: its ghost (Host.Ghost).
	grantOwner
	// grantDoublePuppet is an extension acting as a person's account,
	// which the person, and the operator, let it (double puppeting).
	grantDoublePuppet
)

// delegation is how a connection, or a request, acts as its user: ext is
// the extension that acts, "" for a person's own connection, and grant
// why it may. The zero delegation is a person acting as themself.
type delegation struct {
	ext   string
	grant grant
}

// delegated reports whether the act is by delegation: an extension acting
// as another user than its bot.
func (d delegation) delegated() bool { return d.grant != grantSelf }

// via is the extension whose mark what the act writes carries (viaExt):
// the delegate's, "" for an act of the user's own.
func (d delegation) via() string {
	if !d.delegated() {
		return ""
	}
	return d.ext
}

// manages reports whether the act may manage the user's account: call
// account.*, run /invite-device, and register for push, each of which
// would outlive the delegation, or give away what it does not grant.
func (d delegation) manages() bool { return !d.delegated() }

// present reports whether the act shows its user present (§4.5): a
// delegate acts for someone who may well be away.
func (d delegation) present() bool { return !d.delegated() }

// changesProfile reports whether the act may change the user's profile
// and status (`me`, `status`): an owner keeps its users', such as a
// ghost's name in step with the other network's, but a person's are
// theirs to change.
func (d delegation) changesProfile() bool { return d.grant != grantDoublePuppet }

// dedupScope is the deduplication scope (server.Conn.SetDedupScope) of a
// connection that acts by the delegation: one of the delegate's own, as
// it may do less than its user's own connections may, so that their
// requests are no duplicates of each other's. Requests that act as
// another user on the extension's connection are scoped by the engine
// (server.Local.CallAs).
func (d delegation) dedupScope() string {
	if !d.delegated() {
		return ""
	}
	return "via " + d.ext
}

// delegateRefusal refuses what an act by delegation may not do
// (delegation.manages, changesProfile).
func delegateRefusal() *Error {
	return &Error{Code: CodeDenied, Message: "An extension acting as this account may not manage it"}
}

// mayActAsLocked decides whether the extension named ext may act as u,
// and by which delegation: as the users it owns, its bot and its ghosts,
// and else as a person's account by their grant (doublePuppetLocked).
// It refuses with an error that is ErrMayNotAct, or one of its
// variants, ErrDoublePuppetDisabled and ErrDoublePuppetNotAllowed.
func (s *Server) mayActAsLocked(ext string, u *userState) (delegation, error) {
	switch {
	case u == nil || u.retired:
		return delegation{}, fmt.Errorf("%w: no such user", ErrMayNotAct)
	case u.OwnedBy(ext) && u.Bot:
		return delegation{ext: ext, grant: grantSelf}, nil
	case u.OwnedBy(ext):
		return delegation{ext: ext, grant: grantOwner}, nil
	case u.Owned():
		return delegation{}, fmt.Errorf("%w: %s is extension %s's", ErrMayNotAct, u.id, u.Owner)
	}
	if err := s.doublePuppetLocked(ext, u); err != nil {
		return delegation{}, err
	}
	return delegation{ext: ext, grant: grantDoublePuppet}, nil
}

// Actor returns the Actor of the user userID, which the extension acts
// as: its bot, its ghost, or a person's account that let it, a double
// puppet, which the operator lets it too. Each call for a user returns
// the same Actor. It is refused, with an error that is ErrMayNotAct, for
// any other user: a guest, another extension's bot or ghost, an account
// that has not allowed it (ErrDoublePuppetNotAllowed), or any account
// when the operator does not let the extension double puppet
// (ErrDoublePuppetDisabled). Each request of the Actor is checked again,
// so that one revoked since is refused.
//
// A double puppet's requests are the account's, with its rooms, scope,
// rules, and limits, but it may not manage the account: no account.*
// method, /invite-device, push registration, `me`, or `status` (its
// SetProfile is refused). It does not count toward the account's
// presence (§4.5), as the person may well be away, and neither does a
// ghost's. What a ghost or a double puppet posts carries
// {"via": "<extension>"} under the extension's name in ext (§4.13),
// unless the extension writes that key itself.
func (h *Host) Actor(ctx context.Context, userID string) (*Actor, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := h.s
	s.mu.RLock()
	_, err := s.mayActAsLocked(h.name, s.users.Get(userID))
	s.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	return h.actor(userID), nil
}

// viaExt is a message's ext with {"via": extension} under the extension's
// name, unless it has that key, which the extension wrote: what an
// extension writes by delegation (delegation.via) is marked as its, so
// that clients and other extensions, such as the bridge itself, tell it
// from what the person wrote here. ext is not changed.
func viaExt(ext extObject, extension string) extObject {
	if _, ok := ext[extension]; ok || extension == "" {
		return ext
	}
	marked := make(extObject, len(ext)+1)
	maps.Copy(marked, ext)
	marked[extension] = encodeJSON(map[string]string{"via": extension})
	return marked
}
