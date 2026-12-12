package lobby_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/lobby"
	"github.com/apron-chat/apron-server-go/store"
)

// /welcome lets a guest in once it signs up, and a waiting account at once.
func TestLobbyWelcome(t *testing.T) {
	s := lobbyServer(t)
	ada, _ := s.emailSignUp(t, "ada@example.com", "ada", "general")
	joinRoom(t, ada, "lobby")
	// Rooms a member sees: other, but not the private room, nor general's
	// thread, which room_list lists only by its parent.
	other := makeRoom(t, ada, map[string]any{"title": "Other"})
	makeRoom(t, ada, map[string]any{"title": "Secret", "private": true})
	makeRoom(t, ada, map[string]any{"parent_room_id": "general", "description": "Side talk"})
	ada.drain(t)
	guest, _ := s.lobbyGuest(t)
	expectMembership(t, ada, "lobby", guest.userID, true)

	// /help lists /welcome and /lobby to admins and moderators only.
	before, _ := ada.command(t, "general", "/help")
	if text := noticeText(t, before[0]); !strings.Contains(text, "`/welcome [<user_id>|@user]`") || !strings.Contains(text, "`/lobby [open|close]`") {
		t.Fatalf("an admin's /help: %q", text)
	}
	guest.drain(t)
	before, _ = guest.command(t, "lobby", "/help")
	if text := noticeText(t, before[0]); strings.Contains(text, "/welcome ") || strings.Contains(text, "/lobby") {
		t.Fatalf("a guest's /help: %q", text)
	}

	// Unknown users, and members, change nothing.
	if _, reply := ada.command(t, "general", "/welcome nobody"); errorCode(reply) != aprond.CodeInvalidParams {
		t.Fatalf("/welcome nobody = %#v", reply)
	}
	if _, reply := ada.command(t, "general", "/welcome"); errorCode(reply) != aprond.CodeInvalidParams {
		t.Fatalf("/welcome = %#v", reply)
	}
	if before, reply := ada.command(t, "general", "/welcome @ada"); errorCode(reply) != 0 || len(before) != 1 || !strings.Contains(noticeText(t, before[0]), "already a member") {
		t.Fatalf("/welcome @ada = %#v after %#v", reply, before)
	}

	// The guest is welcomed: its you, then a notice; those in the Lobby see
	// its role; the welcomer a notice before the result.
	before, reply := ada.command(t, "general", "/welcome @"+guest.userID)
	if errorCode(reply) != 0 || len(before) != 2 {
		t.Fatalf("/welcome guest = %#v after %#v", reply, before)
	}
	if user := notificationParams(t, before[0], "user")["new"].(map[string]any); !reflect.DeepEqual(rolesOf(user), []any{aprond.RoleGuest, "welcomed"}) || permissionsOf(user) != nil {
		t.Fatalf("others see the welcomed guest as %#v", user)
	}
	if text := noticeText(t, before[1]); text != "@"+guest.userID+" is welcomed: they become a member once they sign up, unless they leave first." {
		t.Fatalf("the welcomer's notice %q", text)
	}
	you := youOf(notificationParams(t, guest.read(t), "user"))
	if permissionsOf(you) != nil || !reflect.DeepEqual(rolesOf(you), []any{aprond.RoleGuest, "welcomed"}) {
		t.Fatalf("the welcomed guest's you: %#v", you)
	}
	if text := noticeText(t, guest.read(t)); text != "@ada welcomed you. Add a way to sign in to finish joining; until you do, closing this page ends your visit." {
		t.Fatalf("the welcomed guest's notice %q", text)
	}
	if s.access.Waiting(guest.userID) {
		t.Fatal("a welcomed guest is waiting")
	}
	// It is still limited to the Lobby.
	guest.expectError(t, "history", map[string]any{"room_id": "general"}, aprond.CodeInvalidParams)

	// It adds an address, and becomes a member in place (§3.3.3): it
	// keeps its user_id, and its roles guest and welcomed go, which who
	// shares the Lobby with it is told; after the result it joins general,
	// and room_list shows it the other rooms it sees now.
	ada.drain(t)
	propose(t, guest, "gus@example.com")
	_, result := approve(t, guest, s.code(t, "gus@example.com"), nil)
	if you := youOf(result); you["user_id"] != guest.userID || permissionsOf(you) != nil || !reflect.DeepEqual(rolesOf(you), []any{}) {
		t.Fatalf("the welcomed guest signed up as %#v", you)
	}
	if user := notificationParams(t, ada.read(t), "user")["new"].(map[string]any); user["user_id"] != guest.userID || !reflect.DeepEqual(rolesOf(user), []any{}) {
		t.Fatalf("others see the welcomed guest's account as %#v", user)
	}
	expectMembership(t, ada, "general", guest.userID, true)
	expectListedSince(t, guest, expectAdmitted(t, guest), []string{other})
	historyPage(t, guest, "general")
	if s.access.Waiting(guest.userID) {
		t.Fatal("the member is waiting")
	}

	// A guest that signs up unwelcomed waits; welcoming it lets it in at once.
	otto, _ := s.lobbyGuest(t)
	propose(t, otto, "otto@example.com")
	_, result = approve(t, otto, s.code(t, "otto@example.com"), nil)
	if you := youOf(result); you["user_id"] != otto.userID || permissionsOf(you) != nil || !reflect.DeepEqual(rolesOf(you), []any{"waiting"}) {
		t.Fatalf("an unwelcomed guest signed up as %#v", you)
	}
	if !s.access.Waiting(otto.userID) {
		t.Fatal("the waiting account is not waiting")
	}
	otto.drain(t)
	ada.drain(t)
	before, reply = ada.command(t, "general", "/welcome "+otto.userID)
	if errorCode(reply) != 0 || lastNotice(t, before) != "@"+otto.userID+" is in: they are a member now." {
		t.Fatalf("/welcome waiting = %#v after %#v", reply, before)
	}
	you = youOf(notificationParams(t, otto.read(t), "user"))
	if permissionsOf(you) != nil || !reflect.DeepEqual(rolesOf(you), []any{}) {
		t.Fatalf("the admitted account's you: %#v", you)
	}
	since := expectAdmitted(t, otto)
	if text := noticeText(t, otto.read(t)); text != "@ada welcomed you in." {
		t.Fatalf("the admitted account's notice %q", text)
	}
	expectListedSince(t, otto, since, []string{other})
	if s.access.Waiting(otto.userID) {
		t.Fatal("the admitted account still waits")
	}
}

// /welcome takes its user as typed with an autocompleted @, or from the
// message it replies to.
func TestLobbyWelcomeByReply(t *testing.T) {
	s := lobbyServer(t)
	ada, _ := s.emailSignUp(t, "ada@example.com", "ada", "general")
	joinRoom(t, ada, "lobby")
	guest, _ := s.lobbyGuest(t)
	ada.drain(t)
	guest.drain(t)

	// The guest introduces itself; an admin replies to it with /welcome.
	intro := post(t, guest, "lobby", "Hi, I'm Gus")
	ada.drain(t)
	before, _ := ada.request(t, "command", map[string]any{"room_id": "lobby", "reply_to": map[string]any{"message_id": intro}, "body": map[string]any{"text": "/welcome"}})
	if !strings.Contains(lastNotice(t, before), "@"+guest.userID+" is welcomed") {
		t.Fatalf("/welcome in reply: %#v", before)
	}
	// Typed with the @ autocompletion leaves, and a trailing space: the
	// same user, welcomed already.
	if before, reply := ada.command(t, "lobby", "/welcome @"+guest.userID+" "); errorCode(reply) != 0 || lastNotice(t, before) != "@"+guest.userID+" is welcomed already; they become a member once they sign up, unless they leave first." {
		t.Fatalf("/welcome @user = %#v after %#v", reply, before)
	}
	// A mention whose text is a display name of several words: the mention.
	before, _ = ada.request(t, "command", map[string]any{"room_id": "lobby", "body": map[string]any{"text": "/welcome @Guest Gus", "mentions": []any{guest.userID}}})
	if !strings.Contains(lastNotice(t, before), "@"+guest.userID+" is welcomed already") {
		t.Fatalf("/welcome with a mention: %#v", before)
	}
	// Several words and no mention: no one.
	if _, reply := ada.command(t, "lobby", "/welcome Guest Gus"); errorCode(reply) != aprond.CodeInvalidParams {
		t.Fatalf("/welcome of several words = %#v", reply)
	}
	// A reply to one's own message names oneself, a member already.
	mine := post(t, ada, "lobby", "Welcome, all")
	ada.drain(t)
	before, _ = ada.request(t, "command", map[string]any{"room_id": "lobby", "reply_to": map[string]any{"message_id": mine}, "body": map[string]any{"text": "/welcome"}})
	if !strings.Contains(lastNotice(t, before), "already a member") {
		t.Fatalf("/welcome in reply to oneself: %#v", before)
	}
}

// /welcome's target: the one mention, whatever the text; else the one word
// typed; else the author of the message it replies to. Several mentions,
// or no target, are invalid_params, and a guest that left is named so.
func TestLobbyWelcomeTarget(t *testing.T) {
	s := lobbyServer(t)
	ada, _ := s.emailSignUp(t, "ada@example.com", "ada", "general")
	joinRoom(t, ada, "lobby")
	first, _ := s.lobbyGuest(t)
	second, _ := s.lobbyGuest(t)
	third, _ := s.lobbyGuest(t)
	first.drain(t)
	intro := post(t, first, "lobby", "Hi")
	ada.drain(t)
	welcome := func(params map[string]any) (string, int) {
		t.Helper()
		params["room_id"] = "lobby"
		before, reply := ada.exchange(t, "command", params)
		if code := errorCode(reply); code != 0 {
			return errorMessage(reply), code
		}
		var notices []string
		for _, frame := range before {
			if params, _ := frame["params"].(map[string]any); frame["method"] == "message" && params["from"].(map[string]any)["user_id"] == privateNoticeID {
				notices = append(notices, noticeText(t, frame))
			}
		}
		return notices[len(notices)-1], 0
	}
	// The mention wins over the typed word.
	if text, code := welcome(map[string]any{"body": map[string]any{"text": "/welcome @" + second.userID, "mentions": []any{first.userID}}}); code != 0 || !strings.Contains(text, "@"+first.userID+" is welcomed") {
		t.Fatalf("mention over the typed word: %q %d", text, code)
	}
	// The typed word wins over the reply.
	if text, code := welcome(map[string]any{"reply_to": map[string]any{"message_id": intro}, "body": map[string]any{"text": "/welcome " + second.userID}}); code != 0 || !strings.Contains(text, "@"+second.userID+" is welcomed") {
		t.Fatalf("typed word over the reply: %q %d", text, code)
	}
	// The reply's author, without either.
	if text, code := welcome(map[string]any{"reply_to": map[string]any{"message_id": intro}, "body": map[string]any{"text": "/welcome"}}); code != 0 || !strings.Contains(text, "@"+first.userID+" is welcomed already") {
		t.Fatalf("reply: %q %d", text, code)
	}
	// Several mentions, with or without a reply, and nothing at all.
	for name, params := range map[string]map[string]any{
		"mentions":            {"body": map[string]any{"text": "/welcome @a @b", "mentions": []any{first.userID, third.userID}}},
		"mentions with reply": {"reply_to": map[string]any{"message_id": intro}, "body": map[string]any{"text": "/welcome", "mentions": []any{first.userID, third.userID}}},
		"nothing":             {"body": map[string]any{"text": "/welcome"}},
	} {
		if text, code := welcome(params); code != aprond.CodeInvalidParams {
			t.Errorf("%s: %q %d", name, text, code)
		}
	}
	// A guest that left is unknown, as anyone the server does not know.
	_ = third.ws.Close(websocket.StatusNormalClosure, "bye")
	deadline := time.Now().Add(5 * time.Second)
	for {
		text, code := welcome(map[string]any{"body": map[string]any{"text": "/welcome " + third.userID}})
		if code == aprond.CodeInvalidParams {
			if text != `Unknown user "`+third.userID+`"; a guest who has left needs an invite link instead` {
				t.Fatalf("a departed guest: %q", text)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("/welcome of a departed guest: %q %d", text, code)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if text, code := welcome(map[string]any{"body": map[string]any{"text": "/welcome nobody"}}); code != aprond.CodeInvalidParams || text != `Unknown user "nobody"; a guest who has left needs an invite link instead` {
		t.Fatalf("nobody: %q %d", text, code)
	}
}

// A welcomed guest that leaves before signing up is gone, and so is its
// welcome.
func TestLobbyWelcomedGuestLeaves(t *testing.T) {
	s := lobbyServer(t)
	mo, _ := s.emailSignUp(t, "mo@example.com", "mo", "general")
	guest, _ := s.lobbyGuest(t)
	if _, reply := mo.command(t, "general", "/welcome "+guest.userID); errorCode(reply) != 0 {
		t.Fatalf("a moderator's /welcome = %#v", reply)
	}
	_ = guest.ws.Close(websocket.StatusNormalClosure, "bye")
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, reply := mo.command(t, "general", "/welcome "+guest.userID)
		if errorCode(reply) == aprond.CodeInvalidParams {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("/welcome of a departed guest = %#v", reply)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// A new guest is no one welcomed.
	if _, result := s.lobbyGuest(t); !reflect.DeepEqual(rolesOf(youOf(result)), []any{aprond.RoleGuest}) {
		t.Fatalf("a new guest is %#v", youOf(result))
	}
}

// A passkey registration on a new connection makes a waiting account, and
// a welcomed guest, whose notice says to add a passkey, becomes a member
// with its passkey.
func TestLobbyPasskeySignUp(t *testing.T) {
	s := start(t, setup{mode: lobby.ModeLobby, configure: func(config *aprond.Config) {
		lobbyRoles(config)
		config.WebAuthn = testWebAuthn(t)
	}})
	fresh, _ := s.dial(t, testPasskeyOrigin)
	result := passkeyResult(t, registerPasskey(t, fresh, newTestAuthenticator(t), map[string]any{"name": "Fay", "user_id": "fay"}))
	if you := youOf(result); you["user_id"] != "fay" || !reflect.DeepEqual(rolesOf(you), []any{"waiting"}) {
		t.Fatalf("a fresh registration: %#v", you)
	}
	expectJoined(t, fresh, "lobby", "fay")
	if !s.access.Waiting("fay") {
		t.Fatal("a fresh registration does not wait")
	}

	guest, _ := s.guest(t, testPasskeyOrigin, "lobby")
	if err := s.access.Welcome(context.Background(), guest.userID); err != nil {
		t.Fatal(err)
	}
	notificationParams(t, guest.read(t), "user")
	if text := noticeText(t, guest.read(t)); !strings.HasPrefix(text, "An admin welcomed you. Add a passkey to finish joining") {
		t.Fatalf("the welcomed guest's notice %q", text)
	}
	guest.drain(t)
	result = passkeyResult(t, registerPasskey(t, guest, newTestAuthenticator(t), nil))
	if you := youOf(result); you["user_id"] != guest.userID || permissionsOf(you) != nil || !reflect.DeepEqual(rolesOf(you), []any{}) {
		t.Fatalf("a welcomed guest's passkey: %#v", you)
	}
	// The guest, an account in place, keeps the Lobby and joins general.
	expectJoined(t, guest, "general", guest.userID)
	if joined := joinedRooms(t, guest); !reflect.DeepEqual(joined, []string{"general", "lobby"}) {
		t.Fatalf("joined %v", joined)
	}
	if err := s.access.Welcome(context.Background(), "nobody"); err == nil {
		t.Fatal("Welcome of nobody succeeded")
	}
}

// A waiting account resumes as waiting, with its session token or a device
// token, and stays so across a restart until it is welcomed.
func TestLobbyWaitingAccountResumes(t *testing.T) {
	memory := store.NewMemory()
	s := start(t, setup{mode: lobby.ModeLobby, store: memory})
	wes, signedIn := s.emailSignUp(t, "wes@example.com", "wes", "lobby")
	before, reply := wes.command(t, "lobby", "/invite-device phone")
	if errorCode(reply) != 0 || len(before) != 1 {
		t.Fatalf("/invite-device = %#v after %#v", reply, before)
	}
	text := noticeText(t, before[0])
	at := strings.Index(text, "apron_device_")
	device := text[at : at+len("apron_device_")+43]
	s.stop()

	s = start(t, setup{mode: lobby.ModeLobby, store: memory})
	for _, token := range []any{signedIn["token"], device} {
		c, frame := s.resume(t, token)
		you := youOf(frame["result"].(map[string]any))
		if you["user_id"] != "wes" || permissionsOf(you) != nil || !reflect.DeepEqual(rolesOf(you), []any{"waiting"}) {
			t.Fatalf("resumed as %#v", you)
		}
		c.expectError(t, "history", map[string]any{"room_id": "general"}, aprond.CodeInvalidParams)
		if joined := joinedRooms(t, c); !reflect.DeepEqual(joined, []string{"lobby"}) {
			t.Fatalf("joined %v", joined)
		}
	}
	if !s.access.Waiting("wes") {
		t.Fatal("not waiting after a restart")
	}
}

// A welcome decided from what was read of a user before it changed, as a
// concurrent /welcome is, decides again: a guest that signed up meanwhile,
// a waiting account now, becomes a member, never an account in the
// welcomed tier; and a second welcome of a welcomed guest finds it
// welcomed already.
func TestLobbyStaleWelcome(t *testing.T) {
	s := lobbyServer(t)
	s.emailSignUp(t, "ada@example.com", "ada", "general")
	guest, _ := s.lobbyGuest(t)
	stale, _ := s.access.User(guest.userID)
	propose(t, guest, "gus@example.com")
	_, result := approve(t, guest, s.code(t, "gus@example.com"), nil)
	if you := youOf(result); you["user_id"] != guest.userID || !reflect.DeepEqual(rolesOf(you), []any{"waiting"}) {
		t.Fatalf("signed up as %#v", you)
	}
	text, err := s.access.WelcomeAs(context.Background(), stale, "ada")
	now, _ := s.access.User(guest.userID)
	if err != nil || text != "@"+guest.userID+" is in: they are a member now." || now.Tier != aprond.TierMember || s.access.Waiting(guest.userID) {
		t.Fatalf("a stale welcome: %q %v, now %+v", text, err, now)
	}
	guest.drain(t)
	historyPage(t, guest, "general")

	other, _ := s.lobbyGuest(t)
	first, _ := s.access.User(other.userID)
	if _, err := s.access.WelcomeAs(context.Background(), first, "ada"); err != nil {
		t.Fatal(err)
	}
	if text, err := s.access.WelcomeAs(context.Background(), first, "mo"); err != nil || !strings.Contains(text, "is welcomed already") {
		t.Fatalf("a second welcome: %q %v", text, err)
	}
	if now, _ := s.access.User(other.userID); now.Tier != lobby.TierWelcomed || now.Account {
		t.Fatalf("after two welcomes: %+v", now)
	}
}

// A guest that leaves before its welcome is stored is told of as gone,
// invalid_params, not an internal error.
func TestLobbyWelcomeGoneGuest(t *testing.T) {
	s := lobbyServer(t)
	guest, _ := s.lobbyGuest(t)
	stale, _ := s.access.User(guest.userID)
	_ = guest.ws.CloseNow()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := s.access.User(guest.userID); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the guest stays")
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, err := s.access.WelcomeAs(context.Background(), stale, "ada")
	var failure *aprond.Error
	if !errors.As(err, &failure) || failure.Code != aprond.CodeInvalidParams || failure.Message != "Guest "+guest.userID+" has left; send them an invite link instead" {
		t.Fatalf("a welcome of a gone guest: %#v", err)
	}
}

// /welcome names a user_id typed in another case.
func TestLobbyWelcomeCase(t *testing.T) {
	s := lobbyServer(t)
	ada, _ := s.emailSignUp(t, "ada@example.com", "ada", "general")
	s.emailSignUp(t, "wes@example.com", "wes", "lobby")
	ada.drain(t)
	if before, reply := ada.command(t, "general", "/welcome Wes"); errorCode(reply) != 0 || lastNotice(t, before) != "@wes is in: they are a member now." {
		t.Fatalf("/welcome Wes = %#v after %#v", reply, before)
	}
}

// A member's mention of a waiting account in general, or reply there to
// its message in the Lobby, tells the waiting account nothing of general.
func TestLobbyMentionsReachNoWaitingAccount(t *testing.T) {
	s := lobbyServer(t)
	ada, _ := s.emailSignUp(t, "ada@example.com", "ada", "general")
	joinRoom(t, ada, "lobby")
	wes, _ := s.emailSignUp(t, "wes@example.com", "wes", "lobby")
	hi := post(t, wes, "lobby", "hi I am wes")
	wes.drain(t)
	ada.drain(t)
	ada.request(t, "message", map[string]any{"room_id": "general", "body": map[string]any{"text": "@wes secret", "mentions": []any{"wes"}}})
	ada.request(t, "message", map[string]any{"room_id": "general", "reply_to": map[string]any{"message_id": hi}, "body": map[string]any{"text": "about wes: secret"}})
	for _, frame := range wes.drain(t) {
		if raw, _ := json.Marshal(frame); strings.Contains(string(raw), "secret") || strings.Contains(string(raw), `"general"`) {
			t.Fatalf("the waiting account got %s", raw)
		}
	}
}
