package aprond

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/aprond/internal/users"
)

// Links to remote networks. A bridge to a network that does not speak
// Apron, such as IRC, writes here for it as the trusted federation
// recipe's link writes for a remote Apron server
// (recipes/trusted_federation.md), with the draft extension ext:remote's
// shapes:
//
//   - The extension binds a link to the remote server's address
//     (Registrar.Remote), such as ircs://irc.libera.chat:6697, which no
//     other link holds. The link is the principal that acts for that
//     server (delegation.go), on a pool of connections of its own
//     (principal.go), signed in as the extension's system identity.
//   - Each user of the remote network is a remote user here (Link.User):
//     <id>@<host[:port]>, such as alice@irc.libera.chat:6697, owned by the
//     link, which no one signs in as, and whose user_id is never anyone
//     else's. Its user objects, current and recorded, and its messages
//     carry ext.remote {server, user_id}, which the server sets.
//   - A person here who granted the link (/delegate, account.delegate) is
//     acted as by it (Link.Actor): what it writes as them is a copy of
//     what they wrote on the remote network, with ext.remote {server,
//     room_id, message_id}, and no user_id.
//
// remote is a key only the server writes (serverExtKeys): it drops it
// from what every request writes, and stamps it on what a link writes,
// taking only room_id and message_id from the link's request (remoteOf),
// so that no client, nor extension, claims to come from another server.
// A bridge tells what came from its server by ext.remote.server, which
// no one else can write, and so relays nothing back.
//
// The server does not advertise capability ext:remote: it makes no links
// that remote Apron servers sign in as, and none of the recipe's
// mirroring (invites, webhooks, remote users acting from the network). It
// uses the extension's shapes alone, which clients without the
// capability show as ordinary users and messages.

// Link is an extension's binding to a remote server (Registrar.Remote),
// the principal that writes for it: it makes and acts as the server's
// users here, its remote users, and acts as the people here who granted
// it. A Link is safe for concurrent use.
type Link struct {
	host    *Host
	address string
	// suffix is what follows the @ of its remote users' user_ids: the
	// host of address, with its port, if any.
	suffix string
	acting *actingPool
}

// Remote binds the extension to the remote server at address, such as
// ircs://irc.libera.chat:6697 for an IRC network, or
// https://hooks.example for a network of webhooks, and returns the link
// that writes for it. The address is normalized (apron.NormalizeAddress):
// its scheme and host lowercased, its port and path kept as written. An
// extension may bind several; binding one address again returns its
// link. It is refused for an address with user information (@), a
// query, a fragment, or whitespace, or without a host; for one whose
// host and port a mention cannot end with (apron.RemoteUserID); and for
// one whose host and port another link holds, this extension's or
// another's, as their remote users' user_ids would be one.
func (r *Registrar) Remote(address string) (*Link, error) {
	if r.done.Load() {
		panic(fmt.Sprintf("apron: extension %s bound a remote server after Init", r.name))
	}
	normalized, err := apron.NormalizeAddress(address)
	if err != nil {
		return nil, err
	}
	probe, err := apron.RemoteUserID("x", normalized)
	if err != nil {
		return nil, err
	}
	_, suffix, _ := strings.Cut(probe, "@")
	s := r.s
	s.mu.Lock()
	defer s.unlock()
	if l := s.links[normalized]; l != nil && l.host == r.Host {
		return l, nil
	}
	if l := s.linkHosts[suffix]; l != nil {
		return nil, fmt.Errorf("apron: %s is the host of %s, which extension %s links to already", suffix, l.address, l.host.name)
	}
	p := extensionPrincipal(r.name)
	p.server = normalized
	l := &Link{host: r.Host, address: normalized, suffix: suffix}
	l.acting = newActingPool(r.Host, p)
	if s.links == nil {
		s.links, s.linkHosts = make(map[string]*Link), make(map[string]*Link)
	}
	s.links[normalized], s.linkHosts[suffix] = l, l
	return l, nil
}

// Address is the remote server's address, normalized: what ext.remote's
// server holds on what the link writes.
func (l *Link) Address() string { return l.address }

// RemoteUserOptions describe a remote user when it is made.
type RemoteUserOptions struct {
	// Name and Avatar are the user's display name and avatar when it is
	// made: an https: URL or a small data:image URL (§4.8.6), or "" for
	// none. Later changes go through its Actor's SetProfile.
	Name, Avatar string
}

// User returns the Actor of the link's remote user with the ID id on the
// remote server, such as an IRC nick: a user that stands for them, so
// that what they say there is posted here as theirs. The first call with
// an id makes the user, with options, and returns once it is stored;
// later calls, at this start or a later one, return the same user, and
// ignore options. One that Forget retired is made again, with options.
//
// Its user_id is id lowercased, @, and the host of the link's address
// with its port, if any, such as alice@irc.libera.chat:6697 (ext:remote):
// user_ids are told apart ignoring case, so Alice and alice are one
// user. id is letters, digits, _, ., +, :, and -, starting with a letter,
// a digit, or _, which a mention holds (Appendix A.3); a bridge maps the
// network's IDs to that, such as an IRC nick's [ or | to _.
//
// A remote user is owned by the link (User.Owner, User.Remote), and is
// its alone: no other link or extension gets its Actor. It is an
// ordinary member otherwise, which joins rooms, posts, reacts, and
// changes its profile under the same rules and limits as anyone, but it
// is no bot, holds no role but those Config.Roles grants its user_id, and
// is no guest: it is never retired, until Forget. No credential proves
// it and nobody signs in as it, by any scheme or token, and its user_id
// is never assigned to anyone else. It shows offline, as its link acts
// as it, and is not it. Its user objects, current and recorded, and its
// messages carry ext.remote with the link's server and its id there,
// which the server sets. It joins no room until it joins one.
func (l *Link) User(ctx context.Context, id string, options RemoteUserOptions) (*Actor, error) {
	local := strings.ToLower(id)
	userID, err := apron.RemoteUserID(local, l.address)
	if err != nil {
		return nil, err
	}
	if options.Avatar != "" && !validAvatar(options.Avatar) {
		return nil, fmt.Errorf("apron: a remote user's avatar is an https: URL or a data:image URL of at most %d bytes", maxAvatarDataURLBytes)
	}
	s := l.host.s
	owner := l.acting.principal.id()
	s.mu.Lock()
	if s.closed {
		s.unlock()
		return nil, ErrServerClosed
	}
	u := s.users.Get(userID)
	switch {
	case u != nil && u.OwnedBy(owner) && u.Remote.Server == l.address && !u.Forgotten:
		s.unlock()
		return l.acting.actor(userID), nil
	case u != nil && u.OwnedBy(owner) && u.Remote.Server == l.address:
		// Forgotten: the same remote user, which the link makes again.
		u.Forgotten, u.Name, u.Avatar = false, normalizeName(options.Name), options.Avatar
		s.users.Touch(userID)
	case u != nil:
		s.unlock()
		return nil, fmt.Errorf("apron: user_id %q belongs to someone who is not this link's remote user", userID)
	case !s.ids.ClaimGranted(userID, s.roomNamedLocked):
		s.unlock()
		return nil, fmt.Errorf("apron: user_id %q was used by someone else", userID)
	default:
		u = s.newAccountLocked(newAccount{userID: userID, name: options.Name, owner: owner})
		u.Remote = users.Remote{Server: l.address, UserID: local}
		u.Avatar = options.Avatar
	}
	s.remoteUsers++
	f := s.newFenceLocked()
	s.unlock()
	if err := f.Wait(ctx); err != nil {
		return nil, err
	}
	return l.acting.actor(userID), nil
}

// Actor returns the Actor of the user userID, which the link acts as:
// one of its remote users (User), or a person's account that granted the
// link to act as it (/delegate, account.delegate), which the operator
// lets the extension do too (Config.Delegation). Each call for a user
// returns the same Actor, until the link may no longer act as it. It is
// refused, with an error that is ErrMayNotAct, for anyone else: a
// guest, a bot, another link's remote user, one it forgot, an account
// that has not granted it (ErrNotDelegated), or any account when the
// operator does not let the extension act as people
// (ErrDelegationDisabled). Each request of the Actor is checked again,
// so that one revoked since is refused.
//
// The Actor of a person's account acts with the account's rooms, scope,
// rules, and limits, but may not manage it: no account.* method,
// /invite-device, /delegate, push registration, `me`, `status`, or
// /avatar (its SetProfile is refused). It does not count toward the
// account's presence (§4.5), as the person may well be away. What it
// saves is a copy of what the person wrote on the remote network: it
// carries ext.remote with the link's server, and the room_id and
// message_id there that WithRemote names.
func (l *Link) Actor(ctx context.Context, userID string) (*Actor, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := l.host.s
	s.mu.RLock()
	_, err := s.mayActAsLocked(l.acting.principal, s.users.Get(userID))
	s.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	return l.acting.actor(userID), nil
}

// Delegated reports whether the link may act as the person's account
// userID now: the person granted it, the operator lets the extension act
// as people, and the account may sign in. A bridge posts as the person
// while it is so, and as their remote user otherwise.
func (l *Link) Delegated(userID string) bool {
	s := l.host.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, err := s.mayActAsLocked(l.acting.principal, s.users.Get(userID))
	return err == nil && d.grant == grantDelegated
}

// Forget retires the link's remote user with the ID id, such as one gone
// from the remote network: it leaves every room, logging each leave, its
// profile and its sessions go, its Actor is refused, and Stats no longer
// counts it. Its user_id stays its own, never anyone else's, as
// ext:remote says, and its records keep it; User makes it again. Forget
// returns once that is stored, and does nothing for an id the link has
// no user for.
func (l *Link) Forget(ctx context.Context, id string) error {
	local := strings.ToLower(id)
	userID, err := apron.RemoteUserID(local, l.address)
	if err != nil {
		return err
	}
	s := l.host.s
	s.mu.Lock()
	if u := s.users.Get(userID); u != nil && u.OwnedBy(l.acting.principal.id()) && u.Remote.Server == l.address && !u.Forgotten {
		s.forgetRemoteLocked(u)
		l.acting.forget(userID)
	}
	f := s.newFenceLocked()
	s.unlock()
	return f.Wait(ctx)
}

// forgetRemoteLocked retires the remote user u (Link.Forget): its
// sessions close, it leaves every room, its profile goes, and its
// requests kept for deduplication go with it.
func (s *Server) forgetRemoteLocked(u *userState) {
	s.mustHoldLock()
	for c := range u.clients {
		if c.session != nil {
			c.session.setErr(ErrMayNotAct)
		}
		c.closeWithError(Denied("The link forgot this remote user"))
	}
	rooms := slices.SortedFunc(maps.Values(u.joined), func(a, b *roomState) int {
		return cmp.Compare(a.Log().Created(), b.Log().Created())
	})
	for _, r := range rooms {
		s.leaveLocked(u, r)
		s.rooms.ForgetRead(r, u.id)
	}
	s.setAvatarEmbedLocked(u, nil)
	u.Forgotten = true
	u.Name, u.Avatar, u.Ext = "", "", nil
	clear(u.LeftAt)
	clear(u.Pings)
	s.users.Touch(u.id)
	s.remoteUsers--
	s.srv.ForgetUser(u.id)
}

// Revoke revokes the person's grant to the link to act as the account
// userID, if any, and returns once that is stored, as the person's
// /undelegate does: the link's sessions as the account close, and Actor,
// and the requests of the account's Actor, are refused until the person
// grants it again. A bridge drops a grant it no longer needs with it,
// such as once the person released the remote ID it acted as them for.
func (l *Link) Revoke(ctx context.Context, userID string) error {
	s := l.host.s
	s.mu.Lock()
	if u := s.users.Get(userID); u != nil {
		s.revokeDelegationLocked(u, l.address, l.acting.principal.id())
	}
	f := s.newFenceLocked()
	s.unlock()
	return f.Wait(ctx)
}

// ErrNotConnected is the error of RequestDelegation for a person with no
// connection open to ask on.
var ErrNotConnected = errors.New("apron: the user has no connection open")

// RequestDelegation asks the person with the account userID to grant the
// link to act as them, as a bridge does once they proved that a remote
// ID is theirs, such as an IRC nick. The server, not the extension, words
// the ask: a ~private notice in the room roomID, to each connection the
// person has open now, that names the extension and the remote server,
// quotes reason, says what the grant lets the link do, and gives the
// command that grants it, /delegate <address>, which only the person
// can run. The extension observes the grant with Delegated.
//
// It is refused, with ErrDelegationDisabled, when the operator does not
// let the extension act as people; for a user that is no person's
// account, or that does not see roomID; and with ErrNotConnected when the
// person has no connection open, as a notice reaches only those.
func (l *Link) RequestDelegation(_ context.Context, userID, roomID, reason string) error {
	s := l.host.s
	s.mu.Lock()
	defer s.unlock()
	u := s.users.Get(userID)
	switch {
	case !s.delegationsLocked(l.host.name):
		return ErrDelegationDisabled
	case u == nil || !u.Account() || u.Owned():
		return fmt.Errorf("apron: %q is no person's account", userID)
	case s.visibleRoomLocked(u, roomID) == nil:
		return fmt.Errorf("apron: %s does not see room %q", userID, roomID)
	}
	var quoted strings.Builder
	for line := range strings.SplitSeq(strings.TrimSpace(reason), "\n") {
		quoted.WriteString("> " + line + "\n")
	}
	text := fmt.Sprintf("**%s** asks to act as you for `%s`. It says:\n\n%s\nTo let it, run `/delegate %s`. %s",
		l.host.name, l.address, quoted.String(), l.address, delegationScope(l.address))
	sent := false
	for c := range u.clients {
		if c.delegation.delegated() {
			continue
		}
		c.enqueue(privateNotice(roomID, text))
		sent = true
	}
	if !sent {
		return ErrNotConnected
	}
	return nil
}

// delegationScope says what a grant to the link to address lets it do,
// as mayActAsLocked and delegation enforce it, in the words the server's
// notices use.
func delegationScope(address string) string {
	return fmt.Sprintf("In every room you can see, it can read what you read, post, edit, and delete your messages, react, join, leave, and make rooms, and run commands, all as you. It cannot manage your account, change your profile, avatar, or status, or register for push. `/undelegate %s` revokes it at once.",
		address)
}

// Consent. A link acts as a person's account only with two consents: the
// operator's, who lists its extension in Config.Delegation, and the
// person's own, a grant to the link, which only the person makes, in a
// request of their own that the server handles: /delegate <address> or
// account.delegate. The extension can only ask (RequestDelegation). The
// grant is kept with the account until revoked: by the person, with
// /undelegate or account.delegation_revoke, or by the extension
// (Link.Revoke); either closes the link's sessions as the account at
// once. Signing the account out everywhere (Server.SignOut,
// account.sign_out with others) closes them as it closes every
// connection of the account, and leaves the grant, as Slack's sign-out
// leaves the apps a person allowed: the link's Actor goes on acting as
// the account, which a server whose allowlist no longer admits the
// account refuses. Whether a link may act as the account at all is
// decided with its other users, in mayActAsLocked.

// delegableLocked is the link at address that the person on c may grant,
// or the error that says why not: c is the person's own connection, of
// an account, and the operator lets the link's extension act as people.
func (s *Server) delegableLocked(c *client, address string) (*Link, *Error) {
	if err := s.mayDelegateLocked(c); err != nil {
		return nil, err
	}
	normalized, err := apron.NormalizeAddress(address)
	if err != nil {
		return nil, invalidParams("%q is no remote server's address", address)
	}
	l := s.links[normalized]
	switch {
	case l == nil:
		return nil, invalidParams("No extension links to %s", normalized)
	case !s.delegationsLocked(l.host.name):
		return nil, Denied("This server does not let " + l.host.name + " act as people")
	}
	return l, nil
}

// mayDelegateLocked refuses a grant or a revocation on c, unless c is a
// person's own connection, of an account: not a guest's, a bot's, a
// remote user's, a restricted service token's, or a link's act as the
// person.
func (s *Server) mayDelegateLocked(c *client) *Error {
	u := c.user
	switch {
	case c.restrictedService():
		return serviceRefusal()
	case !c.delegation.manages():
		return delegateRefusal()
	case u == nil || !u.Account():
		return Denied("Sign in with an account to let a link act as you")
	case u.Owned():
		return Denied("Only a person's account lets a link act as it")
	}
	return nil
}

// grantDelegationLocked records that the person on c grants l to act as
// them, and holds c's frames until it is stored.
func (s *Server) grantDelegationLocked(c *client, l *Link) {
	u := c.user
	if u.Delegations == nil {
		u.Delegations = make(map[string]users.Delegation)
	}
	u.Delegations[l.address] = users.Delegation{Principal: l.acting.principal.id(), At: time.Now().UnixMilli()}
	s.users.Touch(u.id)
	c.fenceLocked()
}

// revokeDelegationLocked forgets u's grant to the link to address, if it
// is the principal's with the ID owner, or any principal's for "", and
// closes the link's sessions as u, and evicts its Actor.
func (s *Server) revokeDelegationLocked(u *userState, address, owner string) {
	s.mustHoldLock()
	if d, ok := u.Delegations[address]; ok && (owner == "" || d.Principal == owner) {
		delete(u.Delegations, address)
		if len(u.Delegations) == 0 {
			u.Delegations = nil
		}
		s.users.Touch(u.id)
	}
	l := s.links[address]
	if l == nil {
		return
	}
	for c := range u.clients {
		if c.delegation == (delegation{principal: l.acting.principal, grant: grantDelegated}) && c.session != nil {
			c.session.setErr(ErrNotDelegated)
			c.closeWithError(Denied("This account revoked the link's grant to act as it"))
		}
	}
	l.acting.forget(u.id)
}

// delegateCommand runs /delegate: with an address, it grants the link to
// that remote server to act as the person who runs it, and says in a
// ~private notice what that lets it do; without, it lists their grants.
func (s *Server) delegateCommand(c *client, r *roomState, _ *apron.Body, args, _ string) (apron.CommandResult, *Error) {
	address := strings.TrimSpace(args)
	if address == "" {
		if err := s.mayDelegateLocked(c); err != nil {
			return apron.CommandResult{}, err
		}
		c.enqueue(privateNotice(r.ID(), s.delegationsNoticeLocked(c.user)))
		return apron.CommandResult{}, nil
	}
	l, err := s.delegableLocked(c, address)
	if err != nil {
		return apron.CommandResult{}, err
	}
	s.grantDelegationLocked(c, l)
	c.enqueue(privateNotice(r.ID(), fmt.Sprintf("You let **%s** act as you for `%s`. %s", l.host.name, l.address, delegationScope(l.address))))
	return apron.CommandResult{}, nil
}

// undelegateCommand runs /undelegate <address>: it revokes the person's
// grant to the link to that remote server.
func (s *Server) undelegateCommand(c *client, r *roomState, _ *apron.Body, args, _ string) (apron.CommandResult, *Error) {
	address, err := s.revokeOwnLocked(c, strings.TrimSpace(args))
	if err != nil {
		return apron.CommandResult{}, err
	}
	c.enqueue(privateNotice(r.ID(), "The link to `"+address+"` no longer acts as you."))
	return apron.CommandResult{}, nil
}

// revokeOwnLocked revokes the grant of the person on c to the link to
// address, and returns the address normalized, or the error of one they
// did not grant. It needs no reauthentication, as it only takes access
// away.
func (s *Server) revokeOwnLocked(c *client, address string) (string, *Error) {
	if err := s.mayDelegateLocked(c); err != nil {
		return "", err
	}
	normalized, err := apron.NormalizeAddress(address)
	if err != nil {
		return "", invalidParams("Usage: /undelegate <address>")
	}
	if _, ok := c.user.Delegations[normalized]; !ok {
		return "", invalidParams("You have not let %s act as you", normalized)
	}
	s.revokeDelegationLocked(c.user, normalized, "")
	c.fenceLocked()
	return normalized, nil
}

// delegationsNoticeLocked lists u's grants, for /delegate.
func (s *Server) delegationsNoticeLocked(u *userState) string {
	if len(u.Delegations) == 0 {
		return "No link acts as you. `/delegate <address>` lets one."
	}
	lines := []string{"These links act as you; `/undelegate <address>` stops one:"}
	for _, entry := range s.delegationEntriesLocked(u) {
		lines = append(lines, fmt.Sprintf("- `%s`, by %s, since %s", entry.Link, cmp.Or(entry.Extension, "a link no extension holds now"),
			time.UnixMilli(entry.Allowed).UTC().Format(time.DateOnly)))
	}
	return strings.Join(lines, "\n")
}

// delegationEntry is a link an account granted (account.delegations): its
// remote server's address, the extension that holds it, if any still
// does, and when, in Unix milliseconds.
type delegationEntry struct {
	Link      string `json:"link"`
	Extension string `json:"extension,omitempty"`
	Allowed   int64  `json:"allowed"`
}

// delegationEntriesLocked lists u's grants by address.
func (s *Server) delegationEntriesLocked(u *userState) []delegationEntry {
	list := []delegationEntry{}
	for _, address := range slices.Sorted(maps.Keys(u.Delegations)) {
		d := u.Delegations[address]
		entry := delegationEntry{Link: address, Allowed: d.At}
		if l := s.links[address]; l != nil && l.acting.principal.id() == d.Principal {
			entry.Extension = l.host.name
		}
		list = append(list, entry)
	}
	return list
}

// listDelegations answers account.delegations: the links the account
// granted, each by its remote server's address, with the extension that
// holds it and when.
func (s *Server) listDelegations(c *client, _ *server.Request, reply server.Reply[any]) *Error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := accountLocked(c); err != nil {
		return err
	}
	_ = reply.Send(map[string]any{"delegations": s.delegationEntriesLocked(c.user)})
	return nil
}

// delegate answers account.delegate: it grants the link to `link`, a
// remote server's address, to act as the account, as /delegate does, and
// answers {} once that is stored.
func (s *Server) delegate(c *client, r *server.Request, reply server.Reply[any]) *Error {
	address, err := parseString(r.Fields(), "link", required)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.unlock()
	l, err := s.delegableLocked(c, address)
	if err != nil {
		return err
	}
	s.grantDelegationLocked(c, l)
	_ = reply.Send(apron.OK{})
	return nil
}

// revokeDelegation answers account.delegation_revoke: it revokes the
// account's grant to the link to `link`, as /undelegate does, and answers
// {} once that is stored.
func (s *Server) revokeDelegation(c *client, r *server.Request, reply server.Reply[any]) *Error {
	address, err := parseString(r.Fields(), "link", required)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.unlock()
	if _, err := s.revokeOwnLocked(c, address); err != nil {
		return err
	}
	_ = reply.Send(apron.OK{})
	return nil
}

// mayDelegateFormLocked reports whether c may use /delegate: a person's
// own connection, on a server with a link whose extension the operator
// lets act as people.
func (s *Server) mayDelegateFormLocked(c *client) bool {
	if s.mayDelegateLocked(c) != nil {
		return false
	}
	for _, l := range s.links {
		if s.delegationsLocked(l.host.name) {
			return true
		}
	}
	return false
}

// Marking with ext:remote. The server sets remote on what a link writes,
// and on every user object of its remote users; it drops it from every
// write (clientExt, serverExtKeys), so that only the server's stands.

// remote is u's ext.remote, as its user objects and messages carry it,
// or zero for a user that is no remote user.
func (u *userState) remote() apron.Remote {
	if !u.IsRemote() {
		return apron.Remote{}
	}
	return apron.Remote{Server: u.Remote.Server, UserID: u.Remote.UserID}
}

// userExt is the ext of u's current user objects: its own, but remote,
// which only a remote user's carries, as the server sets it
// (ext:remote), whatever a client wrote there before the server kept the
// key for itself.
func (u *userState) userExt() extObject {
	_, stale := u.Ext[apron.RemoteExt]
	if !u.IsRemote() && !stale {
		return maps.Clone(u.Ext)
	}
	ext := maps.Clone(u.Ext)
	delete(ext, apron.RemoteExt)
	if u.IsRemote() {
		ext = ext.With(apron.RemoteExt, u.remote())
	}
	if len(ext) == 0 {
		return nil
	}
	return ext
}

// recordedExt is the ext of u's recorded user objects (from): remote
// alone, for a remote user, and none for anyone else.
func (u *userState) recordedExt() extObject {
	if !u.IsRemote() {
		return nil
	}
	return extObject{}.With(apron.RemoteExt, u.remote())
}

// remoteOf is the ext.remote that a save by c as u stamps on what
// it saves, and whether it stamps one: a remote user's, with its server
// and user_id, and a copy's, when a link acts as a person who granted it,
// with the link's server and no user_id; each with the room_id and
// message_id on the remote server that write, the request's own ext as
// it arrived, carries under remote (WithRemote), if any. The server, not
// the request, sets server and user_id. Nothing is stamped on anyone
// else's save.
func remoteOf(c *client, u *userState, write extObject) (apron.Remote, bool) {
	var remote apron.Remote
	switch {
	case u.IsRemote():
		remote = u.remote()
	case c.delegation.link() != "":
		remote = apron.Remote{Server: c.delegation.link()}
	default:
		return apron.Remote{}, false
	}
	var named apron.Remote
	if raw, ok := write[apron.RemoteExt]; ok && json.Unmarshal(raw, &named) == nil {
		remote.RoomID, remote.MessageID = named.RoomID, named.MessageID
	}
	return remote, true
}

// stampRemote is ext with remote under ext.remote; ext is not changed.
func stampRemote(ext extObject, remote apron.Remote) extObject {
	return ext.With(apron.RemoteExt, remote)
}
