package lobby_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
	"github.com/apron-chat/apron-server-go/aprond/lobby"
	"github.com/apron-chat/apron-server-go/internal/oauthtest"
	"github.com/apron-chat/apron-server-go/store"
)

// /lobby close closes the Lobby to newcomers: its guests go, told why,
// new connections are offered no guests or sign-ups, and waiting accounts
// stay, a guest's that signed up included. It stays closed across a restart, and opens again.
func TestLobbyOpenAndClose(t *testing.T) {
	memory := store.NewMemory()
	mail := &aprondtest.Mailbox{}
	at := setup{mode: lobby.ModeLobby, store: memory, mail: mail, configure: lobbyRoles}
	s := start(t, at)
	ada, adaAuth := s.emailSignUp(t, "ada@example.com", "ada", "general")
	_, waiting := s.emailSignUp(t, "wes@example.com", "wes", "lobby")
	guest, _ := s.lobbyGuest(t)
	// A guest that signs up becomes a waiting account in place, which
	// closing the Lobby does not let go.
	otto, _ := s.lobbyGuest(t)
	propose(t, otto, "otto@example.com")
	approve(t, otto, s.code(t, "otto@example.com"), nil)
	guest.drain(t)
	if before, reply := ada.command(t, "general", "/lobby"); errorCode(reply) != 0 || lastNotice(t, before) != "The Public Lobby is open; `/lobby open` and `/lobby close` open and close it to newcomers." {
		t.Fatalf("/lobby = %#v after %#v", reply, before)
	}
	ada.drain(t)

	if before, reply := ada.command(t, "general", "/lobby open"); errorCode(reply) != 0 || noticeText(t, before[0]) != "The Public Lobby is open already." {
		t.Fatalf("/lobby open = %#v after %#v", reply, before)
	}
	for _, line := range []string{"/lobby shut", "/lobby lobby", "/lobby open now"} {
		if _, reply := ada.command(t, "general", line); errorCode(reply) != aprond.CodeInvalidParams || errorMessage(reply) != "Usage: /lobby [open|close]" {
			t.Fatalf("%s = %#v", line, reply)
		}
	}
	before, reply := ada.command(t, "general", "/lobby close")
	if errorCode(reply) != 0 || len(before) != 2 {
		t.Fatalf("/lobby close = %#v after %#v", reply, before)
	}
	if params := notificationParams(t, before[0], "server"); slices.Contains(asList(params["auth"]), any("guest")) {
		t.Fatalf("the admin's server frame: %#v", params)
	}
	if text := noticeText(t, before[1]); !strings.HasPrefix(text, "The Public Lobby is closed: no new guests or sign-ups") {
		t.Fatalf("the admin's notice %q", text)
	}
	if text := noticeText(t, guest.read(t)); text != "The Public Lobby is closed" {
		t.Fatalf("the guest's notice %q", text)
	}
	// Then the error about the connection as a whole (§1.1), without id.
	if frame := guest.read(t); !reflect.DeepEqual(frame, map[string]any{"error": map[string]any{"code": float64(aprond.CodeDenied), "message": "The Public Lobby is closed. Ask for an invite link."}}) {
		t.Fatalf("the guest's error %#v", frame)
	}
	// Then its connection closes, with 1008, policy violation.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_, _, err := guest.ws.Read(ctx)
	cancel()
	if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("the guest's connection after the error: %v", err)
	}
	if s.access.Open() {
		t.Fatal("Open after closing it")
	}
	// It is told the guest left, perhaps after the close's handshake.
	before, _ = otto.request(t, "history", map[string]any{"room_id": "lobby"})
	for _, frame := range append(otto.drain(t), before...) {
		if frame["error"] != nil || frame["method"] == "message" {
			t.Fatalf("the guest that signed up got %#v", frame)
		}
	}

	checkClosed := func(s *server) {
		t.Helper()
		newcomer, frame := s.dial(t, "")
		params := frame["params"].(map[string]any)
		if !reflect.DeepEqual(params["auth"], []any{"email", "token"}) || !reflect.DeepEqual(params["signup"], []any{}) || params["ext"] != nil {
			t.Fatalf("a newcomer's server frame while closed: %#v", params)
		}
		if frame := newcomer.call(t, "auth", map[string]any{"scheme": "guest"}); errorCode(frame) != aprond.CodeUnsupported || errorMessage(frame) != "The Public Lobby is closed; sign in with an account" {
			t.Fatalf("a guest while closed: %#v", frame)
		}
		// A new address is mailed no code: nobody new may sign up.
		propose(t, newcomer, "new@example.com")
		s.noCode(t, "new@example.com")
		// A waiting account still signs in, to the Lobby.
		c, frame := s.resume(t, waiting["token"])
		if you := youOf(frame["result"].(map[string]any)); permissionsOf(you) != nil || !reflect.DeepEqual(rolesOf(you), []any{"waiting"}) {
			t.Fatalf("a waiting account while closed: %#v", frame)
		}
		// The whole server frame follows the sign-in.
		notificationParams(t, c.read(t), "server")
		historyPage(t, c, "lobby")
	}
	checkClosed(s)
	// Newcomers are let in as in private mode: one the operator names
	// signs up, as a member.
	mo, _ := s.dial(t, "")
	propose(t, mo, "mo@example.com")
	if _, result := approve(t, mo, s.code(t, "mo@example.com"), map[string]any{"user_id": "mo"}); !reflect.DeepEqual(rolesOf(youOf(result)), []any{"moderator"}) {
		t.Fatalf("a named newcomer while closed: %#v", result)
	}
	s.stop()

	s = start(t, at)
	checkClosed(s)
	ada, _ = s.resume(t, adaAuth["token"])
	ada.drain(t)
	if before, reply := ada.command(t, "general", "/lobby close"); errorCode(reply) != 0 || noticeText(t, before[0]) != "The Public Lobby is closed already." {
		t.Fatalf("/lobby close when closed = %#v after %#v", reply, before)
	}
	if before, reply := ada.command(t, "general", "/lobby"); errorCode(reply) != 0 || !strings.HasPrefix(noticeText(t, before[0]), "The Public Lobby is closed;") {
		t.Fatalf("/lobby when closed = %#v after %#v", reply, before)
	}
	if before, reply := ada.command(t, "general", "/lobby open"); errorCode(reply) != 0 || lastNotice(t, before) != "The Public Lobby is open again: anyone may come in as a guest or sign up, and see what it holds, what was posted while it was closed included." {
		t.Fatalf("/lobby open = %#v after %#v", reply, before)
	}
	s.lobbyGuest(t)
	if !s.access.Open() {
		t.Fatal("not open")
	}
}

// Switching modes: existing accounts are members in lobby mode, the waiting
// tier is ignored but kept in public mode, and waiting accounts may not
// sign in in private mode.
func TestAccessModeSwitches(t *testing.T) {
	memory := store.NewMemory()
	mail := &aprondtest.Mailbox{}
	at := func(mode lobby.Mode) *server {
		return start(t, setup{mode: mode, store: memory, mail: mail})
	}
	s := at("public")
	_, bob := s.emailSignUp(t, "bob@example.com", "bob", "general")
	s.stop()

	// Public to lobby: bob is a member, and the Lobby is made.
	s = at(lobby.ModeLobby)
	c, frame := s.resume(t, bob["token"])
	if you := youOf(frame["result"].(map[string]any)); permissionsOf(you) != nil || !reflect.DeepEqual(rolesOf(you), []any{}) || s.access.Waiting("bob") {
		t.Fatalf("bob in lobby mode: %#v", you)
	}
	historyPage(t, c, "general")
	historyPage(t, c, "lobby")
	_, wes := s.emailSignUp(t, "wes@example.com", "wes", "lobby")
	s.stop()

	// Lobby to public: wes signs in as a member, and may join general.
	s = at("public")
	c, frame = s.resume(t, wes["token"])
	if you := youOf(frame["result"].(map[string]any)); permissionsOf(you) != nil || !reflect.DeepEqual(rolesOf(you), []any{}) {
		t.Fatalf("wes in public mode: %#v", you)
	}
	c.drain(t)
	joinRoom(t, c, "general")
	if lobbyRoom := listRooms(t, c, map[string]any{"room_id": "lobby"}); len(roomIDs(t, lobbyRoom["joined"])) != 1 {
		t.Fatalf("the Lobby in public mode: %#v", lobbyRoom)
	}
	_, server := s.dial(t, "")
	if ext, _ := server["params"].(map[string]any)["ext"].(map[string]any); ext["settings"] != nil {
		t.Fatalf("a public server frame %#v", server)
	}
	s.stop()

	// Back to lobby: wes waits again, taken out of general.
	s = at(lobby.ModeLobby)
	c, frame = s.resume(t, wes["token"])
	if you := youOf(frame["result"].(map[string]any)); !reflect.DeepEqual(rolesOf(you), []any{"waiting"}) || !s.access.Waiting("wes") {
		t.Fatalf("wes back in lobby mode: %#v", you)
	}
	c.drain(t)
	if joined := joinedRooms(t, c); !reflect.DeepEqual(joined, []string{"lobby"}) {
		t.Fatalf("wes joined %v", joined)
	}
	s.stop()

	// Lobby to private: wes may not sign in; bob may.
	s = at(lobby.ModePrivate)
	if _, frame = s.resume(t, wes["token"]); errorCode(frame) != aprond.CodeDenied {
		t.Fatalf("wes in private mode: %#v", frame)
	}
	c, _ = s.dial(t, "")
	propose(t, c, "wes@example.com")
	s.noCode(t, "wes@example.com")
	if _, frame = s.resume(t, bob["token"]); errorCode(frame) != 0 {
		t.Fatalf("bob in private mode: %#v", frame)
	}
	s.stop()

	// Private to lobby: wes signs in again, waiting.
	s = at(lobby.ModeLobby)
	c, _ = s.dial(t, "")
	if _, result := s.signInByEmail(t, c, "wes@example.com", nil); !reflect.DeepEqual(rolesOf(youOf(result)), []any{"waiting"}) {
		t.Fatalf("wes after private mode: %#v", result)
	}
}

// Private mode, like DisableGuests, offers no guests.
func TestPrivateMode(t *testing.T) {
	for _, s := range []*server{
		start(t, setup{mode: lobby.ModePrivate}),
		start(t, setup{configure: func(config *aprond.Config) { config.DisableGuests = true }}),
	} {
		c, frame := s.dial(t, "")
		if params := frame["params"].(map[string]any); !reflect.DeepEqual(params["auth"], []any{"email", "token"}) || params["description"] != nil {
			t.Fatalf("private server frame %#v", params)
		}
		if frame := c.call(t, "auth", map[string]any{"scheme": "guest"}); errorCode(frame) != aprond.CodeUnsupported || errorMessage(frame) != "This server has no guests; sign in with an account" {
			t.Fatalf("a guest: %#v", frame)
		}
	}
}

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
	// waiting and welcomed are the policy's, which nothing grants.
	for _, role := range []string{"waiting", " Welcomed"} {
		config := aprond.DefaultConfig()
		config.Access = policy(t, lobby.ModeLobby, "")
		config.Roles = map[string][]string{role: {"ada"}}
		if app, err := aprond.Open(config); err == nil {
			_ = app.Shutdown(context.Background())
			t.Errorf("Open granted the role %q", role)
		}
	}

	// A room that exists becomes the Lobby as it is, but not a private one.
	memory := store.NewMemory()
	s := start(t, setup{store: memory})
	c, _ := s.dial(t, "")
	c.result(t, "auth", map[string]any{"scheme": "guest"})
	c.drain(t)
	private := makeRoom(t, c, map[string]any{"private": true, "title": "Secret"})
	hello := makeRoom(t, c, map[string]any{"title": "Hello"})
	s.stop()
	s = start(t, setup{mode: lobby.ModeLobby, room: hello, store: memory})
	c, _ = s.dial(t, "")
	c.result(t, "auth", map[string]any{"scheme": "guest"})
	c.drain(t)
	if list := listRooms(t, c, map[string]any{"room_id": hello}); asList(list["joined"])[0].(map[string]any)["title"] != "Hello" {
		t.Fatalf("the adopted Lobby: %#v", list)
	}
	s.stop()
	config := aprond.DefaultConfig()
	config.Store = memory
	config.Access = policy(t, lobby.ModeLobby, private)
	if app, err := aprond.Open(config); err == nil || !strings.Contains(err.Error(), "cannot be the Lobby") {
		if app != nil {
			_ = app.Shutdown(context.Background())
		}
		t.Errorf("a private room became the Lobby: %v", err)
	}

	// Nor may it be created with a room_id that is a user's user_id, as
	// one taken while the server was public.
	memory = store.NewMemory()
	mail := &aprondtest.Mailbox{}
	s = start(t, setup{mode: "public", store: memory, mail: mail})
	s.emailSignUp(t, "lou@example.com", "Lobby", "general")
	s.stop()
	config = aprond.DefaultConfig()
	config.Store = memory
	config.Access = policy(t, lobby.ModeLobby, "")
	if app, err := aprond.Open(config); err == nil || !strings.Contains(err.Error(), "is the user_id of a user") {
		if app != nil {
			_ = app.Shutdown(context.Background())
		}
		t.Errorf("the Lobby has a user's user_id: %v", err)
	}
}

// A write without a room_id is in the writer's home room for an extension
// that takes writes over too: the Lobby for a guest.
func TestLobbyTakeOverWithoutARoom(t *testing.T) {
	taken := make(chan []string, 1)
	s := start(t, setup{mode: lobby.ModeLobby, configure: func(config *aprond.Config) {
		config.Extensions = []aprond.Extension{extensionFunc{"mirror", func(r *aprond.Registrar) error {
			r.TakeOver(func(_ context.Context, w *aprond.Write) (aprond.WriteResult, error) {
				taken <- w.Rooms
				return aprond.WriteResult{}, aprond.ErrNotTaken
			})
			return nil
		}}}
	}})
	c, _ := s.lobbyGuest(t)
	c.request(t, "message", map[string]any{"body": map[string]any{"text": "hi"}})
	if rooms := <-taken; !reflect.DeepEqual(rooms, []string{"lobby"}) {
		t.Fatalf("the write is in %v", rooms)
	}
}

// Nobody takes a user_id that reads as the Lobby's room_id.
func TestLobbyNamesNoUser(t *testing.T) {
	s := start(t, setup{mode: lobby.ModeLobby})
	if c, _ := s.emailSignUp(t, "lou@example.com", "LOBBY", "lobby"); strings.EqualFold(c.userID, "lobby") {
		t.Fatalf("a user is %q", c.userID)
	}
}

// Closing the Lobby ends what its guests were still writing there, which a
// guest that leaves by itself goes on with.
func TestLobbyCloseEndsWrites(t *testing.T) {
	s := start(t, setup{mode: lobby.ModeLobby, configure: lobbyRoles})
	ada, _ := s.emailSignUp(t, "ada@example.com", "ada", "general")
	c, _ := s.lobbyGuest(t)
	before, _ := c.request(t, "command", map[string]any{"room_id": "lobby", "body": map[string]any{"text": "/embed-append"}})
	writeURL := ""
	for _, frame := range before {
		if match := regexp.MustCompile(`https?://[^\s"'<>\\]+/w[^\s"'<>\\]*`).FindString(fmt.Sprint(frame["params"])); match != "" {
			writeURL = match
		}
	}
	if writeURL == "" {
		t.Fatalf("no write URL in %#v", before)
	}
	body, writer := io.Pipe()
	done := make(chan int, 1)
	request, err := http.NewRequest(http.MethodPut, writeURL, body)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		status := 0
		if response, err := http.DefaultClient.Do(request); err == nil {
			status = response.StatusCode
			_ = response.Body.Close()
		}
		_ = body.Close()
		done <- status
	}()
	if _, err := io.WriteString(writer, "kept"); err != nil {
		t.Fatal(err)
	}
	text := func() string {
		page := ada.result(t, "history", map[string]any{"room_id": "lobby"})
		return fmt.Sprint(page["messages"])
	}
	// Its live text reads "kept" once the write has begun.
	liveURL := ""
	for deadline := time.Now().Add(5 * time.Second); liveURL == "" && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		liveURL = regexp.MustCompile(`https?://\S+/live/[^\]\s]+`).FindString(text())
	}
	live, err := http.Get(liveURL)
	if err != nil {
		t.Fatalf("live text %q: %v", liveURL, err)
	}
	defer live.Body.Close()
	if _, err := io.ReadFull(live.Body, make([]byte, len("kept"))); err != nil {
		t.Fatal(err)
	}
	if _, reply := ada.command(t, "general", "/lobby close"); errorCode(reply) != 0 {
		t.Fatalf("/lobby close = %#v", reply)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, err := io.WriteString(writer, "spam"); err != nil {
			break
		}
	}
	_ = writer.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the write goes on")
	}
	if got := text(); strings.Contains(got, "spam") || !strings.Contains(got, "kept") {
		t.Fatalf("a guest let go wrote on, or lost what arrived: %s", got)
	}
}

// A waiting account lets no link act as it, which would name the link's
// rooms, that it does not see; and a link it let act for it while the
// server was public acts for it in no room by leaving the room out.
func TestLobbyDelegation(t *testing.T) {
	const address = "wss://irc.example/ws"
	memory, mail := store.NewMemory(), &aprondtest.Mailbox{}
	var link *aprond.Link
	at := func(mode lobby.Mode) setup {
		return setup{mode: mode, store: memory, mail: mail, configure: func(config *aprond.Config) {
			config.Delegation = []string{"irc"}
			config.Extensions = []aprond.Extension{extensionFunc{"irc", func(r *aprond.Registrar) error {
				var err error
				link, err = r.Remote(address, aprond.LinkOptions{Rooms: []aprond.LinkRoom{{Room: "general", Remote: "#general", Direction: aprond.LinkBoth}}})
				return err
			}}}
		}}
	}
	s := start(t, at(lobby.ModeLobby))
	wes, result := s.emailSignUp(t, "wes@example.com", "wes", "lobby")
	frame := wes.call(t, "command", map[string]any{"room_id": "lobby", "body": map[string]any{"text": "/delegate " + address}})
	if errorCode(frame) != aprond.CodeDenied || strings.Contains(fmt.Sprint(frame), "eneral") {
		t.Fatalf("a waiting account's /delegate: %#v", frame)
	}
	wes.expectError(t, "account.delegate", map[string]any{"link": address}, aprond.CodeDenied)
	s.stop()

	s = start(t, at("public"))
	wes, _ = s.resume(t, result["token"])
	wes.request(t, "command", map[string]any{"room_id": "lobby", "body": map[string]any{"text": "/delegate " + address}})
	s.stop()

	start(t, at(lobby.ModeLobby))
	actor, err := link.Actor(context.Background(), "wes")
	if err != nil {
		t.Fatal(err)
	}
	for _, params := range []map[string]any{{"body": map[string]any{"text": "hi"}}, {"room_id": "lobby", "body": map[string]any{"text": "hi"}}} {
		if _, err := actor.Call(context.Background(), "message", params); !errors.Is(err, aprond.ErrDenied) {
			t.Errorf("the link posts %v in the Lobby: %v", params, err)
		}
	}
}

// In lobby mode only the Lobby and its threads are public to extensions,
// while the Lobby is open.
func TestLobbyPublicRooms(t *testing.T) {
	var host *aprond.Host
	s := start(t, setup{mode: lobby.ModeLobby, configure: func(config *aprond.Config) {
		lobbyRoles(config)
		config.Extensions = []aprond.Extension{extensionFunc{"web", func(r *aprond.Registrar) error {
			host = r.Host
			return nil
		}}}
	}})
	ada, _ := s.emailSignUp(t, "ada@example.com", "ada", "general")
	thread := makeRoom(t, ada, map[string]any{"parent_room_id": "lobby", "description": "Intros"})
	if !host.Public("lobby") || !host.Public(thread) || host.Public("general") {
		t.Fatal("Public disagrees with the Lobby")
	}
	if admin, ok := host.User("ada"); !ok || s.access.Waiting(admin.ID) {
		t.Fatal("the admin waits")
	}
	ada.drain(t)
	if _, reply := ada.command(t, "general", "/lobby close"); errorCode(reply) != 0 {
		t.Fatalf("/lobby close = %#v", reply)
	}
	if host.Public("lobby") {
		t.Fatal("a closed Lobby is public")
	}
}

// In private mode nobody makes an account by themselves: a passkey
// registration, an email address no account has, and an external identity
// no account has are refused, unless an invitation comes with the
// registration. Existing accounts sign in by every scheme, and add to
// themselves.
func TestPrivateModeIsInviteOnly(t *testing.T) {
	memory := store.NewMemory()
	mail := &aprondtest.Mailbox{}
	identity := &aprond.Identity{Subject: "idp:1", Name: "Ext", UserID: "ext"}
	at := func(mode lobby.Mode) *server {
		return start(t, setup{mode: mode, store: memory, mail: mail, configure: func(config *aprond.Config) {
			config.WebAuthn = testWebAuthn(t)
			config.Extensions = []aprond.Extension{&sso{identity}}
		}})
	}
	external := func(s *server) map[string]any {
		t.Helper()
		c, _ := s.dial(t, "")
		page := c.result(t, "auth", map[string]any{"scheme": "external"})["external"].(map[string]any)["url"].(string)
		app := oauthtest.New(t, s.http.URL)
		screen := app.Get(app.URL(page, nil))
		if screen.Status != http.StatusOK {
			return map[string]any{"status": screen.Status, "body": screen.Body}
		}
		params := app.Redemption(app.Code(app.Press(screen, "allow"), s.http.URL))
		params["scheme"] = "external"
		return c.call(t, "auth", params)
	}

	// Public mode: an account by email, by passkey, and by external sign-in.
	s := at("public")
	s.emailSignUp(t, "eve@example.com", "eve", "general")
	pat, _ := s.dial(t, testPasskeyOrigin)
	passkey := newTestAuthenticator(t)
	passkeyResult(t, registerPasskey(t, pat, passkey, map[string]any{"user_id": "pat"}))
	if frame := external(s); errorCode(frame) != 0 || frame["result"] == nil {
		t.Fatalf("external sign-up in public mode: %#v", frame)
	}
	s.stop()

	s = at(lobby.ModePrivate)
	newcomer, frame := s.dial(t, testPasskeyOrigin)
	// signup lists nothing: only an invitation makes an account, which
	// webauthn in auth carries.
	if params := frame["params"].(map[string]any); !reflect.DeepEqual(params["auth"], []any{"webauthn", "email", "external", "token"}) || !reflect.DeepEqual(params["signup"], []any{}) {
		t.Fatalf("auth %v, signup %v", params["auth"], params["signup"])
	}

	// A passkey registration without an invitation is refused.
	refusal := passkeyCall(t, newcomer, "register", "begin", map[string]any{"name": "New"})
	if errorCode(refusal) != aprond.CodeDenied || errorMessage(refusal) != "This server is invite-only; ask for an invite link" {
		t.Fatalf("a registration without an invitation: %#v", refusal)
	}
	// An address no account has is mailed no code.
	propose(t, newcomer, "new@example.com")
	s.noCode(t, "new@example.com")
	// An external identity no account has is refused on the page.
	identity.Subject, identity.UserID = "idp:2", "other"
	if refused := external(s); refused["status"] != http.StatusForbidden {
		t.Fatalf("a new external identity: %#v", refused)
	}

	// An invitation makes an account.
	invitation, err := s.Invite(context.Background(), aprond.InvitationOptions{Name: "Ivy"})
	if err != nil {
		t.Fatal(err)
	}
	invited, _ := s.dial(t, testPasskeyOrigin)
	if you := youOf(passkeyResult(t, registerPasskey(t, invited, newTestAuthenticator(t), map[string]any{"invitation": invitation.Token}))); you["name"] != "Ivy" {
		t.Fatalf("an invited registration: %#v", you)
	}

	// Existing accounts sign in by every scheme.
	identity.Subject, identity.UserID = "idp:1", "ext"
	if signedIn := external(s); errorCode(signedIn) != 0 || youOf(signedIn["result"].(map[string]any))["user_id"] != "ext" {
		t.Fatalf("an existing external identity: %#v", signedIn)
	}
	login, _ := s.dial(t, testPasskeyOrigin)
	options := passkeyResult(t, passkeyCall(t, login, "login", "begin", nil))
	if you := youOf(passkeyResult(t, passkeyCall(t, login, "login", "finish", map[string]any{"credential": passkey.assertion(t, options, testPasskeyOrigin)}))); you["user_id"] != "pat" {
		t.Fatalf("a passkey login: %#v", you)
	}
	eve, _ := s.dial(t, testPasskeyOrigin)
	s.signInByEmail(t, eve, "eve@example.com", nil)
	if eve.userID != "eve" {
		t.Fatalf("an email sign-in as %s", eve.userID)
	}
	eve.drain(t)
	// And add to themselves: eve's first passkey.
	if you := youOf(passkeyResult(t, registerPasskey(t, eve, newTestAuthenticator(t), nil))); you["user_id"] != "eve" {
		t.Fatalf("eve's passkey: %#v", you)
	}
}

// restrictedTo is an extension that restricts sign-in to the addresses.
func restrictedTo(addresses ...string) aprond.Extension {
	return extensionFunc{"private", func(r *aprond.Registrar) error {
		list := r.RestrictSignIn()
		for _, address := range addresses {
			p, err := aprond.ParsePrincipal(address)
			if err != nil {
				return err
			}
			if err := list.Allow(p); err != nil {
				return err
			}
		}
		return nil
	}}
}

// An allowlist is the operator's own choice: in private mode an address it
// names may still make its account, and signup lists email.
func TestPrivateModeWithAnAllowlist(t *testing.T) {
	s := start(t, setup{mode: lobby.ModePrivate, configure: func(config *aprond.Config) {
		config.Extensions = []aprond.Extension{restrictedTo("ann@example.com")}
	}})
	ann, frame := s.dial(t, "")
	if params := frame["params"].(map[string]any); !reflect.DeepEqual(params["signup"], []any{"email"}) {
		t.Fatalf("signup %v", params["signup"])
	}
	s.signInByEmail(t, ann, "ann@example.com", map[string]any{"user_id": "ann"})
	// The whole server frame follows the sign-in, then the join.
	notificationParams(t, ann.read(t), "server")
	expectJoined(t, ann, "general", "ann")
	bob, _ := s.dial(t, "")
	propose(t, bob, "bob@example.com")
	s.noCode(t, "bob@example.com")
}

// /welcome in private mode admits a waiting account left from lobby mode,
// which then signs in as a member.
func TestPrivateModeWelcome(t *testing.T) {
	memory := store.NewMemory()
	mail := &aprondtest.Mailbox{}
	at := func(mode lobby.Mode) *server {
		return start(t, setup{mode: mode, store: memory, mail: mail, configure: lobbyRoles})
	}
	s := at(lobby.ModeLobby)
	s.emailSignUp(t, "wes@example.com", "wes", "lobby")
	s.emailSignUp(t, "val@example.com", "val", "lobby")
	s.stop()

	s = at(lobby.ModePrivate)
	if !s.access.Waiting("wes") || !s.access.Waiting("val") {
		t.Fatal("the waiting accounts do not wait in private mode")
	}
	c, _ := s.dial(t, "")
	propose(t, c, "val@example.com")
	s.noCode(t, "val@example.com")
	// An identity a role is granted to, by the operator, makes its account.
	ada, _ := s.dial(t, "")
	s.signInByEmail(t, ada, "ada@example.com", map[string]any{"user_id": "ada"})
	ada.drain(t)
	before, _ := ada.command(t, "general", "/help")
	if text := noticeText(t, before[0]); !strings.Contains(text, "`/welcome [<user_id>|@user]`") || strings.Contains(text, "/lobby") {
		t.Fatalf("/help in private mode: %q", text)
	}
	if before, reply := ada.command(t, "general", "/welcome @ada"); errorCode(reply) != 0 || !strings.Contains(noticeText(t, before[0]), "already a member") {
		t.Fatalf("/welcome @ada = %#v after %#v", reply, before)
	}
	if _, reply := ada.command(t, "general", "/welcome nobody"); errorCode(reply) != aprond.CodeInvalidParams {
		t.Fatalf("/welcome nobody = %#v", reply)
	}
	if before, reply := ada.command(t, "general", "/welcome wes"); errorCode(reply) != 0 || lastNotice(t, before) != "@wes is in: they may sign in as a member now." {
		t.Fatalf("/welcome wes = %#v after %#v", reply, before)
	}
	if s.access.Waiting("wes") || !s.access.Waiting("val") {
		t.Fatal("wes still waits, or val does not")
	}
	wes, _ := s.dial(t, "")
	_, result := s.signInByEmail(t, wes, "wes@example.com", nil)
	if you := youOf(result); you["user_id"] != "wes" || !reflect.DeepEqual(rolesOf(you), []any{}) {
		t.Fatalf("wes signed in as %#v", you)
	}
	wes.drain(t)
	historyPage(t, wes, "general")
	if joined := joinedRooms(t, wes); !slices.Contains(joined, "general") {
		t.Fatalf("wes joined %v", joined)
	}
}

// In private mode the operator's word lets in a waiting account left from
// lobby mode: a role grant or an allowlist entry naming it makes it a
// member, and it signs in as one, in general.
func TestPrivateModeAdmitsNamedWaitingAccounts(t *testing.T) {
	for name, configure := range map[string]func(*aprond.Config){
		"role": func(config *aprond.Config) {
			config.Roles = map[string][]string{"staff": {"wes@example.com"}}
		},
		"allowlist": func(config *aprond.Config) {
			config.Extensions = []aprond.Extension{restrictedTo("wes@example.com")}
		},
	} {
		t.Run(name, func(t *testing.T) {
			memory := store.NewMemory()
			mail := &aprondtest.Mailbox{}
			s := start(t, setup{mode: lobby.ModeLobby, store: memory, mail: mail})
			s.emailSignUp(t, "wes@example.com", "wes", "lobby")
			s.stop()

			s = start(t, setup{mode: lobby.ModePrivate, store: memory, mail: mail, configure: configure})
			if s.access.Waiting("wes") {
				t.Fatal("wes still waits")
			}
			wes, _ := s.dial(t, "")
			_, result := s.signInByEmail(t, wes, "wes@example.com", nil)
			if you := youOf(result); you["user_id"] != "wes" || slices.Contains(rolesOf(you), any("waiting")) {
				t.Fatalf("wes signed in as %#v", you)
			}
			wes.drain(t)
			if joined := joinedRooms(t, wes); !slices.Contains(joined, "general") {
				t.Fatalf("wes joined %v", joined)
			}
		})
	}
	// An allowlist entry made while the server runs lets one in too.
	memory := store.NewMemory()
	mail := &aprondtest.Mailbox{}
	s := start(t, setup{mode: lobby.ModeLobby, store: memory, mail: mail})
	s.emailSignUp(t, "wes@example.com", "wes", "lobby")
	s.stop()
	var list *aprond.Allowlist
	s = start(t, setup{mode: lobby.ModePrivate, store: memory, mail: mail, configure: func(config *aprond.Config) {
		config.Extensions = []aprond.Extension{extensionFunc{"private", func(r *aprond.Registrar) error {
			list = r.RestrictSignIn()
			return nil
		}}}
	}})
	if !s.access.Waiting("wes") {
		t.Fatal("wes does not wait")
	}
	p, err := aprond.ParsePrincipal("wes@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := list.Allow(p); err != nil {
		t.Fatal(err)
	}
	if s.access.Waiting("wes") {
		t.Fatal("wes waits once allowed")
	}
}

// A passkey registration without an invitation, on a server that takes
// nobody new by themselves, is refused in words that fit why.
func TestPasskeySignUpRefusals(t *testing.T) {
	for want, mode := range map[string]lobby.Mode{
		"This server is invite-only; ask for an invite link": lobby.ModePrivate,
		"The Public Lobby is closed; ask for an invite link": lobby.ModeLobby,
	} {
		s := start(t, setup{mode: mode, configure: func(config *aprond.Config) {
			lobbyRoles(config)
			config.WebAuthn = testWebAuthn(t)
		}})
		if mode == lobby.ModeLobby {
			ada, _ := s.emailSignUp(t, "ada@example.com", "ada", "general")
			ada.drain(t)
			if _, reply := ada.command(t, "general", "/lobby close"); errorCode(reply) != 0 {
				t.Fatalf("/lobby close = %#v", reply)
			}
		}
		c, _ := s.dial(t, testPasskeyOrigin)
		refusal := passkeyCall(t, c, "register", "begin", nil)
		if errorCode(refusal) != aprond.CodeDenied || errorMessage(refusal) != want {
			t.Errorf("refusal %#v, want %q", refusal, want)
		}
	}
}

// waiting and welcomed are the policy's: no invitation or identity grants
// them as held roles.
func TestPolicyRolesAreNotGranted(t *testing.T) {
	identity := &aprond.Identity{Subject: "idp:1", Name: "Ext", UserID: "ext", Roles: []string{"Welcomed", "staff", "waiting"}}
	s := start(t, setup{mode: lobby.ModeLobby, configure: func(config *aprond.Config) {
		config.Extensions = []aprond.Extension{&sso{identity}}
	}})
	if _, err := s.Invite(context.Background(), aprond.InvitationOptions{Roles: []string{"Waiting"}}); err == nil {
		t.Fatal("an invitation granted waiting")
	}
	c, _ := s.dial(t, "")
	page := c.result(t, "auth", map[string]any{"scheme": "external"})["external"].(map[string]any)["url"].(string)
	app := oauthtest.New(t, s.http.URL)
	screen := app.Get(app.URL(page, nil))
	params := app.Redemption(app.Code(app.Press(screen, "allow"), s.http.URL))
	params["scheme"] = "external"
	// The account signed itself up: it waits, and holds staff alone.
	if roles := rolesOf(youOf(c.result(t, "auth", params))); !reflect.DeepEqual(roles, []any{"staff", "waiting"}) {
		t.Fatalf("roles %v", roles)
	}
	if !s.access.Waiting("ext") {
		t.Fatal("ext does not wait")
	}
}
