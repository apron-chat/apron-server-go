package aprond

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/aprond/internal/rooms"
	"github.com/apron-chat/apron-server-go/internal/authn"
)

// Access. Who may see which rooms and do what is data the server holds:
// each user has a tier, a class of user that is never sent (users.User.Tier),
// and the tier's definition (Tier) says what its users may do, which rooms
// they see, where they start, and which roles they are shown with. The
// server derives each user's view and capabilities from its tier, its own
// scope (SetScope), and its roles, and keeps them (userState.view,
// userState.caps), so that every check reads what it has, under any tier,
// as it reads a scope. They layer on the server's own rules: private rooms
// (§4.2.4), which only their members see, and the allowlist (allowlist.go)
// and Config.DisableGuests, which keep out who they keep out.
//
// Who comes in, and with which tier, is an Access policy's to decide
// (Config.Access): the server asks it once for each newcomer and sign-in
// (Access.Admit), and that is the only policy code that runs holding the
// server's lock. A policy that changes its mind sets a user's tier, or
// defines a tier again, through its AccessCore, which applies the change
// as a scope change is applied (viewChangedLocked). With no policy, every
// newcomer the server's own checks admit comes in, as a guest or a member.
//
// Who a room's records reach is still the server's: its members, each of
// whom sees it, and, for push, the users of its private rooms (§4.9.2),
// each checked again. A reply or a move across rooms, which must not show
// a room to who cannot see it, is decided by the tiers' scopes, not by who
// has them now (tierRevealsLocked).

// Tier is a class of users, such as guests, members, or the newcomers a
// policy holds back, as the server keeps it (Config.Tiers,
// AccessCore.DefineTier). It is never sent: clients see roles, and the
// tier's Shows. A user's view is its own scope (SetScope) met with Rooms,
// less Hidden, and with JoinedOnly the rooms it is a member of, on top of
// the private rooms it is in (§4.2.4); a room it does not see is answered
// like an unknown room. What it may do is Capabilities with what its roles
// add (Config.RoleCapabilities).
type Tier struct {
	// Capabilities are what the tier's users may do; their roles add
	// theirs.
	Capabilities []Capability
	// Rooms limits the tier's users to some rooms, and their threads with
	// Threads, as SetScope does; nil is no limit. A room made later is
	// outside it until it is listed.
	Rooms *RoomScope
	// Hidden are rooms the tier's users never see, with their threads.
	Hidden []string
	// JoinedOnly limits the tier's users to the rooms they are members
	// of: they join none themselves, and see one once the server or
	// another user adds them (Host.Join, room_join with user_id), until
	// they leave it.
	JoinedOnly bool
	// Home is the room_id of the room the tier's users start in, "" for the
	// server's default room (general): a new user joins it (§3.2), a
	// request without room_id addresses it (§3.5.1), ext:command_list asks
	// about it first, and its description is the server frame's when no
	// other is set (§3.1). A user that a change of tier gives another home
	// joins it, when it sees it, and so does one that is not in it when the
	// server starts. A JoinedOnly tier without one joins its users nowhere.
	Home string
	// Shows are roles the tier's users are shown with beside those they
	// hold (§3.3.4), which grant nothing. Nothing else grants them: Open
	// refuses Config.Roles with one, Server.Invite an invitation, and an
	// identity's proof grants the others. Whatever its tier, a guest is
	// shown with the role guest (RoleGuest) too, and an account never is.
	Shows []string
	// Refusal is the text of the denied error a tier's user gets for an
	// action it may not take, "" for the server's own.
	Refusal string
}

// The tiers the server gives a user that has none stored, or one stored
// that no tier defines, which DefaultTiers defines.
const (
	// TierGuest is a guest's (§3.2).
	TierGuest = "guest"
	// TierMember is an account's.
	TierMember = "member"
)

// DefaultTiers returns the tiers the server defines unless Config.Tiers
// defines them otherwise: TierGuest and TierMember, which may each write,
// make rooms and threads, edit rooms, add others to them, set an avatar,
// register for push, and add custom emoji, and see every room. It is a new
// map each time.
func DefaultTiers() map[string]Tier {
	return map[string]Tier{
		TierGuest:  {Capabilities: slices.Clone(everyoneMay)},
		TierMember: {Capabilities: slices.Clone(everyoneMay)},
	}
}

// DefaultRoles returns the capabilities that each role adds to a user's
// tier's unless Config.RoleCapabilities says otherwise (§3.3.4): RoleAdmin
// may remove people from any room, delete any message it sees, edit the
// rooms newcomers see, set the server's profile, replace and remove any
// custom emoji, and see and change any account's webhooks; RoleModerator
// may remove people from any room, delete any message it sees, and edit
// the rooms newcomers see; and RoleBot may have webhooks. It is a new map
// each time.
func DefaultRoles() map[string][]Capability {
	return map[string][]Capability{
		RoleAdmin:     {CapRemoveMembers, CapDeleteMessages, CapManageRooms, CapServerProfile, CapManageEmoji, CapManageWebhooks},
		RoleModerator: {CapRemoveMembers, CapDeleteMessages, CapManageRooms},
		RoleBot:       {CapWebhooks},
	}
}

var everyoneMay = []Capability{CapWrite, CapCreateRoom, CapCreateThread, CapEditRoom, CapAddMembers, CapAvatar, CapPush, CapEmoji}

// Access decides who comes in, and with which tier (Config.Access).
type Access interface {
	// Bind hands the policy the server's handle on it, once, as Open
	// starts the server, before it restores its state. A policy may define
	// its tiers there (AccessCore.DefineTier), and keeps the handle to set
	// users' tiers later.
	Bind(core *AccessCore)
	// Admit decides whether someone may come in, after the server's own
	// checks (Config.DisableGuests, the allowlist): a new guest, a new
	// account, a guest's sign-up's included (Entrant.From), one an
	// invitation makes (Entrant.Invited), or an account that exists
	// signing in (Entrant.Account): by any scheme, a session's, device's,
	// or service token's resume, a webhook's call token (§4.9.4), and
	// whether email sign-in mails a code to its address; and every account
	// as the server starts, and as Allowlist.Allow names someone new. It
	// returns the user's tier, "" for the default (TierGuest or TierMember)
	// for a newcomer, or to keep its own for an account; or why it may not
	// come in, denied unless it is an *Error. The server stores the tier
	// in the change that makes or signs in the user. It also asks about
	// newcomers who are not there, to tell clients what it offers (the
	// server frame's auth and signup), so Admit changes nothing.
	//
	// Admit runs holding the server's lock, perhaps for reading, beside
	// other calls: it is quick, safe for concurrent use, and calls no
	// method of a Host, a Server, an AccessCore, or anything else that
	// takes the lock. It is the only policy code that runs holding it.
	Admit(e Entrant) (tier string, err error)
}

// Arriver is an Access policy that is told of each newcomer it admitted
// (Access.Admit) once it is in: a new guest, or a new account. A guest's
// sign-up makes no newcomer: the guest, told of already, becomes the
// account in place (Entrant.From). Arrived runs once for each, on a
// goroutine of its own, as extension work that Shutdown waits for, with a
// context that Shutdown cancels, after the change that made the user is
// stored and outside the server's lock: it may use a Host and the
// AccessCore, such as to make a room for the newcomer with a bot,
// Host.Join it there, and AccessCore.SetTier it. It is not called for a
// bot or a remote user, which no policy admits. The newcomer may have
// signed in, and been sent what it sees, before it runs.
type Arriver interface {
	Arrived(ctx context.Context, u User)
}

// Entrant is someone coming in (Access.Admit): a newcomer the server has no
// user for yet, a guest or someone signing up for an account, or an account
// that exists signing in.
type Entrant struct {
	// Guest reports a new guest (§3.2). The server asks about one that is
	// not there to say whether it offers guests (the server frame's auth).
	Guest bool
	// Scheme is the sign-in scheme whose identity makes the account, such
	// as "webauthn", "email", or "external", and Identity that identity;
	// both empty for a guest and an account signing in. The server asks
	// about a Scheme of "webauthn" with no Identity to say whether anyone
	// may sign up with a passkey of their own (the server frame's signup),
	// and passes the refusal's text to the passkey page.
	Scheme   string
	Identity Principal
	// Invited reports an invitation's admission (Server.Invite), which
	// lets in whom the server's own checks do not.
	Invited bool
	// Named reports an identity, or an account, the operator names: on the
	// allowlist (Registrar.RestrictSignIn), or granted a role by
	// Config.Roles, by its user_id or an identity.
	Named bool
	// From is the guest whose sign-up makes it an account, in place: the
	// account keeps the guest's user_id and rooms (§3.2.2), and takes the
	// tier Admit returns. It is nil for none.
	From *User
	// Account is the account that exists signing in, nil for a newcomer.
	Account *User
}

// Capability is an action that a tier grants (Tier.Capabilities), or a
// role (Config.RoleCapabilities), such as CapCreateRoom: one of those the
// server checks, listed below.
type Capability string

// The capabilities the server checks.
const (
	// CapWrite is posting, editing, moving, and deleting one's messages
	// (§3.5, §4.3.1, §4.4), reacting (§4.7), and live text (/embed-*).
	CapWrite Capability = "write"
	// CapCreateRoom is making a top-level room with room_set (§4.2.4).
	CapCreateRoom Capability = "create_room"
	// CapCreateThread is making a thread with room_set.
	CapCreateThread Capability = "create_thread"
	// CapEditRoom is changing a room's record with room_set, but for the
	// rooms newcomers see (CapManageRooms).
	CapEditRoom Capability = "edit_room"
	// CapManageRooms is changing the record of a room that a tier
	// confined to some rooms sees (Tier.Rooms), such as lobby mode's
	// Lobby, whose description is what newcomers see as the server's.
	CapManageRooms Capability = "manage_rooms"
	// CapAddMembers is adding someone else to a room, with room_join's
	// user_id (§4.2.2).
	CapAddMembers Capability = "add_members"
	// CapRemoveMembers is removing someone else from a room, with
	// room_leave's user_id or /kick, which the room's creator may too.
	CapRemoveMembers Capability = "remove_members"
	// CapDeleteMessages is deleting anyone's message one sees (§4.4), as a
	// moderator takes one down; editing and moving stay the author's.
	CapDeleteMessages Capability = "delete_messages"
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

// capBits are the capabilities' bits in a capSet.
var capBits = map[Capability]capSet{
	CapWrite: 1 << 0, CapCreateRoom: 1 << 1, CapCreateThread: 1 << 2, CapEditRoom: 1 << 3,
	CapAddMembers: 1 << 4, CapRemoveMembers: 1 << 5, CapAvatar: 1 << 6, CapPush: 1 << 7,
	CapWebhooks: 1 << 8, CapManageWebhooks: 1 << 9, CapEmoji: 1 << 10, CapManageEmoji: 1 << 11,
	CapServerProfile: 1 << 12, CapDeleteMessages: 1 << 13, CapManageRooms: 1 << 14,
}

// capSet is a set of capabilities, as bits (capBits).
type capSet uint32

func (cs capSet) has(c Capability) bool { return cs&capBits[c] != 0 }

// capSetOf is the set of capabilities, or an error for one the server
// does not check.
func capSetOf(capabilities []Capability) (capSet, error) {
	var cs capSet
	for _, c := range capabilities {
		bit, ok := capBits[c]
		if !ok {
			return 0, fmt.Errorf("unknown capability %q", c)
		}
		cs |= bit
	}
	return cs, nil
}

// tierState is a tier as the server keeps it.
type tierState struct {
	Tier
	name string
	caps capSet
	// scope is the tier's part of its users' view (Rooms, Hidden,
	// JoinedOnly), nil for no limit.
	scope *rooms.Scope
	// shows are Shows, normalized.
	shows []string
}

func newTierState(name string, t Tier) (*tierState, error) {
	if t.Home != "" && !validID(t.Home) {
		return nil, fmt.Errorf("tier %q: Home %q is no room_id", name, t.Home)
	}
	caps, err := capSetOf(t.Capabilities)
	if err != nil {
		return nil, fmt.Errorf("tier %q: %w", name, err)
	}
	ts := &tierState{
		Tier: t, name: name, caps: caps, shows: normalizeRoles(t.Shows),
		scope: rooms.NewViewScope(roomsOf(t.Rooms), t.Rooms == nil, t.Rooms != nil && t.Rooms.Threads, t.Hidden, t.JoinedOnly),
	}
	return ts, nil
}

func roomsOf(scope *RoomScope) []string {
	if scope == nil {
		return nil
	}
	return scope.Rooms
}

// accessState is the server's tiers, roles, and access policy.
type accessState struct {
	// policy is Config.Access, nil for none.
	policy Access
	tiers  map[string]*tierState
	roles  map[string]capSet
	// reserved are the roles the tiers show (Tier.Shows), and guest
	// (RoleGuest), which nothing may grant.
	reserved []string
	// homes are the room_ids of the tiers' homes (Tier.Home), sorted, nil
	// for none; limited are the tiers whose scope limits what their users
	// see (tierRevealsLocked); and unshared is the scope of the rooms that
	// links' users see: every room but those a confined tier sees
	// (confinedLocked), nil for every room.
	homes    []string
	limited  []*tierState
	unshared *roomScope
	// offered is what the server frames offer newcomers as of the last
	// frames sent to every connection (offeredLocked).
	offered offered
}

// offered is what the server frame offers whoever has not signed in, as
// the access policy decides it: guests (§3.2), and sign-up.
type offered struct {
	guests bool
	signUp authn.SignUp
	// signup lists the schemes that make an account (serverParams).
	signup string
	// newcomer is the tier a new guest gets, "" when there are none.
	newcomer string
}

// setAccess takes the server's tiers, Config.Tiers over DefaultTiers, its
// roles' capabilities, and its policy, and binds the policy, which may
// define tiers of its own.
func (s *Server) setAccess(config Config) error {
	tiers := DefaultTiers()
	maps.Copy(tiers, config.Tiers)
	s.access = accessState{policy: config.Access, tiers: make(map[string]*tierState, len(tiers)), roles: make(map[string]capSet)}
	for name, t := range tiers {
		ts, err := newTierState(name, t)
		if err != nil {
			return fmt.Errorf("Config.Tiers: %w", err)
		}
		s.access.tiers[name] = ts
	}
	// Config.RoleCapabilities' go after the defaults they replace, in
	// whatever case they name a role.
	for _, roles := range []map[string][]Capability{DefaultRoles(), config.RoleCapabilities} {
		for role, capabilities := range roles {
			caps, err := capSetOf(capabilities)
			if err != nil {
				return fmt.Errorf("Config.RoleCapabilities: role %q: %w", role, err)
			}
			s.access.roles[normalizeRole(role)] = caps
		}
	}
	s.tiersChangedLocked()
	if config.Access != nil {
		config.Access.Bind(&AccessCore{s: s})
	}
	// What newcomers are offered, which the extensions' Init may ask of
	// (Host.Public), before sign-in starts and takes it again.
	s.access.offered = s.offeredLocked()
	return nil
}

// tiersChangedLocked takes again what follows from every tier: the roles
// they show, their homes, which limit a view, and the rooms links' users
// do not see.
func (s *Server) tiersChangedLocked() {
	a := &s.access
	a.reserved, a.homes, a.limited = []string{RoleGuest}, nil, nil
	var confined []string
	for _, t := range a.tiers {
		a.reserved = append(a.reserved, t.shows...)
		if t.Home != "" {
			a.homes = append(a.homes, t.Home)
		}
		if t.scope != nil {
			a.limited = append(a.limited, t)
		}
		if t.Rooms != nil {
			confined = append(confined, t.Rooms.Rooms...)
		}
	}
	for _, list := range []*[]string{&a.reserved, &a.homes, &confined} {
		slices.Sort(*list)
		*list = slices.Compact(*list)
	}
	a.unshared = rooms.NewViewScope(nil, true, false, confined, false)
}

// tierOfLocked is u's tier: the one stored with it if a tier of that name
// is defined, else TierGuest for a guest, or someone who has not signed in
// (nil), and TierMember for an account. So a server that drops a tier, as
// one that drops a policy does, lets its users do what everyone does, and
// keeps their tiers for when it defines them again.
func (s *Server) tierOfLocked(u *userState) *tierState {
	if u != nil && u.Tier != "" {
		if t := s.access.tiers[u.Tier]; t != nil {
			return t
		}
	}
	return s.defaultTierLocked(u)
}

// defaultTierLocked is the tier of u when it has none stored.
func (s *Server) defaultTierLocked(u *userState) *tierState {
	if u != nil && u.Account() {
		return s.access.tiers[TierMember]
	}
	return s.access.tiers[TierGuest]
}

// refreshCapsLocked takes again u's tier's name (User.Tier) and what u may
// do (capsOfLocked), which permitsLocked reads.
func (s *Server) refreshCapsLocked(u *userState) {
	u.tierName, u.caps, u.capsSet = s.tierOfLocked(u).name, s.capsOfLocked(u), true
}

// capsOfLocked is what u may do: its tier's capabilities and its roles'.
func (s *Server) capsOfLocked(u *userState) capSet {
	caps := s.tierOfLocked(u).caps
	for _, role := range u.roles {
		caps |= s.access.roles[role]
	}
	return caps
}

// permitsLocked reports whether u may do c, as its tier and roles grant
// it, as the server keeps it (refreshCapsLocked): a user that is being
// made, which it does not keep yet for, it asks of afresh.
func (s *Server) permitsLocked(u *userState, c Capability) bool {
	if !u.capsSet {
		return s.capsOfLocked(u).has(c)
	}
	return u.caps.has(c)
}

// refusedLocked is the error that refuses u an action it may not take:
// its tier's Refusal, else fallback.
func (s *Server) refusedLocked(u *userState, fallback *Error) *Error {
	if refusal := s.tierOfLocked(u).Refusal; refusal != "" {
		return Denied(refusal)
	}
	return fallback
}

// viewOfLocked is what u may see as scopes go: its own scope met with its
// tier's (Tier.Rooms, Hidden, JoinedOnly), and for a link's user with the
// rooms links' users see (confinedLocked).
func (s *Server) viewOfLocked(u *userState) *roomScope {
	view := rooms.Both(u.Scope, s.tierOfLocked(u).scope)
	if linkUser(u) {
		view = rooms.Both(view, s.access.unshared)
	}
	return view
}

// refreshShownLocked takes again the roles u's user objects carry: those
// it holds, and those its tier shows (Tier.Shows), with guest (RoleGuest)
// for a guest, whatever its tier, and never for an account; and reports
// whether they changed (shownRoles).
func (s *Server) refreshShownLocked(u *userState) bool {
	before := u.shownRoles()
	shows := s.tierOfLocked(u).shows
	var display []string
	switch {
	case !u.Account():
		// A guest holds no roles.
		display = append([]string{RoleGuest}, shows...)
	case len(shows) > 0:
		display = slices.DeleteFunc(append(slices.Clone(u.roles), shows...), func(role string) bool { return role == RoleGuest })
	}
	slices.Sort(display)
	u.displayRoles = slices.Compact(display)
	return !slices.Equal(before, u.shownRoles())
}

// accessLocked takes what u may do, sees, and is shown with from its tier
// and roles, for a guest being made, before anyone is told of it.
func (s *Server) accessLocked(u *userState) {
	s.storeTierLocked(u, u.Tier)
	s.refreshCapsLocked(u)
	s.refreshShownLocked(u)
	u.view = s.viewOfLocked(u)
}

// storeTierLocked stores tier as u's, "" when it is u's default
// (defaultTierLocked), and reports whether that changed u's.
func (s *Server) storeTierLocked(u *userState, tier string) bool {
	if t := s.access.tiers[tier]; t != nil && t == s.defaultTierLocked(u) {
		tier = ""
	}
	changed := u.Tier != tier
	u.Tier = tier
	return changed
}

// AccessCore is the server's handle on its access policy (Access.Bind),
// through which the policy changes users' tiers and the tiers themselves.
// Its methods take the server's lock, so they may be called from any
// goroutine, such as a policy's timer, or an extension's command or
// Host.Go, but never from Admit, which runs holding the lock, nor while
// holding anything Admit waits for.
type AccessCore struct{ s *Server }

// ErrNoSuchUser is the error of a call about a user that does not exist,
// such as a guest that is gone (§3.2).
var ErrNoSuchUser = errors.New("apron: no such user")

// ErrTierChanged is AccessCore.SetTier's error when the user's tier is not
// the one the caller expected: another change came first, such as the
// guest's sign-up, or another SetTier.
var ErrTierChanged = errors.New("apron: the user's tier changed")

// SetTier stores the user's tier to, "" for the default (TierGuest or
// TierMember), if its tier is from now (User.Tier), and applies what
// changes with it (retierLocked); otherwise it changes nothing and returns
// ErrTierChanged, so that a policy that decided from what it read of the
// user decides again. It returns once the tier is stored, and
// ErrNoSuchUser for a user that does not exist. A guest's tier lasts as
// long as the guest.
func (a *AccessCore) SetTier(ctx context.Context, userID, from, to string) error {
	s := a.s
	s.mu.Lock()
	u := s.users.Get(userID)
	switch {
	case u == nil:
		s.unlock()
		return ErrNoSuchUser
	case s.tierOfLocked(u).name != from:
		s.unlock()
		return ErrTierChanged
	}
	s.setTierLocked(u, to)
	f := s.newFenceLocked()
	s.unlock()
	return f.Wait(ctx)
}

// DefineTier defines the tier name as t, in place of any definition of it,
// Config.Tiers' and DefaultTiers' included, and applies it to every user of
// the tier (retierLocked), and to newcomers (OfferChanged). A policy may
// call it in Bind, before the server restores its users, to define its own
// tiers; then it returns at once. Otherwise it returns once the changes are
// stored.
func (a *AccessCore) DefineTier(ctx context.Context, name string, t Tier) error {
	if name == "" {
		return errors.New("apron: a tier has a name")
	}
	ts, err := newTierState(name, t)
	if err != nil {
		return err
	}
	s := a.s
	s.mu.Lock()
	before, unshared := s.access.tiers[name], s.access.unshared
	s.access.tiers[name] = ts
	s.tiersChangedLocked()
	if s.store == nil {
		// In Bind: there are no users yet, nobody to tell, and no store.
		s.mu.Unlock()
		return nil
	}
	home := ""
	if before != nil {
		home = before.Home
	}
	shares := !s.access.unshared.Equal(unshared)
	for _, u := range s.users.All() {
		switch {
		case s.tierOfLocked(u) == ts:
			s.retierLocked(u, home)
		case shares && linkUser(u):
			// The rooms links' users see changed.
			s.viewChangedLocked(u)
		}
	}
	s.offerChangedLocked()
	f := s.newFenceLocked()
	s.unlock()
	return f.Wait(ctx)
}

// OfferChanged applies a change of what the policy offers newcomers, who
// have not signed in, alone: whether it admits a guest, and an account
// that someone signs up for (Access.Admit). Every connection gets a new
// server frame if that changed (§3.1), and the server frame of a
// connection that signs in follows.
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

// offeredLocked is what the server frames offer newcomers now.
func (s *Server) offeredLocked() offered {
	o := offered{signUp: s.signUpLocked(), signup: strings.Join(s.signupSchemesLocked(s.authSchemesLocked()), " ")}
	if tier, err := s.guestRefusalLocked(); err == nil {
		o.guests = true
		if o.newcomer = tier; tier == "" || s.access.tiers[tier] == nil {
			o.newcomer = TierGuest
		}
	}
	return o
}

// newcomerTierLocked is the tier of someone who has not signed in: the one
// a new guest gets, nil when there are no guests.
func (s *Server) newcomerTierLocked() *tierState {
	if !s.access.offered.guests {
		return nil
	}
	return s.access.tiers[s.access.offered.newcomer]
}

// setTierLocked stores u's tier, the default as "", and applies what
// changes with it (retierLocked).
func (s *Server) setTierLocked(u *userState, tier string) {
	home := s.tierOfLocked(u).Home
	if s.storeTierLocked(u, tier) {
		s.retierLocked(u, home)
	}
}

// retierLocked applies a change of u's tier, or of its definition, or of
// u's roles: what it may do; the roles it is shown with, told as any
// change of u (§3.3.3); what it sees (viewChangedLocked), which takes it
// out of the rooms it no longer sees and tells it of the threads of its
// rooms that it sees now; its webhooks, which stop calling if it may no
// longer have them; its writes, which end where it may no longer make them
// (writeAllowedLocked); its server frame; and its home room, which it
// joins when the home is not home, the room_id of its home before, and it
// sees it and is not in it (joinHomeLocked).
func (s *Server) retierLocked(u *userState, home string) {
	before := u.views()
	s.refreshCapsLocked(u)
	s.applyAccessLocked(u, s.refreshShownLocked(u), nil, before)
	s.joinHomeLocked(u, home)
}

// applyAccessLocked applies a change of what u may do and see, which
// refreshCapsLocked and refreshShownLocked took again, after a change of
// its tier or roles (retierLocked, rolesChangedLocked), or a guest's
// sign-up that made it an account (addProvenLocked): with notify, the
// change of its user objects since before (§3.3.3), but to except, whose
// result carries it; then the rest that retierLocked says but its home
// room, which the caller joins it to (joinHomeLocked).
func (s *Server) applyAccessLocked(u *userState, notify bool, except *client, before userViews) {
	if notify {
		s.notifyProfileLocked(u, except, before)
	}
	s.users.Touch(u.id)
	if !s.viewChangedLocked(u) {
		s.endRefusedWritesLocked(u)
		for c := range u.clients {
			s.refreshFrameLocked(c, u)
		}
	}
	s.webhookRolesChangedLocked(u)
}

// homeIDLocked is the room_id of u's home room (Tier.Home), "" for
// general; u is nil for someone who has not signed in, whose home is a
// new guest's.
func (s *Server) homeIDLocked(u *userState) string {
	if len(s.access.homes) == 0 {
		return ""
	}
	if u == nil {
		if t := s.newcomerTierLocked(); t != nil {
			return t.Home
		}
		return ""
	}
	return s.tierOfLocked(u).Home
}

// homeLocked is u's home room (Tier.Home), where it starts, and what
// requests without room_id address: the server's default room unless its
// tier names another that exists. u is nil for someone who has not signed
// in.
func (s *Server) homeLocked(u *userState) *roomState {
	if id := s.homeIDLocked(u); id != "" {
		if r := s.rooms.Get(id); r != nil {
			return r
		}
	}
	return s.rooms.Get(defaultRoomID)
}

// isHomeLocked reports whether r is some tier's home (Tier.Home), whose
// description is the server frame's for its users.
func (s *Server) isHomeLocked(r *roomState) bool {
	_, found := slices.BinarySearch(s.access.homes, r.ID())
	return found
}

// roomFor is the room_id a request of c's addresses: roomID, or without
// one (§3.5.1) its user's home room (homeLocked). The caller does not hold
// s.mu.
func (s *Server) roomFor(c *client, roomID string) string {
	if roomID != "" {
		return roomID
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.access.homes) == 0 {
		return defaultRoomID
	}
	if r := s.homeLocked(c.user); r != nil {
		return r.ID()
	}
	return defaultRoomID
}

// joinHomeLocked joins u to its home room when the home is not before, as
// a change of tier made it (retierLocked) or a guest's sign-up did: when it
// sees the room and is not in it, it joins, and a room_list with a
// latest_log_id from before then, its join included, lists in full, with
// the top-level rooms it sees now (§4.2.1). A JoinedOnly tier that names no
// home joins it nowhere.
func (s *Server) joinHomeLocked(u *userState, before string) {
	if t := s.tierOfLocked(u); s.homeIDLocked(u) == before || t.JoinedOnly && t.Home == "" {
		return
	}
	r := s.homeLocked(u)
	if r == nil || u.joined[r.ID()] != nil || !r.AddableFor(u) {
		return
	}
	s.joinLocked(u, r)
	u.ViewChanged = s.log.LastIssued()
	s.users.Touch(u.id)
}

// joinHomesLocked joins each account to its tier's home room (Tier.Home),
// when it is not in it, as the server starts: so an account is in its home
// room, as when the home was made since it was last in, or it left it
// while its tier had another.
func (s *Server) joinHomesLocked() {
	if len(s.access.homes) == 0 {
		return
	}
	for _, u := range s.users.All() {
		t := s.tierOfLocked(u)
		if t.Home == "" || !u.Account() {
			continue
		}
		if r := s.rooms.Get(t.Home); r != nil && u.joined[r.ID()] == nil && r.AddableFor(u) {
			s.joinLocked(u, r)
		}
	}
}

// newcomerSeesLocked reports whether a newcomer sees r: someone who signs
// in as a guest, which the server lets anyone do (Config.DisableGuests,
// Registrar.RestrictSignIn, Access.Admit), and then sees a room that is
// not restricted, and that a new guest's tier takes in.
func (s *Server) newcomerSeesLocked(r *roomState) bool {
	t := s.newcomerTierLocked()
	if t == nil {
		return false
	}
	everyone, _ := r.Audience()
	return everyone && (t.scope == nil || !t.JoinedOnly && r.InScope(t.scope))
}

// revealsLocked reports whether a record in r that names to, such as a
// reply in r to a message in to, whose snapshot r logs, would reach
// someone who cannot see to: a private room's outsiders
// (rooms.Room.RevealsTo), or a tier's users (tierRevealsLocked).
func (s *Server) revealsLocked(r, to *roomState) bool {
	return r.RevealsTo(to) || s.tierRevealsLocked(r, to)
}

// tierRevealsLocked reports whether some tier's users may see r but not
// to, as the tiers' scopes say (Tier.Rooms, Hidden), whoever has the tier
// now: so that a record in r that names to reaches none of them, those who
// have it later included, as a newcomer who reads the Lobby's history of
// lobby mode once it opens. A JoinedOnly tier's users see the rooms they
// are in, so for its tier it asks about r's members of it now, as
// rooms.Room.RevealsTo asks about a private room's.
func (s *Server) tierRevealsLocked(r, to *roomState) bool {
	if r == to {
		return false
	}
	for _, t := range s.access.limited {
		switch {
		case !r.InScope(t.scope):
		case !to.InScope(t.scope):
			return true
		case t.JoinedOnly:
			for id, member := range r.Members() {
				if to.Member(id) == nil && s.tierOfLocked(member) == t {
					return true
				}
			}
		}
	}
	return false
}

// confinedLocked reports whether r is a room that a tier confined to some
// rooms sees (Tier.Rooms), with its threads: a room newcomers may see,
// such as lobby mode's Lobby, whose record those who may manage rooms edit
// alone (CapManageRooms), and that links' users never see (linkUser).
func (s *Server) confinedLocked(r *roomState) bool {
	return !r.InScope(s.access.unshared)
}

// linkUser reports whether u is a link's user (ext:remote): its account,
// or a remote user, which see no room a confined tier sees
// (confinedLocked), so that a link shares none of its records.
func linkUser(u *userState) bool {
	return u.Link != "" || u.IsRemote()
}

// admitLockedBy asks the policy whether e may come in, after the server's
// own checks, and with which tier (Access.Admit); its refusal is an *Error
// of code, unless it is one already. With no policy, everyone comes in
// with the default tier.
func (s *Server) admitLockedBy(e Entrant, code int) (string, *Error) {
	if s.access.policy == nil {
		return "", nil
	}
	tier, err := s.access.policy.Admit(e)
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

// entrantLocked is a newcomer of an identity a scheme proved, from a
// guest's sign-up when from is not nil, as the policy sees it.
func (s *Server) entrantLocked(id authn.Identity, from *userState) Entrant {
	e := Entrant{Scheme: id.Scheme, Named: s.namedLocked(id)}
	if id != (authn.Identity{}) {
		e.Identity = principalOf(id)
	}
	if from != nil {
		user := userViewOf(from)
		e.From = &user
	}
	return e
}

// signInTierLocked asks the policy whether the account u may sign in
// (Entrant.Account), and returns the tier it gives, "" to keep its own,
// or its refusal. A user a principal owns is not asked about.
func (s *Server) signInTierLocked(u *userState) (string, *Error) {
	if s.access.policy == nil || !u.Account() || u.Owned() {
		return "", nil
	}
	user := userViewOf(u)
	return s.admitLockedBy(Entrant{Account: &user, Named: s.vouchedLocked(u)}, CodeDenied)
}

// vouchedLocked reports whether the operator names an account, by its
// user_id or an identity: on the allowlist, or granted a role by
// Config.Roles (Entrant.Named).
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

// writeRefusal refuses a write in r to a user that may not write
// (CapWrite).
func writeRefusal(r *roomState) *Error {
	return Denied(fmt.Sprintf("You may not write in %s", r.Title()))
}

// avatarRefusal refuses an avatar to a user that may not set one
// (CapAvatar).
func avatarRefusal() *Error {
	return Denied("You may not set an avatar on this server")
}

// Join joins the user to a room, as its own room_join would (§4.2.2), or
// as another user's add, for a user whose tier is JoinedOnly: the room's
// members, the user's connections included, receive the logged
// membership, and its connections room_update joined. A room the user
// would not see once in it, a private one it is not in included, is an
// error, and so is one another user removed a remote user from
// (ext:remote); joining a room the user is in changes nothing. It returns
// once the membership is stored.
func (h *Host) Join(ctx context.Context, userID, roomID string) error {
	s := h.s
	s.mu.Lock()
	u := s.users.Get(userID)
	if u == nil {
		s.unlock()
		return ErrNoSuchUser
	}
	r := s.rooms.Get(roomID)
	if r == nil || !r.AddableFor(u) {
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

// SeedRoom makes sure a top-level room with the room_id roomID exists, as
// a policy whose tiers start users in a room of its own needs (Tier.Home):
// it creates one, public and titled title, with a logged room record, as
// the server creates general, unless one exists, which it leaves as it is.
// It is an error for a room_id that is a user's user_id. It returns the
// room, and once a room it created is stored.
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
	// No user_id is a room_id, ignoring case (roomNamedLocked).
	for _, u := range s.users.All() {
		if strings.EqualFold(u.id, roomID) {
			s.unlock()
			return Room{}, fmt.Errorf("apron: the room_id %q is the user_id of a user, %q", roomID, u.id)
		}
	}
	r = s.rooms.Create(roomID, nil, false, "", roomlog.RoomRecord{Title: title})
	room := s.roomViewLocked(r)
	f := s.newFenceLocked()
	s.unlock()
	return room, f.Wait(ctx)
}

// Disconnect closes each connection the user userID has open with err, an
// error about the connection as a whole (§1.1), without id: denied unless
// it is an *Error, which a client does not reconnect after; a WebSocket
// then closes with status 1008, policy violation, and err's text. A notice
// sent before (Notice) arrives first. A guest whose last connection closes
// is gone, as any (§3.2), and what it was still writing, an upload or live
// text, ends now, unlike that of a guest that leaves by itself. It reports whether any connection was closed.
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
			c.conn.ClosePolicy(e)
			closed = true
		}
	}
	if !u.Account() {
		s.endWritesLocked(u, nil)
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
