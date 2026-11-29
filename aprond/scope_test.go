package aprond

import (
	"context"
	"encoding/json/v2"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// scopedBotServer starts a server whose extension's bot, "agent", is
// limited to general, with the extension's Host and the bot.
func scopedBotServer(t *testing.T) (*Server, *httptest.Server, *Host, *Bot) {
	t.Helper()
	var host *Host
	var bot *Bot
	app, httpServer := newTestServer(t, extensionConfig(testExtension{"agents", func(r *Registrar) error {
		host = r.Host
		var err error
		bot, err = r.Bot("agent", BotOptions{Name: "Agent", Scope: &RoomScope{Rooms: []string{defaultRoomID}}})
		return err
	}}))
	return app, httpServer, host, bot
}

func roomListIDs(t *testing.T, raw []byte) []string {
	t.Helper()
	var result struct {
		Joined []struct {
			RoomID string `json:"room_id"`
		} `json:"joined"`
		Others []struct {
			RoomID string `json:"room_id"`
		} `json:"others"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range append(result.Joined, result.Others...) {
		ids = append(ids, r.RoomID)
	}
	return ids
}

func TestAScopedBotSeesOnlyItsRooms(t *testing.T) {
	app, httpServer, host, bot := scopedBotServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := dialTestClient(t, httpServer)
	other, _ := saveRoom(t, c, "other", map[string]any{"title": "Other"})
	thread, _ := saveRoom(t, c, "thread", map[string]any{"parent_room_id": defaultRoomID, "description": "Side talk"})
	threadMessage, _ := save(t, c, "in-thread", map[string]any{"room_id": thread, "body": map[string]any{"text": "psst @agent"}})

	if user, _ := host.User("agent"); !host.Visible(user, defaultRoomID) || host.Visible(user, other) || host.Visible(user, thread) {
		t.Fatal("Visible disagrees with the scope")
	}
	if _, err := bot.Post(ctx, defaultRoomID, "in scope"); err != nil {
		t.Fatal(err)
	}
	for name, call := range map[string]func() error{
		"post":     func() error { _, err := bot.Post(ctx, other, "out of scope"); return err },
		"join":     func() error { return bot.Join(ctx, other) },
		"history":  func() error { _, err := bot.History(ctx, other, HistoryOptions{}); return err },
		"thread":   func() error { _, err := bot.History(ctx, thread, HistoryOptions{}); return err },
		"new room": func() error { _, err := bot.Call(ctx, "room_set", map[string]any{"title": "Mine"}); return err },
		"new thread": func() error {
			_, err := bot.Call(ctx, "room_set", map[string]any{"parent_room_id": defaultRoomID})
			return err
		},
		"react": func() error {
			_, err := bot.Call(ctx, "reactions", map[string]any{"room_id": thread, "message_id": threadMessage, "add": []string{"👍"}})
			return err
		},
		"live text": func() error { _, err := bot.StreamAppend(ctx, other, "hi"); return err },
	} {
		if err := call(); err == nil {
			t.Errorf("%s: an out-of-scope request succeeded", name)
		}
	}
	listed, err := bot.Call(ctx, "room_list", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if ids := roomListIDs(t, listed); len(ids) != 1 || ids[0] != defaultRoomID {
		t.Fatalf("room_list = %v", ids)
	}
	threads, err := bot.Call(ctx, "room_list", map[string]any{"parent_room_id": defaultRoomID})
	if err != nil || strings.Contains(string(threads), thread) {
		t.Fatalf("threads listed: %s, %v", threads, err)
	}
	// Nobody can add it to a room outside its scope.
	c.drain(t)
	c.expectError(t, "room_join", "add", map[string]any{"room_id": other, "user_id": "agent"}, CodeDenied)

	// Taking threads in lets it read and start them.
	if err := host.SetScope(ctx, "agent", RoomScope{Rooms: []string{defaultRoomID}, Threads: true}); err != nil {
		t.Fatal(err)
	}
	if history, err := bot.History(ctx, thread, HistoryOptions{}); err != nil || len(history) != 1 {
		t.Fatalf("thread history = %#v, %v", history, err)
	}
	if _, err := bot.Call(ctx, "room_set", map[string]any{"parent_room_id": defaultRoomID}); err != nil {
		t.Fatal(err)
	}

	// A scope without general takes the bot out of it.
	if err := host.SetScope(ctx, "agent", RoomScope{Rooms: []string{other}}); err != nil {
		t.Fatal(err)
	}
	app.mu.RLock()
	_, inGeneral := app.users.Get("agent").joined[defaultRoomID]
	app.mu.RUnlock()
	if scope, ok := host.Scope("agent"); inGeneral || !ok || scope.Rooms[0] != other {
		t.Fatalf("still in general: %v, scope %#v", inGeneral, scope)
	}
	if err := bot.Join(ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := host.ClearScope(ctx, "agent"); err != nil {
		t.Fatal(err)
	}
	if _, ok := host.Scope("agent"); ok {
		t.Fatal("the scope is still there")
	}
	if err := bot.Join(ctx, defaultRoomID); err != nil {
		t.Fatal(err)
	}
}

func TestServiceTokens(t *testing.T) {
	_, httpServer, _, bot := scopedBotServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	issued, err := bot.IssueToken(ctx, ServiceTokenOptions{Name: "python agent", Lifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(issued.Token, serviceTokenPrefix) || issued.UserID != "agent" || time.Until(issued.Expires) > time.Hour {
		t.Fatalf("issued: %#v", issued)
	}
	if listed := bot.ServiceTokens(); len(listed) != 1 || listed[0].Token != "" || listed[0].Name != "python agent" {
		t.Fatalf("listed: %#v", listed)
	}

	// It signs in from any origin, as the bot, with the bot's scope, and
	// may not manage the account.
	agent, _ := dialRaw(t, httpServer)
	result := agent.result(t, "auth", "auth", map[string]any{"scheme": "token", "token": issued.Token})
	if result["you"].(map[string]any)["user_id"] != "agent" {
		t.Fatalf("signed in as %#v", result)
	}
	agent.drain(t)
	agent.expectError(t, "history", "other", map[string]any{"room_id": "nowhere"}, CodeInvalidParams)
	agent.expectError(t, "account.sign_out", "manage", map[string]any{"others": true}, CodeDenied)
	agent.expectError(t, "auth", "again", map[string]any{"scheme": "guest"}, CodeDenied)
	if _, reply := runCommand(t, agent, "/invite-device laptop"); reply["error"] == nil {
		t.Fatalf("/invite-device = %#v", reply)
	}

	// Rotating it with no overlap ends the old one at once.
	rotated, err := bot.RotateToken(ctx, issued.ID, 0, ServiceTokenOptions{Name: "python agent"})
	if err != nil {
		t.Fatal(err)
	}
	expectClosed(t, agent)
	stale, _ := dialRaw(t, httpServer)
	stale.expectError(t, "auth", "stale", map[string]any{"scheme": "token", "token": issued.Token}, CodeDenied)
	fresh, _ := dialRaw(t, httpServer)
	fresh.result(t, "auth", "fresh", map[string]any{"scheme": "token", "token": rotated.Token})

	// Revoking it closes its connections.
	if ok, err := bot.RevokeToken(ctx, rotated.ID); !ok || err != nil {
		t.Fatalf("revoke: %v %v", ok, err)
	}
	expectClosed(t, fresh)

	// A token expires on time, however it is used, and its connections
	// close then.
	short, err := bot.IssueToken(ctx, ServiceTokenOptions{Lifetime: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	brief, _ := dialRaw(t, httpServer)
	brief.result(t, "auth", "brief", map[string]any{"scheme": "token", "token": short.Token})
	expectClosed(t, brief)
	late, _ := dialRaw(t, httpServer)
	late.expectError(t, "auth", "late", map[string]any{"scheme": "token", "token": short.Token}, CodeDenied)
	if listed := bot.ServiceTokens(); len(listed) != 0 {
		t.Fatalf("tokens left: %#v", listed)
	}
}

// Rotating a token with an overlap works at the limit, and changes nothing
// when it fails; a service token's connection registers no push.
func TestRotatingAServiceTokenAtTheLimit(t *testing.T) {
	_, httpServer, _, bot := scopedBotServer(t)
	ctx := context.Background()
	var last ServiceToken
	for range maxServiceTokens {
		var err error
		if last, err = bot.IssueToken(ctx, ServiceTokenOptions{Lifetime: time.Hour}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := bot.IssueToken(ctx, ServiceTokenOptions{}); err == nil {
		t.Fatal("issued past the limit")
	}
	if _, err := bot.RotateToken(ctx, "svc_missing", time.Minute, ServiceTokenOptions{}); err == nil {
		t.Fatal("rotated a token that does not exist")
	}
	rotated, err := bot.RotateToken(ctx, last.ID, time.Minute, ServiceTokenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, listed := range bot.ServiceTokens() {
		if listed.ID == last.ID && time.Until(listed.Expires) > time.Minute {
			t.Fatalf("the replaced token still expires at %v", listed.Expires)
		}
	}
	agent, _ := dialRaw(t, httpServer)
	agent.result(t, "auth", "auth", map[string]any{"scheme": "token", "token": rotated.Token})
	agent.drain(t)
	agent.expectError(t, "push_register", "push", map[string]any{"kind": "relay", "url": "https://push.example/agent"}, CodeDenied)
}

// Lifting a scope, or widening one, tells the account's connections of the
// threads of its rooms that it sees now, as room_update updated, as a new
// thread is told of: before, ClearScope told them nothing. A top-level
// room it sees now is not announced, as a new one is not.
func TestAWiderScopeShowsTheThreadsOfItsRooms(t *testing.T) {
	_, httpServer, host, bot := scopedBotServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := dialTestClient(t, httpServer)
	saveRoom(t, c, "other", map[string]any{"title": "Other"})
	thread, _ := saveRoom(t, c, "thread", map[string]any{"parent_room_id": defaultRoomID, "description": "Side talk"})
	issued, err := bot.IssueToken(ctx, ServiceTokenOptions{Name: "agent"})
	if err != nil {
		t.Fatal(err)
	}
	agent, _ := dialRaw(t, httpServer)
	agent.result(t, "auth", "auth", map[string]any{"scheme": "token", "token": issued.Token})
	agent.drain(t)

	if err := host.ClearScope(ctx, "agent"); err != nil {
		t.Fatal(err)
	}
	if record := roomUpdated(t, agent, "updated"); record["room_id"] != thread {
		t.Fatalf("updated %#v, want the thread %s", record, thread)
	}
	agent.expectQuiet(t)

	// Narrowing it again sends nothing for a thread the account was not
	// in; taking threads in shows it again.
	if err := host.SetScope(ctx, "agent", RoomScope{Rooms: []string{defaultRoomID}}); err != nil {
		t.Fatal(err)
	}
	agent.expectQuiet(t)
	if err := host.SetScope(ctx, "agent", RoomScope{Rooms: []string{defaultRoomID}, Threads: true}); err != nil {
		t.Fatal(err)
	}
	if record := roomUpdated(t, agent, "updated"); record["room_id"] != thread {
		t.Fatalf("updated %#v, want the thread %s", record, thread)
	}
	// The same scope again changes nothing.
	if err := host.SetScope(ctx, "agent", RoomScope{Rooms: []string{defaultRoomID}, Threads: true}); err != nil {
		t.Fatal(err)
	}
	agent.expectQuiet(t)
}

// room_list lists in full, without left, for a latest_log_id up to the
// latest change to what the account sees, which it ignores (§4.2.1):
// before, a listing since then missed the rooms a lifted scope shows,
// whose latest_log_id is older. A later latest_log_id is applied again.
func TestRoomListAfterAScopeChangeIsFull(t *testing.T) {
	_, httpServer, host, bot := scopedBotServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := dialTestClient(t, httpServer)
	other, _ := saveRoom(t, c, "other", map[string]any{"title": "Other"})
	save(t, c, "later", map[string]any{"body": map[string]any{"text": "after the room"}})
	issued, err := bot.IssueToken(ctx, ServiceTokenOptions{Name: "agent"})
	if err != nil {
		t.Fatal(err)
	}
	agent, _ := dialRaw(t, httpServer)
	agent.result(t, "auth", "auth", map[string]any{"scheme": "token", "token": issued.Token})
	agent.drain(t)
	listed := listRooms(t, agent, map[string]any{})
	joined := listed["joined"].([]any)
	if ids := roomIDs(t, joined); len(ids) != 1 || ids[0] != defaultRoomID || len(listed["not_joined"].([]any)) != 0 {
		t.Fatalf("listed %#v", listed)
	}
	since := joined[0].(map[string]any)["latest_log_id"].(string)

	if err := host.ClearScope(ctx, "agent"); err != nil {
		t.Fatal(err)
	}
	listed = listRooms(t, agent, map[string]any{"latest_log_id": since})
	if _, ok := listed["left"]; ok || !slices.Equal(roomIDs(t, listed["not_joined"]), []string{other}) || !slices.Equal(roomIDs(t, listed["joined"]), []string{defaultRoomID}) {
		t.Fatalf("listed since %s after the scope was lifted: %#v", since, listed)
	}
	agent.drain(t)

	_, message := save(t, c, "after", map[string]any{"body": map[string]any{"text": "after the change"}})
	agent.drain(t)
	listed = listRooms(t, agent, map[string]any{"latest_log_id": message["log_id"]})
	if left, ok := listed["left"].([]any); !ok || len(left) != 0 || len(listed["joined"].([]any)) != 0 || len(listed["not_joined"].([]any)) != 0 {
		t.Fatalf("listed since a later log_id: %#v", listed)
	}
}
