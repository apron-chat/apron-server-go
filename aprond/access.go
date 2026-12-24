package aprond

import (
	"cmp"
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
// and the tier (Tier) says what its users may do, which rooms they see,
// where they start, and which roles they are shown with. The server
// derives each user's view and capabilities from its tier, its own scope
// (SetScope), and its roles, and keeps them (userState.view,
// userState.caps), so that every check reads what it has, under any tier,
// as it reads a scope. They layer on the server's own rules: private rooms
// (§4.2.4), which only their members see, and the allowlist (allowlist.go)
// and Config.DisableGuests, which keep out who they keep out.
//
// Which tiers there are, and who comes in with which, is an Access policy's
// to decide (Config.Access). It declares its tiers once, as the server
// starts (Access.Bind), and they stay as they are while it runs. The server
// reads which schemes anyone may sign up with (Access.SignUpSchemes), and
// asks it about newcomers (Access.SignUp) and sign-ins (Access.SignIn),
// each time it checks one, which may be more than once for the same
// person: that is the only policy code that runs holding the server's
// lock. A policy that changes its mind sets a user's tier through its
// AccessCore, which applies the change as a scope change is applied
// (viewChangedLocked). With no policy, every newcomer the server's own
// checks admit comes in, as a guest (GuestTier) or a member (MemberTier).
//
// A policy's mistake keeps people out, or the server from starting, and
// lets nobody see more: a tier says what it sees, a view of rooms always
// holds its default room, and an answer with an error, no tier, or a tier
// the policy did not declare refuses. The accounts of a tier it declares no
// more, as after a rename, have no tier (the zero Tier), and may neither
// sign in nor do anything until its SignIn, or SetTier, gives them one it
// declares (tierOfLocked), which the server warns of as it starts.
//
// Who a room's records reach is still the server's: its members, each of
// whom sees it, and, for push, the users of its private rooms (§4.9.2),
// each checked again. A reply or a move across rooms, which must not show
// a room to who cannot see it, is decided by the tiers' views, not by who
// has them now (tierRevealsLocked).

// Tier is a class of users, such as guests, members, or the newcomers a
// policy holds back: what its users may do, and which rooms they see. It is
// a value that does not change, made by NewTier, and compared with ==: two
// that NewTier made are different tiers, whatever they say. The zero Tier
// is none. It is never sent: clients see roles, and the tier's Roles.
type Tier struct{ def *tierDef }

// tierDef is what NewTier was given.
type tierDef struct {
	name string
	sees View
	TierOptions
}

// TierOptions are what NewTier takes beside the tier's name and view.
type TierOptions struct {
	// Capabilities are what the tier's users may do; their roles add
	// theirs, as RoleAdmin's do.
	Capabilities []Capability
	// Roles are roles the tier's users are shown with beside those they
	// hold (§3.3.4). Unlike Config.Roles, they are only shown, and grant
	// nothing. Nothing else grants them either: Open refuses Config.Roles
	// with one, Server.Invite an invitation, and an identity's proof grants
	// the others. The role guest (RoleGuest) is reserved too, whatever the
	// tiers show: a guest tier that shows it marks guests, as lobby mode's
	// does, and an account is never shown with it. When a user that shows
	// some joins a room, the room's other members get its current object,
	// with them, after the membership (§3.3.3), as recorded objects, such
	// as a membership's, carry no roles.
	Roles []string
	// Refusal is the text of the denied error a tier's user gets for an
	// action it may not take, "" for the server's own.
	Refusal string
	// Confined ends the text of the denied error that refuses to add a
	// tier's user to a room its view leaves out (room_join with user_id),
	// after the user's user_id, such as "is waiting in the Public Lobby;
	// /welcome them first"; "" for "is limited to other rooms".
	Confined string
}

// NewTier makes a tier, for a policy to declare (Access.Bind), which checks
// it. The store keeps an account's tier by its name: a policy that declares
// a tier of the same name when the server next starts has the account in it.
func NewTier(name string, sees View, options TierOptions) Tier {
	options.Capabilities, options.Roles = slices.Clone(options.Capabilities), slices.Clone(options.Roles)
	return Tier{&tierDef{name, sees, options}}
}

// Name is the tier's name, "" for the zero Tier.
func (t Tier) Name() string {
	if t.def == nil {
		return ""
	}
	return t.def.name
}

// String is Name.
func (t Tier) String() string { return t.Name() }

// View is which rooms a tier's users see, and their default room, where
// they start: EveryRoom, OnlyRooms, or JoinedRooms. The zero View is none
// of them, which no tier may have. A user sees the rooms its tier's view
// and its own scope (SetScope) both hold, on top of the private rooms it is
// in (§4.2.4); a room it does not see is answered like an unknown room.
//
// A new user joins its default room (§3.2), a request without room_id
// addresses it (§3.5.1), ext:command_list asks about it first, and its
// description is the server frame's when no other is set (§3.1). A user
// that a change of tier gives another default room joins it, and so, for
// a default room other than general, does an account that is not in it
// when the server starts.
type View struct {
	kind        viewKind
	defaultRoom string
	rooms       []string
}

type viewKind int

const (
	viewNone viewKind = iota
	viewEvery
	viewOnly
	viewJoined
)

// EveryRoom is the view of every room, those made later included. Its users
// start in the room defaultRoom, "" for the server's default room, general,
// as they do while no room defaultRoom exists, or while it is private.
func EveryRoom(defaultRoom string) View { return View{kind: viewEvery, defaultRoom: defaultRoom} }

// OnlyRooms is the view of the room defaultRoom, where its users start, ""
// for general, the rooms others, and the threads of each, and no room
// besides. Once the extensions have started (Extension.Init), defaultRoom
// must be a room newcomers can be in, neither private nor a thread, or Open
// fails. The
// view's rooms are ones newcomers read: only those who may manage rooms
// (CapManageRooms) edit their records, and links share none of them.
func OnlyRooms(defaultRoom string, others ...string) View {
	return View{kind: viewOnly, defaultRoom: defaultRoom, rooms: append([]string{cmp.Or(defaultRoom, defaultRoomID)}, others...)}
}

// JoinedRooms is the view of the rooms the user is a member of alone. Its
// users start in none, and join none themselves: they see a room once the
// server or another user adds them (Host.Join, room_join with user_id),
// until they leave it.
func JoinedRooms() View { return View{kind: viewJoined} }

// guestTier and memberTier are GuestTier and MemberTier.
var (
	guestTier  = NewTier("guest", EveryRoom(""), TierOptions{Capabilities: everyoneMay})
	memberTier = NewTier("member", EveryRoom(""), TierOptions{Capabilities: everyoneMay})
)

// GuestTier is the tier of a guest (§3.2) without a policy: it sees every
// room, and may write, make rooms and threads, edit rooms, add others to
// them, set an avatar, register for push, and add custom emoji. It is the
// same Tier each time.
func GuestTier() Tier { return guestTier }

// MemberTier is the tier of an account without a policy, whose users see
// and may do what GuestTier's may. It is the same Tier each time.
func MemberTier() Tier { return memberTier }

var everyoneMay = []Capability{CapWrite, CapCreateRoom, CapCreateThread, CapEditRoom, CapAddMembers, CapAvatar, CapPush, CapEmoji}

// roleCapabilities are the capabilities that each role adds to a user's
// tier's (§3.3.4).
var roleCapabilities = map[string][]Capability{
	RoleAdmin:     {CapRemoveMembers, CapDeleteMessages, CapManageRooms, CapServerProfile, CapManageEmoji, CapManageWebhooks},
	RoleModerator: {CapRemoveMembers, CapDeleteMessages, CapManageRooms},
	RoleBot:       {CapWebhooks},
}

// Tiers are the tiers a policy declares (Access.Bind), each with a name of
// its own. Open fails without Guest or Member.
type Tiers struct {
	// Guest is the tier of every guest, such as GuestTier, and of someone
	// who has not signed in where SignUpSchemes lists SchemeGuest, who
	// sees what a guest would. SignUp decides only whether a guest comes
	// in: another tier for one refuses it, as the policy's mistake.
	Guest Tier
	// Member is the tier of an account that has none stored, such as
	// MemberTier: every account from before the policy, and every bot and
	// remote user. An account stored with a tier whose name no tier
	// declared has, as after a rename, has none (Access.SignIn).
	Member Tier
	// Others are the policy's other tiers.
	Others []Tier
}

// Access decides who comes in, and with which tier (Config.Access).
//
// Experimental: this interface, and what it takes and gives, the tiers and
// their views and capabilities, Newcomer, AccessCore, and Arriver, may
// change in ways that break a policy, until servers have used policies of
// their own.
//
// SignUp and SignIn each return the tier someone comes in with, one the
// policy declared (Bind), or an error, which keeps them out: denied, with
// the error's text, unless it is an *Error. Any error refuses, a nil *Error
// in one included. So do the zero Tier and a tier the policy did not
// declare, which the server logs as the policy's mistake.
//
// SignUpSchemes, SignUp, and SignIn run holding the server's lock, perhaps
// for reading, beside other calls: they are quick, safe for concurrent use,
// change nothing, and call no method of a Host, a Server, an AccessCore, or
// anything else that takes the lock. They are the only policy code that
// runs holding it.
type Access interface {
	// Bind hands the policy the server's handle on it, once, as Open
	// starts the server, before it restores its state, and returns the
	// policy's tiers, which stay as they are while the server runs. A
	// policy keeps the handle to set users' tiers later.
	Bind(core *AccessCore) Tiers
	// SignUpSchemes lists the schemes with which anyone may sign up, as
	// the server frame's signup does (§3.2): SchemeGuest to come in as a
	// guest, and SchemeWebAuthn, SchemeEmail, and SchemeExternal to make an
	// account. The server's frames list those of them it offers, and
	// SchemeToken, which only an invitation signs up with, so that no
	// policy lists it (PROTOCOL.md Appendix B.3). It reads
	// them as it starts, once the extensions have, and again after each
	// AccessCore.SignUpSchemesChanged; any other name stops it from
	// starting. The server lets in a newcomer only by a scheme listed, and
	// as SignUp lets it in: a guest, a passkey of someone's own, an email
	// address, or an external identity that is not listed it refuses
	// whatever SignUp answers, unless it is invited or the operator named
	// it (Newcomer.Invited, Newcomer.Preapproved), which SignUp decides of,
	// listed or not. Listing none offers no way to sign up, and still lets
	// in the invited, and those the allowlist or Config.Roles names.
	SignUpSchemes() []string
	// SignUp decides whether a newcomer may come in, after the server's own
	// checks (Config.DisableGuests, the allowlist, SignUpSchemes): a new
	// guest, or a new account, a guest's sign-up's included
	// (Newcomer.From), and one an invitation makes (Newcomer.Invited). The
	// server stores the tier in the change that makes the user; a guest's
	// is Tiers.Guest. Someone who comes in as a guest, or signs up with a
	// passkey of their own, an email address, or an external identity, a
	// guest's included, by a scheme SignUpSchemes leaves out is refused, in
	// the words of SignUp's refusal if it refuses them, as a closed lobby
	// says why; but for an address or identity the invited and the
	// operator's (Newcomer.Invited, Newcomer.Preapproved), which SignUp
	// decides of alone.
	SignUp(n Newcomer) (Tier, error)
	// SignIn decides whether an account that exists may sign in, by any
	// scheme, a session's, device's, or service token's resume, or a
	// webhook's call token (§4.9.4), and whether email sign-in mails a code
	// to its address; and wherever else the server checks that an account
	// may still sign in, such as an upload or a webhook's call. A new
	// account signs in right after SignUp made it, so what SignUp lets in,
	// SignIn must too: a refusal then leaves the account made, and its
	// invitation used. It is asked of every account as the server starts,
	// which signs out those it refuses, but keeps their session and device
	// tokens, refused in its words until it lets them in; and of an account whose roles
	// changed, where a refusal waits for the next sign-in. It is not asked
	// of a user a principal owns (User.Owner). Returning u.Tier lets the
	// account in as it is; another tier is stored as the account's. An
	// account stored with a tier the policy does not declare, as after it
	// renamed one, comes with the zero Tier, and may do nothing: SignIn
	// places it with a tier it declares, and leaves it out with the zero
	// Tier, quietly, as the server warns of such accounts as it starts.
	SignIn(u User) (Tier, error)
}

// Arriver is an Access policy that is told of each newcomer it admitted
// (Access.SignUp) once it is in: a new guest, or a new account. A guest's
// sign-up makes no newcomer: the guest, told of already, becomes the
// account in place (Newcomer.From). Arrived runs once for each, on a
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

// Greeter is an Access policy that tells newcomers how its server takes
// them in: the server frame's welcome (§3.1), which clients show on their
// sign-in screen, where the operator set none (Config.Welcome) and the
// frame's description is not that of the newcomer's default room, whose
// words, which admins edit, greet newcomers then. Greeting is that text,
// in CommonMark, given the schemes the server frames list to sign up with
// (§3.2), or "" for none. The server asks it with SignUpSchemes, as it
// starts and after each AccessCore.SignUpSchemesChanged, and holds its
// lock as it does: it is quick, changes nothing, and calls nothing that
// takes the lock. Every connection gets a new server frame when the text
// changes.
type Greeter interface {
	Greeting(signup []string) string
}

// The schemes a policy names (§3.2), in Access.SignUpSchemes and
// Newcomer.Scheme. SchemeToken is only a Newcomer's: an invitation's,
// presented with the token scheme (PROTOCOL.md Appendix B.3), which only
// whoever holds one may use.
const (
	SchemeGuest    = "guest"
	SchemeWebAuthn = "webauthn"
	SchemeEmail    = "email"
	SchemeExternal = "external"
	SchemeToken    = "token"
)

// Newcomer is someone the server has no account for yet, coming in
// (Access.SignUp): a guest, or someone signing up for an account.
type Newcomer struct {
	// Scheme is the scheme the newcomer signs up with (§3.2): SchemeGuest
	// for a guest, SchemeToken for an invitation presented with the token
	// scheme alone, or that of the identity that makes the account, such
	// as SchemeEmail, and Identity that identity. Identity is empty for a
	// guest, for an invitation's token, and for a passkey's sign-up that
	// SignUpSchemes leaves out, which the server refuses whatever SignUp
	// answers, in the words of its refusal; so it does an email or external
	// sign-up SignUpSchemes leaves out, unless Invited or Preapproved.
	Scheme   string
	Identity Principal
	// Invited reports an invitation's admission (Server.Invite), which
	// lets in whom the server's own checks do not.
	Invited bool
	// Preapproved reports an identity the operator let in before it has an
	// account: one on the allowlist (Registrar.RestrictSignIn), or granted
	// a role by Config.Roles.
	Preapproved bool
	// From is the guest whose sign-up makes it an account, in place: the
	// account keeps the guest's user_id and rooms (§3.2.2), and takes the
	// tier SignUp gives it. It is nil for none.
	From *User
}

// Capability is an action that a tier grants (TierOptions.Capabilities), or
// a role, such as CapCreateRoom: one of those the server checks, listed
// below.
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
	// confined to some rooms sees (OnlyRooms), such as lobby mode's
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

// tierState is a tier as the server keeps it, the same one while it runs.
type tierState struct {
	Tier
	caps capSet
	// defaultRoom is the room_id of the view's default room, "" for
	// general; and joined reports a view of the rooms its users are in
	// (JoinedRooms), who start in none.
	defaultRoom string
	joined      bool
	// scope is the tier's part of its users' view (View), nil for no limit.
	scope *rooms.Scope
	// roles are TierOptions.Roles, normalized.
	roles []string
}

func newTierState(t Tier) (*tierState, error) {
	if t.Name() == "" {
		return nil, errors.New("a tier has no name")
	}
	caps, err := capSetOf(t.def.Capabilities)
	if err != nil {
		return nil, fmt.Errorf("the tier %q: %w", t, err)
	}
	sees := t.def.sees
	for _, id := range append(slices.Clone(sees.rooms), cmp.Or(sees.defaultRoom, defaultRoomID)) {
		if !validID(id) {
			return nil, fmt.Errorf("the tier %q sees %q, which is no room_id", t, id)
		}
	}
	ts := &tierState{Tier: t, caps: caps, defaultRoom: sees.defaultRoom, joined: sees.kind == viewJoined, roles: normalizeRoles(t.def.Roles)}
	if ts.defaultRoom == defaultRoomID {
		ts.defaultRoom = ""
	}
	switch sees.kind {
	case viewEvery:
	case viewOnly:
		ts.scope = rooms.NewScope(sees.rooms, true)
	case viewJoined:
		ts.scope = rooms.JoinedScope()
	default:
		return nil, fmt.Errorf("the tier %q does not say which rooms it sees: EveryRoom, OnlyRooms, or JoinedRooms", t)
	}
	return ts, nil
}

// accessState is the server's tiers and access policy.
type accessState struct {
	// policy is Config.Access, nil for none.
	policy Access
	// tiers are the policy's tiers (Tiers), or the defaults, by name;
	// guest and member are those of a user that has none stored.
	tiers         map[string]*tierState
	guest, member *tierState
	// unplaced is the tier of an account whose stored tier the policy does
	// not declare (tierOfLocked), nil without a policy: the zero Tier,
	// which grants nothing and sees the rooms the account is in, until the
	// policy's SignIn places it.
	unplaced *tierState
	// reserved are the roles the tiers show (TierOptions.Roles), and guest
	// (RoleGuest), which nothing may grant.
	reserved []string
	// defaultRooms are the room_ids of the tiers' default rooms (View) but
	// general, sorted, nil for none; limited are the tiers whose view limits what
	// their users see (tierRevealsLocked); and unshared is the scope of the
	// rooms that links' users see: every room but those a confined tier
	// sees (confinedLocked), nil for every room.
	defaultRooms []string
	limited      []*tierState
	unshared     *roomScope
	// signUpSchemes are the schemes the policy lists to sign up with, as
	// the server read them last (readSignUpSchemesLocked).
	signUpSchemes map[string]bool
	// offered is what the server frames offer newcomers as of the last
	// frames sent to every connection (offeredLocked).
	offered offered
}

// offered is what the server frame offers whoever has not signed in, as
// the access policy decides it: guests (§3.2), and sign-up.
type offered struct {
	// open reports that a passkey of someone's own makes an account
	// (signUpLocked).
	open bool
	// signup lists the schemes that make an account (serverParams).
	signup string
	// newcomer is the tier a new guest gets, nil when there are none.
	newcomer *tierState
	// welcome is the policy's words for newcomers (Greeter), or "".
	welcome string
}

// setAccess binds the server's access policy, and takes the tiers it
// declares, or the defaults without one, and what follows from them.
func (s *Server) setAccess(config Config) error {
	a := &s.access
	a.policy = config.Access
	tiers := Tiers{Guest: guestTier, Member: memberTier}
	if a.policy != nil {
		tiers = a.policy.Bind(&AccessCore{s: s})
	}
	switch (Tier{}) {
	case tiers.Guest:
		return errors.New("Config.Access declares no tier for guests (Tiers.Guest)")
	case tiers.Member:
		return errors.New("Config.Access declares no tier for members (Tiers.Member)")
	}
	a.tiers, a.reserved = make(map[string]*tierState), []string{RoleGuest}
	var confined []string
	for _, t := range append([]Tier{tiers.Guest, tiers.Member}, tiers.Others...) {
		ts, err := newTierState(t)
		if err != nil {
			return fmt.Errorf("Config.Access: %w", err)
		}
		if a.tiers[t.Name()] != nil {
			return fmt.Errorf("Config.Access declares two tiers named %q", t)
		}
		a.tiers[t.Name()] = ts
		a.reserved = append(a.reserved, ts.roles...)
		if ts.defaultRoom != "" {
			a.defaultRooms = append(a.defaultRooms, ts.defaultRoom)
		}
		if ts.scope != nil {
			a.limited = append(a.limited, ts)
		}
		confined = append(confined, t.def.sees.rooms...)
	}
	a.guest, a.member = a.tiers[tiers.Guest.Name()], a.tiers[tiers.Member.Name()]
	if a.policy != nil {
		a.unplaced = &tierState{joined: true, scope: rooms.JoinedScope()}
	}
	slices.Sort(a.defaultRooms)
	a.defaultRooms = slices.Compact(a.defaultRooms)
	a.unshared = rooms.ScopeWithout(confined)
	// What newcomers are offered, which the extensions' Init may ask of
	// (Host.Public), before sign-in starts and reads the policy's
	// schemes, and takes it, again.
	if err := s.readSignUpSchemesLocked(); err != nil {
		return err
	}
	a.offered = s.offeredLocked()
	return nil
}

// declaredLocked is the tier t as the server keeps it, nil for one the
// policy did not declare.
func (s *Server) declaredLocked(t Tier) *tierState {
	if ts := s.access.tiers[t.Name()]; ts != nil && ts.Tier == t {
		return ts
	}
	return nil
}

// checkDefaultRoomsLocked checks, once the extensions have started, that each tier
// that sees some rooms alone (OnlyRooms) starts its users in a room they
// see: one that exists, and is neither private nor a thread.
func (s *Server) checkDefaultRoomsLocked() error {
	for _, t := range s.access.limited {
		if t.joined {
			continue
		}
		id := cmp.Or(t.defaultRoom, defaultRoomID)
		r := s.rooms.Get(id)
		if r == nil {
			return fmt.Errorf("the tier %q starts its users in the room %q, which does not exist (Host.SeedRoom makes one)", t, id)
		}
		if everyone, _ := r.Audience(); !everyone || r.Parent() != nil {
			return fmt.Errorf("the tier %q starts its users in the room %q, which is private or a thread", t, id)
		}
	}
	return nil
}

// tierOfLocked is u's tier: the one stored with it if a tier of that name
// is declared, else the policy's for guests, for a guest or someone who has
// not signed in (nil), and for members, for an account. An account whose
// stored tier the policy does not declare, as after it renamed one, has
// none (unplaced), and may not sign in until the policy's SignIn places
// it (signInTierLocked). Without a policy every tier stored is undeclared,
// and its accounts are members: so a server that
// drops a policy lets its users do what
// everyone does, and keeps their tiers for when it declares them again.
func (s *Server) tierOfLocked(u *userState) *tierState {
	if u != nil && u.Tier != "" {
		if t := s.access.tiers[u.Tier]; t != nil {
			return t
		}
		if s.access.unplaced != nil && u.Account() && !u.Owned() {
			return s.access.unplaced
		}
	}
	return s.defaultTierLocked(u)
}

// warnUndeclaredLocked logs the accounts whose stored tier the policy does
// not declare, as after it renamed one, and that its SignIn did not place
// as the server started: they may not sign in (tierOfLocked).
func (s *Server) warnUndeclaredLocked() {
	missing := make(map[string]int)
	for _, u := range s.users.All() {
		if u.Tier != "" && u.Account() && s.access.tiers[u.Tier] == nil {
			missing[u.Tier]++
		}
	}
	for _, name := range slices.Sorted(maps.Keys(missing)) {
		s.logger.Warn("apron: accounts have a tier the access policy does not declare, and may not sign in until its SignIn gives them one", "tier", name, "accounts", missing[name])
	}
}

// defaultTierLocked is the tier of u when it has none stored.
func (s *Server) defaultTierLocked(u *userState) *tierState {
	if u != nil && u.Account() {
		return s.access.member
	}
	return s.access.guest
}

// refreshCapsLocked takes again u's tier (User.Tier) and what u may do
// (capsOfLocked), which permitsLocked reads.
func (s *Server) refreshCapsLocked(u *userState) {
	u.tier, u.caps = s.tierOfLocked(u).Tier, s.capsOfLocked(u)
}

// capsOfLocked is what u may do: its tier's capabilities and its roles'.
func (s *Server) capsOfLocked(u *userState) capSet {
	caps := s.tierOfLocked(u).caps
	for _, role := range u.roles {
		added, _ := capSetOf(roleCapabilities[role])
		caps |= added
	}
	return caps
}

// permitsLocked reports whether u may do c, as its tier and roles grant
// it, as the server keeps it (refreshCapsLocked): a user that is being
// made, which it does not keep yet for, it asks of afresh.
func (s *Server) permitsLocked(u *userState, c Capability) bool {
	if u.tier == (Tier{}) {
		return s.capsOfLocked(u).has(c)
	}
	return u.caps.has(c)
}

// refusedLocked is the error that refuses u an action it may not take:
// its tier's Refusal, else fallback.
func (s *Server) refusedLocked(u *userState, fallback *Error) *Error {
	if t := s.tierOfLocked(u); t.def != nil && t.def.Refusal != "" {
		return Denied(t.def.Refusal)
	}
	return fallback
}

// outsideRefusalLocked refuses to add u to r, which it may not see: in the words
// of u's tier (TierOptions.Confined) when its view leaves r out.
func (s *Server) outsideRefusalLocked(u *userState, r *roomState) *Error {
	text := "is limited to other rooms"
	if t := s.tierOfLocked(u); t.def != nil && t.def.Confined != "" && !r.InScope(t.scope) {
		text = t.def.Confined
	}
	return Denied(u.id + " " + text)
}

// viewOfLocked is what u may see as scopes go: its own scope met with its
// tier's (View), and for a link's user with the rooms links' users see (confinedLocked).
func (s *Server) viewOfLocked(u *userState) *roomScope {
	view := rooms.Both(u.Scope, s.tierOfLocked(u).scope)
	if linkUser(u) {
		view = rooms.Both(view, s.access.unshared)
	}
	return view
}

// refreshShownLocked takes again the roles u's user objects carry: those
// it holds, and those its tier shows (TierOptions.Roles), but guest
// (RoleGuest) for an account; and reports whether they changed
// (shownRoles).
func (s *Server) refreshShownLocked(u *userState) bool {
	before := u.shownRoles()
	tierRoles := s.tierOfLocked(u).roles
	var display []string
	switch {
	case len(tierRoles) == 0:
	case !u.Account():
		// A guest holds no roles.
		display = slices.Clone(tierRoles)
	default:
		display = slices.DeleteFunc(append(slices.Clone(u.roles), tierRoles...), func(role string) bool { return role == RoleGuest })
	}
	slices.Sort(display)
	u.displayRoles = slices.Compact(display)
	return !slices.Equal(before, u.shownRoles())
}

// accessLocked gives a guest being made the tier t, and takes what it may
// do, sees, and is shown with, before anyone is told of it.
func (s *Server) accessLocked(u *userState, t *tierState) {
	s.storeTierLocked(u, t)
	s.refreshCapsLocked(u)
	s.refreshShownLocked(u)
	u.view = s.viewOfLocked(u)
}

// storeTierLocked stores t as u's tier, and reports whether that changed
// u's. The server's own tiers (GuestTier, MemberTier) are stored as "" when
// they are u's default (defaultTierLocked), as without a policy; a policy's
// by name, its default included, so that a policy that later declares
// another default does not move those who were given this one.
func (s *Server) storeTierLocked(u *userState, t *tierState) bool {
	name := t.Name()
	if t == s.defaultTierLocked(u) && (t.Tier == guestTier || t.Tier == memberTier) {
		name = ""
	}
	changed := u.Tier != name
	u.Tier = name
	return changed
}

// AccessCore is the server's handle on its access policy (Access.Bind),
// through which the policy changes users' tiers. Its methods take the
// server's lock, so they may be called from any goroutine, such as a
// policy's timer, or an extension's command or Host.Go, but never from
// SignUpSchemes, SignUp, or SignIn, which run holding the lock, nor while
// holding anything they wait for. While Bind runs, SetTier is an error,
// and SignUpSchemesChanged does nothing.
type AccessCore struct{ s *Server }

// lock takes the server's lock, and reports false, without it, while the
// server has no store yet to take a change (Access.Bind).
func (a *AccessCore) lock() bool {
	a.s.mu.Lock()
	if a.s.store == nil {
		a.s.mu.Unlock()
		return false
	}
	return true
}

// ErrNoSuchUser is the error of a call about a user that does not exist,
// such as a guest that is gone (§3.2).
var ErrNoSuchUser = errors.New("apron: no such user")

// ErrTierChanged is AccessCore.SetTier's error when the user's tier is not
// the one the caller expected: another change came first, such as the
// guest's sign-up, or another SetTier.
var ErrTierChanged = errors.New("apron: the user's tier changed")

// SetTier gives the user the tier to, if its tier is from now (User.Tier),
// and applies what changes with it (retierLocked); otherwise it changes
// nothing and returns ErrTierChanged, so that a policy that decided from
// what it read of the user decides again. It returns once the tier is
// stored, ErrNoSuchUser for a user that does not exist, and another error
// for a tier the policy did not declare (Access.Bind), but from may be the
// zero Tier of an account stored with a tier it does not declare
// (Access.SignIn). A guest's tier lasts as long as the guest.
func (a *AccessCore) SetTier(ctx context.Context, userID string, from, to Tier) error {
	s := a.s
	if !a.lock() {
		return errors.New("apron: SetTier before the server has the access policy's tiers")
	}
	next := s.declaredLocked(to)
	if next == nil || from != (Tier{}) && s.declaredLocked(from) == nil {
		s.unlock()
		return fmt.Errorf("apron: SetTier from %q to %q: the access policy did not declare both tiers", from, to)
	}
	u := s.users.Get(userID)
	switch {
	case u == nil:
		s.unlock()
		return ErrNoSuchUser
	case s.tierOfLocked(u).Tier != from:
		s.unlock()
		return ErrTierChanged
	}
	s.setTierLocked(u, next)
	f := s.newFenceLocked()
	s.unlock()
	return f.Wait(ctx)
}

// SignUpSchemesChanged tells the server that the policy lists other
// schemes to sign up with (Access.SignUpSchemes), which it reads again:
// every connection gets a new server frame if that changed what the frames
// offer (§3.1), and the server frame of a connection that signs in
// follows. A name the server does not know it logs, and leaves out.
func (a *AccessCore) SignUpSchemesChanged() {
	if a.lock() {
		defer a.s.unlock()
		if err := a.s.readSignUpSchemesLocked(); err != nil {
			a.s.logger.Error("apron: " + err.Error())
		}
		a.s.offerChangedLocked()
	}
}

// readSignUpSchemesLocked reads the schemes the access policy lists to sign
// up with (Access.SignUpSchemes), and keeps those the server knows; an
// error names any other.
func (s *Server) readSignUpSchemesLocked() error {
	if s.access.policy == nil {
		return nil
	}
	listed := make(map[string]bool)
	var unknown []string
	for _, scheme := range s.access.policy.SignUpSchemes() {
		switch scheme {
		case SchemeGuest, SchemeWebAuthn, SchemeEmail, SchemeExternal:
			listed[scheme] = true
		default:
			unknown = append(unknown, scheme)
		}
	}
	s.access.signUpSchemes = listed
	if len(unknown) > 0 {
		return fmt.Errorf("the access policy lists schemes to sign up with that there are not: %q", unknown)
	}
	return nil
}

// listsLocked reports whether anyone may sign up with scheme, as the access
// policy lists it (Access.SignUpSchemes): every scheme without a policy.
func (s *Server) listsLocked(scheme string) bool {
	return s.access.policy == nil || s.access.signUpSchemes[scheme]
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
	signup := s.signupSchemesLocked(s.authSchemesLocked())
	o := offered{open: s.signUpLocked().Open, signup: strings.Join(signup, " ")}
	if s.guestsAllowedLocked() {
		o.newcomer = s.access.guest
	}
	if greeter, ok := s.access.policy.(Greeter); ok {
		o.welcome = greeter.Greeting(signup)
	}
	return o
}

// newcomerTierLocked is the tier of someone who has not signed in: the one
// a new guest gets, nil when there are no guests.
func (s *Server) newcomerTierLocked() *tierState { return s.access.offered.newcomer }

// setTierLocked stores t as u's tier, and applies what changes with it
// (retierLocked).
func (s *Server) setTierLocked(u *userState, t *tierState) {
	from := s.tierOfLocked(u)
	if s.storeTierLocked(u, t) {
		s.retierLocked(u, from)
	}
}

// retierLocked applies a change of u's tier: what it may do; the roles it is shown with, told as any
// change of u (§3.3.3); what it sees (viewChangedLocked), which takes it
// out of the rooms it no longer sees and tells it of the threads of its
// rooms that it sees now; its webhooks, which stop calling if it may no
// longer have them; its writes, which end where it may no longer make them
// (writeAllowedLocked); its server frame; and its default room, which it
// joins when that of from, its tier before, was another
// (joinNewDefaultRoomLocked).
func (s *Server) retierLocked(u *userState, from *tierState) {
	before := u.views()
	s.refreshCapsLocked(u)
	s.applyAccessLocked(u, s.refreshShownLocked(u), nil, before)
	s.joinNewDefaultRoomLocked(u, from)
}

// applyAccessLocked applies a change of what u may do and see, which
// refreshCapsLocked and refreshShownLocked took again, after a change of
// its tier or roles (retierLocked, rolesChangedLocked), or a guest's
// sign-up that made it an account (addProvenLocked): with notify, the
// change of its user objects since before (§3.3.3), but to except, whose
// result carries it; then the rest that retierLocked says but its default
// room, which the caller joins it to (joinNewDefaultRoomLocked).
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

// defaultRoomIDLocked is the room_id of u's default room (View), "" for
// general; u is nil for someone who has not signed in, whose default room
// is a new guest's.
func (s *Server) defaultRoomIDLocked(u *userState) string {
	if len(s.access.defaultRooms) == 0 {
		return ""
	}
	if u == nil {
		if t := s.newcomerTierLocked(); t != nil {
			return t.defaultRoom
		}
		return ""
	}
	return s.tierOfLocked(u).defaultRoom
}

// defaultRoomLocked is u's default room (View), where it starts, and what
// requests without room_id address: the server's default room unless its
// tier names another that exists and is not private, whoever is in it: a
// tier's default room adds nobody to a private room, and what a user sends
// without a room_id goes where its server frame says, whether or not it is
// in one.
// u is nil for someone who has not signed in.
func (s *Server) defaultRoomLocked(u *userState) *roomState {
	if id := s.defaultRoomIDLocked(u); id != "" {
		if r := s.rooms.Get(id); r != nil {
			if everyone, _ := r.Audience(); everyone {
				return r
			}
		}
	}
	return s.rooms.Get(defaultRoomID)
}

// isDefaultRoomLocked reports whether r is some tier's default room
// (View), whose description is the server frame's for its users.
func (s *Server) isDefaultRoomLocked(r *roomState) bool {
	_, found := slices.BinarySearch(s.access.defaultRooms, r.ID())
	return found
}

// roomFor is the room_id a request of c's addresses: roomID, or without
// one (§3.5.1) its user's default room (defaultRoomLocked). The caller
// does not hold s.mu, which it takes only while some tier has a default
// room of its own: the tiers do not change while the server runs.
func (s *Server) roomFor(c *client, roomID string) string {
	if roomID != "" {
		return roomID
	}
	if len(s.access.defaultRooms) == 0 {
		return defaultRoomID
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if r := s.defaultRoomLocked(c.user); r != nil {
		return r.ID()
	}
	return defaultRoomID
}

// joinNewDefaultRoomLocked joins u to its default room when its tier
// before, from, had another default room or none (JoinedRooms), as after a
// change of tier (retierLocked) or a guest's sign-up: when it
// sees the room and is not in it, it joins, and a room_list with a
// latest_log_id from before then, its join included, lists in full, with
// the top-level rooms it sees now (§4.2.1). A tier that sees joined rooms
// alone (JoinedRooms) joins it nowhere.
func (s *Server) joinNewDefaultRoomLocked(u *userState, from *tierState) {
	if t := s.tierOfLocked(u); t.joined || t.defaultRoom == from.defaultRoom && !from.joined {
		return
	}
	r := s.defaultRoomLocked(u)
	if r == nil || u.joined[r.ID()] != nil || !r.AddableFor(u) {
		return
	}
	s.joinLocked(u, r)
	u.ViewChanged = s.log.LastIssued()
	s.users.Touch(u.id)
}

// rejoinDefaultRoomsLocked joins each account to its tier's default room
// (View), when it is not in it, as the server starts: so an account is in
// its default room, as when the room was made since it was last in, or it
// left it while its tier had another.
func (s *Server) rejoinDefaultRoomsLocked() {
	if len(s.access.defaultRooms) == 0 {
		return
	}
	for _, u := range s.users.All() {
		t := s.tierOfLocked(u)
		if t.defaultRoom == "" || !u.Account() {
			continue
		}
		if r := s.rooms.Get(t.defaultRoom); r != nil && u.joined[r.ID()] == nil && r.AddableFor(u) {
			s.joinLocked(u, r)
		}
	}
}

// newcomerSeesLocked reports whether a newcomer sees r: someone who signs
// in as a guest, which the server lets anyone do (Config.DisableGuests,
// Registrar.RestrictSignIn, Access.SignUpSchemes), and then sees a room that is
// not restricted, and that a new guest's tier takes in.
func (s *Server) newcomerSeesLocked(r *roomState) bool {
	t := s.newcomerTierLocked()
	if t == nil {
		return false
	}
	everyone, _ := r.Audience()
	return everyone && !t.joined && r.InScope(t.scope)
}

// revealsLocked reports whether a record in r that names to, such as a
// reply in r to a message in to, whose snapshot r logs, would reach
// someone who cannot see to: a private room's outsiders
// (rooms.Room.RevealsTo), or a tier's users (tierRevealsLocked).
func (s *Server) revealsLocked(r, to *roomState) bool {
	return r.RevealsTo(to) || s.tierRevealsLocked(r, to)
}

// tierRevealsLocked reports whether some tier's users may see r but not
// to, as the tiers' views say (OnlyRooms), whoever has the tier now: so
// that a record in r that names to reaches none of them, those who have it
// later included, as a newcomer who reads the Lobby's history of lobby mode
// once it opens. The users of a tier that sees joined rooms (JoinedRooms)
// see those they are in, so for that tier it asks about r's members of it
// now, as rooms.Room.RevealsTo asks about a private room's.
func (s *Server) tierRevealsLocked(r, to *roomState) bool {
	if r == to {
		return false
	}
	for _, t := range s.access.limited {
		switch {
		case !r.InScope(t.scope):
		case !to.InScope(t.scope):
			return true
		case t.joined:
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
// rooms sees (OnlyRooms), with its threads: a room newcomers may see,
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

// admitNewLocked asks the policy whether the newcomer n may come in, after
// the server's own checks, and with which tier (Access.SignUp), never nil
// without an error. Its refusal is an *Error of code, unless it is one
// already. With no policy, everyone comes in, with the default tier. An
// email address or external identity makes an account only by a scheme
// the policy lists (Access.SignUpSchemes), as the server frames offer it,
// unless an invitation or the operator lets it in: the policy's own
// refusal comes first.
func (s *Server) admitNewLocked(n Newcomer, code int) (*tierState, *Error) {
	if s.access.policy == nil {
		if n.Scheme == SchemeGuest {
			return s.access.guest, nil
		}
		return s.access.member, nil
	}
	t, err := s.access.policy.SignUp(n)
	tier, refusal := s.answerLocked(t, err, code)
	if refusal == nil && (n.Scheme == SchemeEmail || n.Scheme == SchemeExternal) && !s.listsLocked(n.Scheme) && !n.Invited && !n.Preapproved {
		return nil, &Error{Code: code, Message: "This server takes no sign-ups this way; ask an admin for an invite link"}
	}
	return tier, refusal
}

// answerLocked is what a policy answered (Access): the tier t as the server
// keeps it, or a refusal, which every answer is but one of a tier the
// policy declared, with no error.
func (s *Server) answerLocked(t Tier, err error, code int) (*tierState, *Error) {
	if err == nil {
		if ts := s.declaredLocked(t); ts != nil {
			return ts, nil
		}
		s.logger.Error("apron: refused someone the access policy lets in with a tier it did not declare, or none", "tier", t.Name())
	}
	return nil, asError(err, code, "You may not sign in to this server")
}

// asError is a policy's refusal as the server replies with it: err as it is
// if it is an *Error, else with code and its text, or with fallback for nil
// and for a nil *Error, as a policy's helper may return it. It is never
// nil.
func asError(err error, code int, fallback string) *Error {
	e, ok := errors.AsType[*Error](err)
	switch {
	case e != nil:
		return e
	case ok || err == nil:
		return &Error{Code: code, Message: fallback}
	}
	return &Error{Code: code, Message: err.Error()}
}

// newcomerLocked is a newcomer of an identity a scheme proved, from a
// guest's sign-up when from is not nil, as the policy sees it.
func (s *Server) newcomerLocked(id authn.Identity, from *userState) Newcomer {
	n := Newcomer{Scheme: id.Scheme, Preapproved: s.preapprovedLocked(id)}
	if id != (authn.Identity{}) {
		n.Identity = principalOf(id)
	}
	if from != nil {
		user := userViewOf(from)
		n.From = &user
	}
	return n
}

// signInTierLocked asks the policy whether the account u may sign in
// (Access.SignIn), and returns the tier it gives, nil to keep its own,
// or its refusal. A user a principal owns is not asked about.
func (s *Server) signInTierLocked(u *userState) (*tierState, *Error) {
	if s.access.policy == nil || !u.Account() || u.Owned() {
		return nil, nil
	}
	user := userViewOf(u)
	t, err := s.access.policy.SignIn(user)
	switch {
	case err == nil && t == user.Tier && t != (Tier{}) && u.Tier != "":
		// Its own. An account with none stored is given the members' by
		// name (storeTierLocked).
		return nil, nil
	case err == nil && t == (Tier{}) && s.tierOfLocked(u) == s.access.unplaced:
		// One whose stored tier the policy does not declare, left where it
		// stands: out, as the server logged as it started
		// (warnUndeclaredLocked).
		return nil, notAdmitted()
	}
	return s.answerLocked(t, err, CodeDenied)
}

// preapprovedLocked reports whether the operator let an identity in ahead
// (Newcomer.Preapproved): on the allowlist, or granted a role by
// Config.Roles.
func (s *Server) preapprovedLocked(id authn.Identity) bool {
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
// as another user's add, for a user whose tier sees joined rooms alone
// (JoinedRooms): the room's members, the user's connections included,
// receive the logged membership, and its connections room_update joined. A
// room the user would not see once in it, a private one it is not in
// included, is an error, and so is one another user removed a remote user
// from (ext:remote); joining a room the user is in changes nothing. It
// returns once the membership is stored.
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
// a policy whose tiers start users in a room of its own needs (View):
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
	e := asError(err, CodeDenied, "The server closed this connection")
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
