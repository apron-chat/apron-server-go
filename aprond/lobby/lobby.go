// Package lobby is the access policy of aprond's lobby and private modes
// (SERVER.md, Access modes), an aprond.Access that is an extension too, for
// its commands. A server is public by default, where anyone may sign in as
// a guest and see every room that is not private, and needs no policy for
// it; in private mode nobody signs themselves up; in lobby mode newcomers
// see one room, the Lobby, and its threads, until an admin or moderator
// welcomes them in.
//
//	access, err := lobby.New(lobby.Config{Mode: lobby.ModeLobby})
//	...
//	config.Access = access
//	server, err := aprond.Open(config)
//
// The policy is data the server holds: tiers (aprond.Tier) it declares as
// the server opens. In lobby mode the users limited to the Lobby,
// restricted users, are guests, welcomed guests, and waiting accounts:
// accounts that signed themselves up there, whose tier the store keeps. A
// guest's welcome lasts as long as the guest. Admins, moderators, and the
// users a principal owns, such as an extension's bots, are members, so a
// server that starts in lobby mode can grant its first admin with
// aprond.Config.Roles. Where a user stands shows as a role beside its name
// (§3.3.4), guest, welcomed, or waiting, which nothing may grant
// (aprond.TierOptions.Roles). Whether the Lobby is closed to newcomers
// (/lobby) is kept in the extension's store.
package lobby

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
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

// DefaultLobbyRoom is the Lobby's room_id unless Config.Room names another.
const DefaultLobbyRoom = "lobby"

// membersRoom is the room_id of the room members start in, which newcomers
// join once they are welcomed in, so it cannot be the Lobby.
const membersRoom = "general"

// Title is the title of a Lobby the policy creates.
const Title = "Public Lobby"

// Where a user stands: the names of its tier (aprond.User.Tier), under
// which the store keeps an account's, and of the role it shows beside its
// name (aprond.TierOptions.Roles).
const (
	// waiting is an account that signed itself up in lobby mode, until
	// someone welcomes it in. A guest waits in a tier of its own, and shows
	// guest (aprond.RoleGuest).
	waiting = "waiting"
	// welcomed is a guest that was welcomed, which becomes a member once it
	// signs up, and shows guest too.
	welcomed = "welcomed"
)

// Config is the policy's configuration.
type Config struct {
	// Mode is lobby or private.
	Mode Mode
	// Room is the Lobby's room_id, DefaultLobbyRoom when empty. In lobby mode
	// the policy creates it, titled Title, unless a room with that room_id
	// exists, which then becomes the Lobby as it is, though not general,
	// where members start. In private mode it
	// names the room the waiting accounts of lobby mode were in.
	Room string
}

// Access is the policy of a server in lobby or private mode, and the
// extension "lobby", which adds its commands: /welcome, and /lobby in
// lobby mode. aprond.Open adds it to the server's extensions, first,
// when it is Config.Access. Its SignUpSchemes, SignUp, and SignIn are the
// server's, which calls them holding its lock.
type Access struct {
	mode Mode
	room string
	// guest, waiting, and welcomed are the policy's tiers (makeTiers).
	guest, waiting, welcomed aprond.Tier
	// closed reports that the Lobby is closed to newcomers (/lobby), which
	// the policy's methods read under the server's lock, and /lobby
	// changes outside it.
	closed atomic.Bool
	// setting is held while closed changes, and is stored (setClosed).
	setting sync.Mutex
	core    *aprond.AccessCore
	host    atomic.Pointer[aprond.Host]
	// guests are the user_ids of the guests that arrived (Arrived), whom
	// closing the Lobby lets go, and arrivals counts them.
	guests   sync.Map
	arrivals atomic.Int64
}

// New is the policy of config.
func New(config Config) (*Access, error) {
	switch config.Mode {
	case ModeLobby, ModePrivate:
	default:
		return nil, fmt.Errorf("unknown access mode %q: use lobby or private, or no policy for public", config.Mode)
	}
	if config.Room == "" {
		config.Room = DefaultLobbyRoom
	}
	if strings.IndexFunc(config.Room, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return nil, fmt.Errorf("the lobby room %q is no room_id: it may not be empty, or contain whitespace or control characters", config.Room)
	}
	if strings.EqualFold(config.Room, membersRoom) {
		return nil, fmt.Errorf("the lobby room may not be %q, the room members start in", membersRoom)
	}
	a := &Access{mode: config.Mode, room: config.Room}
	a.makeTiers()
	return a, nil
}

// Mode is the policy's mode.
func (a *Access) Mode() Mode { return a.mode }

// Room is the Lobby's room_id.
func (a *Access) Room() string { return a.room }

// Name is the extension's name.
func (*Access) Name() string { return "lobby" }

// Bind declares the policy's tiers. In lobby mode guests, welcomed guests,
// and waiting accounts see the Lobby and its threads alone, start there,
// and may write, and waiting accounts keep an avatar and push registrations
// too; each shows where it stands: guests the role guest
// (aprond.RoleGuest), welcomed ones guest and welcomed, and waiting
// accounts waiting. In private mode a waiting
// account left from lobby mode, which may not sign in, shows that it waits,
// and its default room is the Lobby, so the change of tier that lets it in,
// by a welcome or as it signs in once it is an admin or a moderator, joins it to
// general (aprond.EveryRoom); welcomed stays a role nothing grants, and there
// are no guests.
func (a *Access) Bind(core *aprond.AccessCore) aprond.Tiers {
	a.core = core
	return aprond.Tiers{Guest: a.guest, Member: aprond.MemberTier(), Others: []aprond.Tier{a.waiting, a.welcomed}}
}

// refusal is what a user limited to the Lobby is told of what it may not
// do.
const refusal = "You may not do that until an admin or moderator welcomes you in from the " + Title

// makeTiers makes the tiers that Bind declares.
func (a *Access) makeTiers() {
	if a.mode == ModePrivate {
		a.guest = aprond.GuestTier()
		a.waiting = aprond.NewTier(waiting, aprond.EveryRoom(a.room), aprond.TierOptions{Roles: []string{waiting}})
		a.welcomed = aprond.NewTier(welcomed, aprond.EveryRoom(""), aprond.TierOptions{Roles: []string{welcomed}})
		return
	}
	limited := func(name string, shows []string, confined string, capabilities ...aprond.Capability) aprond.Tier {
		return aprond.NewTier(name, aprond.OnlyRooms(a.room), aprond.TierOptions{Capabilities: capabilities, Roles: shows, Refusal: refusal, Confined: confined})
	}
	a.guest = limited("guest", []string{aprond.RoleGuest}, "is a guest in the "+Title+"; /welcome them, and add them once they sign up", aprond.CapWrite)
	a.welcomed = limited(welcomed, []string{aprond.RoleGuest, welcomed}, "is a welcomed guest; add them once they sign up", aprond.CapWrite)
	a.waiting = limited(waiting, []string{waiting}, "is waiting in the "+Title+"; /welcome them first", aprond.CapWrite, aprond.CapAvatar, aprond.CapPush)
}

// moderates reports an admin or a moderator: who may welcome others in and
// open and close the Lobby, and who is a member whatever its tier was. A
// user a principal owns, such as an extension's bot, holds a role only as
// the operator grants it (aprond.Config.Roles), as --admin-token-file's
// admin does, so one with either role moderates too, as it removes
// people from rooms.
func moderates(u aprond.User) bool {
	return u.HasRole(aprond.RoleAdmin) || u.HasRole(aprond.RoleModerator)
}

// inviteOnly refuses, in private mode, someone an invitation, or the
// operator's word, would let in.
func inviteOnly() *aprond.Error {
	return aprond.Denied("This server is invite-only. Ask an admin for an invite link.")
}

// stillWaiting refuses, in private mode, a waiting account lobby mode
// left, which /welcome lets in.
func stillWaiting() *aprond.Error {
	return aprond.Denied("Your account is waiting for an admin or moderator to welcome you in")
}

// roleRefusal refuses a command of the policy's to who may not run it
// (mayWelcome).
func roleRefusal(name string) string {
	return "/" + name + " needs one of the roles " + aprond.RoleAdmin + ", " + aprond.RoleModerator
}

// Greeting tells newcomers how the server takes them in, where neither the
// operator (--welcome) nor the description of the Lobby, or of the room
// they come to, does (aprond.Greeter): in lobby mode, that guests
// introduce themselves in the Lobby and an admin or moderator welcomes
// them in, and, with a scheme to sign up with, that signing up keeps
// their place; while the Lobby is closed, and in private mode, how one
// comes in then.
func (a *Access) Greeting(signup []string) string {
	switch {
	case a.mode == ModePrivate:
		return "**This server is invite-only.** Sign in, or join with an invite link from an admin."
	case a.closed.Load():
		return "**The " + Title + " is closed.** Sign in, or join with an invite link from an admin."
	}
	text := "**Welcome to the " + Title + ".** "
	if slices.Contains(signup, aprond.SchemeGuest) {
		text += "Introduce yourself there as a guest; an admin or moderator can welcome you in."
	} else {
		text += "Sign up and introduce yourself there; an admin or moderator can welcome you in."
	}
	// Only an invitation signs up with token, so it is no way to register.
	if slices.ContainsFunc(signup, func(scheme string) bool { return scheme != aprond.SchemeGuest && scheme != aprond.SchemeToken }) {
		text += " Register to keep your place, or sign in if you have an account."
	}
	return text
}

// SignUpSchemes lists every scheme in lobby mode while the Lobby is open,
// and none while it is closed, or in private mode, where only an
// invitation, or the operator's word, makes an account.
func (a *Access) SignUpSchemes() []string {
	if !a.Open() {
		return nil
	}
	return []string{aprond.SchemeGuest, aprond.SchemeWebAuthn, aprond.SchemeEmail, aprond.SchemeExternal}
}

// SignUp takes newcomers in. In lobby mode a guest waits, in the guest
// tier, and so does an account someone signs up for themselves, but an
// invitation's, one the operator names, and a welcomed guest's, which are
// members; while the Lobby is closed, newcomers are let in as in private
// mode. In private mode there are no guests, and only an invitation, or
// the operator's word, makes an account.
func (a *Access) SignUp(n aprond.Newcomer) (aprond.Tier, error) {
	guest := n.Scheme == aprond.SchemeGuest
	if a.mode == ModePrivate {
		switch {
		case guest:
			return aprond.Tier{}, &aprond.Error{Code: aprond.CodeUnsupported, Message: "This server has no guests; sign in with an account"}
		case n.Invited, n.Preapproved:
			return aprond.MemberTier(), nil
		}
		return aprond.Tier{}, inviteOnly()
	}
	switch {
	case a.closed.Load() && guest:
		return aprond.Tier{}, &aprond.Error{Code: aprond.CodeUnsupported, Message: "The " + Title + " is closed; sign in with an account"}
	case a.closed.Load() && !n.Invited && !n.Preapproved:
		return aprond.Tier{}, aprond.Denied("The " + Title + " is closed. Ask for an invite link.")
	case guest:
		return a.guest, nil
	case n.Invited, n.Preapproved, n.From != nil && n.From.Tier == a.welcomed:
		return aprond.MemberTier(), nil
	}
	return a.waiting, nil
}

// SignIn lets an account in as it is, but a waiting account that is an
// admin or a moderator, which is a member, and any other in private mode,
// which may not sign in until /welcome lets it in. An account of a tier
// the policy does not declare, as another policy left it (the zero Tier),
// waits as a waiting account does.
func (a *Access) SignIn(u aprond.User) (aprond.Tier, error) {
	switch {
	case !a.waits(u):
	case moderates(u):
		return aprond.MemberTier(), nil
	case a.mode == ModePrivate:
		return aprond.Tier{}, stillWaiting()
	default:
		return a.waiting, nil
	}
	return u.Tier, nil
}

// waits reports a waiting account, or one of a tier the policy does not
// declare (Access.SignIn), which waits too.
func (a *Access) waits(u aprond.User) bool {
	return u.Tier == a.waiting || u.Account && u.Tier == (aprond.Tier{})
}

// Arrived keeps each guest, whom closing the Lobby lets go (setClosed)
// unless it has signed up, and lets go one that arrives as it closes.
func (a *Access) Arrived(_ context.Context, u aprond.User) {
	if u.Account {
		return
	}
	a.guests.Store(u.ID, struct{}{})
	if a.closed.Load() {
		a.letGo(u.ID)
	}
	if a.arrivals.Add(1)%256 == 0 {
		// Forget the guests that are gone.
		host := a.host.Load()
		a.guests.Range(func(id, _ any) bool {
			if _, ok := host.User(id.(string)); !ok {
				a.guests.Delete(id)
			}
			return true
		})
	}
}

// letGo sends the guest id, unless another call did, a notice that the
// Lobby closed and then closedError, which closes its connections. A guest
// that signed up since is an account, which stays.
func (a *Access) letGo(id string) {
	if _, ok := a.guests.LoadAndDelete(id); !ok {
		return
	}
	host := a.host.Load()
	if u, ok := host.User(id); !ok || u.Account {
		return
	}
	host.Notice(id, a.room, "The "+Title+" is closed")
	// Then an error about the connection as a whole, which closes it with
	// 1008, policy violation.
	host.Disconnect(id, closedError)
}

// Init adds the policy's commands, and in lobby mode creates the Lobby, or
// adopts the room with its room_id. The server joins each waiting account
// that is not in it there as it starts, the default room of its tier, so
// that one is never in no room, as when the Lobby's room_id changed between
// restarts, or it left the Lobby while the server was public.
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
	r.Command(a.welcomeCommand("let someone in from the " + Title + ", named or by replying to their message: a waiting account becomes a member at once, and a guest once they sign up"))
	r.Command(aprond.Command{
		Name: "lobby", Group: aprond.GroupRole,
		Usage: "/lobby [open|close]", Help: "show whether the " + Title + " is open, or open or close it to newcomers",
		Available: mayWelcome, Refusal: roleRefusal("lobby"),
		Run: a.lobbyCommand,
	})
	return nil
}

// stateKey is the key of the Lobby's state in the extension's store.
const stateKey = "state"

// state is the Lobby's state, as /lobby leaves it.
type state struct {
	Closed bool `json:"closed,omitzero"`
}

// mayWelcome lets admins and moderators use /welcome and /lobby
// (moderates).
func mayWelcome(u aprond.User, _ aprond.Room) bool { return moderates(u) }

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
		Available: mayWelcome, Refusal: roleRefusal("welcome"),
		Run: a.runWelcome,
	}
}

// runWelcome is /welcome <user_id>: it lets a connected guest or a waiting
// account in (welcome), and tells the sender what happened in a ~private
// notice before the result.
func (a *Access) runWelcome(ctx context.Context, call *aprond.CommandCall) (map[string]any, error) {
	if !mayWelcome(call.User, call.Room) {
		return nil, aprond.Denied(roleRefusal("welcome"))
	}
	// Whom: the one user the command mentions, whatever its text says (a
	// client's mention text may be a display name); else the user_id typed
	// as the one word after the command, an autocompleted @ included; else
	// the author of the message it replies to. Several mentions name no one.
	var id string
	switch targets := call.Mentions; {
	case len(targets) > 1:
		return nil, call.UsageError("mentioning at most one user")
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
		return nil, call.UsageError("or in reply to their message")
	}
	// No two users' user_ids differ in case alone (§3.3), and most are
	// lowercase: one typed in another case names who has it lowercase.
	host := a.host.Load()
	target, ok := host.User(id)
	if !ok {
		target, ok = host.User(strings.ToLower(id))
	}
	if !ok {
		// Accounts are never forgotten, but guests are once they leave.
		return nil, invalidParams("Unknown user %q; a guest who has left needs an invite link instead", id)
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

// welcome lets target in on by's word (/welcome, Welcome), by "" for a
// program's: in lobby mode a connected guest becomes welcomed, and a
// waiting account a member at once, which joins general (aprond.View),
// and each is told so in the Lobby; in private mode a waiting account left
// from lobby mode becomes a member, which joins general and may sign in.
// It returns what to tell whoever welcomed it. It decides from target, as
// the caller read it, and sets the tier only if that is still the user's
// (aprond.AccessCore.SetTier); if it is not, as when the guest signed up
// meanwhile or another welcome came first, it decides again from the user
// as it is now.
func (a *Access) welcome(ctx context.Context, target aprond.User, by string) (string, error) {
	welcomer := "An admin"
	if by != "" {
		welcomer = "@" + by
	}
	host := a.host.Load()
	for attempt := 0; ; attempt++ {
		var to aprond.Tier
		var done string
		switch {
		case moderates(target), target.Owner != "":
		case a.mode == ModePrivate && a.waits(target):
			to, done = aprond.MemberTier(), fmt.Sprintf("@%s is in: they may sign in as a member now.", target.ID)
		case a.mode == ModePrivate:
		case target.Tier == a.guest:
			to, done = a.welcomed, fmt.Sprintf("@%s is welcomed: they become a member once they sign up, unless they leave first.", target.ID)
		case target.Tier == a.welcomed:
			return fmt.Sprintf("@%s is welcomed already; they become a member once they sign up, unless they leave first.", target.ID), nil
		case a.waits(target):
			to, done = aprond.MemberTier(), fmt.Sprintf("@%s is in: they are a member now.", target.ID)
		}
		if to == (aprond.Tier{}) {
			return fmt.Sprintf("@%s is already a member.", target.ID), nil
		}
		err := a.core.SetTier(ctx, target.ID, target.Tier, to)
		if errors.Is(err, aprond.ErrTierChanged) && attempt < 3 {
			var ok bool
			if target, ok = host.User(target.ID); ok {
				continue
			}
			err = aprond.ErrNoSuchUser
		}
		switch {
		case errors.Is(err, aprond.ErrNoSuchUser):
			// Accounts are never forgotten: it was a guest, who left.
			return "", invalidParams("Guest %s has left; send them an invite link instead", target.ID)
		case err != nil:
			return "", err
		}
		// A waiting account's change of tier joined it to general, its new
		// default room; in private mode, which has no Lobby, it signs in as a
		// member from now on.
		switch {
		case a.mode == ModePrivate:
		case to == a.welcomed:
			// The guest stays in the Lobby, now welcomed; its sign-up makes
			// it a member in place (SignUp), which joins general.
			host.Notice(target.ID, a.room, fmt.Sprintf("%s welcomed you. %s to finish joining; until you do, closing this page ends your visit.", welcomer, signUpHint(host.Schemes())))
		default:
			host.Notice(target.ID, a.room, welcomer+" welcomed you in.")
		}
		return done, nil
	}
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
	return ok && (a.waits(u) || u.Tier == a.guest && a.mode == ModeLobby)
}

// Open reports whether the Lobby is open to newcomers, in lobby mode.
func (a *Access) Open() bool { return a.mode == ModeLobby && !a.closed.Load() }

// lobbyCommand is /lobby: alone it shows whether the Lobby is open, and
// /lobby open and /lobby close open it to newcomers or close it, saying so
// when it is that already.
func (a *Access) lobbyCommand(ctx context.Context, call *aprond.CommandCall) (map[string]any, error) {
	if !mayWelcome(call.User, call.Room) {
		return nil, aprond.Denied(roleRefusal("lobby"))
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
		return nil, call.UsageError("")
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
	// One at a time, so that what is stored is what is in force.
	a.setting.Lock()
	defer a.setting.Unlock()
	host := a.host.Load()
	if err := host.Store().Put(stateKey, state{Closed: closed}); err != nil {
		return err
	}
	a.closed.Store(closed)
	if closed {
		a.guests.Range(func(id, _ any) bool {
			a.letGo(id.(string))
			return true
		})
	}
	a.core.SignUpSchemesChanged()
	return nil
}

var (
	_ aprond.Access    = (*Access)(nil)
	_ aprond.Arriver   = (*Access)(nil)
	_ aprond.Extension = (*Access)(nil)
)
