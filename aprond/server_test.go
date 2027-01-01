package aprond

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/apron-chat/apron-server-go/aprond/internal/messages"
	"github.com/apron-chat/apron-server-go/aprond/internal/webpush"
)

func TestShutdownClosesConnections(t *testing.T) {
	app, httpServer := newTestServer(t, DefaultConfig())
	closed := dialTestClient(t, httpServer)
	active := dialTestClient(t, httpServer)
	_ = closed.ws.Close(websocket.StatusNormalClosure, "finished")
	// The closed guest's leave is logged in general.
	expectMembership(t, active, "general", closed.userID, false)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := app.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown with accepted connections: %v", err)
	}
	// The connection is told to retry later (an error without id), then
	// closed.
	failure := active.read(t)
	if failure["id"] != nil || failure["error"].(map[string]any)["code"] != float64(CodeRetryAfter) {
		t.Fatalf("shutdown frame = %#v", failure)
	}
	if _, _, err := active.ws.Read(ctx); err == nil {
		t.Fatal("active connection remained open after shutdown")
	}
	if err := app.Shutdown(ctx); err != nil {
		t.Fatalf("repeated shutdown: %v", err)
	}
	_, response, err := websocket.Dial(ctx, "ws"+httpServer.URL[len("http"):]+"/ws", nil)
	if err == nil || response == nil || response.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("connection after shutdown: response=%v, error=%v", response, err)
	}
}

func TestServerFrame(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	_, frame := dialRaw(t, httpServer)
	params := frame["params"].(map[string]any)
	if params["apron"] != float64(11) || params["agent"] != "apron-go/11" || params["ping"] != float64(30) {
		t.Fatalf("version, agent, and ping: %#v", params)
	}
	// The capabilities of the handlers and methods the server has, and of
	// what it does beyond them, in no order of meaning.
	var capabilities []string
	for _, capability := range asList(params["capabilities"]) {
		capabilities = append(capabilities, capability.(string))
	}
	if slices.Sort(capabilities); !reflect.DeepEqual(capabilities, []string{"activity", "command", "edit", "embed:append", "embed:terminal", "embed:upload", "ext", "ext:command_list", "ext:editors", "ext:emoji", "ext:push_filters", "history", "reactions", "rooms", "status"}) {
		t.Fatalf("capabilities: %#v", params["capabilities"])
	}
	// With capability status, server.status lists the optional statuses
	// accepted (§4.5).
	if !reflect.DeepEqual(params["status"], []any{"dnd", "invisible"}) {
		t.Fatalf("status: %#v", params["status"])
	}
	if _, has := params["signup"]; !reflect.DeepEqual(params["auth"], []any{"guest"}) || has {
		t.Fatalf("auth: %#v, signup: %#v", params["auth"], params["signup"])
	}
	// push offers webpush, with the server's VAPID key, and webhook, with
	// the keys its calls are signed with and its modes, each with the
	// triggers it supports (§4.9): reactions only webhook, whose filters
	// ext:push_filters adds.
	push, _ := params["push"].(map[string]any)
	web, _ := push["webpush"].(map[string]any)
	key, _ := web["vapid_key"].(string)
	triggers := []any{"mentions", "replies", "private", "joined"}
	if point, err := webpush.DecodeBase64URL(key); err != nil || len(point) != webpush.P256PointBytes || !reflect.DeepEqual(web["triggers"], append(triggers, "unread")) || len(web) != 2 {
		t.Fatalf("push.webpush: %#v", push["webpush"])
	}
	hook, _ := push["webhook"].(map[string]any)
	signing, _ := hook["signature_keys"].([]any)
	if len(signing) != 1 || !strings.HasPrefix(signing[0].(string), "whpk_") || !reflect.DeepEqual(hook["triggers"], append(triggers, "reactions", "records")) ||
		!reflect.DeepEqual(hook["modes"], []any{"full", "thin"}) || len(hook) != 3 {
		t.Fatalf("push.webhook: %#v", push["webhook"])
	}
	if len(push) != 2 {
		t.Fatalf("push: %#v", push)
	}
	// ext is a capability (§4.12); the server frame's ext carries the
	// custom emoji catalog's URL (ext:emoji).
	ext, _ := params["ext"].(map[string]any)
	emoji, _ := ext["emoji"].(map[string]any)
	if catalog, _ := emoji["catalog_url"].(string); len(ext) != 1 || len(emoji) != 1 || !strings.HasPrefix(catalog, httpServer.URL+emojiPath) {
		t.Fatalf("server.ext: %#v", params["ext"])
	}
	// A bound on the private rooms a user may be in is ext:settings'
	// private_rooms.
	bounded := DefaultConfig()
	bounded.MaxPrivateRooms = 20
	_, boundedServer := newTestServer(t, bounded)
	_, frame = dialRaw(t, boundedServer)
	if params := frame["params"].(map[string]any); !slices.Contains(params["capabilities"].([]any), "ext:settings") ||
		!reflect.DeepEqual(params["ext"].(map[string]any)["settings"], map[string]any{"private_rooms": float64(20)}) {
		t.Fatalf("bounded private rooms: %#v", params)
	}

	// title, description, and avatar show which server this is (§3.1).
	identity := DefaultConfig()
	identity.Title, identity.Description, identity.Avatar = "Example", "Talk about *examples*.", "https://chat.example/icon.png"
	_, identityServer := newTestServer(t, identity)
	_, frame = dialRaw(t, identityServer)
	if params := frame["params"].(map[string]any); params["title"] != "Example" || params["description"] != "Talk about *examples*." || params["avatar"] != "https://chat.example/icon.png" {
		t.Fatalf("server identity: %#v", params)
	}
	for _, field := range []string{"title", "description", "avatar"} {
		if _, has := params[field]; has {
			t.Fatalf("default server frame has %s", field)
		}
	}
	// The avatar follows the rules for user avatars (§4.8.6).
	invalid := DefaultConfig()
	invalid.Avatar = "javascript:alert(1)"
	if _, err := openTest(invalid); err == nil {
		t.Fatal("Open accepted an avatar that is not an https: or data:image URL")
	}

	// A token only signs in, so signup lists the other schemes.
	config := DefaultConfig()
	config.WebAuthn = testWebAuthn(t)
	_, passkeys := newTestServer(t, config)
	_, frame = dialRaw(t, passkeys)
	if params := frame["params"].(map[string]any); !reflect.DeepEqual(params["auth"], []any{"webauthn", "token", "guest"}) || !reflect.DeepEqual(params["signup"], []any{"webauthn", "guest"}) {
		t.Fatalf("passkey schemes: %#v", params)
	}

	config = DefaultConfig()
	config.DisablePush = true
	_, quiet := newTestServer(t, config)
	c, frame := dialRaw(t, quiet)
	if _, has := frame["params"].(map[string]any)["push"]; has {
		t.Fatal("push advertised while disabled")
	}
	guestAuth(t, c)
	c.expectError(t, "push_register", "p", webpushParams(t, "https://relay.example/p"), CodeUnsupported)
}

// signup lists webauthn only where a registration can make an account
// without a secret: where guests are allowed, on a connection that is not
// signed in. Without guests, by DisableGuests or a restricted sign-in, a
// passkey only signs in, and an invited client registers anyway, as
// webauthn stays in auth (§3.2).
func TestSignupWithoutGuests(t *testing.T) {
	for name, configure := range map[string]func(*Config){
		"guests disabled": func(c *Config) { c.DisableGuests = true },
		"sign-in restricted": func(c *Config) {
			c.Extensions = defaults().Add(testExtension{"private", func(r *Registrar) error {
				r.RestrictSignIn()
				return nil
			}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			config := DefaultConfig()
			config.WebAuthn = testWebAuthn(t)
			configure(&config)
			_, passkeys := newTestServer(t, config)
			_, frame := dialRaw(t, passkeys)
			params := frame["params"].(map[string]any)
			// No scheme makes an account: signup is there, and empty.
			if !reflect.DeepEqual(params["auth"], []any{"webauthn", "token"}) || !reflect.DeepEqual(params["signup"], []any{}) {
				t.Fatalf("auth: %#v, signup: %#v", params["auth"], params["signup"])
			}

			config.EmailSender = make(testMailbox, 1)
			config.EmailLinkURL = "https://chat.example/login"
			_, both := newTestServer(t, config)
			_, frame = dialRaw(t, both)
			params = frame["params"].(map[string]any)
			if !reflect.DeepEqual(params["auth"], []any{"webauthn", "email", "token"}) || !reflect.DeepEqual(params["signup"], []any{"email"}) {
				t.Fatalf("with email, auth: %#v, signup: %#v", params["auth"], params["signup"])
			}
		})
	}
}

func TestGuestAuth(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	c, _ := dialRaw(t, httpServer)
	c.expectError(t, "message", "early", map[string]any{"room_id": "general", "body": map[string]any{}}, CodeDenied)
	// A scheme the server does not offer is unsupported, even one the
	// protocol does not define (§3.2).
	c.expectError(t, "auth", "bad-scheme", map[string]any{"scheme": "password"}, CodeUnsupported)
	// A request method without an id is ignored, guest auth included.
	c.write(t, map[string]any{"method": "auth", "params": map[string]any{"scheme": "guest"}})
	c.expectQuiet(t)
	// The new guest's join to general is room_update joined, as any join
	// sends (§4.2.3), delivered to its connection after the auth result
	// (§3.2).
	before, result := c.request(t, "auth", "auth", map[string]any{"scheme": "guest", "name": "Ada", "agent": "apron-test/1"})
	you := result["you"].(map[string]any)
	if you["user_id"] != "guest_1" || you["name"] != "Ada" || len(before) != 0 {
		t.Fatalf("guest identity %#v after %#v", you, before)
	}
	membership := checkJoinedDefault(t, c.read(t), "guest_1")
	wantMembership := map[string]any{
		"log_id": membership["log_id"], "room_id": "general",
		"members": []any{map[string]any{"user": map[string]any{"user_id": "guest_1", "name": "Ada"}, "joined": true}},
	}
	if !reflect.DeepEqual(membership, wantMembership) {
		t.Fatalf("membership = %#v, want %#v", membership, wantMembership)
	}
	// No room_update follows auth; the client lists the rooms it has joined.
	c.expectQuiet(t)
	listed := listRooms(t, c, map[string]any{"filter": "joined", "members": true})
	if _, has := listed["not_joined"]; has || len(listed["joined"].([]any)) != 1 {
		t.Fatalf("joined rooms: %#v", listed)
	}
	general := listed["joined"].([]any)[0].(map[string]any)
	logID := general["log_id"]
	parseID(t, logID)
	want := map[string]any{
		"room_id": "general", "title": "General", "log_id": logID, "latest_log_id": membership["log_id"], "history_log_id": logID,
		"members": []any{map[string]any{"user_id": "guest_1", "status": "online"}},
	}
	if !reflect.DeepEqual(general, want) || !reflect.DeepEqual(listed["users"], []any{you}) {
		t.Fatalf("general = %#v with users %#v, want %#v", general, listed["users"], want)
	}
	c.expectQuiet(t)
}

func TestAuthHonorsRequestedUserIDs(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	auth := func(id string, params map[string]any) string {
		t.Helper()
		c, _ := dialRaw(t, httpServer)
		params["scheme"] = "guest"
		_, result := c.request(t, "auth", id, params)
		return result["you"].(map[string]any)["user_id"].(string)
	}
	// An honored request takes no guest number.
	if got := auth("ada", map[string]any{"user_id": "ada", "name": "Ada"}); got != "ada" {
		t.Fatalf("requested user_id: %q", got)
	}
	// A used ID, in any case, a system identity, a room, IDs outside the
	// suggested convention, and anything in the counter's guest_ namespace
	// are not honored; each such auth takes the next guest number.
	next := 1
	for i, requested := range []string{"ada", "ADA", "@server", "~server", "~alice", "general", "General", "1724803200042", "ada@example.com", "carol:b.example", "trailing.", "guest_1", "guest_99", "GUEST_98", "Guest_7", "guest_05", "guest_abc", "guest_", "user_1", "USER_x"} {
		want := fmt.Sprintf("guest_%d", next)
		if got := auth(fmt.Sprint("r", i), map[string]any{"user_id": requested}); got != want {
			t.Fatalf("requested %q was assigned %q, want %q", requested, got, want)
		}
		next++
	}
	// Refused guest_<n> requests claimed nothing: the counter reaches those
	// numbers in sequence.
	for i := next; i <= 99; i++ {
		if got, want := auth(fmt.Sprint("n", i), map[string]any{}), fmt.Sprintf("guest_%d", i); got != want {
			t.Fatalf("guest %d was assigned %q", i, got)
		}
	}
	// Prefixes that merely resemble the namespace are ordinary requests.
	for _, requested := range []string{"guest", "guest-1", "guests_1"} {
		if got := auth(requested, map[string]any{"user_id": requested}); got != requested {
			t.Fatalf("requested %q was assigned %q", requested, got)
		}
	}
	if got := auth("last", map[string]any{}); got != "guest_100" {
		t.Fatalf("counter after honored requests: %q", got)
	}
	// A user_id is never empty and has no whitespace or control characters
	// (§2.4): requesting one that could be no user_id is invalid_params,
	// with any scheme the server offers, and takes no guest number. A
	// scheme it does not offer is unsupported first.
	c, _ := dialRaw(t, httpServer)
	for i, requested := range []any{5, nil, "", "bad id", "tab\tid", "line\n", "nbsp\u00a0id", "bell\u0007"} {
		c.expectError(t, "auth", fmt.Sprint("bad", i), map[string]any{"scheme": "guest", "user_id": requested}, CodeInvalidParams)
	}
	c.expectError(t, "auth", "bad-token", map[string]any{"scheme": "token", "token": "x", "user_id": "a b"}, CodeUnsupported)
	if got := auth("after", map[string]any{}); got != "guest_101" {
		t.Fatalf("counter after invalid requests: %q", got)
	}
}

func TestGuestNumbersAreSequentialAndNeverReused(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	clients := dialGroup(t, httpServer, 3)
	// Retire guest_1: its last connection closes, and guest_2 sees the leave.
	if err := clients[0].ws.Close(websocket.StatusNormalClosure, "bye"); err != nil {
		t.Fatalf("close: %v", err)
	}
	for _, observer := range clients[1:] {
		expectMembership(t, observer, "general", "guest_1", false)
	}
	// Neither a new guest nor a request for the retired ID gets guest_1.
	d := dialTestClient(t, httpServer)
	if d.userID != "guest_4" {
		t.Fatalf("guest after a retirement was assigned %q", d.userID)
	}
	e, _ := dialRaw(t, httpServer)
	_, result := e.request(t, "auth", "e", map[string]any{"scheme": "guest", "user_id": "guest_1"})
	if got := result["you"].(map[string]any)["user_id"]; got != "guest_5" {
		t.Fatalf("request for a retired guest ID was assigned %q", got)
	}
}

func TestLivenessPing(t *testing.T) {
	config := DefaultConfig()
	config.PingInterval = 20 * time.Millisecond
	config.PingTimeout = 200 * time.Millisecond
	app, httpServer := newTestServer(t, config)
	c, frame := dialRaw(t, httpServer)
	if frame["params"].(map[string]any)["ping"] != float64(1) {
		t.Fatalf("ping interval rounds up to one second: %#v", frame)
	}
	// Pings are answered before authentication too, exact bytes or not.
	ping := func(raw string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := c.ws.Write(ctx, websocket.MessageText, []byte(raw)); err != nil {
			t.Fatal(err)
		}
		if pong := c.read(t); !reflect.DeepEqual(pong, map[string]any{"method": "pong"}) {
			t.Fatalf("%s answered with %#v", raw, pong)
		}
	}
	ping(`{"method":"ping"}`)
	ping(`{ "method": "ping", "params": {} }`)
	// A ping with an id is a ping, answered with pong and nothing else: a
	// server may ignore the id of a notification method, and handle the
	// frame as a notification (§1.1).
	ping(`{"method":"ping","id":"p1"}`)
	guestAuth(t, c)
	ping(`{"method":"ping"}`)

	// A connection that pinged and then fell silent is closed.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for {
		if _, _, err := c.ws.Read(ctx); err != nil {
			if ctx.Err() != nil {
				t.Fatal("a silent connection stayed open")
			}
			break
		}
	}
	waitDisconnected(t, app, c.userID)
	// One that never pinged stays open while it answers WebSocket pings.
	quiet := dialTestClient(t, httpServer)
	for deadline := time.Now().Add(500 * time.Millisecond); time.Now().Before(deadline); {
		quiet.expectQuiet(t)
	}
}

// auth is a barrier (§3.2): requests pipelined behind it run after it, as
// the authenticated user, and are denied when it fails.
func TestAuthIsABarrier(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	c, _ := dialRaw(t, httpServer)
	c.write(t, map[string]any{"method": "auth", "id": "auth", "params": map[string]any{"scheme": "guest", "name": "Ada"}})
	c.write(t, map[string]any{"method": "room_list", "id": "list", "params": map[string]any{"filter": "joined", "members": true}})
	c.write(t, map[string]any{"method": "history", "id": "history", "params": map[string]any{}})
	c.write(t, map[string]any{"method": "message", "id": "post", "params": map[string]any{"body": map[string]any{"text": "hi"}}})
	frames := []map[string]any{}
	for len(frames) < 6 {
		frames = append(frames, c.read(t))
	}
	// The sign-in's join follows its result (§3.2).
	if got := methods(frames); !reflect.DeepEqual(got, []string{"reply", "room_update", "reply", "reply", "message", "reply"}) {
		t.Fatalf("pipelined frames: %v", got)
	}
	membership := checkJoinedDefault(t, frames[1], "guest_1")
	for i, id := range []string{"auth", "", "list", "history"} {
		if id != "" && (frames[i]["id"] != id || frames[i]["result"] == nil) {
			t.Fatalf("reply %d = %#v, want a result for %s", i, frames[i], id)
		}
	}
	listed := frames[2]["result"].(map[string]any)
	if got := roomIDs(t, listed["joined"]); !reflect.DeepEqual(got, []string{"general"}) || !reflect.DeepEqual(memberIDs(listed["joined"].([]any)[0].(map[string]any)), []string{"guest_1"}) {
		t.Fatalf("room_list behind auth: %#v", listed)
	}
	// The joined record repeats what room_list says of the room (§4.2.3).
	if joined := frames[1]["params"].(map[string]any)["joined"].([]any)[0]; !reflect.DeepEqual(joined, listed["joined"].([]any)[0]) {
		t.Fatalf("joined %#v, room_list %#v", joined, listed["joined"])
	}
	page := frames[3]["result"].(map[string]any)
	if got := logIDs(t, page, "memberships"); !reflect.DeepEqual(got, []string{membership["log_id"].(string)}) || page["latest_log_id"] != membership["log_id"] {
		t.Fatalf("history behind auth: %#v", page)
	}
	if frames[5]["id"] != "post" || frames[4]["params"].(map[string]any)["message_id"] != frames[5]["result"].(map[string]any)["message_id"] {
		t.Fatalf("message behind auth: %#v", frames[4:])
	}

	// Requests behind a failed auth are denied; notifications are ignored.
	for i, auth := range []map[string]any{{"scheme": "password"}, {"scheme": "guest", "user_id": 5}} {
		c, _ := dialRaw(t, httpServer)
		c.write(t, map[string]any{"method": "auth", "id": "auth", "params": auth})
		c.write(t, map[string]any{"method": "activity", "params": map[string]any{"room_id": "general", "typing": 3}})
		c.write(t, map[string]any{"method": "room_list", "id": "list", "params": map[string]any{"filter": "joined"}})
		c.write(t, map[string]any{"method": "history", "id": "history", "params": map[string]any{}})
		failed := c.read(t)
		if failed["id"] != "auth" || failed["error"] == nil {
			t.Fatalf("auth %d: %#v", i, failed)
		}
		for _, id := range []string{"list", "history"} {
			if denied := c.read(t); denied["id"] != id || denied["error"].(map[string]any)["code"] != float64(CodeDenied) {
				t.Fatalf("auth %d: %s behind a failed auth: %#v", i, id, denied)
			}
		}
	}
}

func TestMessageSnapshotsReplaceEditableState(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	owner := dialTestClient(t, httpServer)
	observer := dialTestClient(t, httpServer)
	expectMembership(t, owner, "general", observer.userID, true)
	owner.result(t, "me", "name", map[string]any{"name": "Alice"})
	if renamed := observer.notification(t, "user"); !reflect.DeepEqual(renamed, map[string]any{"new": map[string]any{"user_id": "guest_1", "name": "Alice"}}) {
		t.Fatalf("rename notification: %#v", renamed)
	}
	ext := map[string]any{"irc": map[string]any{"nick": "ada_"}}
	id, creation := save(t, owner, "create", map[string]any{
		"from":    map[string]any{"user_id": "forged"},
		"log_id":  "123",
		"body":    map[string]any{"text": "hello", "format": "plain", "embeds": []any{map[string]any{"kind": "ext:file"}}},
		"ext":     ext,
		"custom":  true,
		"deleted": false,
	})
	if first := observer.notification(t, "message"); !reflect.DeepEqual(first, creation) {
		t.Fatalf("observer snapshot %#v differs from %#v", first, creation)
	}
	wantKeys := []string{"body", "ext", "from", "log_id", "message_id", "room_id"}
	if creation["log_id"] != id || !reflect.DeepEqual(slices.Sorted(maps.Keys(creation)), wantKeys) {
		t.Fatalf("creation snapshot: %#v", creation)
	}
	from := creation["from"].(map[string]any)
	if from["user_id"] != "guest_1" || from["name"] != "Alice" || !reflect.DeepEqual(creation["ext"], ext) {
		t.Fatalf("creation fields: %#v", creation)
	}

	owner.result(t, "me", "rename", map[string]any{"name": "Later"})
	observer.notification(t, "user")
	stable, edit := save(t, owner, "edit", map[string]any{"message_id": id, "body": map[string]any{"text": "edited"}, "from": nil})
	observer.notification(t, "message")
	if stable != id || parseID(t, edit["log_id"]) <= parseID(t, id) {
		t.Fatalf("edit snapshot: %#v", edit)
	}
	// A save replaces every client field but ext, which merges (§4.4): the
	// edit that leaves ext out keeps it.
	if !reflect.DeepEqual(edit["ext"], ext) || len(edit["body"].(map[string]any)) != 1 || edit["from"].(map[string]any)["name"] != "Alice" {
		t.Fatalf("replacement merged editable fields, lost ext, or changed author: %#v", edit)
	}

	// A tombstone carries neither body nor ext (§4.4).
	_, deleted := save(t, owner, "delete", map[string]any{"message_id": id, "deleted": true, "body": "discard even invalid body", "ext": map[string]any{"irc": map[string]any{"nick": "x"}}})
	observer.notification(t, "message")
	_, hasBody := deleted["body"]
	_, hasExt := deleted["ext"]
	if hasBody || hasExt || deleted["deleted"] != true {
		t.Fatalf("tombstone: %#v", deleted)
	}

	page := historyPage(t, owner, "general", map[string]any{"after": "0"})
	entries := records(t, page, "messages")
	if len(entries) != 3 {
		t.Fatalf("history: %#v", page)
	}
	// Deletion redacts earlier snapshots into tombstones at their log_ids.
	redacted := func(snapshot map[string]any) map[string]any {
		value := maps.Clone(snapshot)
		delete(value, "body")
		delete(value, "ext")
		value["deleted"] = true
		return value
	}
	for i, expected := range []map[string]any{redacted(creation), redacted(edit), deleted} {
		if !reflect.DeepEqual(entries[i], any(expected)) {
			t.Fatalf("history entry %d = %#v, want %#v", i, entries[i], expected)
		}
	}
	observer.expectError(t, "message", "forged", map[string]any{"room_id": "general", "message_id": id, "body": map[string]any{"text": "forged"}}, CodeDenied)
}

func TestRepliesMayCrossRooms(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	c := dialTestClient(t, httpServer)
	body := map[string]any{"text": "hello"}
	root, _ := save(t, c, "root", map[string]any{"body": body})
	ops, _ := saveRoom(t, c, "ops", map[string]any{"title": "Ops"})

	reply, created := save(t, c, "reply", map[string]any{"room_id": ops, "body": body, "reply_to": map[string]any{"message_id": root}})
	if !reflect.DeepEqual(created["reply_to"], map[string]any{"message_id": root}) {
		t.Fatalf("cross-room reply_to: %#v", created)
	}
	// A client may pass back a snapshot; only its message_id is used.
	_, echoed := save(t, c, "reply-snapshot", map[string]any{"body": body, "reply_to": map[string]any{"message_id": reply, "room_id": ops, "body": body}})
	if !reflect.DeepEqual(echoed["reply_to"], map[string]any{"message_id": reply}) {
		t.Fatalf("reply_to not bare: %#v", echoed)
	}

	before := historyPage(t, c, "general", map[string]any{})
	for i, params := range []map[string]any{
		{"reply_to": nil}, {"reply_to": 123}, {"reply_to": root}, {"reply_to": map[string]any{}},
		{"reply_to": map[string]any{"message_id": ""}}, {"reply_to": map[string]any{"message_id": "0"}},
		{"reply_to": map[string]any{"message_id": "bad"}}, {"reply_to": map[string]any{"message_id": "999"}},
		{"message_id": root, "reply_to": map[string]any{"message_id": root}},
		{"reply_to": map[string]any{"message_id": root}, "room_id": "missing-room"},
	} {
		if _, ok := params["room_id"]; !ok {
			params["room_id"] = "general"
		}
		params["body"] = body
		c.expectError(t, "message", fmt.Sprint("bad-reply-", i), params, CodeInvalidParams)
	}
	after := historyPage(t, c, "general", map[string]any{})
	if before["last_log_id"] != after["last_log_id"] {
		t.Fatal("rejected reply changed history")
	}

	// Replies to tombstones remain valid, and omitting reply_to on a save removes it.
	_, _ = save(t, c, "delete-root", map[string]any{"message_id": root, "deleted": true})
	_, _ = save(t, c, "reply-to-tombstone", map[string]any{"body": body, "reply_to": map[string]any{"message_id": root}})
	_, removed := save(t, c, "remove-reply", map[string]any{"message_id": reply, "room_id": ops, "body": body})
	if _, present := removed["reply_to"]; present {
		t.Fatal("omitted reply_to was retained")
	}
}

func TestRoomSetCreatesAndEditsRoomsAndThreads(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	clients := dialGroup(t, httpServer, 2)
	c, observer := clients[0], clients[1]
	description := "Deploy status\n*second* line"

	// A new thread joins its creator, logging the creator's membership; the
	// parent's other members learn of it as updated, without joining. A
	// thread without a title gets one from its description.
	thread, record := saveRoom(t, c, "thread", map[string]any{"parent_room_id": "general", "description": description})
	if observed := roomUpdated(t, observer, "updated"); !reflect.DeepEqual(observed, record) {
		t.Fatalf("observer room %#v differs from %#v", observed, record)
	}
	want := map[string]any{
		"room_id": thread, "log_id": thread, "parent_room_id": "general", "title": "Deploy status",
		"description": description, "latest_log_id": record["latest_log_id"], "history_log_id": thread,
	}
	if !reflect.DeepEqual(record, want) {
		t.Fatalf("thread record = %#v, want %#v", record, want)
	}
	// The observer has not joined the thread, so no room_update for its nested
	// thread reaches them.
	_, untitled := saveRoom(t, c, "untitled", map[string]any{"parent_room_id": thread})
	if untitled["title"] != "Thread" || untitled["parent_room_id"] != thread {
		t.Fatalf("nested untitled thread: %#v", untitled)
	}
	observer.expectQuiet(t)

	// Edits merge into the client fields, parent_room_id fixed, and reach the
	// room's members and, for a thread, the parent's.
	ext := map[string]any{"app": map[string]any{"pinned": true}}
	sameID, updated := saveRoom(t, c, "update", map[string]any{"room_id": thread, "parent_room_id": "ignored", "title": "Renamed", "ext": ext})
	if observed := roomUpdated(t, observer, "updated"); !reflect.DeepEqual(observed, updated) {
		t.Fatalf("observer update %#v differs from %#v", observed, updated)
	}
	if sameID != thread || updated["parent_room_id"] != "general" || updated["title"] != "Renamed" || !reflect.DeepEqual(updated["ext"], ext) {
		t.Fatalf("thread update: %#v", updated)
	}
	if updated["description"] != description || updated["history_log_id"] != thread || updated["latest_log_id"] != updated["log_id"] {
		t.Fatalf("thread update fields: %#v", updated)
	}
	// A new top-level room joins only its creator.
	top, topRecord := saveRoom(t, observer, "top", map[string]any{"title": "Ops"})
	c.expectQuiet(t)
	if _, isThread := topRecord["parent_room_id"]; isThread || topRecord["title"] != "Ops" {
		t.Fatalf("top-level room: %#v", topRecord)
	}
	// An omitted field keeps its value, and "" clears it (§4.2.4).
	_, kept := saveRoom(t, observer, "keep", map[string]any{"room_id": top})
	if kept["title"] != "Ops" {
		t.Fatalf("omitted title was not kept on a top-level room: %#v", kept)
	}
	_, cleared := saveRoom(t, observer, "clear", map[string]any{"room_id": top, "title": ""})
	if _, present := cleared["title"]; present {
		t.Fatalf("an empty title was retained on a top-level room: %#v", cleared)
	}
	// An editor who has not joined the room still receives the update.
	_, renamed := saveRoom(t, c, "rename-top", map[string]any{"room_id": top, "title": "Ops 2"})
	if observed := roomUpdated(t, observer, "updated"); !reflect.DeepEqual(observed, renamed) {
		t.Fatalf("member's update %#v differs from %#v", observed, renamed)
	}

	// Room records and memberships are part of the room's own log.
	page := historyPage(t, c, thread, map[string]any{})
	if got := logIDs(t, page, "rooms"); !reflect.DeepEqual(got, []string{thread, updated["log_id"].(string)}) {
		t.Fatalf("thread room records: %#v", page)
	}
	if got := logIDs(t, page, "memberships"); !reflect.DeepEqual(got, []string{record["latest_log_id"].(string)}) {
		t.Fatalf("thread memberships: %#v", page)
	}
	if _, has := page["messages"]; has || page["history_log_id"] != thread || page["latest_log_id"] != updated["log_id"] {
		t.Fatalf("thread history: %#v", page)
	}
	general := historyPage(t, c, "general", map[string]any{})
	if len(records(t, general, "rooms")) != 1 || len(records(t, general, "memberships")) != 2 {
		t.Fatalf("thread records leaked into the parent log: %#v", general)
	}

	for i, params := range []map[string]any{
		{"room_id": "missing", "title": "x"},
		{"room_id": nil},
		{"parent_room_id": "missing"},
		{"parent_room_id": ""},
		{"parent_room_id": 12},
		{"title": 12},
		{"title": nil},
		{"description": 12},
		{"description": nil},
		{"ext": []any{}},
		{"ext": nil},
	} {
		c.expectError(t, "room_set", fmt.Sprint("bad-room-", i), params, CodeInvalidParams)
	}
	// A value rejected for its size is too_large (§1.1).
	c.expectError(t, "room_set", "long-description", map[string]any{"description": strings.Repeat("x", maxDescriptionBytes+1)}, CodeTooLarge)
	c.expectQuiet(t)
	observer.expectQuiet(t)

	// A description is set with room_set like any client field, such as by a
	// bot keeping a thread's summary current, and listed rooms carry it.
	summary := "Root cause: **expired cert**."
	_, described := saveRoom(t, c, "describe", map[string]any{"room_id": thread, "title": "Renamed", "description": summary})
	if observed := roomUpdated(t, observer, "updated"); !reflect.DeepEqual(observed, described) || described["description"] != summary {
		t.Fatalf("description update %#v, observed %#v", described, observed)
	}
	listed := listRooms(t, observer, map[string]any{"room_id": thread})
	if _, has := listed["joined"]; !has || len(listed["joined"].([]any)) != 0 {
		t.Fatalf("observer has not joined the thread: %#v", listed)
	}
	if entry := listed["not_joined"].([]any)[0].(map[string]any); entry["description"] != summary || entry["title"] != "Renamed" {
		t.Fatalf("listed room: %#v", entry)
	}
}

// A thread's description is independent of any message: deleting the
// message a thread was started from changes none of its room records.
func TestDeletingAThreadsFirstMessageKeepsItsRecord(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	clients := dialGroup(t, httpServer, 2)
	a, b := clients[0], clients[1]
	id, _ := save(t, a, "root", map[string]any{"body": map[string]any{"text": "Secret line\nmore"}})
	b.notification(t, "message")
	thread, record := saveRoom(t, a, "thread", map[string]any{"parent_room_id": "general", "description": "Why the deploy failed"})
	roomUpdated(t, b, "updated")
	if record["title"] != "Why the deploy failed" {
		t.Fatalf("derived title: %#v", record)
	}
	before, _ := a.request(t, "message", "delete", map[string]any{"room_id": "general", "message_id": id, "deleted": true})
	if got := methods(before); !reflect.DeepEqual(got, []string{"message"}) {
		t.Fatalf("frames before the delete result: %v", got)
	}
	b.notification(t, "message")
	rooms := records(t, historyPage(t, b, thread, map[string]any{}), "rooms")
	if len(rooms) != 1 || rooms[0].(map[string]any)["description"] != "Why the deploy failed" {
		t.Fatalf("thread room records: %#v", rooms)
	}
}

func TestMoveAppearsInBothRoomsAndCarriesReactions(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	clients := dialGroup(t, httpServer, 2)
	author, reactor := clients[0], clients[1]
	body := map[string]any{"text": "move me"}
	id, created := save(t, author, "create", map[string]any{"body": body})
	reactor.notification(t, "message")
	thread, _ := saveRoom(t, author, "thread", map[string]any{"parent_room_id": "general", "description": "move me"})
	roomUpdated(t, reactor, "updated")
	joinRoom(t, reactor, thread)
	expectMembership(t, author, thread, reactor.userID, true)
	first := react(t, author, "react-a", id, "👍")
	reactor.notification(t, "reactions")
	react(t, reactor, "react-b", id, "🎉", "👍")
	author.notification(t, "reactions")
	react(t, reactor, "react-b-clear", id)
	author.notification(t, "reactions")
	react(t, reactor, "react-b-again", id, "🚀")
	author.notification(t, "reactions")

	reactor.expectError(t, "message", "not-owner", map[string]any{"message_id": id, "room_id": thread, "body": body}, CodeDenied)
	author.expectError(t, "message", "missing-room", map[string]any{"message_id": id, "room_id": "missing", "body": body}, CodeInvalidParams)

	// The move snapshot and the reactions record it carries both precede the
	// result (§1).
	before, result := author.request(t, "message", "move", map[string]any{"message_id": id, "room_id": thread, "body": body})
	if !reflect.DeepEqual(methods(before), []string{"message", "reactions"}) || result["message_id"] != id {
		t.Fatalf("move frames: %#v then %#v", before, result)
	}
	moved := notificationParams(t, before[0], "message")
	carried := notificationParams(t, before[1], "reactions")
	// The move snapshot names the room holding its previous snapshot.
	if moved["room_id"] != thread || moved["prev_log_id"] != id || moved["prev_room_id"] != "general" {
		t.Fatalf("move snapshot: %#v", moved)
	}
	if observed := reactor.notification(t, "message"); !reflect.DeepEqual(observed, moved) {
		t.Fatalf("move broadcast differs: %#v", observed)
	}
	if observed := reactor.notification(t, "reactions"); !reflect.DeepEqual(observed, carried) {
		t.Fatalf("carried reactions broadcast differs: %#v", observed)
	}
	if carried["room_id"] != thread || carried["message_id"] != id || parseID(t, carried["log_id"]) <= parseID(t, moved["log_id"]) {
		t.Fatalf("carried reactions record: %#v", carried)
	}
	wantSets := []any{
		map[string]any{"from": map[string]any{"user_id": "guest_1"}, "emojis": []any{"👍"}},
		map[string]any{"from": map[string]any{"user_id": "guest_2"}, "emojis": []any{"🚀"}},
	}
	if !reflect.DeepEqual(carried["reactions"], wantSets) {
		t.Fatalf("carried sets = %#v, want %#v", carried["reactions"], wantSets)
	}

	general := historyPage(t, author, "general", map[string]any{})
	if got := logIDs(t, general, "messages"); !reflect.DeepEqual(got, []string{id, moved["log_id"].(string)}) {
		t.Fatalf("source history entries: %#v", got)
	}
	if got := logIDs(t, general, "reactions"); len(got) != 4 || got[0] != first["log_id"] {
		t.Fatalf("source history keeps earlier reaction records: %#v", got)
	}
	if general["latest_log_id"] != moved["log_id"] {
		t.Fatalf("source latest_log_id: %#v", general)
	}
	threadPage := historyPage(t, author, thread, map[string]any{})
	if got := logIDs(t, threadPage, "messages"); !reflect.DeepEqual(got, []string{moved["log_id"].(string)}) {
		t.Fatalf("destination history entries: %#v", got)
	}
	if got := logIDs(t, threadPage, "reactions"); !reflect.DeepEqual(got, []string{carried["log_id"].(string)}) {
		t.Fatalf("destination history reactions: %#v", got)
	}
	if threadPage["latest_log_id"] != carried["log_id"] || threadPage["history_log_id"] != thread {
		t.Fatalf("destination bounds: %#v", threadPage)
	}
	if historical := general["messages"].([]any)[0]; !reflect.DeepEqual(historical, any(created)) {
		t.Fatalf("earlier snapshot changed: %#v", historical)
	}

	// Later reactions are logged in the message's current room; edits in place
	// stay in one room.
	later := react(t, author, "react-later", id, "✅")
	if later["room_id"] != thread {
		t.Fatalf("reaction after move: %#v", later)
	}
	_, edited := save(t, author, "edit-in-thread", map[string]any{"message_id": id, "room_id": thread, "body": map[string]any{"text": "edited"}})
	if _, has := edited["prev_room_id"]; has || edited["prev_log_id"] != moved["log_id"] {
		t.Fatalf("edit after a move: %#v", edited)
	}
	if after := historyPage(t, author, "general", map[string]any{}); after["latest_log_id"] != moved["log_id"] {
		t.Fatalf("in-place edit leaked into source room: %#v (edit %v)", after, edited["log_id"])
	}

	// A move without reactions logs no reactions record.
	plain, _ := save(t, author, "plain", map[string]any{"body": body})
	_, _ = save(t, author, "plain-move", map[string]any{"message_id": plain, "room_id": thread, "body": body})
	author.expectQuiet(t)
}

// The reactions record a move logs lists the sets in the order their
// users began them, so that a client reading only the destination sees
// the emoji in about the order they first appeared (§4.7); and a second
// move keeps it.
func TestMoveKeepsReactionOrder(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	clients := dialGroup(t, httpServer, 2)
	author, reactor := clients[0], clients[1]
	body := map[string]any{"text": "move me"}
	id, _ := save(t, author, "create", map[string]any{"body": body})
	reactor.notification(t, "message")
	thread, _ := saveRoom(t, author, "thread", map[string]any{"parent_room_id": "general", "description": "move me"})
	roomUpdated(t, reactor, "updated")
	joinRoom(t, reactor, thread)
	expectMembership(t, author, thread, reactor.userID, true)
	react(t, reactor, "react-b", id, "🎉")
	author.notification(t, "reactions")
	react(t, author, "react-a", id, "👍")
	reactor.notification(t, "reactions")
	react(t, reactor, "react-b-more", id, "🎉", "🚀")
	author.notification(t, "reactions")

	want := []any{
		map[string]any{"from": map[string]any{"user_id": reactor.userID}, "emojis": []any{"🎉", "🚀"}},
		map[string]any{"from": map[string]any{"user_id": author.userID}, "emojis": []any{"👍"}},
	}
	for i, room := range []string{thread, "general"} {
		before, _ := author.request(t, "message", fmt.Sprintf("move-%d", i), map[string]any{"message_id": id, "room_id": room, "body": body})
		reactor.notification(t, "message")
		reactor.notification(t, "reactions")
		if len(before) != 2 {
			t.Fatalf("move %d frames: %#v", i, before)
		}
		if carried := notificationParams(t, before[1], "reactions"); !reflect.DeepEqual(carried["reactions"], want) {
			t.Fatalf("move %d carried %#v, want %#v", i, carried["reactions"], want)
		}
	}
}

func TestReactions(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	c := dialTestClient(t, httpServer)
	id, _ := save(t, c, "create", map[string]any{"body": map[string]any{"text": "react to me"}})

	set := react(t, c, "set", id, "👍", "🎉", "👍")
	want := map[string]any{
		"log_id": set["log_id"], "message_id": id, "room_id": "general",
		"reactions": []any{map[string]any{"from": map[string]any{"user_id": "guest_1"}, "emojis": []any{"👍", "🎉"}}},
	}
	if !reflect.DeepEqual(set, want) {
		t.Fatalf("reactions broadcast = %#v, want %#v", set, want)
	}
	// An unchanged set, in any order, logs nothing.
	if result := c.result(t, "reactions", "same", map[string]any{"message_id": id, "emojis": []any{"🎉", "👍"}}); len(result) != 0 {
		t.Fatalf("unchanged result: %#v", result)
	}
	c.expectQuiet(t)
	// Request deduplication returns the original result without rebroadcasting.
	c.result(t, "reactions", "set", map[string]any{"message_id": id, "emojis": []any{"👍", "🎉", "👍"}})
	c.expectQuiet(t)
	c.expectError(t, "reactions", "set", map[string]any{"message_id": id, "emojis": []any{"👎"}}, CodeInvalidParams)

	cleared := react(t, c, "clear", id)
	if sets := cleared["reactions"].([]any); len(sets) != 1 || len(sets[0].(map[string]any)["emojis"].([]any)) != 0 {
		t.Fatalf("clear broadcast: %#v", cleared)
	}
	c.result(t, "reactions", "clear-again", map[string]any{"message_id": id, "emojis": []any{}})
	c.expectQuiet(t)

	tooMany := make([]any, messages.MaxDistinctEmoji+1)
	for i := range tooMany {
		tooMany[i] = strconv.Itoa(i)
	}
	for i, params := range []map[string]any{
		{"message_id": "999", "emojis": []any{"👍"}},
		{"message_id": id},
		{"message_id": id, "emojis": nil},
		{"message_id": id, "emojis": "👍"},
		{"message_id": id, "emojis": []any{12}},
		{"message_id": id, "emojis": []any{""}},
		{"emojis": []any{"👍"}},
	} {
		c.expectError(t, "reactions", fmt.Sprint("bad-", i), params, CodeInvalidParams)
	}
	// A count limit the server sets is denied, and an emoji over its size is
	// too_large (§1.1).
	c.expectError(t, "reactions", "too-many", map[string]any{"message_id": id, "emojis": tooMany}, CodeDenied)
	c.expectError(t, "reactions", "too-long", map[string]any{"message_id": id, "emojis": []any{strings.Repeat("x", messages.MaxEmojiBytes+1)}}, CodeTooLarge)
	c.expectQuiet(t)

	page := historyPage(t, c, "general", map[string]any{})
	if got := logIDs(t, page, "reactions"); !reflect.DeepEqual(got, []string{set["log_id"].(string), cleared["log_id"].(string)}) {
		t.Fatalf("history reactions: %#v", page)
	}
}

func TestHistoryPaginatesAcrossRecordKinds(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	c := dialTestClient(t, httpServer)
	listed := listRooms(t, c, map[string]any{"filter": "joined"})["joined"].([]any)[0].(map[string]any)
	generalID, joinID := listed["log_id"].(string), listed["latest_log_id"].(string)
	id, message := save(t, c, "m1", map[string]any{"body": map[string]any{"text": "one"}})
	reaction := react(t, c, "x1", id, "👍")
	_, updated := saveRoom(t, c, "r1", map[string]any{"room_id": "general", "title": "Lobby"})
	_, second := save(t, c, "m2", map[string]any{"body": map[string]any{"text": "two"}})
	all := []string{generalID, joinID, message["log_id"].(string), reaction["log_id"].(string), updated["log_id"].(string), second["log_id"].(string)}

	full := historyPage(t, c, "general", map[string]any{})
	if full["first_log_id"] != all[0] || full["last_log_id"] != all[5] || full["more"] != false {
		t.Fatalf("full page: %#v", full)
	}
	if full["history_log_id"] != generalID || full["latest_log_id"] != all[5] {
		t.Fatalf("full page bounds: %#v", full)
	}
	if !reflect.DeepEqual(logIDs(t, full, "rooms"), []string{all[0], all[4]}) ||
		!reflect.DeepEqual(logIDs(t, full, "memberships"), []string{all[1]}) ||
		!reflect.DeepEqual(logIDs(t, full, "messages"), []string{all[2], all[5]}) ||
		!reflect.DeepEqual(logIDs(t, full, "reactions"), []string{all[3]}) {
		t.Fatalf("partitioned page: %#v", full)
	}
	if lobby := full["rooms"].([]any)[1].(map[string]any); lobby["title"] != "Lobby" || lobby["latest_log_id"] != nil {
		t.Fatalf("logged room record carries delivery fields: %#v", lobby)
	}
	// Records keep the user objects they were logged with; without room_id,
	// history pages the log of the rooms the user joined, here only general.
	c.result(t, "me", "rename", map[string]any{"name": "Ada"})
	defaulted := c.result(t, "history", "default", map[string]any{})
	if defaulted["last_log_id"] != all[5] {
		t.Fatalf("default room page: %#v", defaulted)
	}
	if from := defaulted["messages"].([]any)[0].(map[string]any)["from"]; !reflect.DeepEqual(from, map[string]any{"user_id": "guest_1"}) {
		t.Fatalf("logged from changed: %#v", from)
	}

	// Forward paging over every record kind, continuing from last_log_id + 1.
	collected := make([]string, 0)
	after := "0"
	for pages := 0; ; pages++ {
		page := historyPage(t, c, "general", map[string]any{"after": after, "limit": 2})
		var ids []string
		for _, key := range []string{"rooms", "memberships", "messages", "reactions"} {
			ids = append(ids, logIDs(t, page, key)...)
		}
		if len(ids) == 0 || len(ids) > 2 || page["latest_log_id"] != all[5] {
			t.Fatalf("forward page: %#v", page)
		}
		collected = append(collected, ids...)
		if page["more"] == false {
			if pages != 2 || page["last_log_id"] != all[5] {
				t.Fatalf("final forward page: %#v", page)
			}
			break
		}
		after = strconv.FormatInt(parseID(t, page["last_log_id"])+1, 10)
	}
	if slices.Sort(collected); !reflect.DeepEqual(collected, all) {
		t.Fatalf("forward paging collected %v, want %v", collected, all)
	}

	// Backward paging selects the newest matches first.
	page := historyPage(t, c, "general", map[string]any{"limit": 2})
	if page["first_log_id"] != all[4] || page["last_log_id"] != all[5] || page["more"] != true {
		t.Fatalf("newest page: %#v", page)
	}
	page = historyPage(t, c, "general", map[string]any{"before": strconv.FormatInt(parseID(t, page["first_log_id"])-1, 10), "limit": 2})
	if page["first_log_id"] != all[2] || page["last_log_id"] != all[3] || page["more"] != true {
		t.Fatalf("backward continuation: %#v", page)
	}
	// Inclusive bounds on both sides.
	page = historyPage(t, c, "general", map[string]any{"after": all[3], "before": all[4]})
	if page["first_log_id"] != all[3] || page["last_log_id"] != all[4] || page["more"] != false {
		t.Fatalf("inclusive window: %#v", page)
	}
	// Empty arrays are omitted.
	page = historyPage(t, c, "general", map[string]any{"after": all[2], "before": all[2]})
	if !reflect.DeepEqual(slices.Sorted(maps.Keys(page)), []string{"first_log_id", "history_log_id", "last_log_id", "latest_log_id", "messages", "more"}) {
		t.Fatalf("one-message page: %#v", page)
	}
	// An empty window has no arrays and neither bound, but keeps the room's
	// latest_log_id and history_log_id.
	empty := historyPage(t, c, "general", map[string]any{"after": strconv.FormatInt(parseID(t, all[5])+1, 10)})
	want := map[string]any{"more": false, "latest_log_id": all[5], "history_log_id": generalID}
	if !reflect.DeepEqual(empty, want) {
		t.Fatalf("empty page = %#v, want %#v", empty, want)
	}
	// Invalid parameters are rejected.
	for i, params := range []map[string]any{
		{"room_id": "missing"}, {"room_id": "general", "limit": 0}, {"room_id": "general", "after": 5},
		{"room_id": "general", "before": "-1"},
	} {
		c.expectError(t, "history", fmt.Sprint("bad-", i), params, CodeInvalidParams)
	}
}

// A window bounded to one log_id returns exactly that record, so a client
// walks prev_log_id back through a message's edits. A move snapshot names
// the source room in prev_room_id, whose log holds the earlier snapshots.
func TestHistorySingleRecordWalksPrevLogID(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	c := dialTestClient(t, httpServer)
	id, created := save(t, c, "create", map[string]any{"body": map[string]any{"text": "one"}})
	_, edited := save(t, c, "edit", map[string]any{"message_id": id, "body": map[string]any{"text": "two"}})
	save(t, c, "other", map[string]any{"body": map[string]any{"text": "unrelated"}})
	thread, _ := saveRoom(t, c, "thread", map[string]any{"parent_room_id": "general", "title": "Moved"})
	_, moved := save(t, c, "move", map[string]any{"message_id": id, "room_id": thread, "body": map[string]any{"text": "three"}})
	_, latest := save(t, c, "edit-again", map[string]any{"message_id": id, "room_id": thread, "body": map[string]any{"text": "four"}})

	var walked []any
	var rooms []string
	for record := latest; ; {
		walked = append(walked, record)
		prev, ok := record["prev_log_id"].(string)
		if !ok {
			break
		}
		room := record["room_id"].(string)
		if previous, ok := record["prev_room_id"].(string); ok {
			room = previous
		}
		rooms = append(rooms, room)
		page := historyPage(t, c, room, map[string]any{"after": prev, "before": prev})
		entries := records(t, page, "messages")
		if len(entries) != 1 || page["first_log_id"] != prev || page["last_log_id"] != prev || page["more"] != false {
			t.Fatalf("single-record page for %s in %s: %#v", prev, room, page)
		}
		record = entries[0].(map[string]any)
	}
	if !reflect.DeepEqual(walked, []any{latest, moved, edited, created}) || !reflect.DeepEqual(rooms, []string{thread, "general", "general"}) {
		t.Fatalf("walked %#v through %v", walked, rooms)
	}
	// The destination's log does not hold the earlier snapshots.
	if page := historyPage(t, c, thread, map[string]any{"after": edited["log_id"], "before": edited["log_id"]}); page["messages"] != nil || page["first_log_id"] != nil {
		t.Fatalf("earlier snapshot in the destination: %#v", page)
	}
}

func TestInvalidSavesLeaveStateUnchanged(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	c := dialTestClient(t, httpServer)
	id, _ := save(t, c, "create", map[string]any{"body": map[string]any{"text": "hello"}})
	for i, params := range []map[string]any{
		{"body": map[string]any{}, "deleted": true},
		{"message_id": "999", "body": map[string]any{}},
		{"message_id": nil, "body": map[string]any{}},
		{"message_id": id},
		{"message_id": id, "body": nil},
		{"message_id": id, "body": map[string]any{"text": nil}},
		{"message_id": id, "body": map[string]any{"format": "html"}},
		{"message_id": id, "body": map[string]any{"embeds": nil}},
		{"message_id": id, "body": map[string]any{}, "ext": nil},
		{"message_id": id, "body": map[string]any{}, "ext": "text"},
		{"body": map[string]any{}, "deleted": nil},
		{"body": map[string]any{}, "room_id": nil},
		{"body": map[string]any{}, "room_id": "missing"},
		{"body": map[string]any{"text": "x", "mentions": "guest_1"}},
		{"body": map[string]any{"text": "x", "mentions": []any{7}}},
		{"body": map[string]any{"text": "x", "mentions": []any{""}}},
		// A user_id has no whitespace or control characters (§2.4).
		{"body": map[string]any{"text": "x", "mentions": []any{"guest 1"}}},
		{"body": map[string]any{"text": "x", "mentions": []any{"guest_1\n"}}},
	} {
		if _, ok := params["room_id"]; !ok {
			params["room_id"] = "general"
		}
		c.expectError(t, "message", fmt.Sprint("bad-", i), params, CodeInvalidParams)
	}
	c.expectQuiet(t)
	page := historyPage(t, c, "general", map[string]any{})
	if len(records(t, page, "messages")) != 1 || page["latest_log_id"] != id {
		t.Fatalf("invalid operations appended history: %#v", page)
	}
}

// A message without room_id goes to the default room; a new message with no
// text and no embeds is invalid_params, and neither logged nor broadcast.
func TestDefaultRoomAndEmptyMessages(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	c := dialTestClient(t, httpServer)
	before, result := c.request(t, "message", "default", map[string]any{"body": map[string]any{"text": "hi"}})
	if snapshot := notificationParams(t, before[0], "message"); len(before) != 1 || snapshot["room_id"] != "general" || snapshot["message_id"] != result["message_id"] {
		t.Fatalf("default room snapshot: %#v", snapshot)
	}
	for i, body := range []map[string]any{{}, {"text": ""}, {"text": "", "embeds": []any{}, "mentions": []any{"guest_1"}}} {
		c.expectError(t, "message", fmt.Sprint("empty-", i), map[string]any{"body": body}, CodeInvalidParams)
	}
	c.expectQuiet(t)
	if page := historyPage(t, c, "general", map[string]any{}); len(records(t, page, "messages")) != 1 {
		t.Fatalf("empty messages were logged: %#v", page)
	}
	// An empty edit is an ordinary save.
	_, edited := save(t, c, "edit", map[string]any{"message_id": result["message_id"], "body": map[string]any{}})
	if !reflect.DeepEqual(edited["body"], map[string]any{}) {
		t.Fatalf("empty edit: %#v", edited)
	}
}

func TestRequestDeduplication(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	c := dialTestClient(t, httpServer)
	thread, _ := saveRoom(t, c, "thread", map[string]any{"parent_room_id": "general", "title": "Deploy"})
	c.write(t, map[string]any{"method": "room_set", "id": "thread", "params": map[string]any{"title": "Deploy", "parent_room_id": "general"}})
	if c.read(t)["result"].(map[string]any)["room_id"] != thread {
		t.Fatal("room retry minted another ID")
	}
	c.expectQuiet(t)

	id, _ := save(t, c, "create", map[string]any{"body": map[string]any{"text": "initial"}})
	params := map[string]any{"room_id": thread, "message_id": id, "body": map[string]any{"text": "edited"}}
	_, move := save(t, c, "edit", params)
	if resultID := c.result(t, "message", "edit", params)["message_id"]; resultID != id {
		t.Fatal("replacement retry changed message ID")
	}
	c.expectQuiet(t)
	params["body"] = map[string]any{"text": "conflicting retry"}
	c.expectError(t, "message", "edit", params, CodeInvalidParams)
	c.expectError(t, "history", "edit", map[string]any{"room_id": thread}, CodeInvalidParams)
	page := historyPage(t, c, thread, map[string]any{})
	if len(records(t, page, "messages")) != 1 || page["last_log_id"] != move["log_id"] {
		t.Fatalf("retry appended log entries: %#v", page)
	}

	// A duplicate is not run again, and its result reflects the current
	// state (§1.2): a retried rename answers with the name set since.
	c.result(t, "me", "rename", map[string]any{"name": "First"})
	c.result(t, "me", "rename-again", map[string]any{"name": "Second"})
	if you := c.result(t, "me", "rename", map[string]any{"name": "First"})["you"].(map[string]any); you["name"] != "Second" {
		t.Fatalf("retried me: %#v", you)
	}
	c.expectQuiet(t)

	// Reads are not kept: a finished history runs again under the same ID.
	first := c.result(t, "history", "read", map[string]any{"room_id": thread})
	save(t, c, "post", map[string]any{"room_id": thread, "body": map[string]any{"text": "new"}})
	second := c.result(t, "history", "read", map[string]any{"room_id": thread})
	if len(logIDs(t, second, "messages")) != len(logIDs(t, first, "messages"))+1 {
		t.Fatalf("a finished read was answered from the cache: %#v", second)
	}
}

func TestHTTPEndpoints(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{"index.html": "app", ".env": "SECRET=1", "assets/app.js": "js"} {
		path := filepath.Join(dir, name)
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	config := DefaultConfig()
	config.StaticDir = dir
	_, httpServer := newTestServer(t, config)
	// The static directory serves files, but not dotfiles or listings.
	for path, want := range map[string]int{"/healthz": 200, "/": 200, "/assets/app.js": 200, "/.env": 404, "/assets/": 404} {
		if status, _, _ := httpDo(t, http.MethodGet, httpServer.URL+path, nil, ""); status != want {
			t.Errorf("GET %s: %d, want %d", path, status, want)
		}
	}

	// The HTTP request host is authorized by coder/websocket; with client
	// origins listed (here none), an origin outside the allowlist is rejected
	// during the WebSocket handshake.
	strict := config
	strict.ClientOrigins = nil
	_, httpServer = newTestServer(t, strict)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, _, err := websocket.Dial(ctx, wsURL(httpServer), &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {"https://untrusted.example"}}}); err == nil {
		t.Fatal("untrusted origin unexpectedly connected")
	}
}

// Without a frontend, a browser that opens the root, or the WebSocket
// address, goes to the client page with this server's WebSocket URL; other
// paths, and the root without ClientURL, are not found.
func TestRootRedirectsToClient(t *testing.T) {
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	_, httpServer := newTestServer(t, DefaultConfig())
	status, header, _ := httpDoWith(t, noRedirect, http.MethodGet, httpServer.URL+"/", nil, "")
	if want := "https://link.apron.chat/#server=" + wsURL(httpServer); status != http.StatusFound || header.Get("Location") != want {
		t.Errorf("GET /: %d to %q, want 302 to %q", status, header.Get("Location"), want)
	}
	if header.Get("Cache-Control") != "no-store" {
		t.Errorf("GET /: Cache-Control %q, want no-store", header.Get("Cache-Control"))
	}
	for method, path := range map[string]string{http.MethodGet: "/missing", http.MethodPost: "/"} {
		if status, _, _ := httpDoWith(t, noRedirect, method, httpServer.URL+path, nil, ""); status != http.StatusNotFound {
			t.Errorf("%s %s: %d, want 404", method, path, status)
		}
	}
	// So does one that opens the WebSocket address itself.
	status, header, _ = httpDoWith(t, noRedirect, http.MethodGet, httpServer.URL+"/ws", nil, "")
	if want := "https://link.apron.chat/#server=" + wsURL(httpServer); status != http.StatusFound || header.Get("Location") != want {
		t.Errorf("GET /ws: %d to %q, want 302 to %q", status, header.Get("Location"), want)
	}

	config := DefaultConfig()
	config.PublicURL = "https://chat.example/app"
	config.ClientURL = "https://client.example/open#ignored"
	_, httpServer = newTestServer(t, config)
	if _, header, _ := httpDoWith(t, noRedirect, http.MethodGet, httpServer.URL+"/", nil, ""); header.Get("Location") != "https://client.example/open#server=wss://chat.example/app/ws" {
		t.Errorf("GET / with PublicURL: Location %q", header.Get("Location"))
	}

	config = DefaultConfig()
	config.ClientURL = ""
	_, httpServer = newTestServer(t, config)
	if status, _, _ := httpDoWith(t, noRedirect, http.MethodGet, httpServer.URL+"/", nil, ""); status != http.StatusNotFound {
		t.Errorf("GET / without ClientURL: %d, want 404", status)
	}
	if status, _, _ := httpDoWith(t, noRedirect, http.MethodGet, httpServer.URL+"/ws", nil, ""); status != http.StatusUpgradeRequired {
		t.Errorf("GET /ws without ClientURL: %d, want 426", status)
	}
}

// Web clients on any site may connect by default, beside the deployment's
// own origins; listing ClientOrigins allows only those, and none allows
// only OriginPatterns.
func TestClientOrigins(t *testing.T) {
	dial := func(t *testing.T, config Config, origin string) error {
		t.Helper()
		_, httpServer := newTestServer(t, config)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, wsURL(httpServer), &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {origin}}})
		if err == nil {
			conn.CloseNow()
		}
		return err
	}
	for _, origin := range []string{"https://web.apron.chat", "https://alt-client.example", "http://localhost:5173"} {
		if err := dial(t, DefaultConfig(), origin); err != nil {
			t.Errorf("%s by default: %v", origin, err)
		}
	}
	own := DefaultConfig()
	own.OriginPatterns = []string{"https://chat.example"}
	if err := dial(t, own, "https://alt-client.example"); err != nil {
		t.Errorf("another site beside OriginPatterns: %v", err)
	}
	strict := DefaultConfig()
	strict.OriginPatterns = []string{"https://chat.example"}
	strict.ClientOrigins = []string{"https://web.apron.chat"}
	if err := dial(t, strict, "https://web.apron.chat"); err != nil {
		t.Errorf("a listed client origin: %v", err)
	}
	if err := dial(t, strict, "https://evil.example"); err == nil {
		t.Error("an origin neither list names connected")
	}
	none := DefaultConfig()
	none.ClientOrigins = nil
	if err := dial(t, none, "https://web.apron.chat"); err == nil {
		t.Error("web.apron.chat connected without ClientOrigins")
	}
}

func TestActivityRelaysTypingWithInlineIdentity(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	c := dialTestClient(t, httpServer)
	thread, _ := saveRoom(t, c, "thread", map[string]any{"parent_room_id": "general"})
	c.write(t, map[string]any{"method": "activity", "params": map[string]any{"room_id": thread, "typing": 8, "from": map[string]any{"user_id": "forged"}}})
	params := c.notification(t, "activity")
	want := map[string]any{"room_id": thread, "from": map[string]any{"user_id": "guest_1"}, "typing": float64(8)}
	if !reflect.DeepEqual(params, want) {
		t.Fatalf("activity = %#v, want %#v", params, want)
	}
	c.write(t, map[string]any{"method": "activity", "params": map[string]any{"room_id": thread, "typing": 0}})
	if stop := c.notification(t, "activity"); stop["typing"] != float64(0) {
		t.Fatalf("stop: %#v", stop)
	}
	// Invalid activity changes nothing, and, as a notification, is not
	// answered even when sent with an id (§1).
	c.write(t, map[string]any{"method": "activity", "id": "missing", "params": map[string]any{"room_id": "missing", "typing": 8}})
	c.write(t, map[string]any{"method": "activity", "params": map[string]any{"room_id": thread, "typing": -1}})
	c.write(t, map[string]any{"method": "activity", "id": "typing", "params": map[string]any{"room_id": thread, "typing": 1}})
	if typing := c.notification(t, "activity"); typing["typing"] != float64(1) {
		t.Fatalf("typing sent with an id: %#v", typing)
	}
	c.expectQuiet(t)
}

// A notification is never answered, and neither is a request method sent
// without an id, which this server ignores (§1.1), whatever its params,
// before sign-in and after: nothing comes back and nothing changes. A
// notification-only method is not answered with an id either, while a
// ping is answered with pong (§1). An error not tied to a request has no
// id.
func TestFramesThatGetNoReply(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	c, _ := dialRaw(t, httpServer)
	raw := func(frame string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := c.ws.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
			t.Fatal(err)
		}
	}
	notificationOnly := func() {
		t.Helper()
		for _, frame := range []string{
			`{"method":"activity","id":"a1","params":[]}`,
			`{"method":"activity","id":7,"params":{"typing":-1}}`,
			`{"method":"activity","id":"a2","params":{"room_id":"missing","typing":3}}`,
			`{"method":"activity","id":"a3","params":{"read_message_id":5}}`,
		} {
			raw(frame)
		}
		c.expectQuiet(t)
		for _, frame := range []string{`{"method":"ping","id":5}`, `{"method":"ping","id":"p","params":[]}`} {
			raw(frame)
			if pong := c.read(t); !reflect.DeepEqual(pong, map[string]any{"method": "pong"}) {
				t.Fatalf("%s answered with %#v", frame, pong)
			}
		}
		c.expectQuiet(t)
	}
	notificationOnly()
	guestAuth(t, c)
	c.drain(t)
	notificationOnly()

	c.write(t, map[string]any{"method": "unknown_notification"})
	c.write(t, map[string]any{"method": "message", "params": []any{}})
	c.write(t, map[string]any{"method": "me", "params": map[string]any{"name": nil}})
	c.write(t, map[string]any{"method": "reactions", "params": map[string]any{"message_id": "999", "emojis": []any{}}})
	c.write(t, map[string]any{"method": "auth"})
	c.expectQuiet(t)
	// Errors not tied to a request omit id (§1.1); a request with an id
	// and bad params is answered with its id.
	for _, frame := range []string{`{`, `{"method":"room_list","id":5}`} {
		raw(frame)
		if failure := c.read(t); failure["id"] != nil || failure["error"] == nil ||
			(frame != `{` && failure["error"].(map[string]any)["code"] != float64(CodeInvalidRequest)) {
			t.Fatalf("%s: error frame = %#v, want an error without id", frame, failure)
		}
	}
	raw(`{"method":"room_list","id":"r1","params":[]}`)
	if reply := c.read(t); reply["id"] != "r1" || reply["error"].(map[string]any)["code"] != float64(CodeInvalidParams) {
		t.Fatalf("bad params on a request: %#v", reply)
	}

	// Request methods without an id change nothing that another member of
	// general would hear of.
	other := dialTestClient(t, httpServer)
	c.drain(t)
	for _, frame := range []map[string]any{
		{"method": "me", "params": map[string]any{"name": "Nobody"}},
		{"method": "message", "params": map[string]any{"room_id": "general", "body": map[string]any{"text": "hi"}}},
		{"method": "room_set", "params": map[string]any{"title": "Nothing"}},
		{"method": "room_join", "params": map[string]any{"room_id": "general"}},
		{"method": "status", "params": map[string]any{"mute": true}},
		{"method": "auth", "params": map[string]any{"scheme": "guest"}},
	} {
		c.write(t, frame)
	}
	c.expectQuiet(t)
	other.expectQuiet(t)
	if rooms := roomIDs(t, listRooms(t, c, map[string]any{})["joined"]); len(rooms) != 1 {
		t.Fatalf("rooms after ignored requests: %v", rooms)
	}
}

// Every notification a sign-in causes on its connection comes after the
// auth result (§3.2): the new guest's join, then the statuses of those who
// share a room (§4.5).
func TestSignInNotificationsFollowTheResult(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	a := dialTestClient(t, httpServer)
	b, _ := dialRaw(t, httpServer)
	watching(b)
	b.write(t, map[string]any{"method": "auth", "id": "auth", "params": map[string]any{"scheme": "guest"}})
	frames := []map[string]any{b.read(t), b.read(t), b.read(t)}
	if got := methods(frames); !reflect.DeepEqual(got, []string{"reply", "room_update", "user"}) {
		t.Fatalf("sign-in frames: %v", got)
	}
	b.userID = frames[0]["result"].(map[string]any)["you"].(map[string]any)["user_id"].(string)
	checkJoinedDefault(t, frames[1], b.userID)
	checkStatus(t, frames[2], a.userID, "online")
	b.expectQuiet(t)
}
