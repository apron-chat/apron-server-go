package aprond

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/apron/server"
)

// Link accounts. A link may have an account here (Link.Account): the
// recipe's link of trusted federation (recipes/trusted_federation.md),
// which the remote Apron server signs in as, over the network, with a
// service token, to read the rooms shared with it and to write as its
// users here. The account is an extension's bot, the "bot" role and all,
// whose user objects carry ext.remote with the link's server alone, and
// which is a member of the rooms it shares, as any account is:
//
//   - The rooms it has joined are the link's rooms (Link.roomLocked),
//     besides those its options list, each bridged both ways: the link
//     acts as its remote users there, threads included, and nowhere else
//     (not_joined). An admin of the room shares it by joining the account
//     (Link.Share), and stops sharing it by removing the account, which
//     takes the link's remote users out of the room and its threads too,
//     not as removals (leaveUnlinkedLocked).
//   - It joins the threads that every member of a room it has joined sees,
//     those there when it joins and each new one, before the creator's
//     result, and leaves a room's threads with the room.
//   - Its requests with ext.remote.user_id (and ext.remote.server, for a
//     user its server relays) act as that remote user (linkActing):
//     message, reactions, me, room_join, room_leave, and room_set, on the
//     account's own connection, so that the records of a request reach it
//     before the result. Its other requests act as the account, but its
//     own room_set, which is denied.
//   - Its webhook may be on its server's host alone (linkWebhookURL), and
//     its calls carry no token: it signs in with its own.

// LinkAccountOptions describe a link's account when it is made.
type LinkAccountOptions struct {
	// UserID is the account's user_id: one a client may request (§3.3),
	// never anyone else's, nor another link's.
	UserID string
	// Name is its display name.
	Name string
}

// Account returns the link's account, the bot its remote server signs in
// as with the service tokens it issues (Bot.IssueToken), made with
// options the first time, and returns once that is stored. Later calls,
// at this start or a later one, return the same account and ignore
// options. A link has one account, which no other link has; it is kept
// by the link's address, for when the extension binds the link again.
func (l *Link) Account(ctx context.Context, options LinkAccountOptions) (*Bot, error) {
	s := l.host.s
	owner := l.host.acting.principal.id()
	s.mu.Lock()
	if s.closed {
		s.unlock()
		return nil, ErrServerClosed
	}
	if u := s.linkAccounts[l.address]; u != nil {
		s.unlock()
		return &Bot{Actor: l.host.acting.actor(u.id)}, nil
	}
	userID := options.UserID
	switch u := s.users.Get(userID); {
	case !requestable(userID):
		s.unlock()
		return nil, fmt.Errorf("apron: %q is no user_id a link's account can have", userID)
	case u != nil:
		s.unlock()
		return nil, fmt.Errorf("apron: user_id %q is taken", userID)
	case !s.ids.ClaimGranted(userID, s.roomNamedLocked):
		s.unlock()
		return nil, fmt.Errorf("apron: user_id %q was used by someone else", userID)
	}
	u := s.newAccountLocked(newAccount{userID: userID, name: options.Name, owner: owner, bot: true})
	u.Link = l.address
	// A link's user does not see the rooms newcomers may (linkUser).
	u.view = s.viewOfLocked(u)
	s.indexLinkAccountLocked(u)
	f := s.newFenceLocked()
	s.unlock()
	if err := f.Wait(ctx); err != nil {
		return nil, err
	}
	return &Bot{Actor: l.host.acting.actor(userID)}, nil
}

// AccountID is the user_id of the link's account, and whether it has one.
func (l *Link) AccountID() (string, bool) {
	s := l.host.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	if u := s.linkAccounts[l.address]; u != nil {
		return u.id, true
	}
	return "", false
}

// AccountConnected reports whether a connection is signed in as the link's
// account now: whether its remote server is connected, as it signs in as
// the account.
func (l *Link) AccountConnected() bool {
	s := l.host.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	u := s.linkAccounts[l.address]
	return u != nil && len(u.clients) > 0
}

// MayShare says why no link shares the room roomID (Link.Share), as
// invalid_params, or nil when one may: no such room exists, or newcomers
// may see it (OnlyRooms).
func (h *Host) MayShare(roomID string) error {
	s := h.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	switch r := s.rooms.Get(roomID); {
	case r == nil:
		return InvalidParams(fmt.Sprintf("Unknown room %q", roomID))
	case s.confinedLocked(r):
		return InvalidParams("Newcomers may see this room, so it can't be shared with other servers")
	}
	return nil
}

// Share joins the link's account to the room roomID, public or private,
// and to its threads that every member of it sees, so that the link
// shares it, as an admin who adds the account does. It is refused for a
// link without an account, for a room that does not exist, and for one
// that newcomers may see, which links' users do not (OnlyRooms).
func (l *Link) Share(ctx context.Context, roomID string) error {
	if err := l.host.MayShare(roomID); err != nil {
		return err
	}
	s := l.host.s
	s.mu.Lock()
	u, r := s.linkAccounts[l.address], s.rooms.Get(roomID)
	switch {
	case s.closed:
		s.unlock()
		return ErrServerClosed
	case u == nil:
		s.unlock()
		return errors.New("apron: the link has no account (Link.Account)")
	case r == nil:
		s.unlock()
		return fmt.Errorf("apron: no room %q", roomID)
	case s.confinedLocked(r):
		// Since MayShare.
		s.unlock()
		return InvalidParams("Newcomers may see this room, so it can't be shared with other servers")
	}
	if !s.joinLocked(u, r) {
		// A member already: the threads it left are joined again.
		s.joinThreadsLocked(u, r)
	}
	f := s.newFenceLocked()
	s.unlock()
	return f.Wait(ctx)
}

// Unshare makes the link's account leave the room roomID and its threads,
// as an admin who removes the account does, and reports whether it was a
// member.
func (l *Link) Unshare(ctx context.Context, roomID string) (bool, error) {
	s := l.host.s
	s.mu.Lock()
	u, r := s.linkAccounts[l.address], s.rooms.Get(roomID)
	if s.closed {
		s.unlock()
		return false, ErrServerClosed
	}
	left := u != nil && r != nil && s.leaveLocked(u, r)
	f := s.newFenceLocked()
	s.unlock()
	return left, f.Wait(ctx)
}

// Shared lists the rooms the link's account has joined, sorted: the rooms
// it shares, threads included.
func (l *Link) Shared() []string {
	s := l.host.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	u := s.linkAccounts[l.address]
	if u == nil {
		return nil
	}
	return slices.Sorted(maps.Keys(u.joined))
}

// indexLinkAccountLocked keeps the link account u by its link's address.
func (s *Server) indexLinkAccountLocked(u *userState) {
	if s.linkAccounts == nil {
		s.linkAccounts = make(map[string]*userState)
	}
	s.linkAccounts[u.Link] = u
}

// accountLocked is the link's account, nil for none.
func (l *Link) accountLocked() *userState {
	return l.host.s.linkAccounts[l.address]
}

// accountRoomLocked is the link's room that r is as a room its account
// has joined, and whether it is one.
func (l *Link) accountRoomLocked(r *roomState) (LinkRoom, bool) {
	if u := l.accountLocked(); u != nil && r != nil && r.Member(u.id) != nil {
		return LinkRoom{Room: r.ID(), Remote: r.ID(), Direction: LinkBoth}, true
	}
	return LinkRoom{}, false
}

// listsLocked reports whether the link shares the room roomID itself: its
// options list it, but as a room it hosts (LinkRoom.Hosted), which
// mirrors the link's server's room rather than sharing it, or its
// account has joined it.
func (l *Link) listsLocked(roomID string) bool {
	if room, ok := l.rooms[roomID]; ok && !room.Hosted {
		return true
	}
	_, ok := l.accountRoomLocked(l.host.s.rooms.Get(roomID))
	return ok
}

// roomIDsLocked are the rooms the link lists or its account has joined.
func (l *Link) roomIDsLocked() []string {
	ids := slices.Collect(maps.Keys(l.rooms))
	if u := l.accountLocked(); u != nil {
		ids = append(ids, slices.Collect(maps.Keys(u.joined))...)
	}
	return ids
}

// linkAccountJoinedLocked follows the link account u joining r: the link
// shares r now, and u joins r's threads that every member of r sees.
func (s *Server) linkAccountJoinedLocked(u *userState, r *roomState) {
	if l := s.links[u.Link]; l != nil {
		changed := map[string]bool{r.ID(): true}
		s.shareLocked(l, changed)
		s.announceSharedLocked(changed)
	}
	s.joinThreadsLocked(u, r)
}

// joinThreadsLocked joins u to the threads of r, at any depth, that every
// member of r sees: those that are not private, below one that is not.
func (s *Server) joinThreadsLocked(u *userState, r *roomState) {
	for _, thread := range r.Children() {
		if thread.Private() {
			continue
		}
		if !s.joinLocked(u, thread) {
			s.joinThreadsLocked(u, thread)
		}
	}
}

// linkAccountLeftLocked follows the link account u leaving r: it leaves
// r's threads too, the link no longer shares them, and its remote users
// leave what the link no longer has, not as removals.
func (s *Server) linkAccountLeftLocked(u *userState, r *roomState) {
	for _, thread := range r.Children() {
		if thread.Member(u.id) != nil {
			s.leaveLocked(u, thread)
		}
	}
	l := s.links[u.Link]
	if l == nil {
		return
	}
	changed := map[string]bool{r.ID(): true}
	s.shareLocked(l, changed)
	s.announceSharedLocked(changed)
	s.leaveUnlinkedLocked(l)
}

// threadMadeLocked joins the link accounts of the room a new thread r is
// of to r, when every member of that room sees r, before the result of
// the request that made it, so that its records reach the links from its
// first one.
func (s *Server) threadMadeLocked(r *roomState) {
	parent := r.Parent()
	if parent == nil || r.Private() || len(s.linkAccounts) == 0 {
		return
	}
	var links []*userState
	for _, u := range parent.Members() {
		if u.Link != "" {
			links = append(links, u)
		}
	}
	slices.SortFunc(links, func(a, b *userState) int { return strings.Compare(a.id, b.id) })
	for _, u := range links {
		s.joinLocked(u, r)
	}
}

// remoteActedMethods are the requests that a link's account sends as one
// of its remote users, with ext.remote.user_id.
var remoteActedMethods = map[string]bool{
	"message": true, "reactions": true, "me": true, "room_join": true, "room_leave": true, "room_set": true,
}

// linkActing is the client that a request r of c, a link account's
// connection, acts as: one of the link's remote users, for a request of
// remoteActedMethods with ext.remote.user_id, which it makes if it does
// not exist, named by ext.remote.name, which renames one that exists when
// it differs (renameRemoteLocked); nil for a request that acts as the
// account. It refuses a
// user the link may not act as, such as another link's, or a new one past
// its cap (LinkOptions.MaxRemoteUsers), with denied; a new one past its
// limit (LinkOptions.RemoteUsersPerMinute), or of a new message that the
// link's limits refuse now, with retry_after, so that neither makes it.
func (s *Server) linkActing(ctx context.Context, c *client, r *server.Request) (*client, *Error) {
	if !remoteActedMethods[r.Method] {
		return nil, nil
	}
	raw, ok := r.Fields().Get("ext")
	if !ok {
		return nil, nil
	}
	var ext struct {
		Remote struct {
			UserID jsontext.Value `json:"user_id"`
			Server jsontext.Value `json:"server"`
			Name   jsontext.Value `json:"name"`
		} `json:"remote"`
	}
	if json.Unmarshal(raw, &ext) != nil || len(ext.Remote.UserID) == 0 {
		return nil, nil
	}
	var key RemoteUserKey
	if json.Unmarshal(ext.Remote.UserID, &key.ID) != nil || (len(ext.Remote.Server) > 0 && json.Unmarshal(ext.Remote.Server, &key.Server) != nil) {
		return nil, invalidParams("ext.remote.user_id and ext.remote.server are strings")
	}
	s.mu.RLock()
	l := s.links[c.user.Link]
	s.mu.RUnlock()
	if l == nil {
		return nil, Denied("This link is not bound now; try again later")
	}
	if key.Server != "" {
		if normalized, err := remote.NormalizeAddress(key.Server); err == nil && normalized == l.address {
			key.Server = ""
		}
	}
	if _, edit := r.Fields().Get("message_id"); r.Method == "message" && !edit {
		// A new message that the link's limits refuse now makes no user.
		s.mu.RLock()
		refused := l.postRefusalLocked(true)
		s.mu.RUnlock()
		if refused != nil {
			return nil, refused
		}
	}
	// The user's name on the link's server, which a name me sets wins
	// over; one that is no string is none, as it never fails the request.
	var options RemoteUserOptions
	var name string
	_ = json.Unmarshal(ext.Remote.Name, &name)
	options.Name = name
	if r.Method == "me" {
		if raw, ok := r.Fields().Get("name"); ok {
			name = ""
			_ = json.Unmarshal(raw, &options.Name)
		}
	}
	actor, err := l.user(ctx, key, options, true)
	refused, isError := errors.AsType[*Error](err)
	switch {
	case isError:
		// Past the link's limit on new users.
		return nil, refused
	case errors.Is(err, ErrMayNotAct):
		return nil, Denied(err.Error())
	case errors.Is(err, ErrServerClosed):
		return nil, nil
	case err != nil:
		return nil, invalidParams("%s", err.Error())
	}
	// Most requests carry the name the user has, which takes no write
	// lock to tell.
	name = normalizeName(name)
	s.mu.RLock()
	u := s.users.Get(actor.UserID())
	d, mayAct := s.mayActAsLocked(l.acting.principal, u)
	renames := mayAct == nil && name != "" && d.changesProfile() && name != u.Name && !u.retired
	s.mu.RUnlock()
	if mayAct != nil {
		return nil, Denied(mayAct.Error())
	}
	acting := &client{server: s, conn: c.conn, user: u, baseURL: c.baseURL, address: c.address, delegation: d, viaAccount: true}
	acting.request = context.WithValue(ctx, actingKey{}, acting)
	if renames {
		s.mu.Lock()
		s.renameRemoteLocked(u, name)
		s.unlock()
	}
	return acting, nil
}

// renameRemoteLocked gives the remote user u name, ext.remote.name of a
// request of its link's that acts as it, when that differs from its own,
// before the request, as me {name} would, which everyone who shares a
// room with it is sent. A name never fails the request: one longer than
// a name may be is cut as me cuts it, and one that is no name once
// cleaned, or past the user's limit on changes (admitActionLocked), is
// passed over, to be taken from a later request.
func (s *Server) renameRemoteLocked(u *userState, name string) {
	name = normalizeName(name)
	if name == "" || name == u.Name || u.retired {
		return
	}
	if admitActionLocked(u) != nil {
		return
	}
	before := u.views()
	s.users.Touch(u.id)
	u.Name = name
	s.notifyProfileLocked(u, nil, before)
}

// linkRoomSetRefusal refuses a room_set of a link's act that makes or
// saves anything but a thread of a room the link has (ext:remote), and
// makes a new thread one that every member of its room sees, whatever
// private says.
func (s *Server) linkRoomSetRefusal(p *apron.RoomSetParams) *Error {
	if p.RoomID == "" {
		if p.ParentRoomID == "" {
			return Denied("A link makes threads as its remote users, and no rooms")
		}
		p.Private = apron.Public
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if r := s.rooms.Get(p.RoomID); r != nil && r.Parent() == nil {
		return Denied("A link saves threads as its remote users, and no rooms")
	}
	return nil
}

// linkWebhookURL checks the url of a webhook that the account of the
// link at address registers (§4.9.4, ext:remote): https, or http on a
// loopback host, on the host and port of the link's server, compared
// after normalization, with wss and https on 443 by default, and ws and
// http on 80, so that a link makes the server call its own server alone.
func linkWebhookURL(endpoint, address string) (string, string) {
	parsed, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Opaque != "" {
		return "", "url must be an absolute https URL"
	}
	scheme := strings.ToLower(parsed.Scheme)
	host := strings.ToLower(parsed.Hostname())
	if scheme != "https" && (scheme != "http" || !loopbackHost(host)) {
		return "", "A link's webhook url is https, or http on a loopback host"
	}
	server, err := url.Parse(address)
	if err != nil {
		return "", "The link's address is no URL"
	}
	if host != strings.ToLower(server.Hostname()) || portOf(parsed) != portOf(server) {
		return "", "A link's webhook url is on the host and port of its server, " + server.Host
	}
	parsed.Scheme, parsed.Host = scheme, strings.ToLower(parsed.Host)
	parsed.Fragment, parsed.RawFragment = "", ""
	return parsed.String(), ""
}

// portOf is the port of a URL, or its scheme's default: 443 for https and
// wss, 80 for http and ws.
func portOf(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
		return "443"
	}
	return "80"
}
