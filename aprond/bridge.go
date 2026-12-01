package aprond

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/server"
)

// Bridges. An extension that bridges another chat network acts as more
// users than its own bot (Actor): ghosts, which it makes and owns to
// stand for the people on the other network (Host.Ghost), and double
// puppets, the accounts of people here who let it post for them
// (Host.Actor, delegation.go).
// A ghost's user_id is the extension's name, a colon, and the ghost's id
// on the other network, such as irc-bridge:alice: the suggested convention
// keeps `@` and `:` out of the IDs that users choose (PROTOCOL.md Appendix
// A.3, §5.3), so that no user can pose as a ghost, `@` is the federated
// user's (carol@b.example), and the extension's name namespaces its
// ghosts, as a Matrix appservice's namespace does.

// ghostIDPattern is the shape of a ghost's id on its network, lowercased
// (Host.Ghost): letters, digits, _, ., and -, starting and ending with a
// letter, a digit, or _, so that a mention of the ghost's user_id ends
// where it does (Appendix A.3). Unlike a requested user_id it may start
// with a digit, as many networks' IDs do: the extension's name before it
// starts the user_id with a letter.
var ghostIDPattern = regexp.MustCompile(`^[a-z0-9_](?:[a-z0-9_.-]{0,62}[a-z0-9_])?$`)

// ghostSeparator joins an extension's name and a ghost's id in the ghost's
// user_id.
const ghostSeparator = ":"

// GhostOptions describe a ghost when it is made.
type GhostOptions struct {
	// Name and Avatar are the ghost's display name and avatar when it is
	// made: an https: URL or a small data:image URL (§4.8.6), or "" for
	// none. Later changes go through its Actor's SetProfile.
	Name, Avatar string
}

// Ghost returns the Actor of the extension's ghost with this id: a user
// that stands for someone on the network the extension bridges, such as
// an IRC nick, so that what they say there is posted here as theirs. The
// first call with an id makes the ghost, with options, and returns once
// it is stored; later calls, at this start or a later one, return the
// same user, and ignore options. Each call returns the same Actor, which
// Host.Actor returns too, and which holds no connection of its own.
//
// Its user_id is the extension's name, a colon, and id lowercased, such
// as irc-bridge:alice for Alice: user_ids are told apart ignoring case,
// so Alice and alice are one ghost. id is 1 to 64 letters, digits, _, .,
// and -, starting and ending with a letter, a digit, or _; a bridge maps
// the other network's IDs to that, such as an IRC nick's [ or | to _.
//
// A ghost is owned by the extension (User.Owner), and is its alone: no
// other extension gets its Actor. It is an ordinary member otherwise,
// which joins rooms, posts, reacts, and changes its profile under the
// same rules and limits as anyone, but it is no bot, holds no role but
// those Config.Roles grants its user_id, and is no guest: it is never
// retired, and stays until the store is deleted. No credential proves it
// and nobody signs in as it, by any scheme or token. It shows offline, as
// its extension acts as it, and is not it.
// Its user objects carry {"ghost": true} under the extension's name in
// ext (§4.13), and what it posts carries {"via": "<extension>"} there
// unless the extension writes that key itself. It joins no room until
// it joins one.
func (h *Host) Ghost(ctx context.Context, id string, options GhostOptions) (*Actor, error) {
	userID, err := h.ghostUserID(id)
	if err != nil {
		return nil, err
	}
	if options.Avatar != "" && !validAvatar(options.Avatar) {
		return nil, fmt.Errorf("apron: a ghost's avatar is an https: URL or a data:image URL of at most %d bytes", maxAvatarDataURLBytes)
	}
	s := h.s
	s.mu.Lock()
	if s.closed {
		s.unlock()
		return nil, ErrServerClosed
	}
	u := s.users.Get(userID)
	switch {
	case u != nil && u.Ghost() && u.OwnedBy(h.name):
		s.unlock()
		return h.actor(userID), nil
	case u != nil:
		s.unlock()
		return nil, fmt.Errorf("apron: user_id %q belongs to someone who is not extension %s's ghost", userID, h.name)
	case !s.ids.ClaimGranted(userID, s.roomNamedLocked):
		s.unlock()
		return nil, fmt.Errorf("apron: user_id %q was used by someone else", userID)
	}
	u = s.newAccountLocked(newAccount{userID: userID, name: options.Name, owner: h.name})
	u.Avatar = options.Avatar
	u.Ext = ghostExt(u.Ext, h.name)
	s.ghosts++
	f := s.newFenceLocked()
	s.unlock()
	if err := f.Wait(ctx); err != nil {
		return nil, err
	}
	return h.actor(userID), nil
}

// ghostUserID is the user_id of the extension's ghost with id, or the
// error of an id no ghost has.
func (h *Host) ghostUserID(id string) (string, error) {
	local := strings.ToLower(id)
	if !ghostIDPattern.MatchString(local) {
		return "", fmt.Errorf("apron: %q is no ghost's id: 1 to 64 letters, digits, _, ., and -, starting and ending with a letter, a digit, or _", id)
	}
	return h.name + ghostSeparator + local, nil
}

// ghostMark is what a ghost's ext carries under its extension's name.
const ghostMark = "ghost"

// ghostExt is ext with the ghost's mark under the extension's name: the
// member ghost true, beside the others of the extension's object there,
// if it is one, or in its place.
func ghostExt(ext extObject, extension string) extObject {
	var fields map[string]jsontext.Value
	if raw, ok := ext[extension]; ok && json.Unmarshal(raw, &fields) == nil && string(fields[ghostMark]) == "true" {
		return ext
	}
	if fields == nil {
		fields = make(map[string]jsontext.Value, 1)
	}
	fields[ghostMark] = jsontext.Value("true")
	encoded, err := apron.Marshal(fields)
	if err != nil {
		// Each member was read as JSON.
		panic(err)
	}
	marked := maps.Clone(ext)
	if marked == nil {
		marked = make(extObject, 1)
	}
	marked[extension] = encoded
	return marked
}

// Double puppets. An extension posts as a person's account only with two
// consents: the operator's, who lists it in Config.DoublePuppet, and the
// person's own, a grant made in a request of theirs, which the extension
// handles (CommandCall.AllowDoublePuppet), kept with the account until
// revoked. The person revokes it with account.double_puppet_revoke, and
// the extension or the program with RevokeDoublePuppet; either closes the
// extension's sessions as the account at once. Signing the account out
// everywhere (Server.SignOut, account.sign_out with others) closes them as
// it closes every connection of the account, and leaves the grant, as
// Slack's sign-out leaves the apps a person allowed: the extension's
// Actor goes on acting as the account, which a server whose allowlist no
// longer admits the account refuses. Whether the extension may act as the
// account at all is decided with its other users, in mayActAsLocked.

// Errors of acting as users (Host.Actor), each of which is ErrMayNotAct:
// errors.Is tells it from other errors, such as a closed server's.
var (
	// ErrMayNotAct is the error of a user an extension may not act as:
	// one it does not own, which did not let it double puppet, such as a
	// guest, another extension's bot or ghost, or no user at all.
	ErrMayNotAct = errors.New("apron: the extension may not act as this user")
	// ErrDoublePuppetDisabled is the error of a person's account, which
	// an extension that Config.DoublePuppet does not list may not act as.
	ErrDoublePuppetDisabled = fmt.Errorf("%w: the operator does not let this extension double puppet (Config.DoublePuppet, aprond --double-puppet)", ErrMayNotAct)
	// ErrDoublePuppetNotAllowed is the error of a person's account that
	// has not allowed the extension to act as it, or revoked that, and
	// why a session of a double puppet closed when it was revoked.
	ErrDoublePuppetNotAllowed = fmt.Errorf("%w: the account has not allowed this extension to post as it", ErrMayNotAct)
)

// doublePuppetsLocked reports whether the operator lets the extension
// named name double puppet.
func (s *Server) doublePuppetsLocked(name string) bool {
	return slices.Contains(s.config.DoublePuppet, name)
}

// doublePuppetLocked refuses the extension named name a double puppet of
// u, a user it does not own: unless the operator lets it, u is a person's
// account, which allowed it, and which may sign in.
func (s *Server) doublePuppetLocked(name string, u *userState) error {
	switch {
	case !s.doublePuppetsLocked(name):
		return ErrDoublePuppetDisabled
	case !u.Account():
		return fmt.Errorf("%w: %s is a guest", ErrMayNotAct, u.id)
	case u.DoublePuppets[name] == 0:
		return ErrDoublePuppetNotAllowed
	case !s.admittedLocked(u):
		return fmt.Errorf("%w: %s may not sign in to this server", ErrMayNotAct, u.id)
	}
	return nil
}

// RevokeDoublePuppet revokes the account userID's grant to the extension
// to post as it, if any, and returns once that is stored: the
// extension's sessions as the account close, and Actor, and the
// requests of the account's Actor, are refused until the account allows
// it again.
func (h *Host) RevokeDoublePuppet(ctx context.Context, userID string) error {
	s := h.s
	s.mu.Lock()
	if u := s.users.Get(userID); u != nil {
		s.revokeDoublePuppetLocked(u, h.name)
	}
	f := s.newFenceLocked()
	s.unlock()
	return f.Wait(ctx)
}

// revokeDoublePuppetLocked forgets u's grant to the extension named name,
// and closes the extension's sessions as u.
func (s *Server) revokeDoublePuppetLocked(u *userState, name string) {
	s.mustHoldLock()
	if _, ok := u.DoublePuppets[name]; ok {
		delete(u.DoublePuppets, name)
		if len(u.DoublePuppets) == 0 {
			u.DoublePuppets = nil
		}
		s.users.Touch(u.id)
	}
	for c := range u.clients {
		if c.delegation == (delegation{ext: name, grant: grantDoublePuppet}) {
			c.session.setErr(ErrDoublePuppetNotAllowed)
			c.closeWithError(Denied("This account revoked the extension's double puppet"))
		}
	}
}

// grantDoublePuppet records that the user of c, in a request of its own
// that the extension named name handles while live is set, allows it to
// post as them; the request's reply waits until it is stored.
func (s *Server) grantDoublePuppet(c *client, name string, userID string, live *atomic.Bool) error {
	s.mu.Lock()
	defer s.unlock()
	u := c.user
	switch {
	case !live.Load():
		return errors.New("apron: AllowDoublePuppet is called while its request is handled, not after")
	case !s.doublePuppetsLocked(name):
		return ErrDoublePuppetDisabled
	case c.delegation.ext != "":
		// An extension's own act, as its bot, a ghost, or a double
		// puppet, is no person's request.
		return Denied("Only a person, in a request of their own, allows an extension to post as them")
	case u == nil || u.id != userID:
		return Denied("The request's user is no longer signed in on its connection")
	case !u.Account():
		return Denied("Sign in with an account to let an extension post as you")
	case u.Owned(), c.restrictedService():
		return Denied("Only a person's account lets an extension post as it")
	}
	if u.DoublePuppets == nil {
		u.DoublePuppets = make(map[string]int64)
	}
	u.DoublePuppets[name] = time.Now().UnixMilli()
	s.users.Touch(u.id)
	c.fenceLocked()
	return nil
}

// AllowDoublePuppet records that the user who ran the command allows the
// extension to post as them (Host.Actor), until they revoke it
// with account.double_puppet_revoke, or the extension with
// RevokeDoublePuppet. It works only while the command runs, in a request
// of the user's own: it is refused after Run returns, for a guest, a bot,
// or a ghost, for an extension's own request, and unless the operator
// lets the extension double puppet (ErrDoublePuppetDisabled). Its errors are
// *Errors, to return as the command's, but ErrDoublePuppetDisabled.
//
// A grant lets the extension post as the person wherever they may, so
// the command says what it allows, and the extension checks first that
// the person is who it will post for, such as the owner of an IRC nick.
func (c *CommandCall) AllowDoublePuppet() error {
	return c.host.s.grantDoublePuppet(c.client, c.host.name, c.User.ID, c.live)
}

// AllowDoublePuppet records that the user who sent the request allows
// the extension to post as them, as CommandCall.AllowDoublePuppet does,
// while the method handles the request.
func (m *MethodCall) AllowDoublePuppet() error {
	return m.host.s.grantDoublePuppet(m.client, m.host.name, m.User.ID, m.live)
}

// doublePuppetEntry is an extension an account allowed to post as it
// (account.double_puppets).
type doublePuppetEntry struct {
	Extension string `json:"extension"`
	Allowed   int64  `json:"allowed"`
}

// listDoublePuppets answers account.double_puppets: the extensions the
// account allowed to post as it, by name, each with when, in Unix
// milliseconds.
func (s *Server) listDoublePuppets(c *client, _ *server.Request, reply server.Reply[any]) *Error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := accountLocked(c); err != nil {
		return err
	}
	list := []doublePuppetEntry{}
	for _, name := range slices.Sorted(maps.Keys(c.user.DoublePuppets)) {
		list = append(list, doublePuppetEntry{Extension: name, Allowed: c.user.DoublePuppets[name]})
	}
	_ = reply.Send(map[string]any{"double_puppets": list})
	return nil
}

// revokeDoublePuppet answers account.double_puppet_revoke: it revokes the
// account's grant to the extension named by `extension`
// (revokeDoublePuppetLocked), and answers {} once that is stored. It
// needs no reauthentication, as it only takes access away.
func (s *Server) revokeDoublePuppet(c *client, r *server.Request, reply server.Reply[any]) *Error {
	name, err := parseString(r.Fields(), "extension", required)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.unlock()
	if err := accountLocked(c); err != nil {
		return err
	}
	if _, ok := c.user.DoublePuppets[name]; !ok {
		return invalidParams("This account has not allowed %q to post as it", name)
	}
	s.revokeDoublePuppetLocked(c.user, name)
	c.fenceLocked()
	_ = reply.Send(apron.OK{})
	return nil
}
