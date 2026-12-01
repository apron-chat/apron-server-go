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
// users than its own bot (Actor): ghosts, which it makes to stand for the
// people on the other network (Host.Ghost), and double puppets, the
// accounts of people here who let it post for them (Host.DoublePuppet).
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
// holds one connection once it makes a request (Stats.Sessions).
//
// Its user_id is the extension's name, a colon, and id lowercased, such
// as irc-bridge:alice for Alice: user_ids are told apart ignoring case,
// so Alice and alice are one ghost. id is 1 to 64 letters, digits, _, .,
// and -, starting and ending with a letter, a digit, or _; a bridge maps
// the other network's IDs to that, such as an IRC nick's [ or | to _.
//
// A ghost is the extension's alone: no other extension gets its Actor.
// It is an ordinary member otherwise, which joins rooms, posts, and
// reacts under the same rules and limits as anyone, but it is no bot,
// holds no role but those Config.Roles grants its user_id, and is no
// guest: it is never retired, and stays until the store is deleted. No
// credential proves it and nobody signs in as it, by any scheme or token.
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
		return h.actor(userID, actorGhost), nil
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
	return h.actor(userID, actorGhost), nil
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

// actsAsLocked refuses a Session of a that may not sign in as u, the user
// a acts as: the extension's own bot, its ghost, or an account that lets
// it double puppet (doublePuppetLocked), checked again at each connection
// the Actor makes, so that a grant revoked or an account signed out of a
// restricted server ends it.
func (s *Server) actsAsLocked(a *Actor, u *userState) error {
	switch a.kind {
	case actorBot:
		if u == nil || !u.OwnedBy(a.host.name) || !u.Bot {
			return fmt.Errorf("apron: %s is not extension %s's bot", a.userID, a.host.name)
		}
		return nil
	case actorGhost:
		if u == nil || !u.OwnedBy(a.host.name) || u.Bot {
			return fmt.Errorf("apron: %s is not extension %s's ghost", a.userID, a.host.name)
		}
		return nil
	case actorDoublePuppet:
		return s.doublePuppetLocked(a.host.name, u)
	}
	return fmt.Errorf("apron: extension %s may not act as %s", a.host.name, a.userID)
}

// acting reports whether the connection is a Session an extension acts as
// someone through who is not its own bot: a ghost, or a double puppet.
// Such a session posts, joins, and reads as its user, but may not manage
// the account (actingRefusal): no account.* method, /invite-device, or
// push registration, which would outlive what lets the extension act.
func (c *client) acting() bool {
	return c.session != nil && c.session.actor.kind != actorBot
}

// actingRefusal refuses what an acting session (client.acting) may not do.
func actingRefusal() *Error {
	return &Error{Code: CodeDenied, Message: "An extension acting as this account may not manage it"}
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
// Actor connects again at its next request, which a server whose
// allowlist no longer admits the account refuses.

// Errors of double puppeting (Host.DoublePuppet, AllowDoublePuppet).
var (
	// ErrDoublePuppetDisabled is the error of an extension that
	// Config.DoublePuppet does not list.
	ErrDoublePuppetDisabled = errors.New("apron: the operator does not let this extension double puppet (Config.DoublePuppet, aprond --double-puppet)")
	// ErrDoublePuppetNotAllowed is the error of an account that has not
	// allowed the extension to post as it, or revoked that, and why a
	// session of a double puppet closed when it was revoked.
	ErrDoublePuppetNotAllowed = errors.New("apron: the account has not allowed this extension to post as it")
)

// doublePuppetsLocked reports whether the operator lets the extension
// named name double puppet.
func (s *Server) doublePuppetsLocked(name string) bool {
	return slices.Contains(s.config.DoublePuppet, name)
}

// doublePuppetLocked refuses the extension named name a double puppet of
// u: unless the operator lets it, u is a person's account, neither a
// guest, a bot, nor a ghost, which allowed it, and which may sign in.
func (s *Server) doublePuppetLocked(name string, u *userState) error {
	switch {
	case !s.doublePuppetsLocked(name):
		return ErrDoublePuppetDisabled
	case u == nil:
		return errors.New("apron: no such user")
	case !u.Account(), u.Owned():
		return fmt.Errorf("apron: %s is no person's account, which a double puppet posts as", u.id)
	case u.DoublePuppets[name] == 0:
		return ErrDoublePuppetNotAllowed
	case !s.admittedLocked(u):
		return fmt.Errorf("apron: %s may not sign in to this server", u.id)
	}
	return nil
}

// DoublePuppet returns the Actor of the account userID, which the
// extension posts as, double puppeting: such as a bridge posting what
// someone says on another network as their account here, rather than as a
// ghost. It is refused unless the operator lets the extension
// (ErrDoublePuppetDisabled), and the account allowed it in a request of
// its own (CommandCall.AllowDoublePuppet), and has not revoked that
// (ErrDoublePuppetNotAllowed); never for a guest, a bot, or a ghost.
//
// The Actor's requests are the account's, with its rooms, scope, rules,
// and limits, but it may not manage the account: no account.* method,
// /invite-device, push registration, or `me` (its SetProfile is refused).
// Its sessions do not count toward the account's presence (§4.5), as the
// person may well be away. What it posts carries {"via": "<extension>"}
// under the extension's name in ext (§4.13), unless the extension writes
// that key itself. Revoking the grant closes its sessions at once, and
// its requests then fail with ErrDoublePuppetNotAllowed. Each call for an
// account returns the same Actor.
func (h *Host) DoublePuppet(ctx context.Context, userID string) (*Actor, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := h.s
	s.mu.RLock()
	err := s.doublePuppetLocked(h.name, s.users.Get(userID))
	s.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	return h.actor(userID, actorDoublePuppet), nil
}

// RevokeDoublePuppet revokes the account userID's grant to the extension
// to post as it, if any, and returns once that is stored: the
// extension's sessions as the account close, and DoublePuppet refuses it
// until the account allows it again.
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
		if c.session != nil && c.session.actor.kind == actorDoublePuppet && c.session.actor.host.name == name {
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
	case c.session != nil:
		// An extension's own session, of a bot, a ghost, or a double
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
// extension to post as them (Host.DoublePuppet), until they revoke it
// with account.double_puppet_revoke, or the extension with
// RevokeDoublePuppet. It works only while the command runs, in a request
// of the user's own: it is refused after Run returns, for a guest, a bot,
// or a ghost, on an extension's session, and unless the operator lets the
// extension double puppet (ErrDoublePuppetDisabled). Its errors are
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

// via is the name of the extension whose session c is, when it acts as a
// ghost or a double puppet, whose posts carry it in ext (viaExt); "" for
// any other connection.
func (c *client) via() string {
	if !c.acting() {
		return ""
	}
	return c.session.actor.host.name
}

// viaExt is a message's ext with {"via": extension} under the extension's
// name, unless it has that key, which the extension wrote: what a ghost or
// a double puppet posts is marked as the extension's, so that clients and
// other extensions, such as the bridge itself, tell it from what the
// person wrote here (Host.Ghost, Host.DoublePuppet). ext is not changed.
func viaExt(ext extObject, extension string) extObject {
	if _, ok := ext[extension]; ok || extension == "" {
		return ext
	}
	marked := make(extObject, len(ext)+1)
	maps.Copy(marked, ext)
	marked[extension] = encodeJSON(map[string]string{"via": extension})
	return marked
}

// present reports whether the connection shows its user present (§4.5):
// every one but an extension's session as a double puppet, which posts
// for a person who may well be away.
func (c *client) present() bool {
	return c.session == nil || c.session.actor.kind != actorDoublePuppet
}
