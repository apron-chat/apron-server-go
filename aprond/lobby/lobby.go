// Package lobby is the access policy of aprond's lobby and private modes
// (SERVER.md, Access modes), an aprond.AccessPolicy that is an extension
// too, for its commands. A server is public by default, where anyone may
// sign in as a guest and see every room that is not private, and needs no
// policy for it; in private mode nobody signs themselves up; in lobby mode
// newcomers see one room, the Lobby, and its threads, until an admin or
// moderator welcomes them in.
//
//	access, err := lobby.New(lobby.Config{Mode: lobby.ModeLobby})
//	...
//	config.Access = access
//	server, err := aprond.Open(config)
//
// In lobby mode the users limited to the Lobby, restricted users, are
// guests, and waiting accounts: accounts that signed themselves up there,
// whose tier is waiting (aprond.AccessCore.SetTier), which the store keeps.
// A guest's welcome, the tier welcomed, lasts as long as the guest.
// Admins, moderators, and the users a principal owns, such as an
// extension's bots, are never limited, so a server that starts in lobby
// mode can grant its first admin with aprond.Config.Roles. Where a user
// stands shows as a role beside its name (§3.3.4), waiting or welcomed,
// which nothing may grant (aprond.RoleShower). Whether the Lobby is closed
// to newcomers (/lobby) is kept in the extension's store.
package lobby

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"unicode"

	"github.com/apron-chat/apron-server-go/aprond"
)

// Mode is who may see what before being admitted.
type Mode string

const (
	// ModeLobby lets anyone sign in as a guest, or sign up, and see the
	// Lobby (Config.Room) and its threads, until an admin or moderator
	// welcomes them in with /welcome.
	ModeLobby Mode = "lobby"
	// ModePrivate offers no guests, and nobody signs themselves up: a new
	// account needs an invitation (aprond.Server.Invite), or an identity
	// the operator names, on an extension's allowlist
	// (aprond.Registrar.RestrictSignIn) or granted a role
	// (aprond.Config.Roles). /welcome lets in the waiting accounts lobby
	// mode left, which may not sign in until then.
	ModePrivate Mode = "private"
)

// DefaultRoom is the Lobby's room_id unless Config.Room names another.
const DefaultRoom = "lobby"

// Title is the title of a Lobby the policy creates.
const Title = "Public Lobby"

// Where a user stands, its tier (aprond.AccessUser.Tier), which shows as a
// role beside its name.
const (
	// TierWaiting is the tier of a guest in lobby mode, and of an account
	// that signed itself up there, until someone welcomes it in.
	TierWaiting = "waiting"
	// TierWelcomed is the tier of a guest that was welcomed, which becomes
	// a member once it signs up.
	TierWelcomed = "welcomed"
)

// Config is the policy's configuration.
type Config struct {
	// Mode is lobby or private.
	Mode Mode
	// Room is the Lobby's room_id, DefaultRoom when empty. In lobby mode
	// the policy creates it, titled Title, unless a room with that room_id
	// exists, which then becomes the Lobby as it is. In private mode it
	// names the room the waiting accounts of lobby mode were in.
	Room string
}

// Access is the policy of a server in lobby or private mode, and the
// extension "lobby", which adds its commands: /welcome, and /lobby in
// lobby mode. aprond.Open adds it to the server's extensions, first,
// when it is Config.Access. Its methods but Welcome, Waiting, and Open are
// the server's, which calls them holding its lock.
type Access struct {
	aprond.DefaultAccess
	mode Mode
	room string
	// closed reports that the Lobby is closed to newcomers (/lobby), which
	// the policy's methods read under the server's lock, and /lobby
	// changes outside it.
	closed atomic.Bool
	core   *aprond.AccessCore
	host   atomic.Pointer[aprond.Host]
}

// New is the policy of config.
func New(config Config) (*Access, error) {
	switch config.Mode {
	case ModeLobby, ModePrivate:
	default:
		return nil, fmt.Errorf("unknown access mode %q: use lobby or private, or no policy for public", config.Mode)
	}
	if config.Room == "" {
		config.Room = DefaultRoom
	}
	if strings.IndexFunc(config.Room, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return nil, fmt.Errorf("the lobby room %q is no room_id: it may not be empty, or contain whitespace or control characters", config.Room)
	}
	return &Access{mode: config.Mode, room: config.Room}, nil
}

// Mode is the policy's mode.
func (a *Access) Mode() Mode { return a.mode }

// Room is the Lobby's room_id.
func (a *Access) Room() string { return a.room }

// Name is the extension's name.
func (*Access) Name() string { return "lobby" }

// Bind keeps the server's handle on the policy.
func (a *Access) Bind(core *aprond.AccessCore) { a.core = core }

// moderates reports an admin or a moderator.
func moderates(u aprond.AccessUser) bool {
	return u.HasRole(aprond.RoleAdmin) || u.HasRole(aprond.RoleModerator)
}

// restricted reports a user limited to the Lobby, in lobby mode: someone
// who has not signed in, a guest, and a waiting account; never an admin,
// a moderator, or a user a principal owns.
func (a *Access) restricted(u aprond.AccessUser) bool {
	switch {
	case a.mode != ModeLobby:
		return false
	case !u.SignedIn():
		return true
	case u.Owner() != "" || moderates(u):
		return false
	}
	return !u.Account() || u.Tier() == TierWaiting
}

// waitingAccount reports an account waiting to be welcomed in: one that
// signed itself up in lobby mode, and is not an admin or moderator, or a
// user a principal owns. In private mode it may not sign in.
func waitingAccount(u aprond.AccessUser) bool {
	return u.Account() && u.Tier() == TierWaiting && u.Owner() == "" && !moderates(u)
}

// inLobby reports whether r is the Lobby, or one of its threads at any
// depth.
func (a *Access) inLobby(r aprond.AccessRoom) bool {
	for ; r.Valid(); r = r.Parent() {
		if r.ID() == a.room {
			return true
		}
	}
	return false
}

// Visible limits restricted users to the Lobby and its threads.
func (a *Access) Visible(u aprond.AccessUser, r aprond.AccessRoom) bool {
	return !a.restricted(u) || a.inLobby(r)
}

// May lets restricted users write in what they see, and keep an avatar and
// push registrations if they are accounts, but not start rooms or threads,
// edit rooms, add others to rooms, or add or remove custom emoji; and only
// admins and moderators edit the Lobby itself, which everyone sees.
func (a *Access) May(u aprond.AccessUser, c aprond.Capability, r aprond.AccessRoom) bool {
	if a.restricted(u) {
		switch c {
		case aprond.CapAvatar, aprond.CapPush:
			// A guest in the Lobby lasts as long as its connection.
			if !u.Account() {
				return false
			}
		case aprond.CapEmoji, aprond.CapCreateRoom, aprond.CapCreateThread, aprond.CapEditRoom, aprond.CapAddMembers:
			return false
		}
	} else if a.mode == ModeLobby && c == aprond.CapEditRoom && r.ID() == a.room && !moderates(u) {
		return false
	}
	return a.DefaultAccess.May(u, c, r)
}

// Refusal says why May refuses.
func (a *Access) Refusal(u aprond.AccessUser, c aprond.Capability, r aprond.AccessRoom) error {
	if !a.restricted(u) {
		if a.mode == ModeLobby && c == aprond.CapEditRoom && r.ID() == a.room {
			return aprond.Denied("Only admins and moderators can edit the " + Title)
		}
		return nil
	}
	var what string
	switch c {
	case aprond.CapCreateRoom, aprond.CapCreateThread:
		what = "start a room or a thread"
	case aprond.CapEditRoom:
		what = "edit rooms"
	case aprond.CapAddMembers:
		what = "add others to a room"
	case aprond.CapEmoji, aprond.CapManageEmoji:
		// Custom emoji show to everyone, past the Lobby.
		what = "add or remove custom emoji"
	case aprond.CapAvatar:
		what = "set an avatar as a guest"
	case aprond.CapPush:
		what = "register for push as a guest"
	default:
		return nil
	}
	return aprond.Denied("In the " + Title + " you may not " + what + " until an admin or moderator welcomes you in")
}

// MayMove refuses a move across the Lobby's edge: restricted users see the
// Lobby and no other room, so a move either way would show them the other
// room's room_id, or take a message out of their sight.
func (a *Access) MayMove(_ aprond.AccessUser, from, to aprond.AccessRoom) error {
	if a.mode == ModeLobby && a.inLobby(from) != a.inLobby(to) {
		return aprond.Denied("A message cannot move into or out of the " + Title)
	}
	return nil
}

// inviteOnly refuses, in private mode, someone an invitation, or the
// operator's word, would let in.
func inviteOnly() *aprond.Error {
	return aprond.Denied("This server is invite-only; ask for an invite link")
}

// Admit takes newcomers in. In lobby mode a guest waits, and so does an
// account someone signs up for themselves, but an invitation's, one the
// operator names, and a welcomed guest's, which are members; while the
// Lobby is closed only an invitation makes an account. In private mode
// there are no guests, and only an invitation, or the operator's word,
// makes an account.
func (a *Access) Admit(n aprond.Newcomer) (string, error) {
	if a.mode == ModePrivate {
		switch {
		case n.Guest:
			return "", &aprond.Error{Code: aprond.CodeUnsupported, Message: "This server has no guests; sign in with an account"}
		case n.Invited, n.Named:
			return "", nil
		}
		return "", inviteOnly()
	}
	switch {
	case a.closed.Load() && n.Guest:
		return "", &aprond.Error{Code: aprond.CodeUnsupported, Message: "The " + Title + " is closed; sign in with an account"}
	case a.closed.Load() && !n.Invited:
		return "", aprond.Denied("The " + Title + " is closed; ask for an invite link")
	case n.Guest:
		return TierWaiting, nil
	case n.Invited, n.Named, n.From.Tier() == TierWelcomed:
		return "", nil
	}
	return TierWaiting, nil
}

// SignIn lets every account sign in as it is, but, in private mode, a
// waiting account, which signs in as a member once the operator names it,
// and not before.
func (a *Access) SignIn(u aprond.AccessUser) (string, error) {
	if a.mode == ModePrivate && waitingAccount(u) {
		if u.Named() {
			return "", nil
		}
		return u.Tier(), inviteOnly()
	}
	return u.Tier(), nil
}

// Home is the Lobby for restricted users, where they start, and where a
// request without room_id goes, and whose description their server frame
// carries; and for a waiting account in private mode, which once welcomed
// starts in general.
func (a *Access) Home(u aprond.AccessUser) string {
	if a.restricted(u) || a.mode == ModePrivate && waitingAccount(u) {
		return a.room
	}
	return ""
}

// ShowsRoles are the roles of where a user stands, which nothing may
// grant.
func (*Access) ShowsRoles() []string { return []string{TierWaiting, TierWelcomed} }

// ShownRoles shows, in lobby mode, waiting on a waiting account, and
// welcomed on a welcomed guest; a guest that waits shows nothing, as every
// guest.
func (a *Access) ShownRoles(u aprond.AccessUser) []string {
	switch {
	case !a.restricted(u):
	case u.Account():
		return []string{TierWaiting}
	case u.Tier() == TierWelcomed:
		return []string{TierWelcomed}
	}
	return nil
}

// Init adds the policy's commands, and in lobby mode creates the Lobby, or
// adopts the room with its room_id, and joins it each waiting account that
// is not in it, so that one is never in no room, as when the Lobby's
// room_id changed between restarts, or it left the Lobby while the server
// was public.
func (a *Access) Init(r *aprond.Registrar) error {
	host := r.Host
	a.host.Store(host)
	if a.mode == ModePrivate {
		r.Command(a.welcomeCommand("let in a waiting account from when the server was in lobby mode, named or by replying to its message, so it signs in as a member"))
		return nil
	}
	var stored state
	if _, err := host.Store().Get(stateKey, &stored); err != nil {
		return fmt.Errorf("the Lobby's stored state: %w", err)
	}
	a.closed.Store(stored.Closed)
	ctx := host.Context()
	room, err := host.SeedRoom(ctx, a.room, Title)
	if err != nil {
		return err
	}
	if room.Restricted || room.ParentID != "" {
		return fmt.Errorf("the lobby room %q is a private room or a thread, which cannot be the Lobby; name another with --access.lobby-room", room.ID)
	}
	var roomless []string
	a.core.Users(func(u aprond.AccessUser) {
		if waitingAccount(u) && !u.Joined(a.room) {
			roomless = append(roomless, u.ID())
		}
	})
	for _, id := range roomless {
		if err := host.Join(ctx, id, a.room); err != nil {
			return fmt.Errorf("joining %s to the Lobby: %w", id, err)
		}
	}
	r.Command(a.welcomeCommand("let someone in from the " + Title + ", named or by replying to their message: a waiting account becomes a member at once, and a guest once they sign up"))
	r.Command(aprond.Command{
		Name: "lobby", Group: aprond.GroupRole,
		Usage: "/lobby [open|close]", Help: "show whether the " + Title + " is open, or open or close it to newcomers",
		Available: mayWelcome,
		Run:       a.lobbyCommand,
	})
	return nil
}

// stateKey is the key of the Lobby's state in the extension's store.
const stateKey = "state"

// state is the Lobby's state, as /lobby leaves it.
type state struct {
	Closed bool `json:"closed,omitzero"`
}

// mayWelcome lets admins and moderators use /welcome and /lobby, but not
// the users a principal owns.
func mayWelcome(u aprond.User, _ aprond.Room) bool {
	return u.Owner == "" && (slices.Contains(u.Roles, aprond.RoleAdmin) || slices.Contains(u.Roles, aprond.RoleModerator))
}

// welcomeCommand is /welcome, with the description of the mode it is in.
// Its user is the one mentioned, else the one typed, else the author of
// the message it replies to: it uses reply_to and body.mentions, and
// requires neither, nor any text, which a reply makes optional. It acts
// the same in every room, so it does not use room_id.
func (a *Access) welcomeCommand(help string) aprond.Command {
	return aprond.Command{
		Name: "welcome", Group: aprond.GroupRole,
		Usage: "/welcome [<user_id>|@user]", Help: help,
		Uses:      []string{aprond.FieldReplyTo, aprond.FieldMentions},
		Available: mayWelcome,
		Run:       a.runWelcome,
	}
}

// runWelcome is /welcome <user_id>: it lets a connected guest or a waiting
// account in (welcome), and tells the sender what happened in a ~private
// notice before the result.
func (a *Access) runWelcome(ctx context.Context, call *aprond.CommandCall) (map[string]any, error) {
	if !mayWelcome(call.User, call.Room) {
		return nil, aprond.Denied("Only admins and moderators can welcome people in")
	}
	// Whom: the one user the command mentions, whatever its text says (a
	// client's mention text may be a display name); else the user_id typed
	// as the one word after the command, an autocompleted @ included; else
	// the author of the message it replies to. Several mentions name no one.
	var id string
	switch targets := call.Mentions; {
	case len(targets) > 1:
		return nil, invalidParams("/welcome lets in one person at a time; mention just one")
	case len(targets) == 1:
		id = targets[0]
	default:
		if words := strings.Fields(call.Args); len(words) == 1 {
			id = strings.TrimPrefix(words[0], "@")
		} else if call.ReplyTo != 0 {
			id = call.ReplyAuthor
		}
	}
	if id == "" {
		return nil, invalidParams("Usage: /welcome <user_id>, or /welcome in reply to their message")
	}
	host := a.host.Load()
	target, ok := host.User(id)
	switch {
	case !ok && host.UserIDUsed(id):
		// Accounts are never forgotten: whoever had the user_id was a guest,
		// who is gone, and so is anything a welcome could give it.
		return nil, invalidParams("No guest %s is connected; send them an invite link instead", id)
	case !ok:
		return nil, invalidParams("Unknown user %q", id)
	}
	text, err := a.welcome(ctx, target, call.User.ID)
	if err != nil {
		return nil, err
	}
	call.Notice(text)
	return nil, nil
}

func invalidParams(format string, args ...any) *aprond.Error {
	return &aprond.Error{Code: aprond.CodeInvalidParams, Message: fmt.Sprintf(format, args...)}
}

// standing is where u stands as lobby mode limits it: waiting, welcomed,
// or "" for a member, and for everyone in private mode.
func (a *Access) standing(u aprond.User) string {
	switch {
	case a.mode != ModeLobby, u.Owner != "", slices.Contains(u.Roles, aprond.RoleAdmin), slices.Contains(u.Roles, aprond.RoleModerator):
		return ""
	case !u.Account && u.Tier == TierWelcomed:
		return TierWelcomed
	case !u.Account, u.Tier == TierWaiting:
		return TierWaiting
	}
	return ""
}

// waitsInPrivate reports a waiting account in private mode, left from
// lobby mode, which may not sign in until it is welcomed.
func (a *Access) waitsInPrivate(u aprond.User) bool {
	return a.mode == ModePrivate && u.Account && u.Tier == TierWaiting && u.Owner == "" &&
		!slices.Contains(u.Roles, aprond.RoleAdmin) && !slices.Contains(u.Roles, aprond.RoleModerator)
}

// welcome lets target in on by's word (/welcome, Welcome), by "" for a
// program's: a connected guest becomes welcomed, and a waiting account a
// member at once, which joins general (aprond.Homer), and each is told so
// in the Lobby. It returns what to tell whoever welcomed it.
func (a *Access) welcome(ctx context.Context, target aprond.User, by string) (string, error) {
	welcomer := "An admin"
	if by != "" {
		welcomer = "@" + by
	}
	if a.waitsInPrivate(target) {
		// Private mode has no Lobby: the account, signed out at start,
		// signs in as a member from now on, in general.
		if err := a.core.SetTier(ctx, target.ID, ""); err != nil {
			return "", err
		}
		return fmt.Sprintf("@%s is in: they may sign in as a member now.", target.ID), nil
	}
	host := a.host.Load()
	switch a.standing(target) {
	case "":
		return fmt.Sprintf("@%s is already a member.", target.ID), nil
	case TierWelcomed:
		return fmt.Sprintf("@%s is welcomed already; they become a member once they sign up, unless they leave first.", target.ID), nil
	}
	if !target.Account {
		// The guest stays in the Lobby, now welcomed; its sign-up makes a
		// member (Admit).
		if err := a.core.SetTier(ctx, target.ID, TierWelcomed); err != nil {
			return "", err
		}
		host.Notice(target.ID, a.room, fmt.Sprintf("%s welcomed you. %s to finish joining; until you do, closing this page ends your visit.", welcomer, signUpHint(host.Schemes())))
		return fmt.Sprintf("@%s is welcomed: they become a member once they sign up, unless they leave first.", target.ID), nil
	}
	if err := a.core.SetTier(ctx, target.ID, ""); err != nil {
		return "", err
	}
	host.Notice(target.ID, a.room, welcomer+" welcomed you in.")
	return fmt.Sprintf("@%s is in: they are a member now.", target.ID), nil
}

// signUpHint says how a welcomed guest finishes joining: with the ways the
// server lets a guest add a sign-in.
func signUpHint(schemes []string) string {
	switch {
	case slices.Contains(schemes, "webauthn"):
		return "Add a passkey"
	case len(schemes) > 0:
		return "Add a way to sign in"
	}
	return "Ask for an invite link"
}

// Welcome lets a user in, as /welcome does: in lobby mode a waiting
// account becomes a member at once, and a connected guest becomes
// welcomed, a member once it signs up; in private mode a waiting account
// left from lobby mode signs in as a member from then on. It returns once
// that is stored. It is an error for a user that does not exist, and
// before the server opened; a member is left as it is.
func (a *Access) Welcome(ctx context.Context, userID string) error {
	host := a.host.Load()
	if host == nil {
		return errors.New("lobby: the server is not open")
	}
	u, ok := host.User(userID)
	if !ok {
		return errors.New("lobby: no such user")
	}
	_, err := a.welcome(ctx, u, "")
	return err
}

// Waiting reports whether the user is waiting to be welcomed in: in lobby
// mode a guest or an account that signed itself up, limited to the
// Lobby, and in private mode such an account left from lobby mode, which
// may not sign in.
func (a *Access) Waiting(userID string) bool {
	host := a.host.Load()
	if host == nil {
		return false
	}
	u, ok := host.User(userID)
	return ok && (a.standing(u) == TierWaiting || a.waitsInPrivate(u))
}

// Open reports whether the Lobby is open to newcomers, in lobby mode.
func (a *Access) Open() bool { return a.mode == ModeLobby && !a.closed.Load() }

// lobbyCommand is /lobby: alone it shows whether the Lobby is open, and
// /lobby open and /lobby close open it to newcomers or close it, saying so
// when it is that already.
func (a *Access) lobbyCommand(ctx context.Context, call *aprond.CommandCall) (map[string]any, error) {
	if !mayWelcome(call.User, call.Room) {
		return nil, aprond.Denied("Only admins and moderators can open and close the " + Title)
	}
	state := func() string {
		if a.closed.Load() {
			return "closed"
		}
		return "open"
	}
	var closed bool
	switch words := strings.Fields(strings.ToLower(call.Args)); {
	case len(words) == 0:
		call.Notice("The " + Title + " is " + state() + "; `/lobby open` and `/lobby close` open and close it to newcomers.")
		return nil, nil
	case len(words) == 1 && words[0] == "open":
		closed = false
	case len(words) == 1 && words[0] == "close":
		closed = true
	default:
		return nil, invalidParams("Usage: /lobby [open|close]")
	}
	if closed == a.closed.Load() {
		call.Notice("The " + Title + " is " + state() + " already.")
		return nil, nil
	}
	if err := a.setClosed(closed); err != nil {
		return nil, err
	}
	text := "The " + Title + " is open again: anyone may come in as a guest or sign up, and see what it holds, what was posted while it was closed included."
	if closed {
		text = "The " + Title + " is closed: no new guests or sign-ups, and its guests were let go. Waiting accounts still see it, and can still be welcomed. Whatever is posted in it is public again once it opens."
	}
	call.Notice(text)
	return nil, nil
}

// closedError is the error about the connection as a whole (§1.1) that
// each guest gets when the Lobby closes: denied, which clients do not
// reconnect after.
var closedError = aprond.Denied("The " + Title + " is closed. Ask for an invite link.")

// setClosed closes the Lobby to newcomers, or opens it, and keeps that:
// closing sends each guest a notice and then closedError, which closes
// its connections; either way every connection gets a new server frame,
// which offers guests and sign-up, or not.
func (a *Access) setClosed(closed bool) error {
	host := a.host.Load()
	if err := host.Store().Put(stateKey, state{Closed: closed}); err != nil {
		return err
	}
	a.closed.Store(closed)
	if closed {
		var guests []string
		a.core.Users(func(u aprond.AccessUser) {
			if !u.Account() {
				guests = append(guests, u.ID())
			}
		})
		for _, id := range guests {
			host.Notice(id, a.room, "The "+Title+" is closed")
			host.Disconnect(id, closedError)
		}
	}
	a.core.OfferChanged()
	return nil
}

var (
	_ aprond.AccessPolicy = (*Access)(nil)
	_ aprond.Extension    = (*Access)(nil)
	_ aprond.Homer        = (*Access)(nil)
	_ aprond.RoleShower   = (*Access)(nil)
	_ aprond.Refuser      = (*Access)(nil)
	_ aprond.Mover        = (*Access)(nil)
	_ aprond.SignInGate   = (*Access)(nil)
)
