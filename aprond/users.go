package aprond

import (
	"cmp"
	"encoding/json/jsontext"
	"fmt"
	"iter"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/aprond/internal/accounts"
	"github.com/apron-chat/apron-server-go/aprond/internal/push"
	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/aprond/internal/users"
	"github.com/apron-chat/apron-server-go/internal/authn"
	"golang.org/x/text/secure/precis"
	"golang.org/x/time/rate"
)

const (
	maxNameRunes = 64
	// maxAvatarDataURLBytes bounds an avatar given inline as a data: URL;
	// larger images go through a /avatar upload (§4.8.6).
	maxAvatarDataURLBytes = 64 << 10
	maxDedupEntries       = 1024
	// maxProfileExtBytes bounds a profile's ext, which is sent to everyone
	// who shares a room with the user.
	maxProfileExtBytes = 16 << 10
)

// userState is a user (§3.3): what the server keeps of it across
// connections and restarts (users.User), and its live links: its
// connections, the rooms it joined (§4.2.2), its roles, the writes and
// limits of its requests, its timers, and its unread counts (§4.9).
// Guest users are retired when their last connection closes; accounts
// persist.
type userState struct {
	id string
	users.User
	// roles are the server roles (§3.3) the account holds, sorted, which
	// grant it what they permit (hasRole); guests have none. They are
	// derived from Config.Roles, Granted, and Bot (grantRolesLocked), and
	// not stored themselves. Its user objects show shownRoles: displayRoles,
	// when its tier shows roles besides (Tier.Shows), else roles.
	roles, displayRoles []string
	// tierName is the name of the user's tier (User.Tier), and caps what
	// the user may do, from its tier and roles, once capsSet
	// (refreshCapsLocked).
	tierName string
	caps     capSet
	capsSet  bool
	// view is the scope of the rooms the user may see: its own, Scope
	// (scope.go), nil for no limit. Only viewChangedLocked changes it.
	view *roomScope
	// avatarEmbed is the hosted /avatar upload behind Avatar, if any.
	avatarEmbed *embedState
	// writes are the user's writes that have not finished (embedState.author).
	writes map[*embedState]struct{}
	// retired is set on a guest retired when its last connection closed,
	// whose writes go on as they could when it left (writeAllowedLocked).
	retired bool

	clients map[*client]struct{}
	joined  map[string]*roomState
	// posts limits the user's new messages, room_set requests, and /avatar
	// commands to MessagesPerMinute; nil when unlimited.
	posts *rate.Limiter
	// actions limits the user's other changes that others receive
	// (admitActionLocked).
	actions *rate.Limiter

	// unread holds the counts known per room while the user has push
	// registrations (§4.9) (unread.go); unreadPush what the pushes of the
	// count to registrations with the trigger unread wait on; and pushDay
	// counts the pushes delivered to the user today, against
	// maxPushesPerUserDay.
	unread     map[string]int
	unreadPush unreadPushState
	pushDay    push.Day
	// hookSlots are the slots of the requests to the user's webhooks that
	// are out, at most maxAccountWebhookCalls (sendWebhook); nil until one
	// goes out.
	hookSlots chan struct{}

	// shownFrame is the latest statusFrame, rendered for the status and
	// seen it holds, which a sign-in sends to the user's sharers' new
	// connections, each of them.
	shownFrame shownFrame

	// shown and profiled are the user's shown object and complete one
	// encoded (shownEncoded, profileEncoded), with what each was made of, which
	// a listing under a read lock checks against the user as it is now
	// before it sends one: replaced, never changed.
	shown    atomic.Pointer[encodedShown]
	profiled atomic.Pointer[encodedProfile]
	// recorded is a remote user's recorded object (from), with the remote
	// it was made of, kept while its name and remote are the user's, so
	// that the messages and other records it writes share one: replaced,
	// never changed.
	recorded atomic.Pointer[recordedFrom]
}

// recordedFrom is a remote user's recorded object, and the remote it
// was made of.
type recordedFrom struct {
	remote apron.Remote
	author roomlog.Author
}

// encodedShown is a user's shown object encoded, for a status and seen.
type encodedShown struct {
	status string
	seen   int64
	user   server.EncodedUser
}

// shownEncoded is shownObject encoded, kept while the status and seen it
// was made of are the user's: for a listing's members
// (server.RoomListMembers).
func (u *userState) shownEncoded() server.EncodedUser {
	status, seen := u.Presence.Status, u.Presence.Seen
	if e := u.shown.Load(); e != nil && e.status == status && e.seen == seen {
		return e.user
	}
	encoded, _ := server.EncodeUser(u.shownObject())
	u.shown.Store(&encodedShown{status, seen, encoded})
	return encoded
}

// encodedProfile is a user's complete object encoded, with what it was
// made of.
type encodedProfile struct {
	name, avatar, status string
	seen                 int64
	roles                []string
	ext                  apron.Ext
	account              bool
	user                 server.EncodedUser
}

// profileEncoded is profile encoded, kept while what it was made of is the
// user's: its name, avatar, shown status and seen, shown roles, ext, and
// whether it is an account's.
func (u *userState) profileEncoded() server.EncodedUser {
	status, seen, account, roles := u.Presence.Status, u.Presence.Seen, u.Account(), u.shownRoles()
	if e := u.profiled.Load(); e != nil && e.name == u.Name && e.avatar == u.Avatar && e.status == status && e.seen == seen &&
		e.account == account && slices.Equal(e.roles, roles) && maps.EqualFunc(e.ext, u.Ext, func(a, b jsontext.Value) bool { return string(a) == string(b) }) {
		return e.user
	}
	encoded, _ := server.EncodeUser(u.profile())
	u.profiled.Store(&encodedProfile{u.Name, u.Avatar, status, seen, slices.Clone(roles), maps.Clone(u.Ext), account, encoded})
	return encoded
}

// shownFrame is a statusFrame rendered for a shown status and seen.
type shownFrame struct {
	status string
	seen   int64
	frame  jsontext.Value
}

// newUserState returns a new user named name.
func newUserState(id, name string) *userState {
	return restoredUser(id, users.New(name, time.Now()))
}

// restoredUser returns the state of a user that is kept as stored. Its
// view is its own scope, as it was applied before it was stored.
func restoredUser(id string, stored users.User) *userState {
	return &userState{
		id:      id,
		User:    stored,
		view:    stored.Scope,
		clients: make(map[*client]struct{}),
		joined:  make(map[string]*roomState),
	}
}

// UserID and Kept make a userState a users.Holder.
func (u *userState) UserID() string    { return u.id }
func (u *userState) Kept() *users.User { return &u.User }

// userDetail is how much of a user a user object carries (§3.3.1).
type userDetail uint8

const (
	// recordedUser is a recorded object, as a logged record carries its
	// user (a message's or reaction's from, a membership's user): user_id
	// and name, and a remote user's remote, which ext:remote sets on every
	// user object of a remote user (recordedExt). Avatars, roles, and other
	// ext travel only in current objects (§3.3, §4.8.6).
	recordedUser userDetail = iota
	// currentUser is a current object as results and listings carry it,
	// which a client keeps whole: user_id, the published fields the user
	// has, its status always, "" too, and an account's roles always, []
	// for none, so that a client that merges it clears a status or a role
	// taken away (§3.3).
	currentUser
	// completeUser is a current object with every profile field the
	// server publishes, each one the user has empty as its empty value:
	// name, avatar, roles, status, and ext, and seen as currentUser has it
	// (§4.5.2). A reader that keeps nothing of the user, such as a
	// webhook's bot (§4.9.4), then tells a field cleared from one the
	// server left out without knowing which fields it publishes.
	completeUser
)

// publishedFields are the fields of a user object that this server
// publishes, but seen, which a complete object carries even when empty.
var publishedFields = []string{"name", "avatar", "roles", "status", "ext"}

// object is u as a user object of the detail: as others see it, with its
// published shown status and its seen when offline, or, with own, as its
// own connections do (you), with its chosen status and never seen.
func (u *userState) object(detail userDetail, own bool) apron.CurrentUser {
	if detail == recordedUser {
		return apron.CurrentUser{User: apron.User{UserID: u.id, Name: u.Name, Ext: u.recordedExt()}}
	}
	status, withSeen := u.Presence.Status, true
	if own {
		status, withSeen = u.Presence.Chosen, false
	}
	object := apron.CurrentUser{User: apron.User{
		UserID: u.id, Name: u.Name, Avatar: u.Avatar, Status: apron.Status(status),
		Roles: slices.Clone(u.shownRoles()), Ext: u.userExt(),
	}}
	if withSeen && status == statusOffline && u.Presence.Seen > 0 {
		object.Seen = apron.LogID(u.Presence.Seen)
	}
	if status == "" {
		object.Cleared = append(object.Cleared, "status")
	}
	if len(object.Roles) == 0 && (u.Account() || detail == completeUser) {
		object.Cleared = append(object.Cleared, "roles")
	}
	if detail == completeUser {
		for _, field := range publishedFields {
			empty := field == "name" && u.Name == "" || field == "avatar" && u.Avatar == "" || field == "ext" && len(object.Ext) == 0
			if empty && !slices.Contains(object.Cleared, field) {
				object.Cleared = append(object.Cleared, field)
			}
		}
	}
	return object
}

// from is u's recorded object, as logged records carry it (recordedUser).
// A remote user's ext, its remote, is shared by every record and message
// that keeps it while it is the same, and is not to be changed.
func (u *userState) from() roomlog.Author {
	if !u.IsRemote() && u.Link == "" {
		return roomlog.Author{UserID: u.id, Name: u.Name}
	}
	remote := u.remote()
	if r := u.recorded.Load(); r != nil && r.remote.Equal(remote) && r.author.Name == u.Name {
		return r.author
	}
	author := roomlog.Author{UserID: u.id, Name: u.Name, Ext: u.recordedExt()}
	u.recorded.Store(&recordedFrom{remote: remote, author: author})
	return author
}

// hasRole reports whether the user holds a server role, which grants it
// what the role permits; a role it is only shown with grants nothing.
func (u *userState) hasRole(role string) bool {
	return slices.Contains(u.roles, role)
}

// shownRoles are the roles u's user objects carry (§3.3.4), labels for
// display: those it holds, and those its tier shows besides (Tier.Shows),
// which say where it stands and grant nothing, as refreshShownLocked last
// took them. Nothing may grant one of those
// (Server.reservedLocked). The caller does not modify them.
func (u *userState) shownRoles() []string {
	if u.displayRoles != nil {
		return u.displayRoles
	}
	return u.roles
}

// normalizeRole is a role as every grant names it: lowercase, without
// spaces around it.
func normalizeRole(role string) string {
	return strings.ToLower(strings.TrimSpace(role))
}

// reservedLocked reports a role nothing may grant, nor a store hold: one
// a tier shows (Tier.Shows), guest under the default tiers. Open refuses Config.Roles and Invite
// InvitationOptions.Roles with one; an identity's proof, such as an
// external Identity's Roles, and a grant stored before the role was
// reserved, grant the others (grantableRoles, grantRolesLocked). role is
// normalized (normalizeRole).
func (s *Server) reservedLocked(role string) bool {
	return slices.Contains(s.access.reserved, role)
}

// checkGrantable refuses a role nothing may grant (reservedLocked), which
// roles name normalized (normalizeRole).
func (s *Server) checkGrantable(roles ...string) error {
	for _, role := range roles {
		if s.reservedLocked(normalizeRole(role)) {
			return fmt.Errorf("%q is a role only the server shows, which nothing grants", normalizeRole(role))
		}
	}
	return nil
}

// grantableRoles are roles normalized (normalizeRoles), without those
// nothing may grant (reservedLocked), as a grant keeps them.
func (s *Server) grantableRoles(roles []string) []string {
	return slices.DeleteFunc(normalizeRoles(roles), s.reservedLocked)
}

// profile is the user's current object for user and users (§3.3), with
// the published shown status, and seen when it is offline (§4.5.2); you
// has the chosen status instead.
func (u *userState) profile() apron.CurrentUser {
	return u.object(currentUser, false)
}

// normalizeName prepares a requested display name with the PRECIS
// Nickname profile (RFC 8266): it maps compatibility characters, folds
// runs of spaces, and trims. Invisible characters, such as controls and
// bidirectional overrides, are dropped first rather than refused, and a
// name that still cannot be a nickname becomes empty. The result is capped
// at maxNameRunes. The server may alter names (§3.3) and `you.name` is the
// answer.
func normalizeName(name string) string {
	name = prepareName(name)
	if utf8.RuneCountInString(name) > maxNameRunes {
		name = strings.TrimSpace(string([]rune(name)[:maxNameRunes]))
	}
	return name
}

// prepareName is normalizeName without the cap.
func prepareName(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Co, unicode.Cs) {
			return -1
		}
		return r
	}, name)
	name, err := precis.Nickname.String(name)
	if err != nil {
		return ""
	}
	return name
}

var avatarDataURL = regexp.MustCompile(`^data:image/(png|jpeg|gif|webp);base64,[A-Za-z0-9+/]+={0,2}$`)

// validAvatar accepts https: URLs and small image data: URLs (§4.8.6).
func validAvatar(value string) bool {
	if strings.HasPrefix(value, "data:") {
		return len(value) <= maxAvatarDataURLBytes && avatarDataURL.MatchString(value)
	}
	return strings.HasPrefix(value, "https://") && len(value) <= 2048 && !strings.ContainsAny(value, " \t\r\n\"'<>")
}

// requestable reports whether a user may request id (accounts.Requestable).
func requestable(id string) bool { return accounts.Requestable(id) }

// assignUserIDLocked honors a requested user_id when it is requestable and
// was never assigned, ignoring case, nor names a room; otherwise it assigns
// the next unused guest_<n> (§3.2, accounts.IDs.Guest).
func (s *Server) assignUserIDLocked(requested string) string {
	return s.ids.Guest(requested, s.roomNamedLocked)
}

// roomNamedLocked reports whether id names a room, ignoring case, so a
// user_id never passes for a room_id to a reader that folds case. Rooms
// created by clients have numeric IDs; only general, and the home rooms of
// tiers (Tier.Home), have letters.
func (s *Server) roomNamedLocked(id string) bool {
	return s.rooms.Get(id) != nil || strings.EqualFold(id, defaultRoomID) ||
		slices.ContainsFunc(s.access.homes, func(home string) bool { return strings.EqualFold(id, home) })
}

// switchUserLocked replies with user as `you`, and the token that resumes
// the sign-in, if any (§3.2, §3.3), then makes user the connection's
// identity. Every
// notification a sign-in causes on its connection follows the result
// (§3.2): the departure of the identity it leaves, the join of a new
// identity to the default room when joinDefault is set, and then what
// follows a sign-in (§4.5). A sign-in signs the connection in as a user it
// was not signed in as: an auth that adds a passkey or address, or that
// signs in again as the same user, is not one, and is sent nothing after
// its result. No room_update is sent for rooms the identity had already
// joined: the client lists them with room_list.
func (s *Server) switchUserLocked(c *client, reply server.Reply[apron.AuthResult], user *userState, token string, signIn, joinDefault bool) {
	you := user.you()
	_ = reply.Send(apron.AuthResult{You: you, Token: token})
	// A connection that got only what signing in needs gets the whole
	// server frame now (§3.1), as does one whose user's view of it differs.
	s.refreshFrameLocked(c, user)
	s.attachLocked(c, user)
	if joinDefault {
		s.joinDefaultRoomLocked(user)
	}
	if signIn && !c.answer {
		s.sendAfterAuthLocked(c)
	}
}

// attachLocked makes user the connection's identity and announces the
// status others see of it and of the identity the connection leaves
// (§4.5). A guest identity left without connections is retired, logging
// its leaves, as when its last connection closes: a sign-in to an existing
// account is announced as the guest's departure, never as a `user` change
// with `old` (§3.3), and the account appears to others through its own
// status, so an invisible one, or one without a status, shows nothing new.
// A guest that becomes a new account does so in place, keeping its user_id
// (a passkey registration or an email addition), so this server has no
// user_id change to announce with `old`.
func (s *Server) attachLocked(c *client, user *userState) {
	s.mustHoldLock()
	previous := c.user
	if previous == user {
		return
	}
	// A webhook answer's connection is signed in, but none of its user's
	// connections (webhook.go): it counts in signedIn, not in online.
	if previous != nil {
		if !c.answer {
			delete(previous.clients, c)
			if len(previous.clients) == 0 {
				s.online--
			}
		}
	} else {
		s.signedIn++
	}
	// Each sign-in decides anew what the connection may do: a call's
	// token's sets its grant after this (authenticateWebhookLocked).
	s.endGrantLocked(c)
	c.grant = nil
	// A pending email proposal was made by the previous identity: it is
	// dropped, so the connection cannot approve it as the next one
	// (§4.11.3).
	if c.proposal != nil {
		s.proposals.Drop(c.proposal)
		c.proposal = nil
	}
	// So is what the schemes kept for it, such as a pending passkey
	// ceremony.
	c.authStates = nil
	c.user = user
	c.conn.SetIdentity(apron.User{UserID: user.id})
	if c.answer {
		// A webhook answer's connection is no connection of the user's: it
		// receives no broadcast, and changes no status (webhook.go).
		return
	}
	if len(user.clients) == 0 {
		s.online++
	}
	user.clients[c] = struct{}{}
	// The previous identity's departure goes first, then the user's own
	// status.
	switch {
	case previous == nil:
	case len(previous.clients) == 0 && !previous.Account():
		s.retireLocked(previous)
	default:
		s.announceStatusLocked(previous)
	}
	s.announceStatusLocked(user)
}

// detachLocked forgets a closed connection, retiring its guest identity.
func (s *Server) detachLocked(c *client) {
	s.mustHoldLock()
	user := c.user
	if user == nil {
		return
	}
	delete(user.clients, c)
	c.user = nil
	s.signedIn--
	if len(user.clients) == 0 && !c.answer {
		s.online--
	}
	c.conn.SignOut()
	s.endGrantLocked(c)
	if c.answer {
		return
	}
	if len(user.clients) == 0 && !user.Account() {
		s.retireLocked(user)
		return
	}
	s.announceStatusLocked(user)
}

// retireLocked removes a guest identity for good. It leaves every room it
// joined, logging each leave as a membership for the remaining members
// (§4.2.2). Its user_id is never reissued, so its records stay consistent
// (§3.3).
func (s *Server) retireLocked(u *userState) {
	s.mustHoldLock()
	u.retired = true
	rooms := slices.SortedFunc(maps.Values(u.joined), func(a, b *roomState) int {
		return cmp.Compare(a.Log().Created(), b.Log().Created())
	})
	// Its registrations go first, so its leaves send it no unread pushes.
	for _, registration := range s.pushes.Of(u.id) {
		s.removePushLocked(registration)
	}
	for _, r := range rooms {
		s.leaveLocked(u, r)
		s.rooms.ForgetRead(r, u.id)
	}
	s.setAvatarEmbedLocked(u, nil)
	s.users.Delete(u.id)
	s.users.Touch(u.id)
	// Its requests kept for deduplication (§1.2) go with it: no retry of
	// them can come, as its user_id is never signed in again.
	s.srv.ForgetUser(u.id)
}

// send queues a frame to every connection of the user.
func (u *userState) send(frames ...any) {
	for c := range u.clients {
		c.enqueueBatch(frames...)
	}
}

// usersConns yields the connections of users, which yields each once.
func usersConns(users iter.Seq[*userState]) iter.Seq[*server.Conn] {
	return func(yield func(*server.Conn) bool) {
		for u := range users {
			for c := range u.clients {
				if !yield(c.conn) {
					return
				}
			}
		}
	}
}

// sharersConnsLocked yields the connections of the other users who share a
// joined room with u, each user's once (membersConns).
func (s *Server) sharersConnsLocked(u *userState) iter.Seq[*server.Conn] {
	return membersConns(slices.Collect(maps.Values(u.joined)), u)
}

// userViews are a user as its two audiences see it (server.UserChange): its
// own connections, which see the chosen status (you), and everyone else,
// who see the shown status (shownView).
type userViews struct{ you, shown apron.User }

// views are u as each audience sees it now, for a change to be told from.
func (u *userState) views() userViews {
	return userViews{you: u.you().User, shown: u.shownView()}
}

// shownView is u as others see it: its profile, with the published shown
// status, and its seen whenever it is known, as a client keeps it. As seen
// changes only when the shown status becomes offline (§4.5.2), the change
// of one view to another carries seen only then, with that status, and
// never clears it: a user object carries seen only with a shown offline.
func (u *userState) shownView() apron.User {
	shown := u.profile().User
	if u.Presence.Seen > 0 {
		shown.Seen = apron.LogID(u.Presence.Seen)
	}
	return shown
}

// notifyProfileLocked tells of a change to u since before, as package
// apron/server does (server.Server.PublishUser): `you` to the user's connections but
// except, whose result carries the user, and `new` to everyone who shares
// a room with them (§3.3.3), each with the fields of their view that
// changed, a cleared one as its empty value (§3.3.1), and only when their
// view changed. The change goes to every sharer, so it publishes the shown
// status, one held back to coalesce included.
func (s *Server) notifyProfileLocked(u *userState, except *client, before userViews) {
	s.publishLocked(u)
	s.publishUserLocked(u, except, before)
	s.profileChangedLocked(u)
}

// profileChangedLocked tells the extensions' OnProfile functions that u's
// profile may have changed, each on a goroutine of its own.
func (s *Server) profileChangedLocked(u *userState) {
	if len(s.profileHooks) == 0 || s.closed {
		return
	}
	id := u.id
	for _, fn := range s.profileHooks {
		s.extensionWork.Go(func() { fn(s.extContext, id) })
	}
}

// rolesChangedLocked follows a change to the roles u holds
// (grantRolesLocked), which took again what it may do (readmitLocked), and
// then joins u to the home room of a new tier (joinHomeLocked).
func (s *Server) rolesChangedLocked(u *userState, except *client, before userViews) {
	home := s.homeIDLocked(u)
	s.readmitLocked(u, except, before)
	s.joinHomeLocked(u, home)
}

// readmitLocked follows a change to the roles of the account u, which
// took again what it may do (grantRolesLocked): it takes the tier the
// access policy gives u with them (Entrant.Account), at once rather than
// at its next sign-in, as lobby mode's waiting account that becomes a
// moderator is a member; and applies what changed (applyAccessLocked): the
// change of its user objects since before goes out, but to except, whose
// result carries it; and without a role that lets it have webhooks, its
// webhooks' call tokens no longer sign in. The caller joins u to the home
// room of a new tier (joinHomeLocked).
func (s *Server) readmitLocked(u *userState, except *client, before userViews) {
	if tier, err := s.signInTierLocked(u); err == nil && tier != "" && s.storeTierLocked(u, tier) {
		s.refreshCapsLocked(u)
		s.refreshShownLocked(u)
	}
	s.applyAccessLocked(u, true, except, before)
}

// publishUserLocked tells of a change to u since before (notifyProfileLocked),
// without publishing its shown status.
func (s *Server) publishUserLocked(u *userState, except *client, before userViews) {
	now := u.views()
	if u.IsRemote() || u.Link != "" {
		// ext:remote: every user object of a remote user carries its
		// remote, a user notification's new too, also when only its name
		// changed. The patch of a change leaves out what did not change,
		// so a change is told as if remote were new.
		if _, changed := now.shown.Patch(before.shown); changed {
			before.shown = before.shown.Clone()
			delete(before.shown.Ext, apron.RemoteExt)
		}
		if _, changed := now.you.Patch(before.you); changed {
			before.you = before.you.Clone()
			delete(before.you.Ext, apron.RemoteExt)
		}
	}
	change := server.UserChange{Before: before.you, After: now.you, ShownBefore: before.shown, ShownAfter: now.shown}
	if except != nil {
		change.Except = except.conn
	}
	// The change goes to the user's connections and its sharers', from the
	// rooms' lists, rather than to every connection the filter of
	// PublishUser would pick from.
	s.srv.PublishUserTo(change, server.Audience{Own: usersConns(func(yield func(*userState) bool) { yield(u) }), Others: s.sharersConnsLocked(u)})
}

// withRemoved clears each removed field of a profile, which sends it as
// its empty value.
func withRemoved(profile apron.CurrentUser, removed []string) apron.CurrentUser {
	for _, field := range removed {
		if !slices.Contains(profile.Cleared, field) {
			profile.Cleared = append(profile.Cleared, field)
		}
	}
	return profile
}

// updateProfile applies a `me` request (§3.3): a given field replaces the
// current value, an omitted one stays, and an empty value ("" or {}) removes
// the field, which the result and notifications carry as that empty value.
// Names are trimmed and capped; avatars must be https: URLs or small image
// data: URLs, or the current avatar unchanged. status is the chosen status
// (§4.5.1), "" for a value the server does not support, and is kept
// across connections and restarts; a change to it counts against the
// user's limit on status changes (admitStatusLocked), beyond which the
// request is retry_after and changes nothing. roles are not settable, and
// like other unknown fields are ignored.
func (s *Server) updateProfile(c *client, p apron.MeParams, reply server.Reply[apron.CurrentUser]) *Error {
	name, hasName := p.Name.Value, p.Name.Set
	avatar, hasAvatar := p.Avatar.Value, p.Avatar.Set
	status, hasStatus := string(p.Status.Value), p.Status.Set
	extWrite, hasExt := clientExt(p.Ext), p.Ext != nil

	s.mu.Lock()
	defer s.unlock()
	u := c.user
	if !c.delegation.changesProfile() {
		// A link acting as a person posts for them, and leaves their
		// profile and status to them.
		return delegateRefusal()
	}
	if hasAvatar && avatar != "" && avatar != u.Avatar && !validAvatar(avatar) {
		if strings.HasPrefix(avatar, "data:") && len(avatar) > maxAvatarDataURLBytes {
			return &Error{Code: CodeTooLarge, Message: fmt.Sprintf("An avatar data: URL is at most %d bytes; upload larger images with /avatar", maxAvatarDataURLBytes)}
		}
		return invalidParams("avatar must be an https: URL or a data:image URL of at most %d bytes; upload larger images with /avatar", maxAvatarDataURLBytes)
	}
	if hasAvatar && avatar != "" && avatar != u.Avatar && !s.permitsLocked(u, CapAvatar) {
		return s.refusedLocked(u, avatarRefusal())
	}
	if hasStatus && !settableStatus(status) {
		status = statusNone
	}
	// ext merges into the kept one (§4.12), and the limit applies to the
	// result.
	ext := u.Ext
	if hasExt {
		ext = mergeExt(u.Ext, extWrite)
		if encodedSize(ext) > maxProfileExtBytes {
			return &Error{Code: CodeTooLarge, Message: fmt.Sprintf("Your profile's ext would be over %d bytes", maxProfileExtBytes)}
		}
	}
	// A status change counts against the user's limit on status changes,
	// as a `status` request does (§4.5), so `me` flipping it in a loop
	// cannot make the server announce it to every sharer without end.
	if hasStatus && status != u.Presence.Chosen {
		if err := admitStatusLocked(u); err != nil {
			return err
		}
	}
	// A change of name, avatar, or ext goes to everyone who shares a room
	// with the user.
	if (hasName && normalizeName(name) != u.Name) || (hasAvatar && avatar != u.Avatar) || (hasExt && !jsonEqual(ext, u.Ext)) {
		if err := admitActionLocked(u); err != nil {
			return err
		}
	}
	before := u.views()
	s.users.Touch(u.id)
	var removed []string
	if hasName {
		u.Name = normalizeName(name)
		if u.Name == "" {
			removed = append(removed, "name")
		}
	}
	if hasAvatar && avatar != u.Avatar {
		s.setAvatarEmbedLocked(u, nil)
		u.Avatar = avatar
	}
	if hasAvatar && avatar == "" {
		removed = append(removed, "avatar")
	}
	u.Ext = ext
	if hasStatus {
		// A change of the chosen status is sent at once, with the profile.
		u.Presence.Chosen = status
		s.publishLocked(u)
	}
	s.notifyProfileLocked(u, c, before)
	// The result is the user's complete object, which Send makes the
	// connection's user too.
	_ = reply.Send(withRemoved(u.you(), removed))
	return nil
}

func jsonEqual(a, b any) bool {
	left, right := encodeJSON(a), encodeJSON(b)
	return left != nil && right != nil && string(left) == string(right)
}

// grantRolesLocked sets the roles an account holds: those Config.Roles
// grants it, by its user_id or an identity, those its identities grant it
// (authn.Proof.Roles), and "bot" for a bot, and reports whether they
// changed. Guests hold no roles, so a granted user_id taken by a guest
// grants nothing until it is an account; assignUserIDLocked never hands out
// a granted user_id that was never used. A role nothing may grant
// (reservedLocked) is not held, as one a store granted before it was
// reserved. What u may do, and the roles its tier shows of it, are taken
// again with them (refreshCapsLocked, refreshShownLocked), and a change of
// those is reported too.
func (s *Server) grantRolesLocked(u *userState) bool {
	var roles []string
	if u.Account() {
		holders := []Principal{UserID(u.id)}
		for scheme, subject := range u.Identities {
			holders = append(holders, principalOf(authn.Identity{Scheme: scheme, Subject: subject}))
		}
		for role, granted := range s.roleHolders {
			if slices.ContainsFunc(granted, func(p Principal) bool { return slices.Contains(holders, p) }) {
				roles = append(roles, role)
			}
		}
		for _, granted := range u.Granted {
			roles = append(roles, granted...)
		}
		// An extension's bot, and a remote user its network marks as one
		// (RemoteUserOptions.Bot), hold the role bot.
		if u.Bot || u.Remote.Bot {
			roles = append(roles, "bot")
		}
		slices.Sort(roles)
		roles = slices.DeleteFunc(slices.Compact(roles), s.reservedLocked)
	}
	if slices.Equal(roles, u.roles) {
		s.refreshCapsLocked(u)
		return s.refreshShownLocked(u)
	}
	u.roles = roles
	s.refreshCapsLocked(u)
	s.refreshShownLocked(u)
	return true
}
