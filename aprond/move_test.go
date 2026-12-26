package aprond

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/store"
)

// moveServer is a server whose ada@example.com is an admin, with configure
// applied to its configuration, and its admin's client signed in.
func moveServer(t *testing.T, configure func(*Config)) (*Server, *testClient, func() *testClient) {
	t.Helper()
	app, mailbox, httpServer := emailTestServer(t, func(config *Config) {
		config.Roles = map[string][]string{RoleAdmin: {"ada@example.com"}}
		if configure != nil {
			configure(config)
		}
	})
	admin, _ := dialRaw(t, httpServer)
	signInAdmin(t, admin, mailbox)
	return app, admin, func() *testClient { return dialTestClient(t, httpServer) }
}

// movedRecords returns the records of thread in the room_update updated
// frames among c's frames up to a fence, and the frames.
func movedRecords(t *testing.T, c *testClient, thread string) []map[string]any {
	t.Helper()
	var found []map[string]any
	for _, frame := range c.drain(t) {
		if frame["method"] != "room_update" {
			continue
		}
		updated, _ := frame["params"].(map[string]any)["updated"].([]any)
		for _, record := range updated {
			if record := record.(map[string]any); record["room_id"] == thread {
				found = append(found, record)
			}
		}
	}
	return found
}

// roomRecordIDs lists the log_ids of the room records of roomID in a
// room's history.
func roomRecordIDs(t *testing.T, c *testClient, room, roomID string) []string {
	t.Helper()
	var ids []string
	for _, record := range records(t, historyPage(t, c, room, map[string]any{}), "rooms") {
		if record := record.(map[string]any); record["room_id"] == roomID {
			ids = append(ids, record["log_id"].(string))
		}
	}
	return ids
}

// A save with another parent_room_id moves a thread: its record, with the
// new parent, goes as room_update updated to the members of the thread and
// of both rooms, and to the mover, before the result, and is logged in the
// thread's history and in both rooms'. The thread keeps its room_id,
// members, log, and threads, and is listed among the new room's threads.
func TestThreadMove(t *testing.T) {
	_, admin, dial := moveServer(t, nil)
	member, fromMember, toMember, outsider := dial(), dial(), dial(), dial()
	admin.drain(t)
	from, _ := saveRoom(t, admin, "from", map[string]any{"title": "From"})
	to, _ := saveRoom(t, admin, "to", map[string]any{"title": "To"})
	everyone := []*testClient{admin, member, fromMember, toMember, outsider}
	drainAll := func() {
		for _, c := range everyone {
			c.drain(t)
		}
	}
	member.reply(t, "room_join", map[string]any{"room_id": from})
	fromMember.reply(t, "room_join", map[string]any{"room_id": from})
	toMember.reply(t, "room_join", map[string]any{"room_id": to})
	drainAll()
	thread, created := saveRoom(t, member, "thread", map[string]any{"parent_room_id": from, "title": "Deploy"})
	nested, _ := saveRoom(t, member, "nested", map[string]any{"parent_room_id": thread, "title": "Nested"})
	// The mover need be in none of them.
	for _, leave := range []struct {
		c    *testClient
		room string
	}{{member, from}, {admin, from}, {admin, to}} {
		leave.c.reply(t, "room_leave", map[string]any{"room_id": leave.room})
	}
	drainAll()

	before, result := admin.request(t, "room_set", "move", map[string]any{"room_id": thread, "parent_room_id": to})
	if result["room_id"] != thread || len(before) != 1 {
		t.Fatalf("move: %#v after %#v", result, before)
	}
	moved := updateRecord(t, before[0], "updated")
	if moved["parent_room_id"] != to || moved["prev_log_id"] != created["log_id"] || moved["title"] != "Deploy" ||
		moved["history_log_id"] != thread || moved["latest_log_id"] != moved["log_id"] {
		t.Fatalf("the move's record %#v after %#v", moved, created)
	}
	for name, c := range map[string]*testClient{"the thread's member": member, "the previous room's member": fromMember, "the new room's member": toMember} {
		if got := movedRecords(t, c, thread); len(got) != 1 || got[0]["log_id"] != moved["log_id"] || got[0]["parent_room_id"] != to {
			t.Errorf("%s got %#v", name, got)
		}
	}
	outsider.expectQuiet(t)

	// The record is in the thread's history and in both rooms', whose
	// latest_log_id it is.
	for _, room := range []string{thread, from, to} {
		if ids := roomRecordIDs(t, outsider, room, thread); !slices.Contains(ids, moved["log_id"].(string)) {
			t.Errorf("room %s's history has the thread's records %v, not the move's", room, ids)
		}
	}
	if ids := roomRecordIDs(t, outsider, thread, thread); !slices.Equal(ids, []string{created["log_id"].(string), moved["log_id"].(string)}) {
		t.Errorf("the thread's history has its records %v", ids)
	}
	listed := listRooms(t, outsider, map[string]any{"room_id": from})
	if record := listed["not_joined"].([]any)[0].(map[string]any); record["latest_log_id"] != moved["log_id"] {
		t.Errorf("the previous room's listing %#v", record)
	}
	if got := roomIDs(t, listRooms(t, outsider, map[string]any{"parent_room_id": to, "filter": "not_joined"})["not_joined"]); !slices.Equal(got, []string{thread}) {
		t.Errorf("the new room's threads %v", got)
	}
	if got := roomIDs(t, listRooms(t, outsider, map[string]any{"parent_room_id": from, "filter": "not_joined"})["not_joined"]); len(got) != 0 {
		t.Errorf("the previous room's threads %v", got)
	}
	joined := listRooms(t, member, map[string]any{"filter": "joined"})
	if got := roomIDs(t, joined["joined"]); !slices.Contains(got, thread) || !slices.Contains(got, nested) {
		t.Errorf("the thread's member lost it or its thread: %v", got)
	}

	// The same parent_room_id is no move, and a save without one keeps it.
	_, kept := saveRoom(t, admin, "same", map[string]any{"room_id": thread, "parent_room_id": to, "title": "Deploy 2"})
	member.drain(t)
	_, kept2 := saveRoom(t, member, "none", map[string]any{"room_id": thread, "title": "Deploy 3"})
	if kept["parent_room_id"] != to || kept2["parent_room_id"] != to {
		t.Errorf("saves without a move: %#v, %#v", kept, kept2)
	}
	if ids := roomRecordIDs(t, outsider, from, thread); len(ids) != 1 {
		t.Errorf("an edit after the move is in the previous room's history: %v", ids)
	}
}

// A move is refused, and logs nothing, unless the mover may move threads,
// the room is a thread that everyone sees, and its new room is one that
// everyone sees, the mover among them, and neither it nor one of its
// threads: denied for what the server does not allow, invalid_params for
// what makes no sense.
func TestThreadMoveRefused(t *testing.T) {
	app, admin, dial := moveServer(t, nil)
	guest := dial()
	admin.drain(t)
	to, _ := saveRoom(t, admin, "to", map[string]any{"title": "To"})
	thread, _ := saveRoom(t, admin, "thread", map[string]any{"parent_room_id": "general", "title": "Thread"})
	child, _ := saveRoom(t, admin, "child", map[string]any{"parent_room_id": thread})
	grandchild, _ := saveRoom(t, admin, "grandchild", map[string]any{"parent_room_id": child})
	privateThread, _ := saveRoom(t, admin, "private-thread", map[string]any{"parent_room_id": "general", "private": true})
	privateRoom, _ := saveRoom(t, admin, "private-room", map[string]any{"title": "Secret", "private": true})
	// Threads of a private room, which only its members see, also one
	// made with private: false.
	inPrivate, _ := saveRoom(t, admin, "in-private", map[string]any{"parent_room_id": privateRoom, "private": false})
	guest.drain(t)
	theirs, _ := saveRoom(t, guest, "theirs", map[string]any{"title": "Theirs", "private": true})
	admin.drain(t)
	guest.drain(t)

	for _, c := range []struct {
		name   string
		c      *testClient
		params map[string]any
		code   int
	}{
		{"a guest", guest, map[string]any{"room_id": thread, "parent_room_id": to}, CodeDenied},
		{"a private thread", admin, map[string]any{"room_id": privateThread, "parent_room_id": to}, CodeDenied},
		{"a thread of a private room", admin, map[string]any{"room_id": inPrivate, "parent_room_id": to}, CodeDenied},
		{"into a private room", admin, map[string]any{"room_id": thread, "parent_room_id": privateRoom}, CodeDenied},
		{"into a thread of a private room", admin, map[string]any{"room_id": child, "parent_room_id": inPrivate}, CodeDenied},
		{"into a private thread", admin, map[string]any{"room_id": thread, "parent_room_id": privateThread}, CodeDenied},
		{"into itself", admin, map[string]any{"room_id": thread, "parent_room_id": thread}, CodeInvalidParams},
		{"into its thread", admin, map[string]any{"room_id": thread, "parent_room_id": child}, CodeInvalidParams},
		{"into a thread of its thread", admin, map[string]any{"room_id": thread, "parent_room_id": grandchild}, CodeInvalidParams},
		{"a top-level room", admin, map[string]any{"room_id": to, "parent_room_id": "general"}, CodeInvalidParams},
		{"clearing the parent", admin, map[string]any{"room_id": thread, "parent_room_id": ""}, CodeInvalidParams},
		{"a parent that is not a string", admin, map[string]any{"room_id": thread, "parent_room_id": 7}, CodeInvalidParams},
		{"an unknown parent", admin, map[string]any{"room_id": thread, "parent_room_id": "nowhere"}, CodeInvalidParams},
		{"a parent the mover cannot see", admin, map[string]any{"room_id": thread, "parent_room_id": theirs}, CodeInvalidParams},
	} {
		app.mu.RLock()
		last := app.log.Last()
		app.mu.RUnlock()
		c.c.expectError(t, "room_set", c.c.nextID("refused"), c.params, c.code)
		app.mu.RLock()
		parent := app.rooms.Get(c.params["room_id"].(string)).Parent()
		logged := app.log.Last() != last
		app.mu.RUnlock()
		if logged || (parent != nil && parent.ID() == c.params["parent_room_id"]) {
			t.Errorf("%s: refused, yet moved or logged", c.name)
		}
	}
	admin.expectQuiet(t)
	guest.expectQuiet(t)
}

// A thread moves only between rooms that every tier sees alike, as a
// message does (tierRevealsLocked): a move would show the thread, its
// threads, and the room it was in to the users of a tier that sees one
// room and not the other, such as lobby mode's guests. A tier that sees
// general and faq (OnlyRooms) lets a thread move between those two, but
// not out of them, nor in, nor a thread's thread either way, whoever has
// the tier now.
func TestThreadMoveAcrossTierViews(t *testing.T) {
	narrow := NewTier("narrow", OnlyRooms("", "faq"), TierOptions{Capabilities: everyoneMay})
	app, admin, _ := moveServer(t, func(config *Config) {
		config.Access = newTestPolicy(Tiers{Others: []Tier{narrow}})
		config.Extensions = append(config.Extensions, testExtension{"faq", func(r *Registrar) error {
			_, err := r.Host.SeedRoom(r.Host.Context(), "faq", "FAQ")
			return err
		}})
	})
	admin.drain(t)
	other, _ := saveRoom(t, admin, "other", map[string]any{"title": "Other"})
	thread, _ := saveRoom(t, admin, "thread", map[string]any{"parent_room_id": "general", "title": "Thread"})
	child, _ := saveRoom(t, admin, "child", map[string]any{"parent_room_id": thread})
	elsewhere, _ := saveRoom(t, admin, "elsewhere", map[string]any{"parent_room_id": other, "title": "Elsewhere"})
	admin.drain(t)
	for name, params := range map[string]map[string]any{
		"out":                   {"room_id": thread, "parent_room_id": other},
		"out into a thread":     {"room_id": thread, "parent_room_id": elsewhere},
		"a thread's thread out": {"room_id": child, "parent_room_id": other},
		"in":                    {"room_id": elsewhere, "parent_room_id": "faq"},
		"in, into a thread":     {"room_id": elsewhere, "parent_room_id": thread},
	} {
		app.mu.RLock()
		last := app.log.Last()
		app.mu.RUnlock()
		failure, _ := admin.call(t, "room_set", admin.nextID("refused"), params)["error"].(map[string]any)
		if failure == nil || failure["code"] != float64(CodeDenied) || failure["message"] != "A thread cannot move between rooms that different people can see" {
			t.Errorf("%s: %#v", name, failure)
		}
		app.mu.RLock()
		logged := app.log.Last() != last
		app.mu.RUnlock()
		if logged {
			t.Errorf("%s: refused, yet logged", name)
		}
	}
	admin.expectQuiet(t)
	for _, move := range []map[string]any{
		{"room_id": thread, "parent_room_id": "faq"},
		{"room_id": child, "parent_room_id": "general"},
		{"room_id": thread, "parent_room_id": child},
	} {
		if _, result := admin.request(t, "room_set", admin.nextID("move"), move); result["room_id"] != move["room_id"] {
			t.Fatalf("a move between rooms the tier sees, %v: %#v", move, result)
		}
	}
}

// A thread moves into and out of no room that a link shares, nor one of
// its threads; and a link's act that moves a thread names a room of the
// link's as the room it moves into, or is denied as one outside them.
func TestThreadMoveLinkedRooms(t *testing.T) {
	ctx := testContext(t)
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc-bridge", []string{ircAddress}})
	mailbox := make(testMailbox, 16)
	config.EmailSender = mailbox
	config.Roles = map[string][]string{RoleAdmin: {"ada@example.com"}}
	_, httpServer := newTestServer(t, config)
	admin, _ := dialRaw(t, httpServer)
	signInAdmin(t, admin, mailbox)
	other, _ := saveRoom(t, admin, "other", map[string]any{"title": "Other"})
	shared, _ := saveRoom(t, admin, "shared", map[string]any{"parent_room_id": "general", "title": "Shared"})
	sharedChild, _ := saveRoom(t, admin, "shared-child", map[string]any{"parent_room_id": shared})
	unshared, _ := saveRoom(t, admin, "unshared", map[string]any{"parent_room_id": other, "title": "Unshared"})
	admin.drain(t)
	for _, params := range []map[string]any{
		{"room_id": shared, "parent_room_id": other},
		{"room_id": sharedChild, "parent_room_id": other},
		{"room_id": unshared, "parent_room_id": "general"},
		{"room_id": unshared, "parent_room_id": shared},
	} {
		admin.expectError(t, "room_set", admin.nextID("linked"), params, CodeDenied)
	}

	alice, err := links[ircAddress].User(ctx, RemoteUserKey{ID: "Alice"}, RemoteUserOptions{Name: "Alice"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = alice.Call(ctx, "room_set", map[string]any{"room_id": shared, "parent_room_id": other})
	var refusal *apron.Error
	if !errors.As(err, &refusal) || refusal.Code != CodeDenied || refusal.Data == nil {
		t.Fatalf("a link's move out of its rooms: %v", err)
	}
	var data struct {
		Ext map[string]string `json:"ext"`
	}
	if raw, _ := refusal.Data.(jsontext.Value); json.Unmarshal(raw, &data) != nil || data.Ext[apron.RemoteExt] != "not_joined" {
		t.Fatalf("a link's move out of its rooms: %#v", refusal.Data)
	}
}

// A scoped user who saw a thread through the room it leaves, and does not
// through the room it moves into, loses it: it leaves the thread if it is
// in it, and is told it left otherwise; one who sees it through the new
// room gets its record.
func TestThreadMoveScopes(t *testing.T) {
	var host *Host
	var leaving, arriving *Bot
	app, admin, dial := moveServer(t, func(config *Config) {
		config.Extensions = []Extension{testExtension{"agents", func(r *Registrar) error {
			host = r.Host
			var err error
			if leaving, err = r.Bot("leaving", BotOptions{Name: "Leaving"}); err != nil {
				return err
			}
			arriving, err = r.Bot("arriving", BotOptions{Name: "Arriving"})
			return err
		}}}
	})
	ctx := testContext(t)
	from, _ := saveRoom(t, admin, "from", map[string]any{"title": "From"})
	to, _ := saveRoom(t, admin, "to", map[string]any{"title": "To"})
	joined, _ := saveRoom(t, admin, "joined", map[string]any{"parent_room_id": from, "title": "Joined"})
	seen, _ := saveRoom(t, admin, "seen", map[string]any{"parent_room_id": from, "title": "Seen"})
	for _, set := range []struct {
		bot   *Bot
		rooms []string
	}{{leaving, []string{from}}, {arriving, []string{to}}} {
		if err := host.SetScope(ctx, set.bot.UserID(), RoomScope{Rooms: set.rooms, Threads: true}); err != nil {
			t.Fatal(err)
		}
	}
	for _, join := range []struct {
		bot  *Bot
		room string
	}{{leaving, from}, {leaving, joined}, {arriving, to}} {
		if err := join.bot.Join(ctx, join.room); err != nil {
			t.Fatal(err)
		}
	}
	// Clients of the bots' own, to see what their connections receive.
	connect := func(bot *Bot) *testClient {
		issued, err := bot.IssueToken(ctx, ServiceTokenOptions{Lifetime: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		c := dial()
		c.result(t, "auth", "auth", map[string]any{"scheme": "token", "token": issued.Token})
		c.userID = bot.UserID()
		c.drain(t)
		return c
	}
	leavingClient, arrivingClient := connect(leaving), connect(arriving)
	admin.drain(t)

	admin.reply(t, "room_set", map[string]any{"room_id": joined, "parent_room_id": to})
	frames := leavingClient.drain(t)
	if len(frames) != 1 {
		t.Fatalf("the bot that lost a thread it was in got %#v", frames)
	}
	checkLeft(t, frames[0], joined, leaving.UserID())
	if got := movedRecords(t, arrivingClient, joined); len(got) != 1 || got[0]["parent_room_id"] != to {
		t.Fatalf("the bot that sees the thread now got %#v", got)
	}

	admin.reply(t, "room_set", map[string]any{"room_id": seen, "parent_room_id": to})
	frames = leavingClient.drain(t)
	if len(frames) != 1 {
		t.Fatalf("the bot that lost a thread it saw got %#v", frames)
	}
	if left := notificationParams(t, frames[0], "room_update")["left"].([]any); len(left) != 1 || left[0].(map[string]any)["room_id"] != seen {
		t.Fatalf("the bot that lost a thread it saw got %#v", frames[0])
	}
	if got := movedRecords(t, arrivingClient, seen); len(got) != 1 {
		t.Fatalf("the bot that sees the thread now got %#v", got)
	}
	app.mu.RLock()
	defer app.mu.RUnlock()
	if r := app.rooms.Get(joined); r.Member(leaving.UserID()) != nil || r.VisibleTo(app.users.Get(leaving.UserID())) {
		t.Fatal("the scoped bot still sees the thread")
	}
}

// A scoped user that writes in a thread without having joined it, or the
// room above, stops when the thread moves out of its scope, as when its
// scope narrows; one whose scope the thread moves into lists its threads,
// which it sees for the first time, though they are older than what it
// listed last.
func TestThreadMoveScopedNonMembers(t *testing.T) {
	var host *Host
	var leaving, arriving *Bot
	_, admin, _ := moveServer(t, func(config *Config) {
		config.Extensions = []Extension{testExtension{"agents", func(r *Registrar) error {
			host = r.Host
			var err error
			if leaving, err = r.Bot("leaving", BotOptions{Name: "Leaving"}); err != nil {
				return err
			}
			arriving, err = r.Bot("arriving", BotOptions{Name: "Arriving"})
			return err
		}}}
	})
	ctx := testContext(t)
	from, _ := saveRoom(t, admin, "from", map[string]any{"title": "From"})
	to, _ := saveRoom(t, admin, "to", map[string]any{"title": "To"})
	thread, _ := saveRoom(t, admin, "thread", map[string]any{"parent_room_id": from, "title": "Thread"})
	nested, _ := saveRoom(t, admin, "nested", map[string]any{"parent_room_id": thread, "title": "Nested"})
	for bot, room := range map[*Bot]string{leaving: from, arriving: to} {
		if err := host.SetScope(ctx, bot.UserID(), RoomScope{Rooms: []string{room}, Threads: true}); err != nil {
			t.Fatal(err)
		}
	}
	stream, err := leaving.StreamAppend(ctx, thread, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Write([]byte("before")); err != nil {
		t.Fatal(err)
	}
	admin.drain(t)
	last, _ := save(t, admin, "last", map[string]any{"room_id": to, "body": map[string]any{"text": "latest"}})

	admin.reply(t, "room_set", map[string]any{"room_id": thread, "parent_room_id": to})
	_, err = stream.Write([]byte("after the move"))
	if err := errors.Join(err, stream.Close()); err == nil {
		t.Fatal("the bot still writes in the thread that left its scope")
	}
	raw, err := arriving.Call(ctx, "room_list", map[string]any{"parent_room_id": thread, "latest_log_id": last})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"room_id":"`+nested+`"`) {
		t.Fatalf("the bot that sees the thread now lists %s, without its thread %s", raw, nested)
	}
}

// What counts as unread in a thread depends on the mutes of the rooms
// above it, so a move into a muted room takes the count again, and a move
// back does too.
func TestThreadMoveRecountsUnread(t *testing.T) {
	relay := newTestRelay(t)
	app, httpServer := pushTestServer(t)
	a := dialTestClient(t, httpServer)
	app.mu.Lock()
	app.users.Get(a.userID).roles = []string{RoleAdmin}
	app.unlock()
	carol := addAccount(t, app, "carol", a)
	addPush(app, carol, pushRegistration{URL: relay.URL + "/carol", Triggers: triggerMentions})
	muted, _ := saveRoom(t, a, "muted", map[string]any{"title": "Muted"})
	thread, _ := saveRoom(t, a, "thread", map[string]any{"parent_room_id": "general", "title": "T"})
	a.request(t, "room_join", "add-carol", map[string]any{"room_id": thread, "user_id": "carol"})
	save(t, a, "p1", map[string]any{"room_id": thread, "body": map[string]any{"text": "one"}})
	app.mu.Lock()
	app.applyStatusLocked(nil, carol, statusUpdate{roomID: muted, scoped: true, set: apron.MuteFor(0)})
	app.unlock()
	if kept, fresh := unreadState(app, carol); kept != 1 || fresh != 1 {
		t.Fatalf("before the move: kept %d, counted %d", kept, fresh)
	}
	for _, move := range []struct {
		to   string
		want int
	}{{muted, 0}, {"general", 1}} {
		a.reply(t, "room_set", map[string]any{"room_id": thread, "parent_room_id": move.to})
		if kept, fresh := unreadState(app, carol); kept != move.want || fresh != move.want {
			t.Fatalf("after the move into %s: kept %d, counted %d, want %d", move.to, kept, fresh, move.want)
		}
	}
}

// A move survives a restart: the thread is where it moved, among the new
// room's threads, and the move's record is in the logs of all three rooms.
func TestThreadMoveRestored(t *testing.T) {
	memory := store.NewMemory()
	mailbox := make(testMailbox, 16)
	configure := func(config *Config) {
		config.EmailSender = mailbox
		config.Roles = map[string][]string{RoleAdmin: {"ada@example.com"}}
	}
	app, httpServer, stop := startWith(t, memory, t.TempDir(), configure)
	admin, _ := dialRaw(t, httpServer)
	signInAdmin(t, admin, mailbox)
	to, _ := saveRoom(t, admin, "to", map[string]any{"title": "To"})
	older, _ := saveRoom(t, admin, "older", map[string]any{"parent_room_id": to})
	thread, _ := saveRoom(t, admin, "thread", map[string]any{"parent_room_id": "general"})
	newer, _ := saveRoom(t, admin, "newer", map[string]any{"parent_room_id": to})
	_, moved := saveRoom(t, admin, "move", map[string]any{"room_id": thread, "parent_room_id": to})
	if err := app.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	stop()

	restored, _, _ := startWith(t, memory, t.TempDir(), configure)
	restored.mu.RLock()
	defer restored.mu.RUnlock()
	r := restored.rooms.Get(thread)
	var threads []string
	for _, child := range restored.rooms.Get(to).Children() {
		threads = append(threads, child.ID())
	}
	if r.Parent().ID() != to || !slices.Equal(threads, []string{older, thread, newer}) || len(restored.rooms.Get("general").Children()) != 0 {
		t.Fatalf("restored: the thread is under %s, %s's threads are %v", r.Parent().ID(), to, threads)
	}
	moveID := parseID(t, moved["log_id"])
	for _, id := range []string{thread, "general", to} {
		found := false
		for _, record := range restored.rooms.Get(id).Log().Since(0, math.MaxInt) {
			found = found || record.ID == moveID
		}
		if !found {
			t.Errorf("restored room %s's log lacks the move", id)
		}
	}
}
