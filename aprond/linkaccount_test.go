package aprond

import (
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/apron-chat/apron-server-go/apron"
)

// linkB is the address of the remote server the tests' link is bound to.
const linkB = "wss://b.example/ws"

// linkAccountServer serves an extension that binds a link to linkB with
// an account, link-b, and returns the link and the account's service
// token, with a guest, ada, signed in, and a connection signed in as the
// account.
func linkAccountServer(t *testing.T) (*Server, *httptest.Server, *Link, string, *testClient) {
	t.Helper()
	app, httpServer, link, token := serveLinkAccount(t)
	ada, _ := dialRaw(t, httpServer)
	ada.result(t, "auth", "auth", map[string]any{"scheme": "guest", "user_id": "ada", "name": "Ada"})
	ada.userID = "ada"
	ada.drain(t)
	linkConn, _ := dialRaw(t, httpServer)
	you := linkConn.result(t, "auth", "auth", map[string]any{"scheme": "token", "token": token})["you"].(map[string]any)
	if you["user_id"] != "link-b" || remoteOfObject(you)["server"] != linkB || remoteOfObject(you)["user_id"] != nil {
		t.Fatalf("the link signs in as %#v", you)
	}
	linkConn.drain(t)
	return app, httpServer, link, token, ada
}

// serveLinkAccount serves an extension that binds a link to linkB with
// an account, link-b, and returns the link and the account's service
// token.
func serveLinkAccount(t *testing.T) (*Server, *httptest.Server, *Link, string) {
	t.Helper()
	return serveLinkAccountWith(t, LinkOptions{})
}

// serveLinkAccountWith is serveLinkAccount with the link bound with
// options.
func serveLinkAccountWith(t *testing.T, options LinkOptions) (*Server, *httptest.Server, *Link, string) {
	t.Helper()
	var link *Link
	var token string
	config := extensionConfig(testExtension{"fed", func(r *Registrar) error {
		var err error
		if link, err = r.Remote(linkB, options); err != nil {
			return err
		}
		bot, err := link.Account(r.Context(), LinkAccountOptions{UserID: "link-b", Name: "b.example"})
		if err != nil {
			return err
		}
		issued, err := bot.IssueToken(r.Context(), ServiceTokenOptions{Name: "invite"})
		token = issued.Token
		return err
	}})
	app, httpServer := newTestServer(t, config)
	return app, httpServer, link, token
}

// AccountConnected reports whether a connection is signed in as the link's
// account: not one that has yet to sign in, and not once it closed.
func TestLinkAccountConnected(t *testing.T) {
	_, httpServer, link, token := serveLinkAccount(t)
	c, _ := dialRaw(t, httpServer)
	if link.AccountConnected() {
		t.Fatal("connected before signing in")
	}
	c.result(t, "auth", "auth", map[string]any{"scheme": "token", "token": token})
	if !link.AccountConnected() {
		t.Fatal("not connected once signed in")
	}
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
	for deadline := time.Now().Add(ioTimeout); link.AccountConnected(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("still connected once closed")
		}
	}
}

// remoteOfObject is the ext.remote of a user object or a record.
func remoteOfObject(object map[string]any) map[string]any {
	ext, _ := object["ext"].(map[string]any)
	remote, _ := ext["remote"].(map[string]any)
	return remote
}

// replyAfter sends a request and returns the frames before its reply,
// and the reply.
func replyAfter(t *testing.T, c *testClient, method, id string, params map[string]any) ([]map[string]any, map[string]any) {
	t.Helper()
	c.write(t, map[string]any{"method": method, "id": id, "params": params})
	var before []map[string]any
	for {
		frame := c.read(t)
		if frame["id"] == id {
			return before, frame
		}
		before = append(before, frame)
	}
}

// errorOf is a reply's error code and its data's ext.remote.
func errorOf(frame map[string]any) (float64, any) {
	failure, _ := frame["error"].(map[string]any)
	code, _ := failure["code"].(float64)
	data, _ := failure["data"].(map[string]any)
	ext, _ := data["ext"].(map[string]any)
	return code, ext["remote"]
}

// As remote users: a link's account writes as the remote users it names
// with ext.remote.user_id, in the rooms it has joined alone, threads
// included, the records reaching it before the results.
func TestLinkAccountActsAsRemoteUsers(t *testing.T) {
	app, httpServer, link, token, ada := linkAccountServer(t)
	ctx := testContext(t)
	ops, _ := saveRoom(t, ada, "ops", map[string]any{"title": "Ops", "private": true})
	open, _ := saveRoom(t, ada, "open", map[string]any{"parent_room_id": ops, "title": "Open", "private": false})
	aside, _ := saveRoom(t, ada, "aside", map[string]any{"parent_room_id": ops, "title": "Aside", "private": true})
	other, _ := saveRoom(t, ada, "other", map[string]any{"title": "Other"})
	if err := link.Share(ctx, ops); err != nil {
		t.Fatal(err)
	}
	if shared := link.Shared(); !slices.Equal(shared, sortedIDs(ops, open)) {
		t.Fatalf("shared %v, want the room and its open thread", shared)
	}
	ada.drain(t)
	// A room it shares carries the link in ext.remote.links.
	listed := listRooms(t, ada, map[string]any{"room_id": ops})
	if room := listed["joined"].([]any)[0].(map[string]any); !slices.Equal(asList(remoteOfObject(room)["links"]), []any{linkB}) {
		t.Fatalf("shared room %#v", room)
	}
	lc := dialLink(t, httpServer, token)
	as := func(user string, params map[string]any) map[string]any {
		params["ext"] = map[string]any{"remote": map[string]any{"user_id": user}}
		return params
	}

	// me: the result's you is the remote user.
	_, me := replyAfter(t, lc, "me", "bob:1", as("bob", map[string]any{"name": "Bob"}))
	you := me["result"].(map[string]any)["you"].(map[string]any)
	if you["user_id"] != "bob@b.example" || you["name"] != "Bob" || remoteOfObject(you)["user_id"] != "bob" || remoteOfObject(you)["server"] != linkB {
		t.Fatalf("me as bob: %#v", me)
	}
	// A message: the record before the result, from the remote user, in a
	// private room it was not in, which its first write joins it to.
	before, reply := replyAfter(t, lc, "message", "bob:2", as("bob", map[string]any{"room_id": ops, "body": map[string]any{"text": "hi"}}))
	var record map[string]any
	for _, frame := range before {
		if frame["method"] == "message" {
			record = frame["params"].(map[string]any)
		}
	}
	id := reply["result"].(map[string]any)["message_id"]
	if record == nil || record["message_id"] != id || record["from"].(map[string]any)["user_id"] != "bob@b.example" || remoteOfObject(record)["user_id"] != "bob" {
		t.Fatalf("the record %#v before the result %#v", record, reply)
	}
	// The same request again is a duplicate.
	if _, again := replyAfter(t, lc, "message", "bob:2", as("bob", map[string]any{"room_id": ops, "body": map[string]any{"text": "hi"}})); again["result"].(map[string]any)["message_id"] != id {
		t.Fatalf("a duplicate: %#v", again)
	}
	// Not in a room it has not joined: not_joined in a room it sees,
	// invalid_params in one it does not, nor in a private thread.
	for _, c := range []struct {
		room    string
		code    int
		remote  any
		comment string
	}{
		{other, CodeDenied, "not_joined", "a public room it is not in"},
		{aside, CodeInvalidParams, nil, "a private thread"},
		{"nowhere", CodeInvalidParams, nil, "no room"},
	} {
		_, refused := replyAfter(t, lc, "message", "bob:"+c.room, as("bob", map[string]any{"room_id": c.room, "body": map[string]any{"text": "x"}}))
		if code, remote := errorOf(refused); code != float64(c.code) || remote != c.remote {
			t.Fatalf("%s: %#v", c.comment, refused)
		}
	}
	// room_set: a thread of a room it shares, made visible to every member
	// whatever private says, which the link joins before the result; the
	// room itself, a top-level room, and the link's own room_set are denied.
	before, made := replyAfter(t, lc, "room_set", "bob:3", as("bob", map[string]any{"parent_room_id": ops, "title": "Bob's", "private": true}))
	thread := made["result"].(map[string]any)["room_id"].(string)
	joined := false
	for _, frame := range before {
		if frame["method"] == "room_update" {
			for _, room := range asList(frame["params"].(map[string]any)["joined"]) {
				joined = joined || room.(map[string]any)["room_id"] == thread
			}
		}
	}
	if !joined || app.rooms.Get(thread).Private() {
		t.Fatalf("the thread %s: joined before the result %v, private %v", thread, joined, app.rooms.Get(thread).Private())
	}
	for _, params := range []map[string]any{
		as("bob", map[string]any{"room_id": ops, "title": "Taken"}),
		as("bob", map[string]any{"title": "Elsewhere"}),
		{"parent_room_id": ops, "title": "Own"},
	} {
		if _, refused := replyAfter(t, lc, "room_set", "set", params); refused["error"] == nil {
			t.Fatalf("room_set %#v: %#v", params, refused)
		}
	}
	if _, saved := replyAfter(t, lc, "room_set", "bob:4", as("bob", map[string]any{"room_id": thread, "title": "Bob's thread"})); saved["error"] != nil {
		t.Fatalf("a save of the thread: %#v", saved)
	}

	// A remote user that another removed is not joined again: removed.
	app.mu.RLock()
	bob := app.users.Get("bob@b.example")
	app.mu.RUnlock()
	ada.drain(t)
	ada.request(t, "room_leave", "kick", map[string]any{"room_id": ops, "user_id": bob.id})
	for _, method := range []string{"message", "room_join"} {
		params := as("bob", map[string]any{"room_id": ops, "body": map[string]any{"text": "back"}})
		if method == "room_join" {
			params = as("bob", map[string]any{"room_id": ops})
		}
		_, refused := replyAfter(t, lc, method, "bob:5"+method, params)
		if code, remote := errorOf(refused); code != CodeDenied || remote != "removed" {
			t.Fatalf("%s after the removal: %#v", method, refused)
		}
	}

	// Carol joins, then the link is removed from the room: its remote
	// users leave it and its threads, not as removals, and the link no
	// longer acts there.
	if _, joined := replyAfter(t, lc, "room_join", "carol:1", as("carol", map[string]any{"room_id": ops})); joined["error"] != nil {
		t.Fatalf("carol's join: %#v", joined)
	}
	if _, posted := replyAfter(t, lc, "message", "carol:2", as("carol", map[string]any{"room_id": open, "body": map[string]any{"text": "in the thread"}})); posted["error"] != nil {
		t.Fatalf("carol's post in the thread: %#v", posted)
	}
	ada.drain(t)
	ada.request(t, "room_leave", "unlink", map[string]any{"room_id": ops, "user_id": "link-b"})
	app.mu.RLock()
	carol := app.users.Get("carol@b.example")
	inRoom, inThread, removed := app.rooms.Get(ops).Member(carol.id) != nil, app.rooms.Get(open).Member(carol.id) != nil, carol.Removed[ops] != 0
	app.mu.RUnlock()
	if inRoom || inThread || removed {
		t.Fatalf("carol after the link's removal: in the room %v, in the thread %v, removed %v", inRoom, inThread, removed)
	}
	if shared := link.Shared(); len(shared) != 0 {
		t.Fatalf("still shared: %v", shared)
	}
	lc.drain(t)
	_, refused := replyAfter(t, lc, "message", "carol:3", as("carol", map[string]any{"room_id": ops, "body": map[string]any{"text": "x"}}))
	if code, _ := errorOf(refused); code != CodeInvalidParams {
		t.Fatalf("after the link left the private room: %#v", refused)
	}
	// Shared again, carol writes again, joining it.
	if err := link.Share(ctx, ops); err != nil {
		t.Fatal(err)
	}
	lc.drain(t)
	if _, posted := replyAfter(t, lc, "message", "carol:4", as("carol", map[string]any{"room_id": ops, "body": map[string]any{"text": "back"}})); posted["error"] != nil {
		t.Fatalf("carol once shared again: %#v", posted)
	}
}

// sortedIDs is ids, sorted.
func sortedIDs(ids ...string) []string {
	slices.Sort(ids)
	return ids
}

// dialLink signs in as a link's account with its token, on a connection
// of the server app's.
func dialLink(t *testing.T, httpServer *httptest.Server, token string) *testClient {
	t.Helper()
	c, _ := dialRaw(t, httpServer)
	c.result(t, "auth", "auth", map[string]any{"scheme": "token", "token": token})
	c.drain(t)
	return c
}

// A post of a link's account as a new remote user that the link's limit
// refuses makes no user and joins no one to the room; at the link's cap
// on remote users, a new one is denied, and those it has write on.
func TestLinkAccountLimitsNewRemoteUsers(t *testing.T) {
	app, httpServer, link, token := serveLinkAccountWith(t, LinkOptions{AccountMessagesPerMinute: 2, MaxRemoteUsers: 3})
	ada, _ := dialRaw(t, httpServer)
	ada.result(t, "auth", "auth", map[string]any{"scheme": "guest", "user_id": "ada", "name": "Ada"})
	ada.userID = "ada"
	ada.drain(t)
	ctx := testContext(t)
	room, _ := saveRoom(t, ada, "ops", map[string]any{"title": "Ops"})
	if err := link.Share(ctx, room); err != nil {
		t.Fatal(err)
	}
	ada.drain(t)
	lc := dialLink(t, httpServer, token)
	as := func(user string, params map[string]any) map[string]any {
		params["ext"] = map[string]any{"remote": map[string]any{"user_id": user}}
		return params
	}
	post := func(user string) map[string]any {
		return lc.reply(t, "message", as(user, map[string]any{"room_id": room, "body": map[string]any{"text": "hi " + user}}))
	}
	var first string
	for _, user := range []string{"u1", "u2"} {
		reply := post(user)
		if reply["error"] != nil {
			t.Fatalf("post as %s: %v", user, reply)
		}
		if first == "" {
			first = reply["result"].(map[string]any)["message_id"].(string)
		}
	}
	ada.drain(t)
	if reply := post("u3"); reply["error"].(map[string]any)["code"] != float64(CodeRetryAfter) {
		t.Fatalf("post past the limit: %v", reply)
	}
	if _, made := link.UserID(RemoteUserKey{ID: "u3"}); made || app.Stats().RemoteUsers != 2 {
		t.Fatalf("a refused post made its user: %+v", app.Stats())
	}
	if frames := ada.drain(t); len(frames) != 0 {
		t.Fatalf("a refused post told a member %v", frames)
	}
	// Nor does it join a user that exists back to the room.
	if reply := lc.reply(t, "room_leave", as("u2", map[string]any{"room_id": room})); reply["error"] != nil {
		t.Fatalf("leave as u2: %v", reply)
	}
	ada.drain(t)
	if reply := post("u2"); reply["error"].(map[string]any)["code"] != float64(CodeRetryAfter) {
		t.Fatalf("post past the limit: %v", reply)
	}
	if frames := ada.drain(t); len(frames) != 0 {
		t.Fatalf("a refused post joined its user: %v", frames)
	}
	// A join makes the third, which the cap allows, and no fourth.
	if reply := lc.reply(t, "room_join", as("u3", map[string]any{"room_id": room})); reply["error"] != nil {
		t.Fatalf("join as u3: %v", reply)
	}
	reply := lc.reply(t, "room_join", as("u4", map[string]any{"room_id": room}))
	if code, _ := errorOf(reply); code != float64(CodeDenied) {
		t.Fatalf("a user past the cap: %v", reply)
	}
	if _, made := link.UserID(RemoteUserKey{ID: "u4"}); made || app.Stats().RemoteUsers != 3 {
		t.Fatalf("past the cap: %+v", app.Stats())
	}
	if reply := lc.reply(t, "reactions", as("u1", map[string]any{"room_id": room, "message_id": first, "emojis": []string{"👍"}})); reply["error"] != nil {
		t.Fatalf("a user at the cap reacts: %v", reply)
	}
}

// ext.remote.name names a link's remote user: a new one takes it, and one
// whose name differs is renamed before the request, which everyone who
// shares a room with it is sent; an empty one, or none, leaves the name;
// one the server would refuse never fails the request, cut or passed
// over; and a me's own name wins.
func TestLinkAccountRemoteNames(t *testing.T) {
	app, httpServer, link, token := serveLinkAccountWith(t, LinkOptions{})
	ada, _ := dialRaw(t, httpServer)
	ada.result(t, "auth", "auth", map[string]any{"scheme": "guest", "user_id": "ada", "name": "Ada"})
	ada.userID = "ada"
	ada.drain(t)
	ctx := testContext(t)
	room, _ := saveRoom(t, ada, "ops", map[string]any{"title": "Ops"})
	if err := link.Share(ctx, room); err != nil {
		t.Fatal(err)
	}
	lc := dialLink(t, httpServer, token)
	post := func(remote map[string]any) {
		t.Helper()
		if reply := lc.reply(t, "message", map[string]any{"room_id": room, "body": map[string]any{"text": "x"}, "ext": map[string]any{"remote": remote}}); reply["error"] != nil {
			t.Fatalf("post with %v: %v", remote, reply)
		}
	}
	nameOf := func() string {
		t.Helper()
		id, ok := link.UserID(RemoteUserKey{ID: "bob"})
		if !ok {
			t.Fatal("no bob")
		}
		app.mu.RLock()
		defer app.mu.RUnlock()
		return app.users.Get(id).Name
	}
	post(map[string]any{"user_id": "bob", "name": "Bob"})
	if got := nameOf(); got != "Bob" {
		t.Fatalf("a new user's name %q", got)
	}
	ada.drain(t)
	post(map[string]any{"user_id": "bob", "name": "Robert"})
	if got := nameOf(); got != "Robert" {
		t.Fatalf("renamed to %q", got)
	}
	ada.readUntil(t, func(frame map[string]any) bool {
		params, _ := frame["params"].(map[string]any)
		user, _ := params["new"].(map[string]any)
		return frame["method"] == "user" && user["name"] == "Robert"
	})
	for _, remote := range []map[string]any{
		{"user_id": "bob"}, {"user_id": "bob", "name": ""}, {"user_id": "bob", "name": " \u200b "}, {"user_id": "bob", "name": 7},
	} {
		post(remote)
		if got := nameOf(); got != "Robert" {
			t.Fatalf("after %v, the name %q", remote, got)
		}
	}
	long := strings.Repeat("b", 200)
	post(map[string]any{"user_id": "bob", "name": long})
	if got := nameOf(); got != long[:maxNameRunes] {
		t.Fatalf("a long name is %q", got)
	}
	if reply := lc.reply(t, "me", map[string]any{"name": "Bobby", "ext": map[string]any{"remote": map[string]any{"user_id": "bob", "name": "Bob"}}}); reply["error"] != nil {
		t.Fatal(reply)
	}
	if got := nameOf(); got != "Bobby" {
		t.Fatalf("after me, the name %q", got)
	}
}

// A link's limit on the new remote users its account names refuses a new
// one with retry_after, and leaves its users that exist alone; the users
// its extension makes itself are not held to it.
func TestRemoteUsersPerMinute(t *testing.T) {
	app, httpServer, link, token := serveLinkAccountWith(t, LinkOptions{RemoteUsersPerMinute: 2})
	ada, _ := dialRaw(t, httpServer)
	ada.result(t, "auth", "auth", map[string]any{"scheme": "guest", "user_id": "ada", "name": "Ada"})
	ada.userID = "ada"
	ada.drain(t)
	ctx := testContext(t)
	room, _ := saveRoom(t, ada, "ops", map[string]any{"title": "Ops"})
	if err := link.Share(ctx, room); err != nil {
		t.Fatal(err)
	}
	lc := dialLink(t, httpServer, token)
	join := func(user string) map[string]any {
		return lc.reply(t, "room_join", map[string]any{"room_id": room, "ext": map[string]any{"remote": map[string]any{"user_id": user}}})
	}
	for _, user := range []string{"alice", "bob"} {
		if reply := join(user); reply["error"] != nil {
			t.Fatalf("join as %s: %v", user, reply)
		}
	}
	reply := join("carol")
	if code, _ := errorOf(reply); code != float64(CodeRetryAfter) {
		t.Fatalf("past the limit: %v", reply)
	}
	if _, made := link.UserID(RemoteUserKey{ID: "carol"}); made || app.Stats().RemoteUsers != 2 {
		t.Fatalf("past the limit: %+v", app.Stats())
	}
	if reply := lc.reply(t, "message", map[string]any{"room_id": room, "body": map[string]any{"text": "still here"}, "ext": map[string]any{"remote": map[string]any{"user_id": "alice"}}}); reply["error"] != nil {
		t.Fatalf("a user that exists: %v", reply)
	}
	if _, err := link.User(ctx, RemoteUserKey{ID: "dave"}, RemoteUserOptions{}); err != nil {
		t.Fatalf("the extension's own user: %v", err)
	}
}

// A remote user's post that the link's limit refuses does not join it to
// the room, as its posts do.
func TestRefusedPostJoinsNothing(t *testing.T) {
	ctx := testContext(t)
	var link *Link
	config := extensionConfig(testExtension{"irc", func(r *Registrar) error {
		options := generalLink
		options.MessagesPerMinute = 1
		var err error
		link, err = r.Remote(ircAddress, options)
		return err
	}})
	app := openServer(t, config, 10*time.Second)
	alice, err := link.User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := alice.Post(ctx, "general", "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := alice.Call(ctx, "room_leave", apron.RoomLeaveParams{RoomID: "general"}); err != nil {
		t.Fatal(err)
	}
	if _, err := alice.Post(ctx, "general", "second"); err == nil {
		t.Fatal("a post past the link's limit")
	}
	app.mu.RLock()
	member := app.rooms.Get(defaultRoomID).Member(alice.UserID()) != nil
	app.mu.RUnlock()
	if member {
		t.Fatal("a refused post joined its user")
	}
}

// A link's webhook is on its server's host and port, https or http on a
// loopback host.
func TestLinkWebhookURL(t *testing.T) {
	for _, c := range []struct {
		url, address string
		ok           bool
	}{
		{"https://b.example/remote/wake", "wss://b.example/ws", true},
		{"https://b.example:443/remote/wake", "wss://b.example/ws", true},
		{"https://B.example/x", "wss://b.example/ws", true},
		{"http://b.example/x", "wss://b.example/ws", false},
		{"https://c.example/x", "wss://b.example/ws", false},
		{"https://b.example:8443/x", "wss://b.example/ws", false},
		{"http://127.0.0.1:8082/x", "ws://127.0.0.1:8082/ws", true},
		{"http://127.0.0.1:8083/x", "ws://127.0.0.1:8082/ws", false},
		{"http://localhost/x", "ws://localhost/ws", true},
		{"https://b.example:80/x", "ws://b.example/ws", true},
	} {
		if _, problem := linkWebhookURL(c.url, c.address); (problem == "") != c.ok {
			t.Errorf("%s for %s: %q", c.url, c.address, problem)
		}
	}
}
