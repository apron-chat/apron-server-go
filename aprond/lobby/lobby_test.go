package lobby_test

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/lobby"
)

func TestLobbyServerFrame(t *testing.T) {
	s := lobbyServer(t)
	_, frame := s.dial(t, "")
	params := frame["params"].(map[string]any)
	capabilities := asList(params["capabilities"])
	// Lobby mode changes nothing in the protocol: no ext:permissions,
	// ext:settings, or ext:lobby.
	if ext, _ := params["ext"].(map[string]any); slices.Contains(capabilities, any("ext:permissions")) || slices.Contains(capabilities, any("ext:settings")) || slices.Contains(capabilities, any("ext:lobby")) || ext["settings"] != nil || ext["lobby"] != nil {
		t.Fatalf("capabilities %v, ext %#v", capabilities, params["ext"])
	}
	if !reflect.DeepEqual(params["auth"], []any{"email", "token", "guest"}) || !reflect.DeepEqual(params["signup"], []any{"email", "guest"}) {
		t.Fatalf("auth %v, signup %v", params["auth"], params["signup"])
	}
	if room, ok := s.access.Room(), true; !ok || room != "lobby" {
		t.Fatalf("the Lobby is %q", room)
	}
	ada, _ := s.emailSignUp(t, "ada@example.com", "ada", "general")
	if lobbyRoom := listRooms(t, ada, map[string]any{"room_id": "lobby"}); asList(lobbyRoom["not_joined"])[0].(map[string]any)["title"] != lobby.Title {
		t.Fatalf("the Lobby: %#v", lobbyRoom)
	}

	// A public server says nothing of a lobby.
	public := start(t, setup{})
	_, frame = public.dial(t, "")
	params = frame["params"].(map[string]any)
	if ext, _ := params["ext"].(map[string]any); slices.Contains(asList(params["capabilities"]), any("ext:permissions")) || ext["settings"] != nil {
		t.Fatalf("public server frame %#v", params)
	}
}

// The description of a server frame for a newcomer is the Lobby's; for a
// member it is general's, which a sign-in sends.
func TestLobbyDescription(t *testing.T) {
	s := lobbyServer(t)
	ada, signedIn := s.emailSignUp(t, "ada@example.com", "ada", "general")
	edit := func(roomID, description string) {
		t.Helper()
		if _, result := ada.request(t, "room_set", map[string]any{"room_id": roomID, "description": description}); result["room_id"] != roomID {
			t.Fatalf("edit %s: %#v", roomID, result)
		}
	}
	edit("general", "For members")
	edit("lobby", "Say hello")
	newcomer, frame := s.dial(t, "")
	if description := frame["params"].(map[string]any)["description"]; description != "Say hello" {
		t.Fatalf("a newcomer's description %v", description)
	}
	newcomer.result(t, "auth", map[string]any{"scheme": "token", "token": signedIn["token"]})
	if params := notificationParams(t, newcomer.read(t), "server"); params["description"] != "For members" {
		t.Fatalf("after signing in as a member: %#v", params)
	}
	// An edit of the Lobby's description reaches the newcomers, and the
	// connections whose home it is, but an edit of another room's sends
	// nobody a new server frame.
	other := makeRoom(t, ada, map[string]any{"title": "Other"})
	guest, _ := s.lobbyGuest(t)
	guest.drain(t)
	edit(other, "Elsewhere")
	if got := methods(guest.drain(t)); slices.Contains(got, "server") {
		t.Fatalf("a guest after an edit of another room: %v", got)
	}
	edit("lobby", "Say hi")
	if params := notificationParams(t, frame2(t, s), "server"); params["description"] != "Say hi" {
		t.Fatalf("a newcomer's description after an edit %#v", params)
	}
	if got := methods(guest.drain(t)); !slices.Contains(got, "server") {
		t.Fatalf("a guest after an edit of the Lobby: %v", got)
	}
}

// frame2 is the server frame a new connection gets.
func frame2(t *testing.T, s *server) map[string]any {
	t.Helper()
	_, frame := s.dial(t, "")
	return frame
}

// A guest, or a waiting account, sees the Lobby and its threads: every
// other room answers as one that does not exist, and it starts nothing.
func TestLobbyVisibility(t *testing.T) {
	s := lobbyServer(t)
	ada, _ := s.emailSignUp(t, "ada@example.com", "ada", "general")
	inGeneral := post(t, ada, "general", "members only")
	thread := makeRoom(t, ada, map[string]any{"parent_room_id": "general", "description": "Side talk"})
	joinRoom(t, ada, "lobby")
	lobbyThread := makeRoom(t, ada, map[string]any{"parent_room_id": "lobby", "description": "Intros"})
	inLobby := post(t, ada, "lobby", "welcome")
	ada.drain(t)

	guest, guestAuth := s.lobbyGuest(t)
	if you := youOf(guestAuth); permissionsOf(you) != nil || !reflect.DeepEqual(rolesOf(you), []any{aprond.RoleGuest}) {
		t.Fatalf("a guest's you: %#v", you)
	}
	waiting, waitingAuth := s.emailSignUp(t, "wes@example.com", "wes", "lobby")
	if you := youOf(waitingAuth); permissionsOf(you) != nil || !reflect.DeepEqual(rolesOf(you), []any{"waiting"}) {
		t.Fatalf("a waiting account's you: %#v", you)
	}
	if !s.access.Waiting("wes") || !s.access.Waiting(guest.userID) || s.access.Waiting("ada") {
		t.Fatal("Waiting disagrees")
	}
	ada.drain(t)
	// The admin is not limited, and has no ext.permissions.
	if you := youOf(ada.result(t, "me", map[string]any{})); permissionsOf(you) != nil {
		t.Fatalf("the admin's you: %#v", you)
	}

	for _, c := range []*client{guest, waiting} {
		c.drain(t)
		list := listRooms(t, c, map[string]any{})
		if joined, others := roomIDs(t, list["joined"]), roomIDs(t, list["not_joined"]); !reflect.DeepEqual(joined, []string{"lobby"}) || len(others) != 0 {
			t.Fatalf("%s lists joined %v, not_joined %v", c.userID, joined, others)
		}
		if threads := roomIDs(t, listRooms(t, c, map[string]any{"parent_room_id": "lobby"})["not_joined"]); !reflect.DeepEqual(threads, []string{lobbyThread}) {
			t.Fatalf("%s lists the Lobby's threads %v", c.userID, threads)
		}
		historyPage(t, c, "lobby")
		historyPage(t, c, lobbyThread)
		for name, request := range map[string]struct {
			method string
			params map[string]any
		}{
			"list general":    {"room_list", map[string]any{"room_id": "general"}},
			"list threads":    {"room_list", map[string]any{"parent_room_id": "general"}},
			"history":         {"history", map[string]any{"room_id": "general"}},
			"thread history":  {"history", map[string]any{"room_id": thread}},
			"join":            {"room_join", map[string]any{"room_id": "general"}},
			"join thread":     {"room_join", map[string]any{"room_id": thread}},
			"leave":           {"room_leave", map[string]any{"room_id": "general"}},
			"edit":            {"room_set", map[string]any{"room_id": "general", "title": "Mine"}},
			"new thread":      {"room_set", map[string]any{"parent_room_id": "general"}},
			"post":            {"message", map[string]any{"room_id": "general", "body": map[string]any{"text": "hi"}}},
			"reply":           {"message", map[string]any{"room_id": "lobby", "reply_to": map[string]any{"message_id": inGeneral}, "body": map[string]any{"text": "hi"}}},
			"react":           {"reactions", map[string]any{"message_id": inGeneral, "emojis": []any{"👍"}}},
			"command":         {"command", map[string]any{"room_id": "general", "body": map[string]any{"text": "/help"}}},
			"lobby edit":      {"room_set", map[string]any{"room_id": "lobby", "title": "Mine"}},
			"lobby thread":    {"room_set", map[string]any{"parent_room_id": "lobby"}},
			"new room":        {"room_set", map[string]any{"title": "Mine"}},
			"new private":     {"room_set", map[string]any{"private": true}},
			"add someone":     {"room_join", map[string]any{"room_id": "lobby", "user_id": "ada"}},
			"emoji":           {"command", map[string]any{"room_id": "lobby", "body": map[string]any{"text": "/emoji add :wave:", "embeds": []any{map[string]any{"kind": "upload", "content_type": "image/png", "size": 10}}}}},
			"welcome":         {"command", map[string]any{"room_id": "lobby", "body": map[string]any{"text": "/welcome ada"}}},
			"lobby":           {"command", map[string]any{"room_id": "lobby", "body": map[string]any{"text": "/lobby close"}}},
			"history in room": {"history", map[string]any{"room_id": "general", "after": inGeneral, "before": inGeneral}},
		} {
			want := aprond.CodeInvalidParams
			switch name {
			case "lobby edit", "lobby thread", "new room", "new private", "add someone", "emoji", "welcome", "lobby":
				want = aprond.CodeDenied
			}
			frame := c.call(t, request.method, request.params)
			if code := errorCode(frame); code != want {
				t.Errorf("%s: %s = %#v, want error %d", c.userID, name, frame, want)
			}
			switch name {
			case "lobby edit", "lobby thread", "new room", "new private", "add someone", "emoji":
				// Each in words that say why.
				if !strings.HasPrefix(errorMessage(frame), "You may not do that until an admin or moderator welcomes you in from the Public Lobby") {
					t.Errorf("%s: %s = %#v", c.userID, name, frame)
				}
			}
		}
		// A move out of the Lobby is to a room it does not see.
		mine := post(t, c, "lobby", "hello from "+c.userID)
		c.expectError(t, "message", map[string]any{"message_id": mine, "room_id": "general", "body": map[string]any{"text": "moved"}}, aprond.CodeInvalidParams)
		// What it may do: post, reply, and react in the Lobby, and a
		// request without room_id goes there.
		if before, result := c.request(t, "message", map[string]any{"body": map[string]any{"text": "no room"}}); result["message_id"] == nil || notificationParams(t, before[0], "message")["room_id"] != "lobby" {
			t.Fatalf("%s: a message without room_id: %#v after %#v", c.userID, result, before)
		}
		c.request(t, "reactions", map[string]any{"message_id": inLobby, "emojis": []any{"👋"}})
		if _, reply := c.command(t, "lobby", "/help"); errorCode(reply) != 0 {
			t.Fatalf("%s: /help = %#v", c.userID, reply)
		}
		c.drain(t)
	}
	// A guest keeps no avatar or push registration; a waiting account may.
	guest.drain(t)
	guest.expectError(t, "command", map[string]any{"room_id": "lobby", "body": map[string]any{"text": "/avatar", "embeds": []any{map[string]any{"kind": "upload", "content_type": "image/png", "size": 10}}}}, aprond.CodeDenied)
	guest.expectError(t, "push_register", map[string]any{"kind": "webpush", "url": "https://push.example/send"}, aprond.CodeDenied)
	guest.expectError(t, "me", map[string]any{"avatar": "https://example.com/me.png"}, aprond.CodeDenied)
	// No member can add a restricted user elsewhere.
	ada.drain(t)
	ada.expectError(t, "room_join", map[string]any{"room_id": "general", "user_id": guest.userID}, aprond.CodeDenied)
	ada.expectError(t, "room_join", map[string]any{"room_id": "general", "user_id": "wes"}, aprond.CodeDenied)
	// Only an admin or moderator edits the Lobby, whose description
	// newcomers see as the server's (aprond.CapManageRooms); a member edits
	// other rooms, and threads it starts in the Lobby, as before.
	member, _ := s.emailSignUp(t, "mel@example.com", "mel", "lobby")
	if err := s.access.Welcome(context.Background(), "mel"); err != nil {
		t.Fatal(err)
	}
	member.drain(t)
	intros := makeRoom(t, member, map[string]any{"parent_room_id": "lobby", "title": "Intros"})
	for _, roomID := range []string{"lobby", intros} {
		if frame := member.call(t, "room_set", map[string]any{"room_id": roomID, "description": "Mine"}); errorCode(frame) != aprond.CodeDenied {
			t.Fatalf("a member's edit of %s: %#v", roomID, frame)
		}
	}
	member.request(t, "room_set", map[string]any{"room_id": "general", "title": "Main"})
	ada.drain(t)
	if _, result := ada.request(t, "room_set", map[string]any{"room_id": "lobby", "description": "Say hello"}); result["room_id"] != "lobby" {
		t.Fatalf("an admin's edit of the Lobby: %#v", result)
	}
	// Who shares the Lobby sees a waiting account's role.
	ada.drain(t)
	list := listRooms(t, ada, map[string]any{"room_id": "lobby", "members": true, "user_id": "wes"})
	if users := asList(list["users"]); len(users) != 1 || !reflect.DeepEqual(rolesOf(users[0].(map[string]any)), []any{"waiting"}) || permissionsOf(users[0].(map[string]any)) != nil {
		t.Fatalf("the waiting account to others: %#v", users)
	}
}
