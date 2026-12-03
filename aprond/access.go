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
// each checked again. Only a reply or a move across rooms, which must not
// show a room to who cannot see it, asks about every user, and only while
// some tier limits what its users see (revealsLocked).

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
	// identity's proof grants the others.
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
// register for push, and add custom emoji, and see every room. A guest
// shows the role guest (RoleGuest), so that a guest that takes a member's
// name does not pass for the member (§3.3.4). It is a new map each time.
func DefaultTiers() map[string]Tier {
	return map[string]Tier{
		TierGuest:  {Capabilities: slices.Clone(everyoneMay), Shows: []string{RoleGuest}},
		TierMember: {Capabilities: slices.Clone(everyoneMay)},
	}
}

// DefaultRoles returns the capabilities that each role adds to a user's
// tier's unless Config.RoleCapabilities says otherwise (§3.3.4): RoleAdmin
// may remove people from any room, set the server's profile, replace and
// remove any custom emoji, and see and change any account's webhooks;
// RoleModerator may remove people from any room; and RoleBot may have
// webhooks. It is a new map each time.
func DefaultRoles() map[string][]Capability {
	return map[string][]Capability{
		RoleAdmin:     {CapRemoveMembers, CapServerProfile, CapManageEmoji, CapManageWebhooks},
		RoleModerator: {CapRemoveMembers},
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
// (Access.Admit) once it is in: a new guest, or a new account, a guest's
// sign-up's included. Arrived runs once for each, on a goroutine of its
// own, as extension work that Shutdown waits for, with a context that
// Shutdown cancels, after the change that made the user is stored and
// outside the server's lock: it may use a Host and the AccessCore, such as
// to make a room for the newcomer with a bot, Host.Join it there, and
// AccessCore.SetTier it. It is not called for a bot or a remote user, which
// no policy admits. The newcomer may have signed in, and been sent what it
// sees, before it runs.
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
	// From is the guest whose sign-up makes the account, which becomes a
	// separate account (§3.2.2), nil for none.
	From *User
	// Account is the account that exists signing in, nil for a newcomer.
	Account *User
}

// Capability is an action that a tier grants (Tier.Capabilities), or a
// role (Config.RoleCapabilities), such as CapCreateRoom. A policy may name
// others of its own.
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
	// CapEditRoom is changing a room's record with room_set.
	CapEditRoom Capability = "edit_room"
	// CapAddMembers is adding someone else to a room, with room_join's
	// user_id (§4.2.2).
	CapAddMembers Capability = "add_members"
	// CapRemoveMembers is removing someone else from a room, with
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

// capBits are the bits of the server's own capabilities in a capSet.
var capBits = map[Capability]uint32{
	CapWrite: 1 << 0, CapCreateRoom: 1 << 1, CapCreateThread: 1 << 2, CapEditRoom: 1 << 3,
	CapAddMembers: 1 << 4, CapRemoveMembers: 1 << 5, CapAvatar: 1 << 6, CapPush: 1 << 7,
	CapWebhooks: 1 << 8, CapManageWebhooks: 1 << 9, CapEmoji: 1 << 10, CapManageEmoji: 1 << 11,
	CapServerProfile: 1 << 12,
}

// capSet is a set of capabilities: the server's own as bits, and others
// a policy names by name.
type capSet struct {
	bits  uint32
	other []Capability
}

func (cs *capSet) add(c Capability) {
	if bit, ok := capBits[c]; ok {
		cs.bits |= bit
	} else if !slices.Contains(cs.other, c) {
		cs.other = append(cs.other, c)
	}
}

func (cs *capSet) addAll(other capSet) {
	cs.bits |= other.bits
	for _, c := range other.other {
		cs.add(c)
	}
}

func (cs capSet) has(c Capability) bool {
	if bit, ok := capBits[c]; ok {
		return cs.bits&bit != 0
	}
	return slices.Contains(cs.other, c)
}

func capSetOf(capabilities []Capability) capSet {
	var cs capSet
	for _, c := range capabilities {
		cs.add(c)
	}
	return cs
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
	ts := &tierState{
		Tier: t, name: name, caps: capSetOf(t.Capabilities), shows: normalizeRoles(t.Shows),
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
	// reserved are the roles the tiers show (Tier.Shows), which nothing may
	// grant.
	reserved []string
	// homes reports a tier with a Home; views a tier whose scope limits
	// what its users see, for which a reply or a move across rooms asks
	// about every user (revealsLocked).
	homes, views bool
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
			s.access.roles[normalizeRole(role)] = capSetOf(capabilities)
		}
	}
	s.tiersChangedLocked()
	if config.Access != nil {
		config.Access.Bind(&AccessCore{s: s})
	}
	return nil
}

// tiersChangedLocked takes again what follows from every tier: the roles
// they show, and whether some has a home or limits a view.
func (s *Server) tiersChangedLocked() {
	a := &s.access
	a.reserved, a.homes, a.views = nil, false, false
	for _, t := range a.tiers {
		a.reserved = append(a.reserved, t.shows...)
		a.homes = a.homes || t.Home != ""
		a.views = a.views || t.scope != nil
	}
	slices.Sort(a.reserved)
	a.reserved = slices.Compact(a.reserved)
	if a.views {
		s.rooms.Reveals = s.revealsLocked
	} else {
		s.rooms.Reveals = nil
	}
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

// refreshCapsLocked takes again what u may do (capsOfLocked), which
// permitsLocked reads.
func (s *Server) refreshCapsLocked(u *userState) {
	u.caps, u.capsSet = s.capsOfLocked(u), true
}

// capsOfLocked is what u may do: its tier's capabilities and its roles'.
func (s *Server) capsOfLocked(u *userState) capSet {
	caps := s.tierOfLocked(u).caps
	if len(u.roles) > 0 {
		caps.other = slices.Clone(caps.other)
		for _, role := range u.roles {
			caps.addAll(s.access.roles[role])
		}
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
// tier's (Tier.Rooms, Hidden, JoinedOnly).
func (s *Server) viewOfLocked(u *userState) *roomScope {
	return rooms.Both(u.Scope, s.tierOfLocked(u).scope)
}

// refreshShownLocked takes again the roles u's user objects carry: those
// it holds, and those its tier shows (Tier.Shows); and reports whether
// they changed (shownRoles).
func (s *Server) refreshShownLocked(u *userState) bool {
	before := u.shownRoles()
	var display []string
	if shows := s.tierOfLocked(u).shows; len(shows) > 0 {
		display = slices.Clone(u.roles)
		for _, role := range shows {
			if !slices.Contains(display, role) {
				display = append(display, role)
			}
		}
		slices.Sort(display)
	}
	u.displayRoles = display
	return !slices.Equal(before, u.shownRoles())
}

// accessLocked takes what u may do, sees, and is shown with from its tier
// and roles, for a user being made, before anyone is told of it; a tier
// that is its default it keeps as "".
func (s *Server) accessLocked(u *userState) {
	if t := s.access.tiers[u.Tier]; t != nil && t == s.defaultTierLocked(u) {
		u.Tier = ""
	}
	s.refreshCapsLocked(u)
	s.refreshShownLocked(u)
	u.view = s.viewOfLocked(u)
}

// AccessCore is the server's handle on its access policy (Access.Bind),
// through which the policy changes users' tiers and the tiers themselves.
// Its methods take the server's lock, so they may be called from any
// goroutine, such as a policy's timer, or an extension's command or
// Host.Go, but never from Admit, which runs holding the lock, nor while
// holding anything Admit waits for.
type AccessCore struct{ s *Server }

// SetTier stores a user's tier, "" for the default (TierGuest or
// TierMember), and applies what changes with it (retierLocked). It returns
// once the tier is stored. A guest's tier lasts as long as the guest.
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
	before := s.access.tiers[name]
	s.access.tiers[name] = ts
	s.tiersChangedLocked()
	if s.store == nil {
		// In Bind: there are no users yet, nobody to tell, and no store.
		s.mu.Unlock()
		return nil
	}
	for _, u := range s.users.All() {
		if s.tierOfLocked(u) == ts {
			home := ""
			if before != nil {
				home = before.Home
			}
			s.retierLocked(u, home)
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
	if t := s.access.tiers[tier]; t != nil && t == s.defaultTierLocked(u) {
		tier = ""
	}
	if u.Tier == tier {
		return
	}
	home := s.tierOfLocked(u).Home
	u.Tier = tier
	s.users.Touch(u.id)
	s.retierLocked(u, home)
}

// retierLocked applies a change of u's tier, or of its definition, or of
// u's roles: what it may do; the roles it is shown with, told as any
// change of u (§3.3.3); what it sees (viewChangedLocked), which takes it
// out of the rooms it no longer sees and tells it of the threads of its
// rooms that it sees now; its webhooks, which stop calling if it may no
// longer have them; its writes, which end where it may no longer write;
// its server frame; and its home room, which it joins when the home is
// not home, the room_id of its home before, and it sees it and is not in
// it (joinHomeLocked).
func (s *Server) retierLocked(u *userState, home string) {
	before := u.views()
	s.refreshCapsLocked(u)
	if s.refreshShownLocked(u) {
		s.notifyProfileLocked(u, nil, before)
	}
	s.users.Touch(u.id)
	if !s.viewChangedLocked(u) {
		s.endRefusedWritesLocked(u)
		for c := range u.clients {
			s.refreshFrameLocked(c, u)
		}
	}
	s.webhookRolesChangedLocked(u)
	s.joinHomeLocked(u, home)
}

// homeIDLocked is the room_id of u's home room (Tier.Home), "" for
// general; u is nil for someone who has not signed in, whose home is a
// new guest's.
func (s *Server) homeIDLocked(u *userState) string {
	if !s.access.homes {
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

// defaultRoomFor is the room_id a request of c's addresses without one
// (§3.5.1): its user's home room (homeLocked). The caller does not hold
// s.mu.
func (s *Server) defaultRoomFor(c *client) string {
	if !s.access.homes {
		return defaultRoomID
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if r := s.homeLocked(c.user); r != nil {
		return r.ID()
	}
	return defaultRoomID
}

// joinHomeLocked joins u to its home room when the home is not before, as
// a change of tier made it (retierLocked) or a guest's sign-up did: when it
// sees the room and is not in it, it joins, and a room_list with a
// latest_log_id from before then, its join included, lists in full, with
// the top-level rooms it sees now (§4.2.1).
func (s *Server) joinHomeLocked(u *userState, before string) {
	if s.homeIDLocked(u) == before {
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
	if !s.access.homes {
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

// visibleLocked reports whether u may see r: its view takes r in, and it
// is a member of the private rooms on the way up (rooms.Room.VisibleTo).
func (s *Server) visibleLocked(u *userState, r *roomState) bool {
	return r.VisibleTo(u)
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
// reply in r to a message in to, or a move between them, whose snapshot
// both rooms log (§4.3.1), would reach someone who cannot see to: a
// private room's outsiders (rooms.Room.RevealsTo), or, while a tier limits
// what its users see (accessState.views), a user who sees r but not to,
// or, when newcomers see r, someone who has not signed in. It asks about
// every user: it runs only for a reply or a move across rooms.
func (s *Server) revealsLocked(r, to *roomState) bool {
	if r.RevealsTo(to) {
		return true
	}
	if !s.access.views || r == to {
		return false
	}
	if s.newcomerSeesLocked(r) && !s.newcomerSeesLocked(to) {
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
		return errors.New("apron: no such user")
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
// It returns the room, and once a room it created is stored.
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
