package lobby_test

import (
	"context"
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
	"github.com/apron-chat/apron-server-go/aprond/lobby"
	"github.com/apron-chat/apron-server-go/store"
)

// Nothing crosses the Lobby's edge that would show restricted users what
// they may not see: a message does not move out of the Lobby and its
// threads, and a reply there quotes nothing from outside. Within the
// Lobby, replies from outside into it, and a move into it, which names no
// room it came from to those in it, are as before.
func TestLobbyEdge(t *testing.T) {
	s := lobbyServer(t)
	ada, _ := s.emailSignUp(t, "ada@example.com", "ada", "general")
	joinRoom(t, ada, "lobby")
	thread := makeRoom(t, ada, map[string]any{"parent_room_id": "lobby", "description": "Intros"})
	inLobby := post(t, ada, "lobby", "lobby")
	inGeneral := post(t, ada, "general", "general")
	ada.drain(t)
	for name, params := range map[string]map[string]any{
		"move out":        {"message_id": inLobby, "room_id": "general", "body": map[string]any{"text": "lobby"}},
		"reply":           {"room_id": "lobby", "reply_to": map[string]any{"message_id": inGeneral}, "body": map[string]any{"text": "re"}},
		"reply in thread": {"room_id": thread, "reply_to": map[string]any{"message_id": inGeneral}, "body": map[string]any{"text": "re"}},
	} {
		if frame := ada.call(t, "message", params); errorCode(frame) != aprond.CodeDenied {
			t.Errorf("%s = %#v", name, frame)
		}
	}
	if frame := ada.call(t, "command", map[string]any{"room_id": "lobby", "reply_to": map[string]any{"message_id": inGeneral}, "body": map[string]any{"text": "/embed-append hi"}}); errorCode(frame) != aprond.CodeDenied {
		t.Errorf("/embed-append reply = %#v", frame)
	}
	if _, result := ada.request(t, "message", map[string]any{"message_id": inLobby, "room_id": thread, "body": map[string]any{"text": "lobby"}}); result["message_id"] != inLobby {
		t.Fatalf("a move within the Lobby: %#v", result)
	}
	if _, result := ada.request(t, "message", map[string]any{"room_id": "general", "reply_to": map[string]any{"message_id": inLobby}, "body": map[string]any{"text": "re"}}); result["message_id"] == nil {
		t.Fatalf("a reply in general to the Lobby: %#v", result)
	}
	before, result := ada.request(t, "message", map[string]any{"message_id": inGeneral, "room_id": thread, "body": map[string]any{"text": "general"}})
	if result["message_id"] != inGeneral {
		t.Fatalf("a move into the Lobby's thread: %#v", result)
	}
	for _, frame := range before {
		if params := notificationParams(t, frame, "message"); params["room_id"] == thread && params["prev_room_id"] != nil {
			t.Fatalf("the move into the Lobby names where it came from: %#v", params)
		}
	}
}

// A waiting account is never left in no room: it joins the Lobby when the
// Lobby moves to another room, and when it left the Lobby while the server
// was public.
func TestLobbyWaitingAccountsAreNeverRoomless(t *testing.T) {
	memory := store.NewMemory()
	mail := &aprondtest.Mailbox{}
	at := func(mode lobby.Mode, room string) *server {
		return start(t, setup{mode: mode, room: room, store: memory, mail: mail})
	}
	joinedBy := func(s *server, token any) []string {
		t.Helper()
		c, _ := s.resume(t, token)
		c.drain(t)
		return joinedRooms(t, c)
	}
	s := at(lobby.ModeLobby, "lobby")
	_, wes := s.emailSignUp(t, "wes@example.com", "wes", "lobby")
	s.stop()

	// The Lobby is another room now.
	s = at(lobby.ModeLobby, "hall")
	if joined := joinedBy(s, wes["token"]); !reflect.DeepEqual(joined, []string{"hall"}) {
		t.Fatalf("after the Lobby moved, wes joined %v", joined)
	}
	s.stop()

	// It leaves the Lobby while the server is public.
	s = at("public", "")
	c, _ := s.resume(t, wes["token"])
	c.drain(t)
	leaveRoom(t, c, "hall")
	s.stop()
	s = at(lobby.ModeLobby, "hall")
	if joined := joinedBy(s, wes["token"]); !reflect.DeepEqual(joined, []string{"hall"}) {
		t.Fatalf("after leaving the Lobby, wes joined %v", joined)
	}
}

// A waiting account that was a member while the server was public keeps
// none of a member's powers once back in lobby mode: the rooms it made and
// joined are gone from its sight, so it kicks, edits, and posts in none,
// and it welcomes, opens or closes the Lobby, and touches custom emoji no
// more.
func TestLobbyAfterAPublicSpell(t *testing.T) {
	memory := store.NewMemory()
	mail := &aprondtest.Mailbox{}
	at := func(mode lobby.Mode) *server {
		return start(t, setup{mode: mode, store: memory, mail: mail})
	}
	s := at(lobby.ModeLobby)
	_, wes := s.emailSignUp(t, "wes@example.com", "wes", "lobby")
	s.stop()

	s = at("public")
	c, _ := s.resume(t, wes["token"])
	c.drain(t)
	mine := makeRoom(t, c, map[string]any{"title": "Wes's"})
	joinRoom(t, c, "general")
	s.stop()

	s = at(lobby.ModeLobby)
	c, _ = s.resume(t, wes["token"])
	c.drain(t)
	if joined := joinedRooms(t, c); !reflect.DeepEqual(joined, []string{"lobby"}) {
		t.Fatalf("wes joined %v", joined)
	}
	for name, request := range map[string]struct {
		method string
		params map[string]any
		code   int
	}{
		"history of its room": {"history", map[string]any{"room_id": mine}, aprond.CodeInvalidParams},
		"edit its room":       {"room_set", map[string]any{"room_id": mine, "title": "Mine"}, aprond.CodeInvalidParams},
		"kick in its room":    {"command", map[string]any{"room_id": mine, "body": map[string]any{"text": "/kick @ada", "mentions": []any{"ada"}}}, aprond.CodeInvalidParams},
		"post in general":     {"message", map[string]any{"room_id": "general", "body": map[string]any{"text": "hi"}}, aprond.CodeInvalidParams},
		"welcome":             {"command", map[string]any{"room_id": "lobby", "body": map[string]any{"text": "/welcome wes"}}, aprond.CodeDenied},
		"lobby":               {"command", map[string]any{"room_id": "lobby", "body": map[string]any{"text": "/lobby close"}}, aprond.CodeDenied},
		"emoji remove":        {"command", map[string]any{"room_id": "lobby", "body": map[string]any{"text": "/emoji remove :wave:"}}, aprond.CodeDenied},
		"new room":            {"room_set", map[string]any{"title": "Another"}, aprond.CodeDenied},
	} {
		if frame := c.call(t, request.method, request.params); errorCode(frame) != request.code {
			t.Errorf("%s = %#v, want %d", name, frame, request.code)
		}
	}
	if !s.access.Waiting("wes") {
		t.Fatal("wes does not wait")
	}
}

// ext:command_list lists /welcome and /lobby exactly to who may run them:
// admins and moderators, /lobby in lobby mode, /welcome in lobby and
// private mode. Restricted users get no form they would be refused: a
// guest in the Lobby no /avatar, and none of them /emoji add.
func TestAccessCommandList(t *testing.T) {
	welcome := map[string]any{
		"name": "welcome", "group": "role", "hint": "[<user_id>|@user]", "uses": []any{"reply_to", "body.mentions"},
	}
	lobbyForm := map[string]any{"name": "lobby", "group": "role", "hint": "[open|close]"}
	check := func(who string, commands []map[string]any, want ...map[string]any) {
		t.Helper()
		for _, name := range []string{"welcome", "lobby"} {
			var got, expected map[string]any
			for _, command := range commands {
				if command["name"] == name {
					got = maps.Clone(command)
					delete(got, "description")
				}
			}
			for _, w := range want {
				if w["name"] == name {
					expected = w
				}
			}
			if !reflect.DeepEqual(got, expected) {
				t.Errorf("%s's /%s = %#v, want %#v", who, name, got, expected)
			}
		}
	}

	// Lobby mode.
	s := lobbyServer(t)
	ada, _ := s.emailSignUp(t, "ada@example.com", "ada", "general")
	mo, _ := s.emailSignUp(t, "mo@example.com", "mo", "general")
	waiting, _ := s.emailSignUp(t, "wes@example.com", "wes", "lobby")
	guest, _ := s.lobbyGuest(t)
	for _, c := range []*client{ada, mo, waiting, guest} {
		c.drain(t)
	}
	check("the admin", commandList(t, ada), welcome, lobbyForm)
	check("the moderator", commandList(t, mo), welcome, lobbyForm)
	check("a waiting account", commandList(t, waiting))
	check("a guest", commandList(t, guest))
	if names := commandNames(commandList(t, guest)); slices.Contains(names, "avatar") || slices.Contains(names, "emoji add") {
		t.Errorf("a guest in the Lobby is offered %v", names)
	}
	if names := commandNames(commandList(t, waiting)); !slices.Contains(names, "avatar") || slices.Contains(names, "emoji add") {
		t.Errorf("a waiting account is offered %v", names)
	}
	// Welcomed in, the account's list is a member's: /emoji add included,
	// and still no /welcome or /lobby.
	if _, reply := ada.command(t, "general", "/welcome wes"); errorCode(reply) != 0 {
		t.Fatalf("/welcome wes = %#v", reply)
	}
	waiting.drain(t)
	if names := commandNames(commandList(t, waiting)); !slices.Contains(names, "emoji add") || slices.Contains(names, "welcome") || slices.Contains(names, "lobby") {
		t.Errorf("a welcomed account is offered %v", names)
	}

	// Private mode: /welcome only.
	private := start(t, setup{mode: lobby.ModePrivate, configure: lobbyRoles})
	admin, _ := private.dial(t, "")
	private.signInByEmail(t, admin, "ada@example.com", nil)
	admin.drain(t)
	check("a private server's admin", commandList(t, admin), welcome)

	// Public mode: neither.
	public := start(t, setup{configure: lobbyRoles})
	admin, _ = public.dial(t, "")
	public.signInByEmail(t, admin, "ada@example.com", nil)
	admin.drain(t)
	check("a public server's admin", commandList(t, admin))
}

// A bot is no newcomer: in lobby mode an extension's bot posts in general
// and waits for nobody's welcome.
func TestLobbyBots(t *testing.T) {
	var bot *aprond.Bot
	s := start(t, setup{mode: lobby.ModeLobby, configure: func(config *aprond.Config) {
		config.Extensions = []aprond.Extension{extensionFunc{"helper", func(r *aprond.Registrar) error {
			var err error
			bot, err = r.Bot("helper", aprond.BotOptions{Name: "Helper"})
			return err
		}}}
	}})
	if s.access.Waiting("helper") {
		t.Fatal("the bot waits")
	}
	if _, err := bot.Post(context.Background(), "general", "hi"); err != nil {
		t.Fatalf("the bot's post in general: %v", err)
	}
	guest, _ := s.lobbyGuest(t)
	guest.drain(t)
	if _, reply := guest.command(t, "lobby", "/welcome helper"); errorCode(reply) != aprond.CodeDenied {
		t.Fatalf("a guest's /welcome = %#v", reply)
	}
}
