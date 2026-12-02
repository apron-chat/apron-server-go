package aprond

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/internal/authn"
)

// Access. Who may see which rooms, who may do what, and who may come in
// are an AccessPolicy's to decide (Config.Access), on top of what the
// server itself holds to: private rooms (§4.2.4), which only their members
// see, and room scopes (scope.go), which an account sees only the rooms
// of; the allowlist (allowlist.go) and Config.DisableGuests, which keep
// out who they keep out. A policy can only narrow these: it hides more
// rooms, refuses more actions, and admits fewer newcomers. DefaultAccess,
// the policy of a server that names none, narrows nothing, and grants the
// actions of each tier and role (Capability).
//
// A tier is a class of user that only the policy interprets: core stores
// it with the user (users.User.Tier) and never sends it in the protocol,
// where roles are what users see. The policy picks a newcomer's tier when
// it admits it (Admit), in the same change that makes the user, and
// changes it with AccessCore.SetTier.
//
// The server asks the policy holding its lock, often for reading, on
// every check of a room or an action: a policy is quick, and keeps its own
// state safe for concurrent use. The server keeps nothing of its answers
// but what follows from them, such as who is in which room, and a policy
// whose answers change by themselves, such as one that opens a room at
// nine, says so with AccessCore.Changed, which applies the change. Under
// DefaultAccess the server asks nothing of rooms (accessState.plain), so
// that every check costs what it did before policies.
//
// Who a room's records reach is still the server's: its members, each of
// whom sees it, as the policy decides user by user, and, for push, the
// users of its private rooms (§4.9.2), each checked again. So a policy
// never lists who may see a room. Only a reply or a move across rooms,
// which must not show a room to who cannot see it, asks about every user
// (revealsLocked).

// AccessPolicy decides who may see which rooms, who may do what in them,
// and who may come in (Config.Access). Its methods run holding the
// server's lock, perhaps for reading, beside others: each is quick, safe
// for concurrent use, changes nothing of the server's, and calls no
// method of a Host, a Server, an AccessCore, or anything else that takes
// the lock. The users and rooms it is asked about are valid only during
// the call. A policy that embeds DefaultAccess, and overrides some of its
// methods, keeps the others' answers.
type AccessPolicy interface {
	// Visible reports whether u may see r: its record, members, and
	// history, and to post, react, and type in it. The server asks only
	// about a room it would show u itself, one in u's scope (SetScope) of
	// whose private rooms on the way up u is a member (§4.2.4) or is
	// being made one, by a join or an add; u is zero for someone who has
	// not signed in (Host.Public). A room that u may not see is answered
	// like an unknown room (§1.1), and u leaves it once the policy says
	// so with AccessCore.Changed. Every check of a room asks it: requests,
	// deliveries of a thread's record, unread counts and push (§4.9), live
	// text, Host.Visible, and whether a reply or a move across rooms would
	// show a room to someone who cannot see it, which the server denies,
	// and which keeps a move's prev_room_id out (§4.3.1). A thread may be
	// visible where its room is not, as with a scope that lists the thread
	// alone.
	Visible(u AccessUser, r AccessRoom) bool
	// May reports whether u may do c, in r, or, for a zero r, on the
	// server (Capability). The server asks it after its own checks, such
	// as that u sees r.
	May(u AccessUser, c Capability, r AccessRoom) bool
	// Admit decides whether a newcomer may come in, as a guest or with a
	// new account, after the server's own checks (Config.DisableGuests,
	// the allowlist), and with which tier, "" for the policy's default
	// (DefaultAccess.Tier), which the server stores with the user in the
	// change that makes it. An error refuses it, with its text, or as an
	// *Error says. The server also asks it about newcomers that are not
	// there, to tell clients what it offers (Newcomer.Guest), so it
	// changes nothing.
	Admit(n Newcomer) (tier string, err error)
	// Bind hands the policy the server's handle on it, once, as Open
	// starts the server, before it restores its state. A policy whose
	// answers change by themselves keeps it, and calls its Changed.
	Bind(core *AccessCore)
}

// Arriver is an AccessPolicy that is told of each newcomer it admitted
// (AccessPolicy.Admit) once it is in: a new guest, or a new account, a
// guest's sign-up's included. Arrived runs once for each, on a goroutine
// of its own, as extension work that Shutdown waits for, with a context
// that Shutdown cancels, after the change that made the user is stored and
// outside the server's lock: unlike the policy's other methods, it may use
// a Host and the AccessCore, such as to make a room for the newcomer with
// a bot, Host.Join it there, and AccessCore.SetTier it so that it sees the
// room. It is not called for a bot or a remote user, which no policy
// admits. The newcomer may have signed in, and been sent what it sees,
// before it runs.
type Arriver interface {
	Arrived(ctx context.Context, u User)
}

// The optional parts of a policy: an AccessPolicy that has one of these
// methods decides more than AccessPolicy does. Each runs as the policy's
// other methods do, holding the server's lock, and is asked only of a
// policy other than DefaultAccess.

// Homer is an AccessPolicy that gives a user a room of its own to start
// in. Home is the room_id of u's home room, "" for the server's default
// room (general), and so is a room that does not exist: the room a new
// user joins (§3.2), that a request without room_id addresses (§3.5.1),
// that ext:command_list asks about first, and whose description is the
// server frame's when no other is set (§3.1); u is zero for someone who
// has not signed in. When SetTier, or a guest's sign-up, changes a user's
// home room to one it sees and is not in, it joins it, and room_list
// lists in full for a latest_log_id from before the join (§4.2.1).
type Homer interface {
	Home(u AccessUser) string
}

// RoleShower is an AccessPolicy that shows roles of its own beside the
// roles users hold (§3.3.4): labels, such as of a user's tier, that grant
// nothing. ShowsRoles are all the roles it may show, which nothing may
// grant: Open refuses Config.Roles with one, Server.Invite an invitation,
// and an identity's proof grants the others. ShownRoles are those it
// shows of u. The server takes them again when what they may depend on
// changes: u's tier (AccessCore.SetTier), its roles, and
// AccessCore.Changed; and tells of a change as of any change of u
// (§3.3.3).
type RoleShower interface {
	ShowsRoles() []string
	ShownRoles(u AccessUser) []string
}

// Refuser is an AccessPolicy that says why it refuses (AccessPolicy.May):
// Refusal is the error the server replies with when the policy refused u
// c in r, denied unless it is an *Error, or nil for the server's own.
type Refuser interface {
	Refusal(u AccessUser, c Capability, r AccessRoom) error
}

// Mover is an AccessPolicy that decides moves across rooms (§4.3.1)
// beyond the server's checks, which come first: MayMove returns why u may
// not move a message from one room to another, denied unless it is an
// *Error, or nil to let it.
type Mover interface {
	MayMove(u AccessUser, from, to AccessRoom) error
}

// SignInGate is an AccessPolicy that decides each sign-in to an account
// that exists (§3.2), after the server's own checks (the allowlist): every
// scheme's, a session's, device's, or service token's resume, a webhook's
// call token (§4.9.4), and whether email sign-in mails a code to its
// address. SignIn returns the tier the account signs in with, u.Tier() to
// keep its own, which the server stores as SetTier does, or why it may
// not sign in, denied unless it is an *Error. The server also asks it as
// it starts, and signs out the accounts it refuses then, as when the
// policy changed while the server was down; and as Allowlist.Allow names
// someone new, taking a tier it returns then.
type SignInGate interface {
	SignIn(u AccessUser) (tier string, err error)
}

// Capability is an action that a policy grants (AccessPolicy.May), such as
// CapCreateRoom. DefaultAccess grants each by the user's tier and roles.
// A policy may name others of its own.
type Capability string

// The capabilities the server asks a policy about. Those of a room are
// asked with the room, after the server checked that the user sees it.
const (
	// CapWrite is posting, editing, moving, and deleting one's messages
	// (§3.5, §4.3.1, §4.4), reacting (§4.7), and live text (/embed-*) in
	// the room.
	CapWrite Capability = "write"
	// CapCreateRoom is making a top-level room with room_set (§4.2.4).
	CapCreateRoom Capability = "create_room"
	// CapCreateThread is making a thread of the room with room_set.
	CapCreateThread Capability = "create_thread"
	// CapEditRoom is changing the room's record with room_set.
	CapEditRoom Capability = "edit_room"
	// CapAddMembers is adding someone else to the room, with room_join's
	// user_id (§4.2.2).
	CapAddMembers Capability = "add_members"
	// CapRemoveMembers is removing someone else from the room, with
	// room_leave's user_id or /kick, which the room's creator may too.
	CapRemoveMembers Capability = "remove_members"
	// CapAvatar is setting one's avatar, with `me` (§3.3) or /avatar.
	CapAvatar Capability = "avatar"
	// CapPush is registering for webpush (§4.9).
	CapPush Capability = "push"
	// CapWebhooks is having webhooks (§4.9.4), which only an account may.
	CapWebhooks Capability = "webhooks"
	// CapManageWebhooks is seeing and changing other accounts' webhooks
	// with /webhook.
	CapManageWebhooks Capability = "manage_webhooks"
	// CapEmoji is adding custom emoji (ext:emoji), and replacing one's
	// own, with /emoji add.
	CapEmoji Capability = "emoji"
	// CapManageEmoji is replacing and removing anyone's custom emoji.
	CapManageEmoji Capability = "manage_emoji"
	// CapServerProfile is seeing and setting the server's title,
	// description, and avatar with /server (§3.1).
	CapServerProfile Capability = "server_profile"
)

// The tiers DefaultAccess gives a user that has none stored.
const (
	// TierGuest is a guest's (§3.2).
	TierGuest = "guest"
	// TierMember is an account's.
	TierMember = "member"
)

// defaultTiers and defaultRoles are DefaultTiers and DefaultRoles, shared
// by every DefaultAccess that leaves its own nil: nothing changes them.
var (
	defaultTiers = map[string][]Capability{
		TierGuest:  everyoneMay,
		TierMember: everyoneMay,
	}
	defaultRoles = map[string][]Capability{
		RoleAdmin:     {CapRemoveMembers, CapServerProfile, CapManageEmoji, CapManageWebhooks},
		RoleModerator: {CapRemoveMembers},
		RoleBot:       {CapWebhooks},
	}
	everyoneMay = []Capability{CapWrite, CapCreateRoom, CapCreateThread, CapEditRoom, CapAddMembers, CapAvatar, CapPush, CapEmoji}
)

// DefaultTiers returns the capabilities of each tier that DefaultAccess
// grants by default: a guest and a member may each write, make rooms and
// threads, edit rooms, add others to them, set an avatar, register for
// push, and add custom emoji. It is a new map each time, for a policy to
// change, or to add its own tiers to.
func DefaultTiers() map[string][]Capability { return cloneCapabilities(defaultTiers) }

// DefaultRoles returns the capabilities that each role adds to a user's
// tier's by default (§3.3.4): RoleAdmin may remove people from any room,
// set the server's profile, replace and remove any custom emoji, and see
// and change any account's webhooks; RoleModerator may remove people from
// any room; and RoleBot may have webhooks. It is a new map each time.
func DefaultRoles() map[string][]Capability { return cloneCapabilities(defaultRoles) }

func cloneCapabilities(m map[string][]Capability) map[string][]Capability {
	clone := make(map[string][]Capability, len(m))
	for name, capabilities := range m {
		clone[name] = slices.Clone(capabilities)
	}
	return clone
}

// DefaultAccess is the access policy of a server whose Config.Access is
// nil: everyone sees every room the server shows them, private rooms and
// scopes as they go; every newcomer that the server's own checks admit
// comes in, with no tier stored; and a user may do what its tier and
// roles grant. A policy may embed it, and override some of its methods.
type DefaultAccess struct {
	// Tiers are the capabilities of each tier, DefaultTiers when nil. A
	// tier stored with a user that it does not list, such as one another
	// policy stored before the server changed policies, is read as none
	// (Tier).
	Tiers map[string][]Capability
	// Roles are the capabilities each role adds to its holders' tier's,
	// DefaultRoles when nil.
	Roles map[string][]Capability
}

// Visible lets every user see every room the server shows it.
func (DefaultAccess) Visible(AccessUser, AccessRoom) bool { return true }

// May grants u what its tier (Tier) and its roles do, in any room.
func (d DefaultAccess) May(u AccessUser, c Capability, _ AccessRoom) bool {
	roles := d.Roles
	if slices.Contains(d.tiers()[d.Tier(u)], c) {
		return true
	}
	if u.u == nil || len(u.u.roles) == 0 {
		return false
	}
	if roles == nil {
		roles = defaultRoles
	}
	for _, role := range u.u.roles {
		if slices.Contains(roles[role], c) {
			return true
		}
	}
	return false
}

// tiers is Tiers, or DefaultTiers when nil.
func (d DefaultAccess) tiers() map[string][]Capability {
	if d.Tiers == nil {
		return defaultTiers
	}
	return d.Tiers
}

// Admit lets in every newcomer the server's own checks admit, with no tier
// stored.
func (DefaultAccess) Admit(Newcomer) (string, error) { return "", nil }

// Bind keeps nothing: DefaultAccess's answers change only with the users'.
func (DefaultAccess) Bind(*AccessCore) {}

// Tier is u's tier as DefaultAccess reads it: the one stored with u, if
// Tiers lists it, else TierGuest for a guest, or someone who has not
// signed in, and TierMember for an account. So a server that drops a
// policy, such as one whose tiers held some users back, lets them do what
// everyone does, and keeps their tiers for when it takes the policy back.
func (d DefaultAccess) Tier(u AccessUser) string {
	if tier := u.Tier(); tier != "" {
		if _, listed := d.tiers()[tier]; listed {
			return tier
		}
	}
	if u.Account() {
		return TierMember
	}
	return TierGuest
}

// AccessUser is a user as an AccessPolicy sees it, during the call that it
// is passed to. The zero AccessUser is someone who has not signed in.
type AccessUser struct {
	u *userState
	s *Server
}

// SignedIn reports a user, false for someone who has not signed in.
func (u AccessUser) SignedIn() bool { return u.u != nil }

// ID is the user's user_id.
func (u AccessUser) ID() string {
	if u.u == nil {
		return ""
	}
	return u.u.id
}

// Account is false for a guest.
func (u AccessUser) Account() bool { return u.u != nil && u.u.Account() }

// Owner is the ID of the principal that manages the user, as User.Owner
// says, "" for a person or a guest.
func (u AccessUser) Owner() string {
	if u.u == nil {
		return ""
	}
	return u.u.Owner
}

// Tier is the tier stored with the user, "" for none.
func (u AccessUser) Tier() string {
	if u.u == nil {
		return ""
	}
	return u.u.Tier
}

// HasRole reports whether the user holds role, which grants it what the
// role permits (User.Roles).
func (u AccessUser) HasRole(role string) bool { return u.u != nil && u.u.hasRole(role) }

// Roles are the roles the user holds, sorted. The caller does not modify
// them.
func (u AccessUser) Roles() []string {
	if u.u == nil {
		return nil
	}
	return u.u.roles
}

// Named reports an account the operator names, by its user_id or an
// identity: on an extension's allowlist (Registrar.RestrictSignIn), or
// granted a role by Config.Roles.
func (u AccessUser) Named() bool {
	return u.u != nil && u.s != nil && u.u.Account() && u.s.vouchedLocked(u.u)
}

// Joined reports whether the user has joined the room roomID.
func (u AccessUser) Joined(roomID string) bool {
	return u.u != nil && u.u.joined[roomID] != nil
}

// User is a copy of the user as extensions see it, which the policy may
// keep.
func (u AccessUser) User() User { return userViewOf(u.u) }

// AccessRoom is a room as an AccessPolicy sees it, during the call that it
// is passed to. The zero AccessRoom is no room, as May takes for an action
// on the server.
type AccessRoom struct{ r *roomState }

// Valid reports a room, false for the zero AccessRoom.
func (r AccessRoom) Valid() bool { return r.r != nil }

// ID is the room's room_id.
func (r AccessRoom) ID() string {
	if r.r == nil {
		return ""
	}
	return r.r.ID()
}

// Parent is the room that r is a thread of, zero for a top-level room.
func (r AccessRoom) Parent() AccessRoom {
	if r.r == nil {
		return AccessRoom{}
	}
	return AccessRoom{r.r.Parent()}
}

// Private reports a private room (§4.2.4); its threads are private too
// when they were made so.
func (r AccessRoom) Private() bool { return r.r != nil && r.r.Private() }

// Member reports whether the user userID has joined the room.
func (r AccessRoom) Member(userID string) bool { return r.r != nil && r.r.Member(userID) != nil }

// Creator is the user_id of the user who made the room, "" for one the
// server made.
func (r AccessRoom) Creator() string {
	if r.r == nil {
		return ""
	}
	return r.r.Creator()
}

// Room is a copy of the room as extensions see it, which the policy may
// keep.
func (r AccessRoom) Room() Room { return roomViewOf(r.r) }

// Newcomer is someone coming in whom the server has no user for yet
// (AccessPolicy.Admit): a guest, or someone signing up for an account.
type Newcomer struct {
	// Guest reports a guest (§3.2). The server asks about one that is not
	// there to say whether it offers guests (the server frame's auth).
	Guest bool
	// Scheme is the sign-in scheme whose identity makes the account, such
	// as "webauthn", "email", or "external", and Identity that identity;
	// both empty for a guest. The server asks about a Scheme of
	// "webauthn" with no Identity to say whether anyone may sign up with
	// a passkey of their own (the server frame's signup), and passes the
	// refusal's text to the passkey page.
	Scheme   string
	Identity Principal
	// Invited reports an invitation's admission (Server.Invite), which
	// lets in whom the server's own checks do not.
	Invited bool
	// Named reports an identity the operator names: on the allowlist
	// (Registrar.RestrictSignIn), or granted a role by Config.Roles.
	Named bool
	// From is the guest whose sign-up makes the account, which becomes a
	// separate account (§3.2.2), zero for none.
	From AccessUser
}

// AccessCore is the server's handle on its access policy (AccessPolicy.Bind),
// through which the policy changes what it decides.
type AccessCore struct{ s *Server }

// Changed applies a change of what the policy decides for the users
// userIDs, or, with none, for everyone, once its answers give it: a user
// leaves the rooms and threads it no longer sees, which ends its
// writes into them, and gets room_update left; room_list lists in full for
// a latest_log_id from before (§4.2.1); its connections get room_update
// updated with the threads of its rooms that it sees, which they may know
// already; its unread count is taken again (§4.9); the roles the policy
// shows of it are taken again (RoleShower), and a change of them told
// (§3.3.3); its webhooks stop calling if it may no longer have them; and
// every connection gets a new server frame if what it offers changed, such
// as guests (§3.1), as OfferChanged sends it. An ID of no user is skipped.
//
// It takes the server's lock, so it may be called from any goroutine, such
// as a policy's timer, or an extension's command or Host.Go, but never
// from an AccessPolicy method, which runs holding the lock, or while
// holding anything that such a method waits for. It returns once the
// change is applied; the store has it by the next Sync.
func (a *AccessCore) Changed(userIDs ...string) {
	s := a.s
	s.mu.Lock()
	defer s.unlock()
	if len(userIDs) == 0 {
		userIDs = s.users.IDs()
	}
	for _, id := range userIDs {
		if u := s.users.Get(id); u != nil {
			before := u.views()
			if s.refreshShownLocked(u) {
				s.notifyProfileLocked(u, nil, before)
			}
			s.accessChangedLocked(u, nil)
		}
	}
	s.offerChangedLocked()
}

// OfferChanged applies a change of what the policy offers newcomers, who
// have not signed in, alone: whether it admits a guest, and an account
// that someone signs up for (AccessPolicy.Admit). Every connection gets a
// new server frame if that changed (§3.1), and the server frame of a
// connection that signs in follows. It takes the server's lock, as
// Changed does.
func (a *AccessCore) OfferChanged() {
	s := a.s
	s.mu.Lock()
	defer s.unlock()
	s.offerChangedLocked()
}

// offerChangedLocked sends every connection a new server frame if what
// the frames offer newcomers changed (offeredLocked).
func (s *Server) offerChangedLocked() {
	if offered := s.offeredLocked(); offered != s.access.offered {
		s.access.offered = offered
		s.announceFramesLocked(everyView)
	}
}

// SetTier stores a user's tier, "" for none, which the policy reads as
// its default, and applies what changes with it, as Changed does, but
// announcing only the threads that the user sees now and did not before;
// a home room that changes with it it joins (Homer). It returns once the
// tier is stored. A guest's tier lasts as long as the guest. It takes the
// server's lock, as Changed does.
func (a *AccessCore) SetTier(ctx context.Context, userID, tier string) error {
	s := a.s
	s.mu.Lock()
	u := s.users.Get(userID)
	if u == nil {
		s.unlock()
		return errors.New("apron: no such user")
	}
	s.setTierLocked(u, tier)
	f := s.newFenceLocked()
	s.unlock()
	return f.Wait(ctx)
}

// Users calls fn with each user the server has, guests and bots included,
// holding the server's lock for reading: fn is as quick as a policy's
// methods, and calls nothing that takes the lock, as they may not
// (AccessPolicy). A policy that acts on some users, such as at start,
// notes which, and acts once Users returns.
func (a *AccessCore) Users(fn func(u AccessUser)) {
	s := a.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, u := range s.users.All() {
		fn(AccessUser{u, s})
	}
}

// setTierLocked stores u's tier, and applies what changes with it
// (AccessCore.SetTier): the roles the policy shows of u, told as any
// change of u; what u sees, telling it of the threads it sees now; and its
// home room, which it joins when that changed to one it sees and is not
// in, after which room_list lists in full (joinHomeLocked).
func (s *Server) setTierLocked(u *userState, tier string) {
	if u.Tier == tier {
		return
	}
	before, saw, home := u.views(), s.seenThreadsLocked(u), s.homeIDLocked(u)
	u.Tier = tier
	if s.refreshShownLocked(u) {
		s.notifyProfileLocked(u, nil, before)
	}
	s.accessChangedLocked(u, saw)
	s.joinHomeLocked(u, home)
}

// refreshShownLocked takes again the roles the access policy shows of u
// besides those it holds (RoleShower), and reports whether its user
// objects change with them (shownRoles); never under a policy that shows
// none, as DefaultAccess.
func (s *Server) refreshShownLocked(u *userState) bool {
	if s.access.shower == nil {
		return false
	}
	before := u.shownRoles()
	var display []string
	if shown := s.access.shower.ShownRoles(AccessUser{u, s}); len(shown) > 0 {
		display = slices.Clone(u.roles)
		for _, role := range normalizeRoles(shown) {
			if s.reservedLocked(role) && !slices.Contains(display, role) {
				display = append(display, role)
			}
		}
		slices.Sort(display)
	}
	u.displayRoles = display
	return !slices.Equal(before, u.shownRoles())
}

// homeIDLocked is the room_id the access policy names as u's home room
// (Homer), "" for general; u is nil for someone who has not signed in.
func (s *Server) homeIDLocked(u *userState) string {
	if s.access.homer == nil {
		return ""
	}
	if u == nil {
		return s.access.homer.Home(AccessUser{})
	}
	return s.access.homer.Home(AccessUser{u, s})
}

// homeLocked is u's home room (Homer), where it starts, and what requests
// without room_id address: the server's default room unless the access
// policy names another that exists. u is nil for someone who has not
// signed in.
func (s *Server) homeLocked(u *userState) *roomState {
	if id := s.homeIDLocked(u); id != "" {
		if r := s.rooms.Get(id); r != nil {
			return r
		}
	}
	return s.rooms.Get(defaultRoomID)
}

// defaultRoomFor is the room_id a request of c's addresses without one
// (§3.5.1): its user's home room (homeLocked). The caller does not hold
// s.mu.
func (s *Server) defaultRoomFor(c *client) string {
	if s.access.homer == nil {
		return defaultRoomID
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if r := s.homeLocked(c.user); r != nil {
		return r.ID()
	}
	return defaultRoomID
}

// joinHomeLocked joins u to its home room when the policy's name for it
// is no longer before, as a tier changed it (setTierLocked) or a guest's
// sign-up did: when it sees the room and is not in it, it joins, and a
// room_list with a latest_log_id from before then, its join included,
// lists in full, with the top-level rooms it sees now (§4.2.1).
func (s *Server) joinHomeLocked(u *userState, before string) {
	if s.homeIDLocked(u) == before {
		return
	}
	r := s.homeLocked(u)
	if r == nil || u.joined[r.ID()] != nil || !s.visibleLocked(u, r) {
		return
	}
	s.joinLocked(u, r)
	u.ViewChanged = s.log.LastIssued()
	s.users.Touch(u.id)
}

// refusedLocked is the error that refuses u c in r: the access policy's
// own (Refuser), else fallback.
func (s *Server) refusedLocked(u *userState, c Capability, r *roomState, fallback *Error) *Error {
	if s.access.refuser != nil {
		if err := s.access.refuser.Refusal(AccessUser{u, s}, c, AccessRoom{r}); err != nil {
			return asError(err, CodeDenied)
		}
	}
	return fallback
}

// moveRefusalLocked is why the access policy does not let u move a
// message from one room to another (Mover), nil when it does.
func (s *Server) moveRefusalLocked(u *userState, from, to *roomState) *Error {
	if s.access.mover == nil {
		return nil
	}
	if err := s.access.mover.MayMove(AccessUser{u, s}, AccessRoom{from}, AccessRoom{to}); err != nil {
		return asError(err, CodeDenied)
	}
	return nil
}

// accessState is the server's access policy (Config.Access).
type accessState struct {
	policy AccessPolicy
	// plain is set when the policy is DefaultAccess, which is def: its
	// Visible and Reveals narrow nothing, so the server skips asking them,
	// and asks May without going through the interface.
	plain bool
	def   DefaultAccess
	// The policy's optional parts, nil for those it does not have, and for
	// DefaultAccess, which has none; reserved are the roles shower shows,
	// normalized (normalizeRole), which nothing may grant.
	homer    Homer
	shower   RoleShower
	refuser  Refuser
	mover    Mover
	gate     SignInGate
	reserved []string
	// offered is what the server frames offer newcomers as of the last
	// frames sent to every connection (offeredLocked), from when the
	// server opened or the policy last changed it (AccessCore.Changed).
	offered offered
}

// offered is what the server frame offers whoever has not signed in, as
// the access policy decides it: guests (§3.2), and sign-up.
type offered struct {
	guests bool
	signUp authn.SignUp
	// signup lists the schemes that make an account (serverParams).
	signup string
}

// offeredLocked is what the server frames offer newcomers now.
func (s *Server) offeredLocked() offered {
	return offered{guests: s.guestsAllowedLocked(), signUp: s.signUpLocked(), signup: strings.Join(s.signupSchemesLocked(s.authSchemesLocked()), " ")}
}

// setAccess takes the server's policy, DefaultAccess for nil, and binds it.
func (s *Server) setAccess(policy AccessPolicy) {
	switch p := policy.(type) {
	case nil:
		s.access = accessState{policy: DefaultAccess{}, plain: true}
	case DefaultAccess:
		s.access = accessState{policy: p, plain: true, def: p}
	case *DefaultAccess:
		s.access = accessState{policy: p, plain: true, def: *p}
	default:
		s.access = accessState{policy: p}
		s.rooms.Reveals = s.revealsLocked
		s.access.homer, _ = p.(Homer)
		s.access.refuser, _ = p.(Refuser)
		s.access.mover, _ = p.(Mover)
		s.access.gate, _ = p.(SignInGate)
		if shower, ok := p.(RoleShower); ok {
			s.access.shower = shower
			s.access.reserved = normalizeRoles(shower.ShowsRoles())
		}
	}
	s.access.policy.Bind(&AccessCore{s: s})
}

// policyShowsLocked reports whether the policy lets u, nil for someone who
// has not signed in, see r, beside the server's own checks of who may
// (visibleLocked).
func (s *Server) policyShowsLocked(u *userState, r *roomState) bool {
	return s.access.plain || s.access.policy.Visible(AccessUser{u, s}, AccessRoom{r})
}

// visibleLocked reports whether u may see r: the server shows it to u
// (rooms.Room.VisibleTo: its scope and the private rooms on the way up),
// and so does the policy.
func (s *Server) visibleLocked(u *userState, r *roomState) bool {
	return r.VisibleTo(u) && s.policyShowsLocked(u, r)
}

// hiddenFromLocked is what a room listing leaves out of u's unjoined rooms
// beside what rooms.Room.VisibleTo does (rooms.Listing.Hidden): the rooms
// the policy hides from u; nil for DefaultAccess, which hides none.
func (s *Server) hiddenFromLocked(u *userState) func(id string) bool {
	if s.access.plain {
		return nil
	}
	return func(id string) bool { return !s.policyShowsLocked(u, s.rooms.Get(id)) }
}

// inViewLocked reports whether r is in what u may see as a room it joins
// or is added to: its scope, and the policy's, with the private rooms on
// the way up left to the caller.
func (s *Server) inViewLocked(u *userState, r *roomState) bool {
	return r.InScope(u.MemberScope()) && s.policyShowsLocked(u, r)
}

// revealsLocked reports whether a record in r that names to, such as a
// reply in r to a message in to, or a move between them, whose snapshot
// both rooms log (§4.3.1), would reach someone who cannot see to: a
// private room's outsiders (rooms.Room.RevealsTo), or, under a policy
// other than DefaultAccess, a user who sees r but not to, or, when r is
// public (Host.Public), someone who has not signed in. The policy decides
// user by user (AccessPolicy.Visible), so this asks it of every user: it
// runs only for a reply or a move across rooms.
func (s *Server) revealsLocked(r, to *roomState) bool {
	if r.RevealsTo(to) {
		return true
	}
	if s.access.plain || r == to {
		return false
	}
	if !restricted(r) && s.policyShowsLocked(nil, r) && !s.policyShowsLocked(nil, to) {
		return true
	}
	for _, u := range s.users.All() {
		if s.visibleLocked(u, r) && !s.visibleLocked(u, to) {
			return true
		}
	}
	return false
}

// restricted reports a room that only some users see as private rooms go:
// a private room, or a thread of one (§4.2.4).
func restricted(r *roomState) bool {
	for room := r; room != nil; room = room.Parent() {
		if room.Private() {
			return true
		}
	}
	return false
}

// permitsLocked reports whether the policy lets u do c, in r, or, for a
// nil r, on the server (AccessPolicy.May).
func (s *Server) permitsLocked(u *userState, c Capability, r *roomState) bool {
	if s.access.plain {
		return s.access.def.May(AccessUser{u, s}, c, AccessRoom{r})
	}
	return s.access.policy.May(AccessUser{u, s}, c, AccessRoom{r})
}

// admitNewcomerLocked asks the policy whether a newcomer may come in, after the
// server's own checks, and with which tier (AccessPolicy.Admit); its
// refusal is an *Error of code, unless it is one already.
func (s *Server) admitNewcomerLocked(n Newcomer, code int) (string, *Error) {
	tier, err := s.access.policy.Admit(n)
	if err == nil {
		return tier, nil
	}
	return "", asError(err, code)
}

// asError is a policy's refusal as the server replies with it: as it is
// if it is an *Error, else with code and its text.
func asError(err error, code int) *Error {
	if e, ok := errors.AsType[*Error](err); ok {
		return e
	}
	return &Error{Code: code, Message: err.Error()}
}

// newcomerLocked is a newcomer of an identity a scheme proved, from a
// guest's sign-up when from is not nil, as the policy sees it.
func (s *Server) newcomerLocked(id authn.Identity, from *userState) Newcomer {
	n := Newcomer{Scheme: id.Scheme, Identity: principalOf(id), Named: s.namedLocked(id), From: AccessUser{from, s}}
	if id == (authn.Identity{}) {
		n.Identity = Principal{}
	}
	return n
}

// vouchedLocked reports whether the operator names an account, by its
// user_id or an identity: on the allowlist, or granted a role by
// Config.Roles (AccessUser.Named).
func (s *Server) vouchedLocked(u *userState) bool {
	if s.allowlist != nil && s.listedLocked(u) {
		return true
	}
	holders := []Principal{UserID(u.id)}
	for scheme, subject := range u.Identities {
		holders = append(holders, principalOf(authn.Identity{Scheme: scheme, Subject: subject}))
	}
	for _, granted := range s.roleHolders {
		if slices.ContainsFunc(granted, func(p Principal) bool { return slices.Contains(holders, p) }) {
			return true
		}
	}
	return false
}

// namedLocked reports whether the operator names an identity: on the
// allowlist, or granted a role by Config.Roles.
func (s *Server) namedLocked(id authn.Identity) bool {
	if id == (authn.Identity{}) {
		return false
	}
	p := principalOf(id)
	if s.allowlist != nil && s.allowlist.principals[p] {
		return true
	}
	for _, holders := range s.roleHolders {
		if slices.Contains(holders, p) {
			return true
		}
	}
	return false
}

// seenThreadsLocked lists the threads of the rooms u is in that it sees,
// for accessChangedLocked to tell the ones it sees after a change; nil when
// the policy is DefaultAccess, under which no change of what it decides by
// changes what u sees.
func (s *Server) seenThreadsLocked(u *userState) map[*roomState]bool {
	if s.access.plain {
		return nil
	}
	seen := make(map[*roomState]bool)
	for _, r := range u.joined {
		for _, thread := range r.Children() {
			if s.visibleLocked(u, thread) {
				seen[thread] = true
			}
		}
	}
	return seen
}

// accessChangedLocked applies a change of what the policy decides for u
// (AccessCore.Changed, SetTier, a change of its roles): it leaves the rooms
// it no longer sees, and is shown the threads of its rooms that it sees,
// those not in saw, or every one when saw is nil (seeAgainLocked); and its
// webhooks stop calling when it may no longer have them. The policy may
// decide by anything that changes, so it never knows that nothing did.
func (s *Server) accessChangedLocked(u *userState, saw map[*roomState]bool) {
	s.users.Touch(u.id)
	shown := func(thread *roomState) bool { return saw == nil || !saw[thread] }
	if s.access.plain && saw == nil {
		// DefaultAccess's Visible changes for nobody, so neither does what u
		// sees: only what it may do (May).
		shown = func(*roomState) bool { return false }
	}
	s.seeAgainLocked(u, shown)
	s.webhookRolesChangedLocked(u)
}

// arrivedLocked tells an Arriver policy of a newcomer it admitted, once
// the change that made it is stored (Arriver.Arrived).
func (s *Server) arrivedLocked(u *userState) {
	arriver, ok := s.access.policy.(Arriver)
	if !ok || s.closed {
		return
	}
	f, user, ctx := s.newFenceLocked(), userViewOf(u), s.extContext
	s.extensionWork.Go(func() {
		if f.Wait(ctx) == nil {
			arriver.Arrived(ctx, user)
		}
	})
}

// writeRefusal refuses a write in r to a user the policy does not let write
// there (CapWrite).
func writeRefusal(r *roomState) *Error {
	return Denied(fmt.Sprintf("You may not write in %s", r.Title()))
}

// avatarRefusal refuses an avatar to a user the policy does not let set
// one (CapAvatar).
func avatarRefusal() *Error {
	return Denied("You may not set an avatar on this server")
}

// roomViewOf is r as extensions see it (Room).
func roomViewOf(r *roomState) Room {
	if r == nil {
		return Room{}
	}
	room := Room{ID: r.ID(), Title: r.Title(), Restricted: restricted(r), MemberCount: r.MemberCount()}
	if r.Parent() != nil {
		room.ParentID = r.Parent().ID()
	}
	return room
}

// Join joins the user to a room it sees, as its own room_join would
// (§4.2.2): the room's members, the user's connections included, receive
// the logged membership, and its connections room_update joined. A room
// the user does not see, a private one it is not in included, is an
// error, and so is one another user removed a remote user from
// (ext:remote); joining a room the user is in changes nothing. It returns
// once the membership is stored.
func (h *Host) Join(ctx context.Context, userID, roomID string) error {
	s := h.s
	s.mu.Lock()
	u := s.users.Get(userID)
	if u == nil {
		s.unlock()
		return errors.New("apron: no such user")
	}
	r := s.visibleRoomLocked(u, roomID)
	if r == nil {
		s.unlock()
		return invalidParams("Unknown room %q", roomID)
	}
	if _, removed := u.Removed[r.ID()]; removed {
		s.unlock()
		return removedError(r.ID())
	}
	s.joinLocked(u, r)
	f := s.newFenceLocked()
	s.unlock()
	return f.Wait(ctx)
}

// SeedRoom makes sure a top-level room with the room_id roomID exists,
// as a policy that gives users a room of their own needs (Homer): it
// creates one, public and titled title, with a logged room record, as the
// server creates general, unless one exists, which it leaves as it is. It
// returns the room, and once a room it created is stored.
func (h *Host) SeedRoom(ctx context.Context, roomID, title string) (Room, error) {
	if !validID(roomID) {
		return Room{}, fmt.Errorf("apron: %q is no room_id", roomID)
	}
	s := h.s
	s.mu.Lock()
	r := s.rooms.Get(roomID)
	if r != nil {
		room := s.roomViewLocked(r)
		s.unlock()
		return room, nil
	}
	r = s.rooms.Create(roomID, nil, false, "", roomlog.RoomRecord{Title: title})
	room := s.roomViewLocked(r)
	f := s.newFenceLocked()
	s.unlock()
	return room, f.Wait(ctx)
}

// UserIDUsed reports whether the user_id id was ever assigned, to a user
// that exists or to a guest that is gone (§3.3), whose user_id the server
// never assigns again.
func (h *Host) UserIDUsed(id string) bool {
	h.s.mu.RLock()
	defer h.s.mu.RUnlock()
	return h.s.ids.Used(id)
}

// Disconnect closes each connection the user userID has open with err, an
// error about the connection as a whole (§1.1), without id: denied unless
// it is an *Error, which a client does not reconnect after. A notice sent
// before (Notice) arrives first. A guest whose last connection closes is
// gone, as any (§3.2). It reports whether any connection was closed.
func (h *Host) Disconnect(userID string, err error) bool {
	e := asError(err, CodeDenied)
	s := h.s
	s.mu.Lock()
	defer s.unlock()
	u := s.users.Get(userID)
	if u == nil {
		return false
	}
	closed := false
	for c := range u.clients {
		if !c.answer {
			c.closeWithError(e)
			closed = true
		}
	}
	return closed
}

// Schemes lists the names of the sign-in schemes the server offers, such
// as webauthn and email (§3.2), as the server frame's auth does, but for
// token and guest.
func (h *Host) Schemes() []string {
	h.s.mu.RLock()
	defer h.s.mu.RUnlock()
	names := make([]string, 0, len(h.s.schemes))
	for _, scheme := range h.s.schemes {
		names = append(names, scheme.Name())
	}
	return names
}

var _ AccessPolicy = DefaultAccess{}
