package lobby_test

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/conformance"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
	"github.com/apron-chat/apron-server-go/aprond/lobby"
	"github.com/apron-chat/apron-server-go/store"
)

// Lobby mode keeps the protocol's core: the checks, which run as guests,
// pass in the Lobby, a guest's default room. Those left out wait out a
// silence, for seconds in all, on what no policy changes.
func TestLobbyConformance(t *testing.T) {
	t.Parallel()
	skip := make(map[string]string)
	for _, id := range []string{
		"core.delivery.slow-reader", "core.message.empty", "core.retry.dedup",
		"core.shape.unknown-notification", "activity.shape.notification", "status.seen.invisible",
	} {
		skip[id] = "slow, and no different in lobby mode: package aprond's TestConformance checks it"
	}
	conformance.Run(t, conformance.Config{URL: serve(t, lobby.ModeLobby).WebSocketURL(), Skip: skip})
}

// welcomeOpen is the server frame's welcome while the Lobby is open, and
// the server has a scheme to sign up with.
const welcomeOpen = "**Welcome to the Public Lobby.** Introduce yourself there as a guest; an admin or moderator can welcome you in. Register to keep your place, or sign in if you have an account."

// Newcomers are offered guests and sign-up, and the server frame's
// description is the Lobby's for them, and general's for a member, which a
// sign-in sends. Without one, its welcome tells newcomers what to do. An
// edit of the Lobby's reaches those it is for; an edit of another room's
// sends nobody a server frame. The operator's welcome comes first.
func TestLobbyServerFrame(t *testing.T) {
	s := serve(t, lobby.ModeLobby)
	ada := s.account(t, "ada")
	if info := s.Dial().ServerInfo(); info.Welcome != welcomeOpen || info.Description != "" {
		t.Fatalf("a newcomer's server frame before any description: %+v", info)
	}
	if info := s.Guest("Gus").ServerInfo(); info.Welcome != welcomeOpen {
		t.Fatalf("a guest's server frame: %+v", info)
	}
	other := makeRoom(t, ada, object{"title": "Other"})
	describe := func(roomID, description string) {
		t.Helper()
		do(t, ada, "room_set", object{"room_id": roomID, "description": description})
	}
	describe("general", "For members")
	describe("lobby", "Say hello")
	newcomer := s.Dial()
	info := newcomer.ServerInfo()
	// signup is absent, the same as auth: an invitation signs up with
	// token too.
	if !slices.Equal(info.Auth, []string{"email", "token", "guest"}) || info.Signup != nil || info.Description != "Say hello" || info.Welcome != "" {
		t.Fatalf("a newcomer's server frame %+v", info)
	}
	// Only an invitation signs up with token, so a Lobby that takes
	// newcomers only as guests asks nobody to register.
	if policy, err := lobby.New(lobby.Config{Mode: lobby.ModeLobby}); err != nil {
		t.Fatal(err)
	} else if greeting := policy.Greeting([]string{"token", "guest"}); strings.Contains(greeting, "Register") {
		t.Errorf("the welcome where only guests sign up: %q", greeting)
	}
	if err := newcomer.SignInWithToken(ada.Token); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	frame, err := newcomer.Conn.Next(ctx)
	if err != nil || frame.Method != "server" || frame.Decode(&info) != nil || info.Description != "For members" {
		t.Fatalf("after signing in as a member: %s, %v", frame.Raw, err)
	}

	guest := s.Guest("Gus")
	told(t, guest)
	describe(other, "Elsewhere")
	expect(t, guest)
	describe("lobby", "Say hi")
	if got := told(t, guest); !slices.Contains(got, "server") {
		t.Fatalf("a guest after an edit of the Lobby: %v", got)
	}
	if info := s.Dial().ServerInfo(); info.Description != "Say hi" {
		t.Fatalf("a newcomer's description after an edit: %q", info.Description)
	}

	s = serve(t, lobby.ModeLobby, func(config *aprond.Config) { config.Welcome = "Read the rules first." })
	if info := s.Dial().ServerInfo(); info.Welcome != "Read the rules first." {
		t.Fatalf("the operator's welcome: %+v", info)
	}
}

// Guests and waiting accounts see the Lobby and its threads alone, and
// nothing of another room reaches them: not in what they ask for, nor by a
// mention, a reply, or a move of someone who sees both.
func TestLobbyVisibility(t *testing.T) {
	s := serve(t, lobby.ModeLobby)
	ada := s.account(t, "ada")
	inGeneral := post(t, ada, "general", "members only")
	thread := makeRoom(t, ada, object{"parent_room_id": "general", "description": "Side talk"})
	do(t, ada, "room_join", object{"room_id": "lobby"})
	lobbyThread := makeRoom(t, ada, object{"parent_room_id": "lobby", "description": "Intros"})
	inLobby := post(t, ada, "lobby", "welcome")
	guest, wes := s.Guest("Gus"), s.account(t, "wes")
	const unknown, denied = aprond.CodeInvalidParams, aprond.CodeDenied
	hi := object{"text": "hi"}

	// Every other room answers as one that does not exist, and they start
	// nothing.
	t.Run("restricted", func(t *testing.T) {
		const refusal = "You may not do that until an admin or moderator welcomes you in from the Public Lobby"
		limited := map[string]request{
			"list general":      {"room_list", object{"room_id": "general"}, unknown, ""},
			"list threads":      {"room_list", object{"parent_room_id": "general"}, unknown, ""},
			"history":           {"history", object{"room_id": "general"}, unknown, ""},
			"history of thread": {"history", object{"room_id": thread}, unknown, ""},
			"history around":    {"history", object{"room_id": "general", "after": inGeneral, "before": inGeneral}, unknown, ""},
			"join":              {"room_join", object{"room_id": "general"}, unknown, ""},
			"join thread":       {"room_join", object{"room_id": thread}, unknown, ""},
			"leave":             {"room_leave", object{"room_id": "general"}, unknown, ""},
			"edit":              {"room_set", object{"room_id": "general", "title": "Mine"}, unknown, ""},
			"thread":            {"room_set", object{"parent_room_id": "general"}, unknown, ""},
			"post":              {"message", object{"room_id": "general", "body": hi}, unknown, ""},
			"reply":             {"message", object{"room_id": "lobby", "reply_to": object{"message_id": inGeneral}, "body": hi}, unknown, ""},
			"react":             {"reactions", object{"message_id": inGeneral, "emojis": []string{"👍"}}, unknown, ""},
			"command":           command("general", "/help", unknown, ""),
			"edit the Lobby":    {"room_set", object{"room_id": "lobby", "title": "Mine"}, denied, refusal},
			"thread of Lobby":   {"room_set", object{"parent_room_id": "lobby"}, denied, refusal},
			"room":              {"room_set", object{"title": "Mine"}, denied, refusal},
			"private room":      {"room_set", object{"private": true}, denied, refusal},
			"add someone":       {"room_join", object{"room_id": "lobby", "user_id": "ada"}, denied, refusal},
			"emoji": {"command", object{"room_id": "lobby", "body": object{
				"text": "/emoji add :wave:", "embeds": []object{{"kind": "upload", "content_type": "image/png", "size": 10}},
			}}, denied, refusal},
			"/welcome":     command("lobby", "/welcome ada", denied, ""),
			"/lobby close": command("lobby", "/lobby close", denied, ""),
		}
		shows(t, s, guest, "guest")
		shows(t, s, wes, "waiting")
		shows(t, s, ada, "admin")
		for _, c := range []*aprondtest.Client{guest, wes} {
			if joined, others := rooms(t, c, object{}); !slices.Equal(joined, []string{"lobby"}) || len(others) != 0 {
				t.Fatalf("%s lists %v, and unjoined %v", c.UserID, joined, others)
			}
			if _, threads := rooms(t, c, object{"parent_room_id": "lobby"}); !slices.Equal(threads, []string{lobbyThread}) {
				t.Fatalf("%s lists the Lobby's threads %v", c.UserID, threads)
			}
			refused(t, c, limited)
			// What it may do: read, post, reply, and react in the Lobby, where a
			// request without room_id goes.
			do(t, c, "history", object{"room_id": "lobby"})
			do(t, c, "history", object{"room_id": lobbyThread})
			do(t, c, "command", object{"room_id": "lobby", "body": object{"text": "/help"}})
			do(t, c, "reactions", object{"message_id": inLobby, "emojis": []string{"👋"}})
			told(t, c)
			do(t, c, "message", object{"body": object{"text": "no room"}})
			expect(t, c, "message lobby no room")
			mine := post(t, c, "lobby", "mine")
			refused(t, c, map[string]request{
				"move out": {"message", object{"message_id": mine, "room_id": "general", "body": hi}, unknown, ""},
			})
		}
		// A guest has no avatar or push registration, as a waiting account has.
		refused(t, guest, map[string]request{
			"avatar": {"me", object{"avatar": "https://example.com/me.png"}, denied, refusal},
			"/avatar": {"command", object{"room_id": "lobby", "body": object{
				"text": "/avatar", "embeds": []object{{"kind": "upload", "content_type": "image/png", "size": 10}},
			}}, denied, refusal},
			"push": {"push_register", object{"kind": "webpush", "url": "https://push.example/send"}, denied, ""},
		})
		do(t, wes, "me", object{"avatar": "https://example.com/me.png"})
	})

	// A mention in general, or a reply there to what wes posted in the
	// Lobby, tells wes nothing.
	t.Run("mentions", func(t *testing.T) {
		hello := post(t, wes, "lobby", "hi I am wes")
		told(t, wes)
		do(t, ada, "message", object{"room_id": "general", "body": object{"text": "@wes secret", "mentions": []string{"wes"}}})
		do(t, ada, "message", object{"room_id": "general", "reply_to": object{"message_id": hello}, "body": object{"text": "secret"}})
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		if err := wes.Conn.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		for _, f := range wes.Conn.Pending() {
			if strings.Contains(string(f.Raw), "secret") || strings.Contains(string(f.Raw), `"general"`) {
				t.Errorf("the waiting account got %s", f.Raw)
			}
		}
	})

	// Nor does a member bring them elsewhere, told what lets them out, or
	// edit the Lobby, whose description newcomers see
	// (aprond.CapManageRooms), as an admin may. A user_id that reads as the
	// Lobby's room_id is nobody's.
	t.Run("members", func(t *testing.T) {
		mel := s.Dial()
		s.prove(t, mel, "mel@example.com", "LOBBY")
		if strings.EqualFold(mel.UserID, "lobby") {
			t.Fatalf("a user is %q", mel.UserID)
		}
		if err := s.access.Welcome(t.Context(), mel.UserID); err != nil {
			t.Fatal(err)
		}
		intros := makeRoom(t, mel, object{"parent_room_id": "lobby", "title": "Intros"})
		refused(t, mel, map[string]request{
			"add a guest":     {"room_join", object{"room_id": "general", "user_id": guest.UserID}, denied, guest.UserID + " is a guest in the Public Lobby; /welcome them, and add them once they sign up"},
			"add an account":  {"room_join", object{"room_id": "general", "user_id": "wes"}, denied, "wes is waiting in the Public Lobby; /welcome them first"},
			"edit the Lobby":  {"room_set", object{"room_id": "lobby", "description": "Mine"}, denied, ""},
			"edit its thread": {"room_set", object{"room_id": intros, "description": "Mine"}, denied, ""},
		})
		do(t, mel, "room_set", object{"room_id": "general", "title": "Main"})
		do(t, ada, "room_set", object{"room_id": "lobby", "description": "Say hello"})
	})

	// No message or thread moves between the Lobby and another room, and no
	// reply in it quotes one: that is the tiers' to say, not who waits now,
	// so it holds while the Lobby is closed and has no guests too, whose
	// history they read once it opens again. Guests and waiting accounts
	// are told nothing of a refused move, nor of one between members' rooms.
	t.Run("edge", func(t *testing.T) {
		const moved = "A thread cannot move between rooms that different people can see"
		side := makeRoom(t, ada, object{"title": "Side"})
		nested := makeRoom(t, ada, object{"parent_room_id": thread, "description": "Nested"})
		lobbyNested := makeRoom(t, ada, object{"parent_room_id": lobbyThread, "description": "Hello again"})
		edge := map[string]request{
			"move out":           {"message", object{"message_id": inLobby, "room_id": "general", "body": hi}, denied, ""},
			"move in":            {"message", object{"message_id": inGeneral, "room_id": "lobby", "body": hi}, denied, ""},
			"move into a thread": {"message", object{"message_id": inGeneral, "room_id": lobbyThread, "body": hi}, denied, ""},
			"reply":              {"message", object{"room_id": "lobby", "reply_to": object{"message_id": inGeneral}, "body": hi}, denied, ""},
			"reply in a thread":  {"message", object{"room_id": lobbyThread, "reply_to": object{"message_id": inGeneral}, "body": hi}, denied, ""},
			"reply of live text": {"command", object{"room_id": "lobby", "reply_to": object{"message_id": inGeneral}, "body": object{"text": "/embed-append hi"}}, denied, ""},
			"thread in":          {"room_set", object{"room_id": thread, "parent_room_id": "lobby"}, denied, moved},
			"thread in a thread": {"room_set", object{"room_id": thread, "parent_room_id": lobbyThread}, denied, moved},
			"its thread in":      {"room_set", object{"room_id": nested, "parent_room_id": lobbyThread}, denied, moved},
			"thread out":         {"room_set", object{"room_id": lobbyThread, "parent_room_id": "general"}, denied, moved},
			"its thread out":     {"room_set", object{"room_id": lobbyNested, "parent_room_id": thread}, denied, moved},
		}
		for _, c := range []*aprondtest.Client{guest, wes} {
			taken(t, c)
		}
		refused(t, ada, edge)
		do(t, ada, "room_set", object{"room_id": thread, "parent_room_id": side})
		for _, c := range []*aprondtest.Client{guest, wes} {
			if frames := raw(t, c); len(frames) != 0 {
				t.Errorf("%s was told %v", c.UserID, frames)
			}
		}
		do(t, ada, "room_set", object{"room_id": thread, "parent_room_id": "general"})
		do(t, ada, "command", object{"room_id": "general", "body": object{"text": "/lobby close"}})
		refused(t, ada, edge)
		do(t, ada, "message", object{"message_id": inLobby, "room_id": lobbyThread, "body": hi})
		do(t, ada, "message", object{"room_id": "general", "reply_to": object{"message_id": inLobby}, "body": hi})
		do(t, ada, "room_set", object{"room_id": lobbyNested, "parent_room_id": "lobby"})
	})
}

// /welcome lets a guest in once it signs up, and a waiting account at
// once, and tells each, those who see them, and who welcomed them.
func TestLobbyWelcome(t *testing.T) {
	s := serve(t, lobby.ModeLobby)
	ada := s.account(t, "ada")
	do(t, ada, "room_join", object{"room_id": "lobby"})
	// Rooms a member sees: other, but not the private room, nor general's
	// thread, which room_list lists only by its parent.
	other := makeRoom(t, ada, object{"title": "Other"})
	makeRoom(t, ada, object{"title": "Secret", "private": true})
	makeRoom(t, ada, object{"parent_room_id": "general", "description": "Side talk"})
	// admitted checks that room_list, with a latest_log_id up to c's join of
	// general, lists in full the rooms c sees now.
	admitted := func(t *testing.T, c *aprondtest.Client) {
		t.Helper()
		var general apron.HistoryResult
		if err := c.Call("history", apron.HistoryParams{RoomID: "general", Limit: 1}, &general); err != nil {
			t.Fatal(err)
		}
		joined, others := rooms(t, c, object{"latest_log_id": general.LatestLogID})
		if !slices.Equal(joined, []string{"general", "lobby"}) || !slices.Equal(others, []string{other}) {
			t.Fatalf("%s lists %v, and unjoined %v", c.UserID, joined, others)
		}
	}

	t.Run("guest", func(t *testing.T) {
		// A guest that takes a member's name reaches those in the Lobby as
		// its membership, then its current object with the role guest
		// (§3.3.3), which a name cannot hide. Its rename tells the name.
		told(t, ada)
		guest := s.Guest("Ada")
		id := guest.UserID
		told(t, guest)
		arrived(t, ada, id, `{"new":{"user_id":"`+id+`","name":"Ada","roles":["guest"],"status":"online"}}`)
		do(t, guest, "me", object{"name": "Gus"})
		if frames := raw(t, ada); !slices.Equal(frames, []string{`{"method":"user","params":{"new":{"user_id":"` + id + `","name":"Gus"}}}`}) {
			t.Fatalf("the rename: %s", frames)
		}
		do(t, ada, "command", object{"room_id": "general", "body": object{"text": "/welcome @" + id}})
		expect(t, ada, "user "+id+" [guest welcomed]", "notice @"+id+" is welcomed: they become a member once they sign up, unless they leave first.")
		expect(t, guest, "you [guest welcomed]", "notice @ada welcomed you. Add a way to sign in to finish joining; until you do, closing this page ends your visit.")
		shows(t, s, guest, "guest", "welcomed")
		// It is still limited to the Lobby, until it adds an address, and
		// becomes a member in place (§3.3.3): it keeps its user_id, and joins
		// general after the result.
		refused(t, guest, map[string]request{"history": {"history", object{"room_id": "general"}, aprond.CodeInvalidParams, ""}})
		s.prove(t, guest, "gus@example.com", "")
		if guest.UserID != id {
			t.Fatalf("%s signed up as %s", id, guest.UserID)
		}
		expect(t, ada, "user "+id+" []")
		expect(t, guest, "joined general")
		shows(t, s, guest)
		admitted(t, guest)
	})

	t.Run("waiting account", func(t *testing.T) {
		// A guest that signs up unwelcomed waits, as itself.
		otto := s.Guest("Otto")
		id := otto.UserID
		s.prove(t, otto, "otto@example.com", "")
		if otto.UserID != id {
			t.Fatalf("%s signed up as %s", id, otto.UserID)
		}
		shows(t, s, otto, "waiting")
		// Invisible, it joins a thread of the Lobby: those in it are told
		// where it stands, and not that it is there.
		do(t, otto, "me", object{"status": "invisible"})
		thread := makeRoom(t, ada, object{"parent_room_id": "lobby", "title": "Intros"})
		told(t, ada)
		do(t, otto, "room_join", object{"room_id": thread})
		arrived(t, ada, id, `{"new":{"user_id":"`+id+`","name":"Otto","roles":["waiting"]}}`)
		do(t, otto, "room_leave", object{"room_id": thread})
		told(t, otto)
		says(t, ada, "general", "/welcome "+id, "@"+id+" is in: they are a member now.")
		expect(t, otto, "you []", "joined general", "notice @ada welcomed you in.")
		shows(t, s, otto)
		admitted(t, otto)
	})

	// Whom: the one mention, whatever the text; else the one word typed, @
	// and case aside; else the author of the message it replies to.
	t.Run("target", func(t *testing.T) {
		first, second := s.Guest("First"), s.Guest("Second")
		s.account(t, "wes")
		intro := post(t, first, "lobby", "Hi")
		mine := post(t, ada, "lobby", "Welcome, all")
		welcomed := func(c *aprondtest.Client) string { return "@" + c.UserID + " is welcomed" }
		for _, test := range []struct {
			name, args string
			mentions   []string
			replyTo    apron.LogID
			want       string // of the notice, or of the refusal
		}{
			{"a mention over the word", "@" + second.UserID, []string{first.UserID}, 0, welcomed(first) + ":"},
			{"a mention of a display name", "@Guest First", []string{first.UserID}, 0, welcomed(first) + " already;"},
			{"the word over the reply", second.UserID, nil, intro, welcomed(second) + ":"},
			{"a word with an @ and a space", "@" + second.UserID + " ", nil, 0, welcomed(second) + " already;"},
			{"a word in another case", "Wes", nil, 0, "@wes is in: "},
			{"the reply's author", "", nil, intro, welcomed(first) + " already;"},
			{"oneself, in reply", "", nil, mine, "@ada is already a member."},
			{"nobody", "nobody", nil, 0, `Unknown user "nobody"; a guest who has left needs an invite link instead`},
			{"several mentions", "", []string{first.UserID, second.UserID}, intro, "Usage: /welcome"},
			{"several words", "Guest First", nil, 0, "Usage: /welcome"},
			{"nothing", "", nil, 0, "Usage: /welcome"},
		} {
			told(t, ada)
			params := object{"room_id": "lobby", "body": object{"text": "/welcome " + test.args, "mentions": append([]string{}, test.mentions...)}}
			if test.replyTo != 0 {
				params["reply_to"] = object{"message_id": test.replyTo}
			}
			text := ""
			if err := ada.Call("command", params, nil); err != nil {
				if text = err.Error(); apron.CodeOf(err) != aprond.CodeInvalidParams {
					t.Errorf("%s: %v", test.name, err)
				}
			} else if frames := told(t, ada); len(frames) > 0 {
				text = frames[len(frames)-1]
			}
			if !strings.Contains(text, test.want) {
				t.Errorf("%s: %q, want %q", test.name, text, test.want)
			}
		}
	})

	// A welcome decided from what was read of a user before it changed, as
	// a /welcome beside another change of it is, decides again.
	t.Run("stale", func(t *testing.T) {
		read := func(c *aprondtest.Client) aprond.User {
			u, _ := s.access.User(c.UserID)
			return u
		}
		welcome := func(u aprond.User, want string) {
			t.Helper()
			if text, err := s.access.WelcomeAs(t.Context(), u, "ada"); err != nil || !strings.HasPrefix(text, "@"+u.ID+want) {
				t.Fatalf("a stale welcome: %q, %v, want %q", text, err, want)
			}
		}
		// A guest that signed up meanwhile is a member, not a welcomed account.
		guest := s.Guest("Gus")
		stale := read(guest)
		s.prove(t, guest, "gus2@example.com", "")
		welcome(stale, " is in: ")
		if now := read(guest); now.Tier != aprond.MemberTier() {
			t.Fatalf("after a stale welcome: %+v", now)
		}
		// One welcomed meanwhile is welcomed already.
		guest = s.Guest("Gus")
		stale = read(guest)
		welcome(stale, " is welcomed: ")
		welcome(stale, " is welcomed already")
		// One that left meanwhile is told of as gone, not as an internal error.
		guest = s.Guest("Gus")
		stale = read(guest)
		_ = guest.Conn.Close()
		for deadline := time.Now().Add(timeout); read(guest).ID != ""; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the guest stays")
			}
		}
		_, err := s.access.WelcomeAs(t.Context(), stale, "ada")
		if apron.CodeOf(err) != aprond.CodeInvalidParams || !strings.Contains(err.Error(), "Guest "+guest.UserID+" has left") {
			t.Fatalf("a welcome of a guest that left: %v", err)
		}
	})

	// ext:command_list lists /welcome and /lobby to admins and moderators,
	// and nobody a command they would be refused, which says who may.
	t.Run("commands", func(t *testing.T) {
		mo, val := s.account(t, "mo"), s.account(t, "val")
		check := func(c *aprondtest.Client, want ...string) {
			t.Helper()
			var got []string
			for _, name := range commands(t, c) {
				if slices.Contains([]string{"avatar", "emoji add", "lobby", "welcome"}, name) {
					got = append(got, name)
				}
			}
			if slices.Sort(got); !slices.Equal(got, want) {
				t.Errorf("%s is offered %v, want %v", c.UserID, got, want)
			}
		}
		check(ada, "avatar", "emoji add", "lobby", "welcome")
		check(mo, "avatar", "emoji add", "lobby", "welcome")
		gus := s.Guest("Gus")
		check(gus)
		check(val, "avatar")
		// Who is not offered them is told who may run them.
		roles := func(c *aprondtest.Client) {
			t.Helper()
			refused(t, c, map[string]request{
				"/welcome": command("lobby", "/welcome ada", aprond.CodeDenied, "/welcome needs one of the roles admin, moderator"),
				"/lobby":   command("lobby", "/lobby close", aprond.CodeDenied, "/lobby needs one of the roles admin, moderator"),
			})
		}
		roles(gus)
		roles(val)
		says(t, mo, "general", "/welcome val", "@val is in: they are a member now.")
		check(val, "avatar", "emoji add")
		roles(val)
	})
}

// commands names the commands ext:command_list lists to c.
func commands(t *testing.T, c *aprondtest.Client) []string {
	t.Helper()
	var list struct{ Commands []struct{ Name string } }
	if err := c.Call("ext:command_list", object{}, &list); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, command := range list.Commands {
		names = append(names, command.Name)
	}
	return names
}

// /lobby close closes the Lobby to newcomers: its guests go, told why, new
// connections are offered no guests or sign-ups, and waiting accounts
// stay, a guest's that signed up included. It stays closed across a
// restart, and opens again.
func TestLobbyOpenAndClose(t *testing.T) {
	t.Parallel()
	memory := store.NewMemory()
	passkeys := func(config *aprond.Config) { config.WebAuthn = webAuthn(t) }
	s := serve(t, lobby.ModeLobby, keptIn(memory), passkeys)
	ada, wes := s.account(t, "ada"), s.account(t, "wes")
	guest, otto := s.Guest("Gus"), s.Guest("Otto")
	s.prove(t, otto, "otto@example.com", "")
	says(t, ada, "general", "/lobby", "The Public Lobby is open; `/lobby open` and `/lobby close` open and close it to newcomers.")
	says(t, ada, "general", "/lobby open", "The Public Lobby is open already.")
	refused(t, ada, map[string]request{
		"another word": command("general", "/lobby shut", aprond.CodeInvalidParams, "Usage: /lobby [open|close]"),
		"two words":    command("general", "/lobby open now", aprond.CodeInvalidParams, "Usage: /lobby [open|close]"),
	})
	// The hint of a server with passkeys.
	if err := s.access.Welcome(t.Context(), guest.UserID); err != nil {
		t.Fatal(err)
	}
	if got := told(t, guest); !strings.HasPrefix(got[len(got)-1], "notice An admin welcomed you. Add a passkey to finish joining") {
		t.Fatalf("the welcomed guest was told %q", got)
	}
	if err := s.access.Welcome(t.Context(), "nobody"); err == nil {
		t.Fatal("Welcome of nobody succeeded")
	}
	told(t, ada)
	told(t, otto)
	// An invitation's token alone makes a member, not a guest or a waiting
	// account (PROTOCOL.md Appendix B.3).
	invitation, err := s.Invite(t.Context(), aprond.InvitationOptions{Uses: 2})
	if err != nil {
		t.Fatal(err)
	}
	shows(t, s, s.invited(t, invitation.Token, "Ina"))
	told(t, ada)
	told(t, otto)

	do(t, ada, "command", object{"room_id": "general", "body": object{"text": "/lobby close"}})
	expect(t, ada, "server", "notice The Public Lobby is closed: no new guests or sign-ups, and its guests were let go. Waiting accounts still see it, and can still be welcomed. Whatever is posted in it is public again once it opens.")
	// The guest is told why, then that its connection closes (§1.1), as it
	// does, with 1008, policy violation; otto, a guest no more, stays.
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	for _, want := range []string{"notice The Public Lobby is closed", fmt.Sprintf("error %d The Public Lobby is closed. Ask for an invite link.", aprond.CodeDenied)} {
		frame, err := guest.Conn.Next(ctx)
		if err != nil || describe(t, frame) != want {
			t.Fatalf("the guest got %s, %v, want %q", frame.Raw, err, want)
		}
	}
	if _, err := guest.Conn.Next(ctx); err == nil || !strings.Contains(err.Error(), "StatusPolicyViolation") {
		t.Fatalf("the guest's connection after the error: %v", err)
	}
	expect(t, otto, "server")
	// Newcomers are let in as in private mode: one the operator names signs
	// up, as a member.
	shows(t, s, s.account(t, "mo"), "moderator")
	s.stop(t)

	s = serve(t, lobby.ModeLobby, keptIn(memory), passkeys)
	newcomer := s.Dial()
	if info := newcomer.ServerInfo(); slices.Contains(info.Auth, "guest") || !slices.Equal(info.Signup, []string{"token"}) || s.access.Open() ||
		info.Welcome != "**The Public Lobby is closed.** Sign in, or join with an invite link from an admin." {
		t.Fatalf("a newcomer's server frame while closed: %+v", info)
	}
	if err := newcomer.SignInAsGuest("Gus"); apron.CodeOf(err) != aprond.CodeUnsupported || !strings.Contains(err.Error(), "The Public Lobby is closed; sign in with an account") {
		t.Fatalf("a guest while closed: %v", err)
	}
	passkeyRefused(t, s, "The Public Lobby is closed. Ask for an invite link.")
	s.noCodes(t, "new@example.com")
	// An invitation's token still makes a member, while it has uses left,
	// and is kept across the restart.
	inRooms(t, s.invited(t, invitation.Token, "Ivo"), "general")
	s.usedUp(t, invitation.Token)
	// A waiting account still signs in, to the Lobby.
	wes = s.SignIn(apron.AuthParams{Scheme: "token", Token: wes.Token})
	expect(t, wes, "server")
	shows(t, s, wes, "waiting")
	do(t, wes, "history", object{"room_id": "lobby"})

	ada = s.account(t, "ada")
	// An admin's /invite-code makes members too.
	notices, err := ada.Command("general", "/invite-code 1")
	if err != nil || len(notices) != 1 {
		t.Fatalf("/invite-code: %q, %v", notices, err)
	}
	_, code, _ := strings.Cut(notices[0], "```\n")
	code, _, _ = strings.Cut(code, "\n```")
	inRooms(t, s.invited(t, code, "Ida"), "general")
	s.usedUp(t, code)
	says(t, ada, "general", "/lobby", "The Public Lobby is closed; `/lobby open` and `/lobby close` open and close it to newcomers.")
	says(t, ada, "general", "/lobby close", "The Public Lobby is closed already.")
	says(t, ada, "general", "/lobby open", "The Public Lobby is open again: anyone may come in as a guest or sign up, and see what it holds, what was posted while it was closed included.")
	s.Guest("Gus")
	if !s.access.Open() {
		t.Fatal("not open")
	}
}

// Closing the Lobby ends what its guests were still writing there, which a
// guest that leaves by itself goes on with, and keeps what arrived.
func TestLobbyCloseEndsWrites(t *testing.T) {
	t.Parallel()
	s := serve(t, lobby.ModeLobby)
	ada, guest := s.account(t, "ada"), s.Guest("Gus")
	notices, err := guest.Command("lobby", "/embed-append")
	writeURL := regexp.MustCompile(`http://[^\s"'<>\\]+/w[^\s"'<>\\]*`).FindString(strings.Join(notices, " "))
	if err != nil || writeURL == "" {
		t.Fatalf("/embed-append: %q, %v", notices, err)
	}
	body, writer := io.Pipe()
	defer writer.Close()
	request, err := http.NewRequest(http.MethodPut, writeURL, body)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if response, err := http.DefaultClient.Do(request); err == nil {
			_ = response.Body.Close()
		}
	}()
	if _, err := io.WriteString(writer, "kept"); err != nil {
		t.Fatal(err)
	}
	text := func() string {
		var raw jsontext.Value
		if err := ada.Call("history", object{"room_id": "lobby"}, &raw); err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	// Its live text reads "kept" once the write has begun.
	liveURL := ""
	for deadline := time.Now().Add(timeout); liveURL == "" && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		liveURL = regexp.MustCompile(`http://[^\s"\\]+/live/[^\s"\\]+`).FindString(text())
	}
	live, err := http.Get(liveURL)
	if err != nil {
		t.Fatalf("live text %q: %v", liveURL, err)
	}
	defer live.Body.Close()
	if _, err := io.ReadFull(live.Body, make([]byte, len("kept"))); err != nil {
		t.Fatal(err)
	}
	do(t, ada, "command", object{"room_id": "general", "body": object{"text": "/lobby close"}})
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatal("the write goes on")
	}
	if got := text(); !strings.Contains(got, "kept") {
		t.Fatalf("a guest let go lost what arrived: %s", got)
	}
}

// What extensions see and do in lobby mode: only the Lobby and its
// threads are public, while it is open; a write without a room_id is in the
// writer's default room, the Lobby for a guest; bots and links' users are
// members, who wait for nobody; and a bot with a role welcomes people in.
func TestLobbyExtensions(t *testing.T) {
	const remote, bob = "wss://b.example/ws", "bob@b.example"
	var host *aprond.Host
	var bot *aprond.Bot
	var link *aprond.Link
	var token string
	taken := make(chan []string, 100)
	s := serve(t, lobby.ModeLobby, with("helper", func(r *aprond.Registrar) (err error) {
		host = r.Host
		r.TakeOver(func(_ context.Context, w *aprond.Write) (aprond.WriteResult, error) {
			taken <- w.Rooms
			return aprond.WriteResult{}, aprond.ErrNotTaken
		})
		if bot, err = r.Bot("helper", aprond.BotOptions{Name: "Helper"}); err != nil {
			return err
		}
		if link, err = r.Remote(remote, aprond.LinkOptions{}); err != nil {
			return err
		}
		account, err := link.Account(r.Context(), aprond.LinkAccountOptions{UserID: "link-b", Name: "b.example"})
		if err != nil {
			return err
		}
		issued, err := account.IssueToken(r.Context(), aprond.ServiceTokenOptions{Name: "federation"})
		token = issued.Token
		return err
	}), func(config *aprond.Config) {
		config.Roles[aprond.RoleModerator] = append(config.Roles[aprond.RoleModerator], "helper")
	})
	do(t, s.Guest("Gus"), "message", object{"body": object{"text": "hi"}})
	if rooms := <-taken; !slices.Equal(rooms, []string{"lobby"}) {
		t.Fatalf("a guest's write is in %v", rooms)
	}
	if _, err := bot.Post(t.Context(), "general", "hi"); err != nil || s.access.Waiting("helper") {
		t.Fatalf("the bot waits, or does not post in general: %v", err)
	}
	// A bot the operator made a moderator, as --admin-token-file's admin
	// is an admin, lets people in, and opens and closes the Lobby.
	s.account(t, "wes")
	if _, err := bot.Call(t.Context(), "command", object{"room_id": "general", "body": object{"text": "/welcome wes"}}); err != nil || s.access.Waiting("wes") {
		t.Fatalf("a bot's /welcome: %v", err)
	}
	if _, err := bot.Call(t.Context(), "command", object{"room_id": "general", "body": object{"text": "/lobby"}}); err != nil {
		t.Fatalf("a bot's /lobby: %v", err)
	}

	// A link's rooms bound where its users act (Link.Share), and no link has
	// the Lobby, whose guests' posts it would copy out: a link may not share
	// it, nor list it, nor may a member add the link's account to it, and to
	// the link's users it is an unknown room.
	ada := s.account(t, "ada")
	do(t, ada, "room_join", object{"room_id": "lobby"})
	thread := makeRoom(t, ada, object{"parent_room_id": "lobby", "description": "Intros"})
	if err := link.Share(t.Context(), "general"); err != nil {
		t.Fatal(err)
	}
	peer := s.SignIn(apron.AuthParams{Scheme: "token", Token: token})
	asBob := func(roomID string) object {
		return object{"room_id": roomID, "body": object{"text": "hi from b"}, "ext": object{"remote": object{"user_id": "bob"}}}
	}
	do(t, peer, "message", asBob("general"))
	if u, ok := host.User(bob); !ok || u.Tier != aprond.MemberTier() || s.access.Waiting(bob) {
		t.Fatalf("the remote user is %+v", u)
	}
	if err := link.Share(t.Context(), "lobby"); err == nil {
		t.Error("the link shares the Lobby")
	}
	if err := host.MayShare("lobby"); apron.CodeOf(err) != aprond.CodeInvalidParams || host.MayShare("general") != nil {
		t.Errorf("MayShare of the Lobby: %v", err)
	}
	if _, err := host.Remote("wss://c.example/ws", aprond.LinkOptions{Rooms: []aprond.LinkRoom{{Room: "lobby", Remote: "lobby", Direction: aprond.LinkBoth}}}); err == nil {
		t.Error("a link lists the Lobby")
	}
	refused(t, ada, map[string]request{"add the link": {"room_join", object{"room_id": "lobby", "user_id": "link-b"}, aprond.CodeDenied, ""}})
	refused(t, peer, map[string]request{"the remote user's post in the Lobby": {"message", asBob("lobby"), aprond.CodeInvalidParams, ""}})

	if !host.Public("lobby") || !host.Public(thread) || host.Public("general") {
		t.Error("not the Lobby and its threads alone are public")
	}
	do(t, ada, "command", object{"room_id": "general", "body": object{"text": "/lobby close"}})
	if host.Public("lobby") {
		t.Error("a closed Lobby is public")
	}
	do(t, peer, "message", asBob("general"))
}
