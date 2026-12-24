package lobby_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
	"github.com/apron-chat/apron-server-go/aprond/lobby"
	"github.com/apron-chat/apron-server-go/store"
)

// passkeyOrigin is the origin of the pages that passkeys work on.
const passkeyOrigin = "http://localhost:5173"

func webAuthn(t *testing.T) *webauthn.WebAuthn {
	t.Helper()
	w, err := webauthn.New(&webauthn.Config{RPID: "localhost", RPDisplayName: "Apron", RPOrigins: []string{passkeyOrigin}})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// passkeyRefused checks that a page that begins to register a passkey for a
// new account is refused in words that say why.
func passkeyRefused(t *testing.T, s *server, want string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, s.WebSocketURL(), &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {passkeyOrigin}}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	if err := ws.Write(ctx, websocket.MessageText, []byte(`{"method":"auth","id":"1","params":{"scheme":"webauthn","action":"register","step":"begin"}}`)); err != nil {
		t.Fatal(err)
	}
	for {
		var reply struct {
			ID    string
			Error apron.Error
		}
		_, frame, err := ws.Read(ctx)
		if err != nil || json.Unmarshal(frame, &reply, json.MatchCaseInsensitiveNames(true)) != nil {
			t.Fatalf("%s, %v", frame, err)
		}
		if reply.ID == "" {
			continue // the server frame
		}
		if reply.Error.Code != aprond.CodeDenied || reply.Error.Message != want {
			t.Errorf("a passkey of nobody's: %s, want %q", frame, want)
		}
		return
	}
}

// What New and Open refuse, and a room that exists becoming the Lobby.
func TestAccessConfiguration(t *testing.T) {
	for name, config := range map[string]lobby.Config{
		"unknown mode": {Mode: "secret"},
		"public":       {Mode: "public"},
		"no mode":      {},
		"lobby room":   {Mode: lobby.ModeLobby, Room: "two words"},
		"general":      {Mode: lobby.ModeLobby, Room: "General"},
	} {
		if _, err := lobby.New(config); err == nil {
			t.Errorf("%s: New succeeded", name)
		}
	}

	memory := store.NewMemory()
	s := serve(t, public, keptIn(memory))
	lou := s.Dial()
	s.prove(t, lou, "lou@example.com", "Lobby")
	private := makeRoom(t, lou, object{"private": true, "title": "Secret"})
	hello := makeRoom(t, lou, object{"title": "Hello"})
	s.stop(t)
	for name, test := range map[string]struct {
		access lobby.Config
		role   string
		want   string
	}{
		// waiting and welcomed are the policy's, which nothing grants.
		"waiting":        {lobby.Config{Mode: lobby.ModeLobby, Room: hello}, "waiting", "waiting"},
		"welcomed":       {lobby.Config{Mode: lobby.ModePrivate}, "welcomed", "welcomed"},
		"a private room": {lobby.Config{Mode: lobby.ModeLobby, Room: private}, "", "cannot be the Lobby"},
		"a user_id":      {lobby.Config{Mode: lobby.ModeLobby}, "", "is the user_id of a user"},
	} {
		config := aprond.DefaultConfig()
		config.Store, config.Access = memory, policy(t, test.access)
		if test.role != "" {
			config.Roles = map[string][]string{test.role: {"ada"}}
		}
		if app, err := aprond.Open(config); err == nil {
			_ = app.Shutdown(t.Context())
			t.Errorf("%s: Open succeeded", name)
		} else if !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: %v", name, err)
		}
	}

	s = serve(t, lobby.ModeLobby, keptIn(memory), func(config *aprond.Config) {
		config.Access = policy(t, lobby.Config{Mode: lobby.ModeLobby, Room: hello})
	})
	inRooms(t, s.Guest("Gus"), hello)
}

// An account keeps where it stands as the server restarts in another mode:
// one of a public server, whose guests show no role, is a member in lobby
// mode, and one that waits
// there is a member of a public server, may not sign in to a private one,
// and waits again in lobby mode, with none of what it was in between.
func TestAccessModeSwitches(t *testing.T) {
	t.Parallel()
	const irc = "wss://irc.example/ws"
	memory := store.NewMemory()
	var link *aprond.Link
	links := with("irc", func(r *aprond.Registrar) (err error) {
		link, err = r.Remote(irc, aprond.LinkOptions{Rooms: []aprond.LinkRoom{{Room: "general", Remote: "#general", Direction: aprond.LinkBoth}}})
		return err
	})
	at := func(mode lobby.Mode, configure ...func(*aprond.Config)) *server {
		return serve(t, mode, append([]func(*aprond.Config){keptIn(memory), links, func(config *aprond.Config) { config.Delegation = []string{"irc"} }}, configure...)...)
	}
	resume := func(s *server, token string) *aprondtest.Client {
		t.Helper()
		return s.SignIn(apron.AuthParams{Scheme: "token", Token: token})
	}

	s := at(public)
	bob := s.account(t, "bob")
	told(t, bob)
	// A guest shows no role here, as it does with no access modes at all,
	// and its arrival tells others its status alone.
	gus := s.Guest("Gus")
	shows(t, s, gus)
	if info := gus.ServerInfo(); info.Welcome != "" {
		t.Fatalf("a public server's welcome: %q", info.Welcome)
	}
	arrived(t, bob, gus.UserID, `{"new":{"user_id":"`+gus.UserID+`","status":"online"}}`)
	s.stop(t)

	s = at(lobby.ModeLobby)
	bob = resume(s, bob.Token)
	shows(t, s, bob)
	do(t, bob, "history", object{"room_id": "general"})
	wes := s.account(t, "wes")
	notices, err := wes.Command("lobby", "/invite-device phone")
	device := regexp.MustCompile(`apron_device_[\w-]{43}`).FindString(strings.Join(notices, " "))
	if err != nil || device == "" {
		t.Fatalf("/invite-device: %q, %v", notices, err)
	}
	// It lets no link act as it, which would name the link's rooms.
	_, err = wes.Command("lobby", "/delegate "+irc)
	if apron.CodeOf(err) != aprond.CodeDenied || strings.Contains(err.Error(), "eneral") {
		t.Fatalf("a waiting account's /delegate: %v", err)
	}
	refused(t, wes, map[string]request{"delegate": {"account.delegate", object{"link": irc}, aprond.CodeDenied, ""}})
	s.stop(t)

	s = at(public)
	wes = resume(s, wes.Token)
	shows(t, s, wes)
	do(t, wes, "room_join", object{"room_id": "general"})
	mine := makeRoom(t, wes, object{"title": "Wes's"})
	do(t, wes, "room_leave", object{"room_id": "lobby"})
	do(t, wes, "command", object{"room_id": "general", "body": object{"text": "/delegate " + irc}})
	s.stop(t)

	// It is back in the Lobby, which it left, and in no other room, with
	// either of its tokens; and the link acts for it in no room, not by
	// leaving the room out either.
	s = at(lobby.ModeLobby)
	for _, token := range []string{wes.Token, device} {
		wes = resume(s, token)
		shows(t, s, wes, "waiting")
		inRooms(t, wes, "lobby")
	}
	refused(t, wes, map[string]request{
		"history of general":  {"history", object{"room_id": "general"}, aprond.CodeInvalidParams, ""},
		"history of its room": {"history", object{"room_id": mine}, aprond.CodeInvalidParams, ""},
		"edit of its room":    {"room_set", object{"room_id": mine, "title": "Mine"}, aprond.CodeInvalidParams, ""},
		"/kick in its room":   command(mine, "/kick ada", aprond.CodeInvalidParams, ""),
		"/emoji remove":       command("lobby", "/emoji remove :wave:", aprond.CodeDenied, ""),
	})
	actor, err := link.Actor(t.Context(), "wes")
	if err != nil {
		t.Fatal(err)
	}
	for _, params := range []object{{"body": object{"text": "hi"}}, {"room_id": "lobby", "body": object{"text": "hi"}}} {
		if _, err := actor.Call(t.Context(), "message", params); !errors.Is(err, aprond.ErrDenied) {
			t.Errorf("the link posts %v in the Lobby: %v", params, err)
		}
	}
	s.stop(t)

	var host *aprond.Host
	s = at(lobby.ModePrivate, with("peek", func(r *aprond.Registrar) error {
		host = r.Host
		return nil
	}))
	if err := s.Dial().SignInWithToken(device); apron.CodeOf(err) != aprond.CodeDenied {
		t.Fatalf("wes in private mode: %v", err)
	}
	// The policy tells it, as one that signs in with a passkey, that it
	// waits, not that the server is invite-only.
	if user, ok := host.User("wes"); !ok {
		t.Fatal("no wes")
	} else if _, err := s.access.SignIn(user); apron.CodeOf(err) != aprond.CodeDenied || !strings.Contains(err.Error(), "Your account is waiting for an admin or moderator to welcome you in") {
		t.Fatalf("wes's sign-in in private mode: %v", err)
	}
	s.noCodes(t, "wes@example.com")
	resume(s, bob.Token)
	s.stop(t)

	// The Lobby is another room now, which wes is in instead.
	s = at(lobby.ModeLobby, func(config *aprond.Config) {
		config.Access = policy(t, lobby.Config{Mode: lobby.ModeLobby, Room: "hall"})
	})
	wes = s.account(t, "wes")
	shows(t, s, wes, "waiting")
	inRooms(t, wes, "hall")
}

// sso is an extension that signs people in with an external identity
// (§4.12): its identity provider asks nothing, and proves identity.
func sso(identity *aprond.Identity) func(*aprond.Config) {
	return with("sso", func(r *aprond.Registrar) error {
		var signIn *aprond.ExternalSignIn
		signIn = r.ExternalSignIn(func(w http.ResponseWriter, req *http.Request, p aprond.ExternalRequest) {
			_ = signIn.Complete(w, req, p.ID, *identity)
		})
		return nil
	})
}

// In private mode nobody makes an account by themselves, by any scheme,
// but with an invitation or if the operator let them in ahead; accounts
// sign in as ever; and /welcome lets in those that lobby mode left waiting.
func TestPrivateMode(t *testing.T) {
	t.Parallel()
	memory := store.NewMemory()
	identity := &aprond.Identity{Subject: "idp:1", Name: "Ext", UserID: "ext"}
	external := func(s *server) (int, apron.AuthResult) {
		t.Helper()
		app := s.App()
		page := app.Open()
		if page.Status != http.StatusOK {
			return page.Status, apron.AuthResult{}
		}
		result, err := app.Redeem(app.Press(page, "allow"))
		if err != nil {
			t.Fatal(err)
		}
		return page.Status, result
	}
	configure := []func(*aprond.Config){keptIn(memory), sso(identity), func(config *aprond.Config) {
		config.WebAuthn = webAuthn(t)
		config.Roles["staff"] = []string{"sam@example.com", "sal@example.com"}
	}}
	s := serve(t, lobby.ModeLobby, configure[0], configure[1])
	s.account(t, "eve")
	if _, result := external(s); !slices.Equal(result.You.Roles, []string{"waiting"}) {
		t.Fatalf("an external sign-up shows %v", result.You.Roles)
	}
	for _, id := range []string{"eve", "ext"} {
		if err := s.access.Welcome(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"wes", "val", "sam"} {
		s.account(t, id)
	}
	s.stop(t)

	s = serve(t, lobby.ModePrivate, configure...)
	t.Run("newcomers", func(t *testing.T) {
		c := s.Dial()
		// signup lists token alone: only an invitation makes an account.
		if info := c.ServerInfo(); slices.Contains(info.Auth, "guest") || !slices.Contains(info.Auth, "email") || !slices.Equal(info.Signup, []string{"token"}) || info.Description != "" ||
			info.Welcome != "**This server is invite-only.** Sign in, or join with an invite link from an admin." {
			t.Fatalf("the server frame %+v", info)
		}
		if err := c.SignInAsGuest("Gus"); apron.CodeOf(err) != aprond.CodeUnsupported || !strings.Contains(err.Error(), "This server has no guests; sign in with an account") {
			t.Fatalf("a guest: %v", err)
		}
		passkeyRefused(t, s, "This server is invite-only. Ask an admin for an invite link.")
		s.noCodes(t, "new@example.com", "val@example.com")
		known := *identity
		identity.Subject, identity.UserID = "idp:2", "other"
		if status, result := external(s); status != http.StatusForbidden {
			t.Fatalf("a new external identity: %d, %+v", status, result)
		}
		*identity = known
		inRooms(t, s.Member("ivy"), "general")
		// An invitation's token alone makes a member, once (PROTOCOL.md
		// Appendix B.3).
		invitation, err := s.Invite(t.Context(), aprond.InvitationOptions{})
		if err != nil {
			t.Fatal(err)
		}
		invited := s.invited(t, invitation.Token, "Ina")
		shows(t, s, invited)
		inRooms(t, invited, "general")
		s.usedUp(t, invitation.Token)
	})
	t.Run("accounts", func(t *testing.T) {
		s.account(t, "eve")
		if status, result := external(s); result.You.UserID != "ext" {
			t.Fatalf("an external identity that has an account: %d, %+v", status, result)
		}
		// A role the operator grants to nobody yet lets its holder in, and
		// an account that waits only if it is a moderator's or an admin's.
		shows(t, s, s.account(t, "sal"), "staff")
		if !s.access.Waiting("sam") {
			t.Fatal("sam does not wait")
		}
		shows(t, s, s.account(t, "mo"), "moderator")
	})
	t.Run("welcome", func(t *testing.T) {
		ada := s.account(t, "ada")
		if offered := commands(t, ada); !slices.Contains(offered, "welcome") || !slices.Contains(offered, "invite-code") || slices.Contains(offered, "lobby") {
			t.Fatalf("an admin is offered %v", offered)
		}
		if !s.access.Waiting("wes") {
			t.Fatal("wes does not wait")
		}
		says(t, ada, "general", "/welcome @ada", "@ada is already a member.")
		says(t, ada, "general", "/welcome wes", "@wes is in: they may sign in as a member now.")
		if !s.access.Waiting("val") {
			t.Fatal("val does not wait")
		}
		wes := s.account(t, "wes")
		shows(t, s, wes)
		inRooms(t, wes, "general", "lobby")
	})
}

// trustedPolicy is another policy than lobby mode's, which gives every
// account it makes a tier of its own.
type trustedPolicy struct{ trusted aprond.Tier }

func (p *trustedPolicy) Bind(*aprond.AccessCore) aprond.Tiers {
	p.trusted = aprond.NewTier("trusted", aprond.EveryRoom(""), aprond.TierOptions{Capabilities: []aprond.Capability{aprond.CapWrite}})
	return aprond.Tiers{Guest: aprond.GuestTier(), Member: aprond.MemberTier(), Others: []aprond.Tier{p.trusted}}
}

func (*trustedPolicy) SignUpSchemes() []string {
	return []string{aprond.SchemeGuest, aprond.SchemeEmail}
}

func (p *trustedPolicy) SignUp(n aprond.Newcomer) (aprond.Tier, error) {
	if n.Scheme == aprond.SchemeGuest {
		return aprond.GuestTier(), nil
	}
	return p.trusted, nil
}

func (*trustedPolicy) SignIn(u aprond.User) (aprond.Tier, error) { return u.Tier, nil }

// An account of a tier that lobby and private mode do not declare, as
// another policy left it, waits as a waiting account does: in the Lobby,
// in lobby mode, and out in private mode until /welcome lets it in; an
// admin or moderator is a member.
func TestUndeclaredTiers(t *testing.T) {
	t.Parallel()
	for _, mode := range []lobby.Mode{lobby.ModeLobby, lobby.ModePrivate} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			memory := store.NewMemory()
			s := serve(t, public, keptIn(memory), func(config *aprond.Config) { config.Access = &trustedPolicy{} })
			for _, id := range []string{"tess", "tom", "mo"} {
				s.account(t, id)
			}
			s.stop(t)

			s = serve(t, mode, keptIn(memory))
			shows(t, s, s.account(t, "mo"), "moderator")
			if !s.access.Waiting("tess") {
				t.Fatal("tess does not wait")
			}
			if mode == lobby.ModeLobby {
				tess := s.account(t, "tess")
				shows(t, s, tess, "waiting")
				inRooms(t, tess, "lobby")
				return
			}
			s.noCodes(t, "tom@example.com")
			says(t, s.account(t, "ada"), "general", "/welcome tess", "@tess is in: they may sign in as a member now.")
			shows(t, s, s.account(t, "tess"))
		})
	}
}

// An allowlist is the operator's own word in private mode: an address it
// names may make its account. An account that waits is let in by /welcome,
// not by the list, which it must be on as well.
func TestPrivateModeAllowlist(t *testing.T) {
	t.Parallel()
	memory := store.NewMemory()
	s := serve(t, lobby.ModeLobby, keptIn(memory))
	s.account(t, "wes")
	s.stop(t)

	address := func(address string) aprond.Principal {
		p, err := aprond.ParsePrincipal(address)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	s = serve(t, lobby.ModePrivate, keptIn(memory), with("private", func(r *aprond.Registrar) error {
		return r.RestrictSignIn().Allow(address("ann@example.com"), address("wes@example.com"))
	}))
	// signup is absent, the same as auth: an allowlisted address signs up
	// by email, and an invitation with its token.
	if info := s.Dial().ServerInfo(); !slices.Equal(info.Auth, []string{"email", "token"}) || info.Signup != nil {
		t.Fatalf("auth %v, signup %v", info.Auth, info.Signup)
	}
	s.noCodes(t, "bob@example.com")
	inRooms(t, s.account(t, "ann"), "general")
	if !s.access.Waiting("wes") {
		t.Fatal("wes does not wait")
	}
	if err := s.access.Welcome(t.Context(), "wes"); err != nil {
		t.Fatal(err)
	}
	wes := s.account(t, "wes")
	shows(t, s, wes)
	inRooms(t, wes, "general", "lobby")
}
