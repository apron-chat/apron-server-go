package aprond

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/time/rate"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond/internal/push"
	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/aprond/internal/rooms"
	"github.com/apron-chat/apron-server-go/aprond/internal/users"
	"github.com/apron-chat/apron-server-go/aprond/internal/webpush"
	"github.com/apron-chat/apron-server-go/store"
)

// defaultTriggers is a webpush registration's scopes without wake (§4.9.2).
const defaultTriggers = push.Mentions | push.Replies

type relayRequest struct {
	path    string
	header  http.Header
	body    []byte
	payload map[string]any
}

// testRelay is a push service that records the deliveries it receives,
// with their payloads decrypted for the subscriptions the tests made. A
// path ending in /gone answers 410 and one ending in /missing 404.
type testRelay struct {
	*httptest.Server
	received chan relayRequest
	// failing makes paths ending in /flaky answer 500 while set.
	failing atomic.Bool
}

func newTestRelay(t *testing.T) *testRelay {
	t.Helper()
	relay := &testRelay{received: make(chan relayRequest, 64)}
	relay.Server = httptest.NewServer(relay.handler())
	t.Cleanup(relay.Close)
	return relay
}

// newMemoryRelay is newTestRelay in memory, on net.Pipes, which app's
// deliverer dials, as newMemoryServer serves the server: so that a test
// that pushes runs in a synctest bubble.
func newMemoryRelay(t *testing.T, app *Server) *testRelay {
	t.Helper()
	relay := &testRelay{received: make(chan relayRequest, 64)}
	relay.Server = httptest.NewUnstartedServer(relay.handler())
	_ = relay.Server.Listener.Close()
	pipes := &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
	relay.Server.Listener = pipes
	relay.Server.Start()
	app.push.DialWith(pipes.dial)
	t.Cleanup(relay.Close)
	return relay
}

// handler answers deliveries as the relay does.
func (relay *testRelay) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		request := relayRequest{path: r.URL.Path, header: r.Header.Clone(), body: body}
		if payload, ok := readPush(body); ok {
			_ = json.Unmarshal(payload, &request.payload)
		}
		relay.received <- request
		switch {
		case strings.HasSuffix(r.URL.Path, "/gone"):
			w.WriteHeader(http.StatusGone)
		case strings.HasSuffix(r.URL.Path, "/missing"):
			w.WriteHeader(http.StatusNotFound)
		case strings.HasSuffix(r.URL.Path, "/flaky") && relay.failing.Load():
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusCreated)
		}
	})
}

// pushes returns the deliveries made so far, sorted by path, after the
// requests c sent before, and any request whose notification the test has
// read, have finished waking users.
func (relay *testRelay) pushes(t *testing.T, app *Server, c *testClient) []relayRequest {
	t.Helper()
	// A handler sends its notifications holding app.mu, and goes on before
	// it unlocks: a notification the test has read can come before the
	// push it goes with is handed over. Taking app.mu waits for such a
	// handler to finish, and the drain, which a Server answers after c's
	// requests, takes what it sent c.
	app.mu.Lock()
	//lint:ignore SA2001 the critical section orders what the server did before it.
	app.mu.Unlock()
	c.drain(t)
	app.push.Wait()
	// A later Add to the WaitGroup must happen after this Wait, and a
	// server timer, such as a mute running out, can add one at any time. The
	// server adds only holding app.mu, so taking it here orders those Adds
	// after the Wait.
	app.mu.Lock()
	//lint:ignore SA2001 the critical section orders the Adds after the Waits.
	app.mu.Unlock()
	var requests []relayRequest
	for len(relay.received) > 0 {
		requests = append(requests, <-relay.received)
	}
	slices.SortStableFunc(requests, func(a, b relayRequest) int { return strings.Compare(a.path, b.path) })
	return requests
}

// paths lists the paths of deliveries.
func paths(requests []relayRequest) []string {
	list := make([]string, len(requests))
	for i, request := range requests {
		list[i] = request.path
	}
	return list
}

// pushTestServer accepts internal push endpoints.
func pushTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	config := DefaultConfig()
	config.AllowInsecurePush = true
	return newTestServer(t, config)
}

// addAccount adds an account that has joined general and has no connection,
// like a passkey user who is away. others are told of the join.
func addAccount(t *testing.T, app *Server, id string, others ...*testClient) *userState {
	t.Helper()
	app.mu.Lock()
	u := newUserState(id, strings.ToUpper(id[:1])+id[1:])
	u.Identities = map[string]string{"webauthn": id}
	app.users.Add(u)
	app.addMemberLocked(u, app.rooms.Get(defaultRoomID))
	app.unlock()
	for _, other := range others {
		expectMembership(t, other, "general", id, true)
	}
	return u
}

// addPush registers an endpoint for a user without a connection: a
// webpush subscription, with new keys readPush reads, unless p says
// otherwise.
func addPush(app *Server, u *userState, p pushRegistration) *pushRegistration {
	if p.Kind == "" {
		p.Kind = "webpush"
	}
	if p.Kind == "webpush" && p.Keys == nil {
		p.Keys = newTestKeys()
	}
	app.mu.Lock()
	defer app.unlock()
	p.User = u.id
	if p.Renewed.IsZero() {
		p.Renewed = time.Now()
	}
	registration := push.New(p)
	app.pushes.Add(registration)
	return registration
}

// pushEntries are the store entries of registrations.
func pushEntries(registrations ...*pushRegistration) []store.Entry {
	table := push.NewTable(nil)
	for _, p := range registrations {
		table.Add(p)
	}
	return table.Entries()
}

// goIdle tells the server nobody attends c, which tells c nothing.
func goIdle(t *testing.T, c *testClient) {
	t.Helper()
	if frames := c.status(t, map[string]any{"idle": 300}); len(frames) != 0 {
		t.Fatalf("frames after idle: %#v", frames)
	}
}

func TestPushWakesMentionsAndRepliesOfIdleUsers(t *testing.T) {
	relay := newTestRelay(t)
	app, httpServer := pushTestServer(t)
	clients := dialGroup(t, httpServer, 2)
	a, b := clients[0], clients[1]
	alice := addAccount(t, app, "alice", a, b)
	addPush(app, alice, pushRegistration{URL: relay.URL + "/alice", PushID: "alice-phone", Triggers: defaultTriggers})
	addPush(app, alice, pushRegistration{URL: relay.URL + "/alice/gone", Triggers: defaultTriggers})
	post := func(id string, params map[string]any) string {
		t.Helper()
		messageID, _ := save(t, a, id, params)
		b.notification(t, "message")
		return messageID
	}

	// Only body.mentions decides who is mentioned; text is never parsed.
	text := "@alice: the deploy is done"
	id := post("text", map[string]any{"body": map[string]any{"text": text, "format": "markdown"}})
	if got := relay.pushes(t, app, a); len(got) != 0 {
		t.Fatalf("text mention woke %d", len(got))
	}
	// An edit wakes the users it adds to mentions, on every registration.
	post("add-mention", map[string]any{"message_id": id, "body": map[string]any{"text": text, "format": "markdown", "mentions": []any{"alice"}}})
	got := relay.pushes(t, app, a)
	if !reflect.DeepEqual(paths(got), []string{"/alice", "/alice/gone"}) {
		t.Fatalf("deliveries: %v", paths(got))
	}
	// The payload is the envelope (§4.9.3): push_id, unread, and the
	// message without log_id, format, or embeds, encrypted for the
	// subscription and signed with VAPID.
	message := map[string]any{"message_id": id, "room_id": "general", "from": map[string]any{"user_id": "guest_1"}, "body": map[string]any{"text": text, "mentions": []any{"alice"}}}
	if want := map[string]any{"push_id": "alice-phone", "unread": float64(1), "message": message}; !reflect.DeepEqual(got[0].payload, want) {
		t.Fatalf("payload: %#v", got[0].payload)
	}
	if !strings.HasPrefix(got[0].header.Get("Authorization"), "vapid t=") || got[0].header.Get("Content-Type") != "application/octet-stream" || got[0].header.Get("Content-Encoding") != "aes128gcm" {
		t.Fatalf("webpush headers: %v", got[0].header)
	}
	if want := map[string]any{"unread": float64(1), "message": message}; !reflect.DeepEqual(got[1].payload, want) {
		t.Fatalf("payload without push_id: %#v %v", got[1].payload, got[1].header)
	}
	// An endpoint that answers 410 loses its registration.
	app.mu.RLock()
	kept := app.pushes.Get(alice.id, relay.URL+"/alice/gone") != nil
	app.mu.RUnlock()
	if kept {
		t.Fatal("gone registration was kept")
	}
	post("same-mention", map[string]any{"message_id": id, "body": map[string]any{"text": "edited", "mentions": []any{"alice"}}})
	if got := relay.pushes(t, app, a); len(got) != 0 {
		t.Fatalf("an edit re-mentioned: %d", len(got))
	}

	// A connected user is woken only when no connection of theirs is
	// attended (§4.5).
	b.result(t, "push_register", "b", webpushParams(t, relay.URL+"/b"))
	mentionB := map[string]any{"body": map[string]any{"text": "@guest_2 ping", "mentions": []any{"guest_2"}}}
	post("attended", maps.Clone(mentionB))
	if got := relay.pushes(t, app, a); len(got) != 0 {
		t.Fatalf("attended user woken: %d", len(got))
	}
	goIdle(t, b)
	post("idle", maps.Clone(mentionB))
	if got := relay.pushes(t, app, a); !reflect.DeepEqual(paths(got), []string{"/b"}) {
		t.Fatalf("idle user: %#v", got)
	}
	// Neither typing nor a message from the connection ends idle; only
	// idle: false does (§4.5).
	b.write(t, map[string]any{"method": "activity", "params": map[string]any{"room_id": "general", "typing": 3}})
	a.notification(t, "activity")
	b.notification(t, "activity")
	own, _ := save(t, b, "own", map[string]any{"body": map[string]any{"text": "mine"}})
	a.notification(t, "message")
	post("still-idle", maps.Clone(mentionB))
	if got := relay.pushes(t, app, a); len(got) != 1 {
		t.Fatalf("typing or a message ended idle: %d", len(got))
	}
	if frames := b.status(t, map[string]any{"idle": false}); len(frames) != 0 {
		t.Fatalf("frames after idle: false: %#v", frames)
	}
	post("back", maps.Clone(mentionB))
	if got := relay.pushes(t, app, a); len(got) != 0 {
		t.Fatalf("user back from idle woken: %d", len(got))
	}
	// A reply wakes the author of the message it replies to.
	goIdle(t, b)
	post("reply", map[string]any{"body": map[string]any{"text": "a reply"}, "reply_to": map[string]any{"message_id": own}})
	if got := relay.pushes(t, app, a); len(got) != 1 || got[0].payload["message"].(map[string]any)["reply_to"] == nil {
		t.Fatalf("reply: %#v", got)
	}
	// Mentions and replies wake a user in any room they can see, joined or
	// not. Mentions in commands notify no one.
	ops, _ := saveRoom(t, a, "ops", map[string]any{"title": "Ops"})
	save(t, a, "elsewhere", map[string]any{"room_id": ops, "body": map[string]any{"text": "@guest_2", "mentions": []any{"guest_2"}}})
	if got := relay.pushes(t, app, a); len(got) != 1 || got[0].payload["message"].(map[string]any)["room_id"] != ops {
		t.Fatalf("mention in an unjoined room: %#v", got)
	}
	save(t, a, "reply-elsewhere", map[string]any{"room_id": ops, "body": map[string]any{"text": "a reply"}, "reply_to": map[string]any{"message_id": own}})
	if got := relay.pushes(t, app, a); len(got) != 1 {
		t.Fatalf("reply in an unjoined room woke %d", len(got))
	}
	// A mention in a private room wakes only its members (§4.2.4).
	hidden, _ := saveRoom(t, a, "hidden", map[string]any{"title": "Hidden", "private": true})
	save(t, a, "hidden-mention", map[string]any{"room_id": hidden, "body": map[string]any{"text": "@guest_2", "mentions": []any{"guest_2"}}})
	if got := relay.pushes(t, app, a); len(got) != 0 {
		t.Fatalf("mention in a private room woke a non-member: %#v", got)
	}
	before, _ := a.request(t, "command", "help", map[string]any{"body": map[string]any{"text": "/help", "mentions": []any{"guest_2"}}})
	if len(before) != 1 {
		t.Fatalf("help frames: %#v", before)
	}
	if got := relay.pushes(t, app, a); len(got) != 0 {
		t.Fatalf("command woke %d", len(got))
	}
}

func TestPushRegistration(t *testing.T) {
	app, httpServer := pushTestServer(t)
	clients := dialGroup(t, httpServer, 2)
	a, b := clients[0], clients[1]
	_, keys := testSubscription(t)
	endpoint := "https://push.example.net/s/abc"
	for i, params := range []map[string]any{
		{"kind": "ext:other", "url": endpoint},
		// relay retired in version 11 (§4.9).
		{"kind": "relay", "url": endpoint, "token": "t"},
		{"kind": "webpush"},
		{"kind": "webpush", "url": "ftp://relay.example/a", "subscription_keys": keys},
		{"kind": "webpush", "url": "/relative", "subscription_keys": keys},
		{"kind": "webpush", "url": "https://user:pass@relay.example/a", "subscription_keys": keys},
		{"kind": "webpush", "url": "https://relay.example/a b", "subscription_keys": keys},
		{"kind": "webpush", "url": endpoint, "subscription_keys": keys, "push_id": ""},
		{"kind": "webpush", "url": endpoint, "subscription_keys": keys, "push_id": "has space"},
		{"kind": "webpush", "url": endpoint, "subscription_keys": keys, "push_id": "dot.ted"},
		{"kind": "webpush", "url": endpoint, "subscription_keys": keys, "push_id": strings.Repeat("a", 65)},
		{"kind": "webpush", "url": endpoint, "subscription_keys": keys, "push_id": 7},
		{"kind": "webpush", "url": endpoint, "subscription_keys": "abc"},
		{"kind": "webpush", "url": endpoint, "subscription_keys": map[string]any{"p256dh": keys["p256dh"]}},
		{"kind": "webpush", "url": endpoint, "subscription_keys": map[string]any{"p256dh": "AAAA", "auth": keys["auth"]}},
		{"kind": "webpush", "url": endpoint},
		{"kind": "webpush", "url": endpoint, "subscription_keys": map[string]any{"p256dh": keys["p256dh"], "auth": "AAAA"}},
		{"kind": "webpush", "url": endpoint, "subscription_keys": keys, "triggers": "mentions"},
		{"kind": "webpush", "url": endpoint, "subscription_keys": keys, "triggers": []any{"mentions", 5}},
		{"kind": "webpush", "url": endpoint, "subscription_keys": keys, "triggers": nil},
		// Triggers with none the server supports for the kind, an empty
		// list included, is invalid_params (§4.9.2): badge retired, and
		// webpush has no records.
		{"kind": "webpush", "url": endpoint, "subscription_keys": keys, "triggers": []any{}},
		// compat_v10: version 10's keys, which stand in for
		// subscription_keys when they are absent, are checked as those
		// are (compat_v10_test.go).
		{"kind": "webpush", "url": endpoint, "keys": "abc"},
		{"kind": "webpush", "url": endpoint, "subscription_keys": keys, "triggers": []any{}},
		{"kind": "webpush", "url": endpoint, "subscription_keys": keys, "triggers": []any{"badge"}},
		{"kind": "webpush", "url": endpoint, "subscription_keys": keys, "triggers": []any{"records", "ext:later"}},
	} {
		a.expectError(t, "push_register", "bad-"+formatID(int64(i)), params, CodeInvalidParams)
	}
	// A url rejected for its size is too_large (§1.1).
	a.expectError(t, "push_register", "long-url", map[string]any{"kind": "webpush", "url": "https://relay.example/" + strings.Repeat("a", maxPushURLBytes), "subscription_keys": keys}, CodeTooLarge)
	// A guest may not register a webhook: only an account with the role
	// bot may, as this server's policy (§4.9.1).
	a.expectError(t, "push_register", "guest-webhook", map[string]any{"kind": "webhook", "url": "https://bot.example/apron"}, CodeDenied)
	registration := func(u string) *pushRegistration {
		app.mu.RLock()
		defer app.mu.RUnlock()
		return app.pushes.Get(u, endpoint)
	}
	// A registration belongs to its user and url: another user's of the
	// same url is their own, and re-registering replaces only the caller's.
	// Triggers the server does not implement are ignored. The result is
	// the state (§4.9.1).
	if result := a.result(t, "push_register", "webpush", map[string]any{"kind": "webpush", "url": endpoint, "subscription_keys": keys, "push_id": "t65S5XBst9bSDpjJ", "triggers": []any{"mentions", "private", "ext:later", "unknown", "badge"}, "token": "ignored"}); !reflect.DeepEqual(result, map[string]any{"state": "on"}) {
		t.Fatalf("webpush result: %#v", result)
	}
	b.result(t, "push_register", "other", webpushParams(t, endpoint))
	first := registration(a.userID)
	if first.Kind != "webpush" || first.PushID != "t65S5XBst9bSDpjJ" || first.Triggers != triggerMentions|triggerPrivate || first.Keys == nil {
		t.Fatalf("webpush registration: %#v", first)
	}
	if other := registration(b.userID); other.Kind != "webpush" || other.Triggers != defaultTriggers || other.Keys == nil || other.Keys == first.Keys {
		t.Fatalf("other registration: %#v", other)
	}
	a.result(t, "push_register", "again", map[string]any{"kind": "webpush", "url": endpoint, "subscription_keys": keys, "triggers": []any{"joined"}})
	if again := registration(a.userID); again == first || again.Kind != "webpush" || again.Keys == nil || again.PushID != "" || again.Triggers != triggerJoined || again.Renewed.Before(first.Renewed) {
		t.Fatalf("re-registration: %#v", again)
	}
	// Another spelling of the same endpoint is the same registration.
	a.result(t, "push_register", "spelling", map[string]any{"kind": "webpush", "url": "HTTPS://Push.Example.NET:443/s/abc", "subscription_keys": keys, "triggers": []any{"replies"}})
	app.mu.RLock()
	spellings := app.pushes.Count(a.userID)
	app.mu.RUnlock()
	if spellings != 1 {
		t.Fatalf("registrations of one endpoint under two spellings: %d", spellings)
	}
	a.expectError(t, "push_register", "long", map[string]any{"kind": "webpush", "subscription_keys": keys, "url": "https://push.example.net/" + strings.Repeat("a", maxPushURLBytes-len("https://push.example.net/")+1)}, CodeTooLarge)
	// Unregistering removes only the caller's; an unknown url succeeds.
	a.result(t, "push_unregister", "unregister", map[string]any{"url": "https://PUSH.example.net/s/abc"})
	a.result(t, "push_unregister", "unknown", map[string]any{"url": "https://push.example.net/never"})
	if registration(a.userID) != nil || registration(b.userID) == nil {
		t.Fatal("unregister removed the wrong registration")
	}
	a.expectError(t, "push_unregister", "no-url", map[string]any{}, CodeInvalidParams)

	// A user holds at most ten; another replaces the least recently
	// registered, and registering a url again renews it.
	for i := range maxPushesPerUser {
		a.result(t, "push_register", "many-"+formatID(int64(i)), webpushParams(t, endpoint+formatID(int64(i))))
		time.Sleep(time.Millisecond)
	}
	a.result(t, "push_register", "renew", webpushParams(t, endpoint+"0"))
	a.result(t, "push_register", "eleventh", webpushParams(t, endpoint+"new"))
	app.mu.RLock()
	var urls []string
	for _, p := range app.pushes.Of(a.userID) {
		urls = append(urls, strings.TrimPrefix(p.URL, endpoint))
	}
	app.mu.RUnlock()
	if len(urls) != maxPushesPerUser || slices.Contains(urls, "1") || !slices.Contains(urls, "0") || !slices.Contains(urls, "new") {
		t.Fatalf("registrations after the eleventh: %v", urls)
	}
	a.expectQuiet(t)
	b.expectQuiet(t)
}

// push_unregister with kind and without url removes every registration of
// the caller's of that kind, and no other's; with url, kind is ignored;
// with neither, it is invalid_params (§4.9.1).
func TestPushUnregisterByKind(t *testing.T) {
	app, httpServer := pushTestServer(t)
	clients := dialGroup(t, httpServer, 2)
	a, b := clients[0], clients[1]
	endpoint := "https://push.example.net/s/"
	urls := func(userID string) []string {
		app.mu.RLock()
		defer app.mu.RUnlock()
		var list []string
		for _, p := range app.pushes.Of(userID) {
			list = append(list, p.Kind+" "+strings.TrimPrefix(p.URL, endpoint))
		}
		return list
	}
	a.result(t, "push_register", "one", webpushParams(t, endpoint+"one"))
	a.result(t, "push_register", "two", webpushParams(t, endpoint+"two"))
	b.result(t, "push_register", "other", webpushParams(t, endpoint+"one"))
	for i, params := range []map[string]any{
		{},
		{"kind": 5},
		{"url": 5, "kind": "webpush"},
		{"token": "ignored"},
	} {
		a.expectError(t, "push_unregister", "bad-"+formatID(int64(i)), params, CodeInvalidParams)
	}
	// Another kind, or one the server does not offer, removes nothing.
	a.result(t, "push_unregister", "webhooks", map[string]any{"kind": "webhook"})
	a.result(t, "push_unregister", "unknown", map[string]any{"kind": "ext:other"})
	if got := urls(a.userID); !slices.Equal(got, []string{"webpush one", "webpush two"}) {
		t.Fatalf("registrations after unregistering other kinds: %v", got)
	}
	// With url, the one registration goes, whatever kind says.
	a.result(t, "push_unregister", "url-wins", map[string]any{"url": endpoint + "two", "kind": "webhook"})
	if got := urls(a.userID); !slices.Equal(got, []string{"webpush one"}) {
		t.Fatalf("registrations after unregistering a url: %v", got)
	}
	a.result(t, "push_register", "three", webpushParams(t, endpoint+"three"))
	a.result(t, "push_unregister", "all", map[string]any{"kind": "webpush"})
	if got, other := urls(a.userID), urls(b.userID); len(got) != 0 || !slices.Equal(other, []string{"webpush one"}) {
		t.Fatalf("after unregistering every webpush: %v, the other user's %v", got, other)
	}
	a.expectQuiet(t)
	b.expectQuiet(t)
}

// Wake scopes (§4.9.2): mentions, replies, private, joined; without wake
// the default is mentions and replies.
func TestPushWakeScopes(t *testing.T) {
	relay := newTestRelay(t)
	app, httpServer := pushTestServer(t)
	a := dialTestClient(t, httpServer)
	carol := addAccount(t, app, "carol", a)
	for name, wake := range map[string]triggers{
		"default": defaultTriggers, "joined": triggerJoined, "private": triggerPrivate, "replies": triggerReplies, "mentions": triggerMentions,
	} {
		addPush(app, carol, pushRegistration{URL: relay.URL + "/" + name, Triggers: wake})
	}
	post := func(params map[string]any) string {
		t.Helper()
		id, _ := save(t, a, a.nextID("post"), params)
		return id
	}

	// A message in a joined room wakes only joined.
	post(map[string]any{"body": map[string]any{"text": "chatter"}})
	if got := paths(relay.pushes(t, app, a)); !reflect.DeepEqual(got, []string{"/joined"}) {
		t.Fatalf("joined room message woke %v", got)
	}
	// A mention wakes mentions and the default, and joined in a joined room.
	post(map[string]any{"body": map[string]any{"text": "@carol", "mentions": []any{"carol"}}})
	if got := paths(relay.pushes(t, app, a)); !reflect.DeepEqual(got, []string{"/default", "/joined", "/mentions"}) {
		t.Fatalf("mention woke %v", got)
	}
	// A reply to carol's message wakes replies and the default.
	app.mu.Lock()
	logID := app.log.NextID()
	own := formatID(logID)
	m := app.rooms.NewMessage(own, carol.from(), carol.id)
	app.commitSnapshotLocked(m, &roomlog.Message{MessageID: own, LogID: own, RoomID: "general", From: carol.from(), Body: &roomlog.Body{Text: "carol's"}}, logID)
	app.unlock()
	a.notification(t, "message")
	post(map[string]any{"body": map[string]any{"text": "re"}, "reply_to": map[string]any{"message_id": own}})
	if got := paths(relay.pushes(t, app, a)); !reflect.DeepEqual(got, []string{"/default", "/joined", "/replies"}) {
		t.Fatalf("reply woke %v", got)
	}
	// A message in a private room carol joined wakes private and joined,
	// and so does one in a thread of it.
	secret, _ := saveRoom(t, a, "secret", map[string]any{"title": "Secret", "private": true})
	a.request(t, "room_join", "add-carol", map[string]any{"room_id": secret, "user_id": "carol"})
	post(map[string]any{"room_id": secret, "body": map[string]any{"text": "psst"}})
	if got := paths(relay.pushes(t, app, a)); !reflect.DeepEqual(got, []string{"/joined", "/private"}) {
		t.Fatalf("private room message woke %v", got)
	}
	thread, _ := saveRoom(t, a, "thread", map[string]any{"parent_room_id": secret, "private": false})
	a.request(t, "room_join", "add-carol-thread", map[string]any{"room_id": thread, "user_id": "carol"})
	post(map[string]any{"room_id": thread, "body": map[string]any{"text": "in the thread"}})
	if got := paths(relay.pushes(t, app, a)); !reflect.DeepEqual(got, []string{"/joined", "/private"}) {
		t.Fatalf("private thread message woke %v", got)
	}
	// A room carol has not joined wakes neither joined nor private.
	open, _ := saveRoom(t, a, "open", map[string]any{"title": "Open"})
	post(map[string]any{"room_id": open, "body": map[string]any{"text": "elsewhere"}})
	if got := relay.pushes(t, app, a); len(got) != 0 {
		t.Fatalf("unjoined room message woke %v", paths(got))
	}
}

// expectMute reads the `status` notification that tells c of a mute
// (§4.5): everywhere, or of roomID.
func expectMute(t *testing.T, c *testClient, roomID string, mute any) {
	t.Helper()
	checkMute(t, c.read(t), roomID, mute)
}

func checkMute(t *testing.T, frame map[string]any, roomID string, mute any) {
	t.Helper()
	want := map[string]any{"mute": mute}
	if roomID != "" {
		want["room_id"] = roomID
	}
	if params := notificationParams(t, frame, "status"); !reflect.DeepEqual(params, want) {
		t.Fatalf("status = %#v, want %#v", params, want)
	}
}

// Muted users, and those whose status is dnd, get no pushes; a muted room
// wakes only for mentions, as in other chat apps (§4.9, §4.5).
func TestPushRespectsMutes(t *testing.T) {
	relay := newTestRelay(t)
	app, httpServer := pushTestServer(t)
	clients := dialGroup(t, httpServer, 2)
	a, b := clients[0], clients[1]
	b.result(t, "push_register", "all", webpushParams(t, relay.URL+"/b", map[string]any{"triggers": []any{"joined", "mentions"}}))
	goIdle(t, b)
	post := func(params map[string]any) {
		t.Helper()
		save(t, a, a.nextID("post"), params)
		b.notification(t, "message")
	}
	mention := map[string]any{"body": map[string]any{"text": "@guest_2", "mentions": []any{"guest_2"}}}
	chatter := map[string]any{"body": map[string]any{"text": "chatter"}}

	// A muted room wakes only for mentions.
	expectEcho(t, b, map[string]any{"room_id": "general", "mute": true}, "general", true)
	post(maps.Clone(chatter))
	if got := relay.pushes(t, app, a); len(got) != 0 {
		t.Fatalf("muted room woke %d for chatter", len(got))
	}
	post(maps.Clone(mention))
	if got := relay.pushes(t, app, a); len(got) != 1 {
		t.Fatalf("muted room woke %d for a mention", len(got))
	}
	expectEcho(t, b, map[string]any{"room_id": "general", "mute": false}, "general", false)
	post(maps.Clone(chatter))
	if got := relay.pushes(t, app, a); len(got) != 1 {
		t.Fatalf("unmuted room woke %d", len(got))
	}
	// A muted user gets no pushes at all, mentions included.
	expectEcho(t, b, map[string]any{"mute": 3600}, "", float64(3600))
	post(maps.Clone(mention))
	if got := relay.pushes(t, app, a); len(got) != 0 {
		t.Fatalf("muted user woken %d", len(got))
	}
	expectEcho(t, b, map[string]any{"mute": false}, "", false)
	post(maps.Clone(mention))
	if got := relay.pushes(t, app, a); len(got) != 1 {
		t.Fatalf("unmuted user woken %d", len(got))
	}
	// A dnd status silences like the mute.
	if you := b.result(t, "me", "dnd", map[string]any{"status": "dnd"})["you"].(map[string]any); you["status"] != "dnd" {
		t.Fatalf("you after dnd: %#v", you)
	}
	post(maps.Clone(mention))
	if got := relay.pushes(t, app, a); len(got) != 0 {
		t.Fatalf("dnd user woken %d", len(got))
	}
	b.result(t, "me", "online", map[string]any{"status": "online"})
	post(maps.Clone(mention))
	if got := relay.pushes(t, app, a); len(got) != 1 {
		t.Fatalf("online user woken %d", len(got))
	}

	// A room's mute covers its threads, and applies to a room the user has
	// not joined: replies are silenced there, mentions still wake.
	thread, _ := saveRoom(t, a, "thread", map[string]any{"parent_room_id": "general", "title": "Thread"})
	b.notification(t, "room_update")
	joinRoom(t, b, thread)
	expectMembership(t, a, thread, b.userID, true)
	b.status(t, map[string]any{"room_id": "general", "mute": true})
	save(t, a, "in-thread-chatter", map[string]any{"room_id": thread, "body": map[string]any{"text": "chatter"}})
	b.notification(t, "message")
	if got := relay.pushes(t, app, a); len(got) != 0 {
		t.Fatalf("thread of a muted room woke %d for chatter", len(got))
	}
	save(t, a, "in-thread", map[string]any{"room_id": thread, "body": map[string]any{"text": "@guest_2", "mentions": []any{"guest_2"}}})
	b.notification(t, "message")
	if got := relay.pushes(t, app, a); len(got) != 1 {
		t.Fatalf("thread of a muted room woke %d for a mention", len(got))
	}
	b.status(t, map[string]any{"room_id": "general", "mute": false})
	ops, _ := saveRoom(t, a, "ops", map[string]any{"title": "Ops"})
	frames := b.status(t, map[string]any{"room_id": ops, "mute": true})
	if len(frames) != 1 {
		t.Fatalf("frames after muting an unjoined room: %#v", frames)
	}
	checkMute(t, frames[0], ops, true)
	theirs := formatID(serverMessage(t, app, b.userID))
	a.notification(t, "message")
	b.notification(t, "message")
	save(t, a, "ops-reply", map[string]any{"room_id": ops, "body": map[string]any{"text": "re"}, "reply_to": map[string]any{"message_id": theirs}})
	if got := relay.pushes(t, app, a); len(got) != 0 {
		t.Fatalf("muted unjoined room woke %d for a reply", len(got))
	}
	save(t, a, "ops-mention", map[string]any{"room_id": ops, "body": map[string]any{"text": "@guest_2", "mentions": []any{"guest_2"}}})
	if got := relay.pushes(t, app, a); len(got) != 1 {
		t.Fatalf("muted unjoined room woke %d for a mention", len(got))
	}
	b.status(t, map[string]any{"room_id": ops, "mute": false})
	save(t, a, "ops-mention-again", map[string]any{"room_id": ops, "body": map[string]any{"text": "@guest_2", "mentions": []any{"guest_2"}}})
	if got := relay.pushes(t, app, a); len(got) != 1 || got[0].header.Get("Urgency") != "high" {
		t.Fatalf("mention in an unmuted unjoined room: %#v", got)
	}
}

// serverMessage is the message_id of a message by userID, made in general.
func serverMessage(t *testing.T, app *Server, userID string) int64 {
	t.Helper()
	app.mu.Lock()
	defer app.unlock()
	u := app.users.Get(userID)
	logID := app.log.NextID()
	id := formatID(logID)
	m := app.rooms.NewMessage(id, u.from(), u.id)
	app.commitSnapshotLocked(m, &roomlog.Message{MessageID: id, LogID: id, RoomID: "general", From: u.from(), Body: &roomlog.Body{Text: "theirs"}}, logID)
	return logID
}

// webpush deliveries are RFC 8291 ciphertext signed with VAPID (RFC 8292),
// with the key server.push.webpush advertises as vapid_key (§4.9.3).
func TestWebPushDelivery(t *testing.T) {
	relay := newTestRelay(t)
	config := DefaultConfig()
	config.AllowInsecurePush = true
	config.PublicURL = "https://chat.example"
	app, httpServer := newTestServer(t, config)
	c, frame := dialRaw(t, httpServer)
	guestAuth(t, c)
	webpushConfig := frame["params"].(map[string]any)["push"].(map[string]any)["webpush"].(map[string]any)
	key := webpushConfig["vapid_key"].(string)
	if !reflect.DeepEqual(webpushConfig["triggers"], []any{"mentions", "replies", "private", "joined", "unread"}) {
		t.Fatalf("server.push.webpush: %#v", webpushConfig)
	}
	browser, keys := testSubscription(t)
	auth := mustDecode(t, keys["auth"].(string))
	c.result(t, "push_register", "web", map[string]any{"kind": "webpush", "url": relay.URL + "/web", "subscription_keys": keys, "push_id": "web-1"})
	goIdle(t, c)
	poster := dialTestClient(t, httpServer)
	expectMembership(t, c, "general", poster.userID, true)
	save(t, poster, "mention", map[string]any{"body": map[string]any{"text": "hi @guest_1", "format": "markdown", "mentions": []any{"guest_1"}}})
	c.notification(t, "message")
	got := relay.pushes(t, app, poster)
	if !reflect.DeepEqual(paths(got), []string{"/web"}) {
		t.Fatalf("deliveries: %v", paths(got))
	}
	for _, request := range got {
		header := request.header
		if header.Get("Content-Encoding") != "aes128gcm" || header.Get("Content-Type") != "application/octet-stream" {
			t.Fatalf("%s headers: %v", request.path, header)
		}
		var payload map[string]any
		if err := json.Unmarshal(decryptPush(t, request.body, browser, auth), &payload); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"push_id": strings.TrimPrefix(request.path, "/") + "-1", "unread": float64(1), "message": map[string]any{
			"message_id": payload["message"].(map[string]any)["message_id"], "room_id": "general", "from": map[string]any{"user_id": "guest_2"},
			"body": map[string]any{"text": "hi @guest_1", "mentions": []any{"guest_1"}},
		}}
		if !reflect.DeepEqual(payload, want) {
			t.Fatalf("%s payload: %#v", request.path, payload)
		}
	}
	header := got[0].header
	if header.Get("TTL") != "86400" || header.Get("Urgency") != "high" {
		t.Fatalf("webpush headers: %v", header)
	}
	// The VAPID token is for the endpoint's origin, signed with the key the
	// server frame advertises, with the public URL as its contact.
	token, k, ok := strings.Cut(strings.TrimPrefix(header.Get("Authorization"), "vapid t="), ", k=")
	if !ok || k != key {
		t.Fatalf("Authorization: %q", header.Get("Authorization"))
	}
	parts := strings.Split(token, ".")
	var claims map[string]any
	if err := json.Unmarshal(mustDecode(t, parts[1]), &claims); err != nil {
		t.Fatal(err)
	}
	if claims["aud"] != relay.URL || claims["sub"] != "https://chat.example" {
		t.Fatalf("claims: %#v", claims)
	}
	public, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), mustDecode(t, key))
	if err != nil {
		t.Fatal(err)
	}
	signature := mustDecode(t, parts[2])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(public, digest[:], new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:])) {
		t.Fatal("VAPID signature does not verify with server.push.webpush.vapid_key")
	}
	// A subscription that answers 404 is removed.
	c.result(t, "push_register", "missing", map[string]any{"kind": "webpush", "url": relay.URL + "/web/missing", "subscription_keys": keys})
	save(t, poster, "again", map[string]any{"body": map[string]any{"text": "again", "mentions": []any{"guest_1"}}})
	c.notification(t, "message")
	if got := paths(relay.pushes(t, app, poster)); !reflect.DeepEqual(got, []string{"/web", "/web/missing"}) {
		t.Fatalf("deliveries: %v", got)
	}
	app.mu.RLock()
	kept := app.pushes.Get(c.userID, relay.URL+"/web/missing") != nil
	app.mu.RUnlock()
	if kept {
		t.Fatal("a webpush subscription answering 404 was kept")
	}
	// A push that fails otherwise, which is not retried, makes the
	// registration failing, with the reason, which registering again keeps
	// and says; a push that succeeds turns it on, without one (§4.9.1).
	flaky := map[string]any{"kind": "webpush", "url": relay.URL + "/web/flaky", "subscription_keys": keys}
	c.result(t, "push_register", "flaky", flaky)
	relay.failing.Store(true)
	save(t, poster, "fails", map[string]any{"body": map[string]any{"text": "fails", "mentions": []any{"guest_1"}}})
	c.notification(t, "message")
	relay.pushes(t, app, poster)
	failing := map[string]any{"state": "failing", "reason": "delivery: HTTP 500 from the push service"}
	if result := c.result(t, "push_register", "flaky-again", flaky); !reflect.DeepEqual(result, failing) {
		t.Fatalf("registered again while failing: %#v", result)
	}
	relay.failing.Store(false)
	save(t, poster, "works", map[string]any{"body": map[string]any{"text": "works", "mentions": []any{"guest_1"}}})
	c.notification(t, "message")
	relay.pushes(t, app, poster)
	if result := c.result(t, "push_register", "flaky-on", flaky); !reflect.DeepEqual(result, map[string]any{"state": "on"}) {
		t.Fatalf("registered again once a push succeeded: %#v", result)
	}
}

func TestPushPayloadFitsInLimit(t *testing.T) {
	snapshot := map[string]any{
		"message_id": "1724803200042", "log_id": "1724803200043", "room_id": "general",
		"from":     map[string]any{"user_id": "alice", "name": "Alice"},
		"reply_to": map[string]any{"message_id": "1724803200001"},
		"body":     map[string]any{"text": "short", "format": "markdown", "embeds": []any{map[string]any{"kind": "upload"}}},
		"ext":      map[string]any{"x": 1},
	}
	typed := func(snapshot map[string]any) *roomlog.Message { return roomlog.DecodeMessage(encodeJSON(snapshot)) }
	decode := func(payload []byte) map[string]any {
		t.Helper()
		if len(payload) > maxPushPayloadBytes {
			t.Fatalf("payload of %d bytes", len(payload))
		}
		var value map[string]any
		if err := json.Unmarshal(payload, &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	got := decode(pushPayload("p", 3, typed(snapshot)))
	want := map[string]any{"push_id": "p", "unread": float64(3), "message": map[string]any{
		"message_id": "1724803200042", "room_id": "general", "from": map[string]any{"user_id": "alice", "name": "Alice"},
		"reply_to": map[string]any{"message_id": "1724803200001"}, "body": map[string]any{"text": "short"},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("payload: %#v", got)
	}
	// Text is truncated to maxPushTextRunes.
	snapshot["body"] = map[string]any{"text": strings.Repeat("e", maxPushTextRunes+500)}
	text := decode(pushPayload("", 0, typed(snapshot)))["message"].(map[string]any)["body"].(map[string]any)["text"].(string)
	if runes := []rune(text); len(runes) != maxPushTextRunes || runes[len(runes)-1] != '…' {
		t.Fatalf("truncated text: %d runes", len(runes))
	}
	// Mentions go first.
	many := make([]any, 200)
	for i := range many {
		many[i] = "a_rather_long_user_id_" + formatID(int64(i))
	}
	snapshot["body"] = map[string]any{"text": "hi", "mentions": many}
	if body := decode(pushPayload("", 0, typed(snapshot)))["message"].(map[string]any)["body"]; !reflect.DeepEqual(body, map[string]any{"text": "hi"}) {
		t.Fatalf("body without mentions: %#v", body)
	}
	// Then text is shortened to fit.
	snapshot["body"] = map[string]any{"text": strings.Repeat(" ", maxPushTextRunes)}
	payload := pushPayload("", 0, typed(snapshot))
	text = decode(payload)["message"].(map[string]any)["body"].(map[string]any)["text"].(string)
	if !strings.HasSuffix(text, "…") || len(payload) < maxPushPayloadBytes-16 {
		t.Fatalf("shortened text: %d bytes of payload", len(payload))
	}
	// Then body goes, from keeps only user_id, and reply_to goes.
	snapshot["body"] = map[string]any{"text": "hi"}
	snapshot["from"] = map[string]any{"user_id": "alice", "name": strings.Repeat("\\", 3000)}
	message := decode(pushPayload("", 0, typed(snapshot)))["message"].(map[string]any)
	if _, has := message["body"]; has || !reflect.DeepEqual(message["from"], map[string]any{"user_id": "alice"}) || message["reply_to"] == nil {
		t.Fatalf("message without body and name: %#v", message)
	}
}

func TestPushRegistrationsExpire(t *testing.T) {
	relay := newTestRelay(t)
	app, httpServer := pushTestServer(t)
	a := dialTestClient(t, httpServer)
	dora := addAccount(t, app, "dora", a)
	stale := addPush(app, dora, pushRegistration{URL: relay.URL + "/stale", Triggers: defaultTriggers, Renewed: time.Now().Add(-pushExpiry - time.Minute)})
	addPush(app, dora, pushRegistration{URL: relay.URL + "/fresh", Triggers: defaultTriggers, Renewed: time.Now().Add(-pushExpiry + time.Hour)})
	save(t, a, "mention", map[string]any{"body": map[string]any{"text": "@dora", "mentions": []any{"dora"}}})
	if got := paths(relay.pushes(t, app, a)); !reflect.DeepEqual(got, []string{"/fresh"}) {
		t.Fatalf("deliveries: %v", got)
	}
	app.mu.RLock()
	kept := app.pushes.Get("dora", stale.URL) != nil
	app.mu.RUnlock()
	if kept {
		t.Fatal("an expired registration was kept")
	}
}

// unread is the user's one count of messages after their read positions,
// the same in every registration's pushes (§4.9.3). No push carries unread
// alone: a change of the count that no scope selects pushes nothing, as
// badge retired in version 11.
func TestPushUnread(t *testing.T) {
	relay := newTestRelay(t)
	app, httpServer := pushTestServer(t)
	clients := dialGroup(t, httpServer, 2)
	a, b := clients[0], clients[1]
	b.result(t, "push_register", "phone", webpushParams(t, relay.URL+"/phone", map[string]any{"push_id": "phone", "triggers": []any{"joined"}}))
	b.result(t, "push_register", "web", webpushParams(t, relay.URL+"/mentions", map[string]any{"triggers": []any{"mentions"}}))
	goIdle(t, b)
	// expect checks each delivery: its path, unread, Urgency, and that it
	// carries a message.
	type delivery struct {
		path    string
		unread  any
		urgency string
	}
	expect := func(want ...delivery) {
		t.Helper()
		got := relay.pushes(t, app, a)
		var deliveries []delivery
		for _, request := range got {
			if _, ok := request.payload["message"]; !ok {
				t.Fatalf("a push without message: %#v", request.payload)
			}
			deliveries = append(deliveries, delivery{path: request.path, unread: request.payload["unread"], urgency: request.header.Get("Urgency")})
		}
		if !reflect.DeepEqual(deliveries, want) {
			t.Fatalf("deliveries %+v, want %+v", deliveries, want)
		}
	}
	post := func(params map[string]any) string {
		t.Helper()
		id, _ := save(t, a, a.nextID("post"), params)
		b.notification(t, "message")
		return id
	}
	read := func(roomID, messageID string, others ...*testClient) {
		t.Helper()
		b.write(t, map[string]any{"method": "activity", "params": map[string]any{"room_id": roomID, "read_message_id": messageID}})
		for _, c := range append(others, b) {
			c.notification(t, "activity")
		}
	}
	first := post(map[string]any{"body": map[string]any{"text": "one"}})
	expect(delivery{"/phone", float64(1), "normal"})
	second := post(map[string]any{"body": map[string]any{"text": "@guest_2", "mentions": []any{"guest_2"}}})
	expect(delivery{"/mentions", float64(2), "high"}, delivery{"/phone", float64(2), "normal"})
	// Reading on another connection changes the count, and pushes nothing.
	read("general", first, a)
	expect()
	read("general", second, a)
	expect()
	third := post(map[string]any{"body": map[string]any{"text": "three"}})
	expect(delivery{"/phone", float64(1), "normal"})
	// Deleting a counted message lowers the count.
	a.request(t, "message", "delete", map[string]any{"room_id": "general", "message_id": third, "deleted": true})
	b.notification(t, "message")
	expect()
	post(map[string]any{"body": map[string]any{"text": "four"}})
	expect(delivery{"/phone", float64(1), "normal"})
	// The user's own message moves their read position.
	save(t, b, "own", map[string]any{"body": map[string]any{"text": "mine"}})
	a.notification(t, "message")
	post(map[string]any{"body": map[string]any{"text": "five"}})
	expect(delivery{"/phone", float64(1), "normal"})
	// A mention in a room the user has not joined counts until read there.
	ops, _ := saveRoom(t, a, "ops", map[string]any{"title": "Ops"})
	elsewhere, _ := save(t, a, "elsewhere", map[string]any{"room_id": ops, "body": map[string]any{"text": "@guest_2", "mentions": []any{"guest_2"}}})
	expect(delivery{"/mentions", float64(2), "high"})
	read(ops, elsewhere)
	expect()
	// What a mute or a dnd status silences pushes nothing at all.
	b.status(t, map[string]any{"mute": true})
	post(map[string]any{"body": map[string]any{"text": "@guest_2", "mentions": []any{"guest_2"}}})
	expect()
	b.status(t, map[string]any{"mute": false})
	b.result(t, "me", "dnd", map[string]any{"status": "dnd"})
	post(map[string]any{"body": map[string]any{"text": "@guest_2", "mentions": []any{"guest_2"}}})
	expect()
	// A room's mute leaves what it silences out of unread, but not mentions,
	// which still wake.
	b.result(t, "me", "online", map[string]any{"status": "online"})
	b.status(t, map[string]any{"room_id": "general", "mute": true})
	post(map[string]any{"body": map[string]any{"text": "chatter"}})
	expect()
	post(map[string]any{"body": map[string]any{"text": "@guest_2", "mentions": []any{"guest_2"}}})
	expect(delivery{"/mentions", float64(3), "high"})
}

// Registrations, with their keys, push_id, and scopes, survive a restart,
// and so do the VAPID key and the status and mutes the user set (§4.5). A
// stored status the server does not support loads as "".
func TestPushAndStatusSurviveRestart(t *testing.T) {
	memory := store.NewMemory()
	_, keys := testSubscription(t)
	if err := memory.Apply([]store.Entry{
		{Kind: entryUser, ID: "erin", Value: encodeJSON(users.Stored{Name: "Erin", Passkey: jsontext.Value(`{"handle":"aA=="}`)})},
		{Kind: entryUser, ID: "finn", Value: []byte(`{"name":"Finn","passkey":{"handle":"aA=="},"status":"invisible"}`)},
		{Kind: entryUser, ID: "gail", Value: []byte(`{"name":"Gail","passkey":{"handle":"aQ=="},"status":"away"}`)},
	}); err != nil {
		t.Fatal(err)
	}
	// A relay registration of version 10 is dropped (§4.9).
	if err := memory.Apply([]store.Entry{{Kind: entryPush, ID: "erin https://relay.example/erin", Value: []byte(`{"user":"erin","kind":"relay","url":"https://relay.example/erin","token":"tok","wake":["mentions","replies"]}`)}}); err != nil {
		t.Fatal(err)
	}
	app, httpServer, stop := startWithStore(t, memory, t.TempDir())
	_, frame := dialRaw(t, httpServer)
	key := frame["params"].(map[string]any)["push"].(map[string]any)["webpush"].(map[string]any)["vapid_key"]
	app.mu.Lock()
	erin := app.users.Get("erin")
	if relay := app.pushes.Get("erin", "https://relay.example/erin"); relay != nil {
		app.mu.Unlock()
		t.Fatalf("relay registration: %#v", relay)
	}
	subscription, _ := webpush.ParseKeys(keys["p256dh"].(string), keys["auth"].(string))
	app.pushes.Add(push.New(pushRegistration{
		User: "erin", Kind: "webpush", URL: "https://push.example/s", PushID: "p1", Keys: &subscription,
		Triggers: triggerJoined | triggerMentions, Renewed: time.Now(),
	}))
	if finn, gail := app.users.Get("finn"), app.users.Get("gail"); finn.Presence.Chosen != statusInvisible || gail.Presence.Chosen != statusNone || erin.Presence.Chosen != statusOnline {
		app.mu.Unlock()
		t.Fatalf("loaded statuses: erin %q finn %q gail %q", erin.Presence.Chosen, finn.Presence.Chosen, gail.Presence.Chosen)
	}
	erin.Presence.Chosen = statusDND
	app.users.Get("finn").Presence.Chosen = statusNone
	erin.Mute = muteState{Until: time.Now().Add(time.Hour)}
	erin.RoomMutes["general"] = muteState{Forever: true}
	app.users.Touch("erin")
	app.users.Touch("finn")
	app.unlock()
	stop()

	app, httpServer, _ = startWithStore(t, memory, t.TempDir())
	_, frame = dialRaw(t, httpServer)
	if again := frame["params"].(map[string]any)["push"].(map[string]any)["webpush"].(map[string]any)["vapid_key"]; again != key {
		t.Fatalf("VAPID key changed across a restart: %v then %v", key, again)
	}
	app.mu.RLock()
	erin = app.users.Get("erin")
	web := app.pushes.Get("erin", "https://push.example/s")
	if web == nil || web.Kind != "webpush" || web.PushID != "p1" || web.Triggers != triggerJoined|triggerMentions || web.Keys == nil || webpush.EncodeBase64URL(web.Keys.Auth) != keys["auth"] {
		t.Fatalf("webpush registration after restart: %#v", web)
	}
	if app.pushes.Len() != 1 {
		t.Fatalf("registrations after restart: %v", app.pushes)
	}
	if erin.Presence.Chosen != statusDND || app.users.Get("finn").Presence.Chosen != statusNone || !erin.Mute.Active(time.Now()) || !erin.RoomMutes["general"].Forever {
		t.Fatalf("status after restart: %q %q %v %v", erin.Presence.Chosen, app.users.Get("finn").Presence.Chosen, erin.Mute, erin.RoomMutes)
	}
	app.mu.RUnlock()
	var stored []string
	_ = memory.Load(func(e store.Entry) error {
		if e.Kind == entryPush {
			stored = append(stored, e.ID)
		}
		return nil
	})
	slices.Sort(stored)
	if !reflect.DeepEqual(stored, []string{"erin https://push.example/s"}) {
		t.Fatalf("stored registrations: %v", stored)
	}
	// A configured VAPID key replaces the stored one, and a malformed one
	// stops the server from starting.
	configured, _ := webpush.NewVAPIDKey()
	config := DefaultConfig()
	config.VAPIDPrivateKey = configured.Encoded()
	if app, _ := newTestServer(t, config); app.push.VAPID.Public != configured.Public {
		t.Fatal("the configured VAPID key is not used")
	}
	config.VAPIDPrivateKey = "nope"
	if _, err := Open(config); err == nil {
		t.Fatal("a malformed VAPID key was accepted")
	}
}

// A user gets at most maxPushesPerUserDay pushes a day, counting only
// those their endpoints accepted.
func TestPushesPerUserDay(t *testing.T) {
	relay := newTestRelay(t)
	app, httpServer := pushTestServer(t)
	a := dialTestClient(t, httpServer)
	dora := addAccount(t, app, "dora", a)
	addPush(app, dora, pushRegistration{URL: relay.URL + "/broken/missing", Triggers: defaultTriggers})
	mention := func() int {
		t.Helper()
		save(t, a, a.nextID("mention"), map[string]any{"body": map[string]any{"text": "@dora", "mentions": []any{"dora"}}})
		return len(relay.pushes(t, app, a))
	}
	// Refused deliveries count nothing (and 404 forgets the registration).
	if got := mention(); got != 1 {
		t.Fatalf("deliveries: %d", got)
	}
	app.mu.Lock()
	count := dora.pushDay.Count(time.Now())
	app.unlock()
	if count != 0 {
		t.Fatalf("a refused push counted: %d", count)
	}
	addPush(app, dora, pushRegistration{URL: relay.URL + "/dora", Triggers: defaultTriggers})
	if got := mention(); got != 1 {
		t.Fatalf("deliveries: %d", got)
	}
	app.mu.Lock()
	count = dora.pushDay.Count(time.Now())
	for range maxPushesPerUserDay - count {
		dora.pushDay.Accepted(time.Now())
	}
	app.unlock()
	if count != 1 {
		t.Fatalf("an accepted push counted %d", count)
	}
	if got := mention(); got != 0 {
		t.Fatalf("deliveries past the daily cap: %d", got)
	}
	// A new day starts over.
	app.mu.Lock()
	dora.pushDay = push.Day{}
	app.unlock()
	if got := mention(); got != 1 {
		t.Fatalf("deliveries on a new day: %d", got)
	}
}

// With push disabled, stored registrations are kept but not loaded;
// enabled again, they apply.
func TestDisabledPushIgnoresStoredRegistrations(t *testing.T) {
	memory := store.NewMemory()
	url := "https://push.example/erin"
	if err := memory.Apply([]store.Entry{
		{Kind: entryUser, ID: "erin", Value: encodeJSON(users.Stored{Name: "Erin", Passkey: jsontext.Value(`{"handle":"aA=="}`)})},
	}); err != nil {
		t.Fatal(err)
	}
	if err := memory.Apply(pushEntries(&pushRegistration{User: "erin", Kind: "webpush", URL: url, Keys: newTestKeys(), Triggers: defaultTriggers, Renewed: time.Now()})); err != nil {
		t.Fatal(err)
	}
	pushesOf := func(app *Server) int {
		app.mu.RLock()
		defer app.mu.RUnlock()
		return app.pushes.Len()
	}
	app, _, stop := startWith(t, memory, t.TempDir(), func(c *Config) { c.DisablePush = true })
	if pushes := pushesOf(app); pushes != 0 {
		t.Fatalf("with push disabled: %d registrations", pushes)
	}
	stop()
	app, _, _ = startWithStore(t, memory, t.TempDir())
	if pushes := pushesOf(app); pushes != 1 {
		t.Fatalf("with push enabled again: %d registrations", pushes)
	}
}

// A timed room mute that runs out changes what counts, so the count is
// taken again (§4.9.3, §4.5).
func TestRoomMuteExpiryRecounts(t *testing.T) {
	synctest.Test(t, testRoomMuteExpiryRecounts)
}

func testRoomMuteExpiryRecounts(t *testing.T) {
	config := DefaultConfig()
	config.AllowInsecurePush = true
	app, httpServer := newMemoryServer(t, config)
	relay := newMemoryRelay(t, app)
	clients := dialGroup(t, httpServer, 2)
	a, b := clients[0], clients[1]
	b.result(t, "push_register", "joined", webpushParams(t, relay.URL+"/b", map[string]any{"triggers": []any{"joined", "mentions"}}))
	goIdle(t, b)
	if frames := b.status(t, map[string]any{"room_id": "general", "mute": 1}); len(frames) != 1 {
		t.Fatalf("room mute echo: %#v", frames)
	}
	save(t, a, "post", map[string]any{"body": map[string]any{"text": "hi"}})
	b.notification(t, "message")
	if got := relay.pushes(t, app, a); len(got) != 0 {
		t.Fatalf("pushes while the room is muted: %#v", got)
	}
	time.Sleep(1200 * time.Millisecond)
	synctest.Wait()
	// Its end is sent to the user's connections (§4.5).
	expectMute(t, b, "general", false)
	b.expectQuiet(t)
	save(t, a, "mention", map[string]any{"body": map[string]any{"text": "@guest_2", "mentions": []any{"guest_2"}}})
	b.notification(t, "message")
	if got := relay.pushes(t, app, a); len(got) != 1 || got[0].payload["unread"] != float64(2) {
		t.Fatalf("push after the room mute ran out: %#v", got)
	}
}

// A wake list's names past the first maxTriggers, and names longer than
// maxTriggerBytes, are ignored rather than refused (§4.9).
func TestWakeNamesPastTheBoundsAreIgnored(t *testing.T) {
	app, httpServer := pushTestServer(t)
	a := dialTestClient(t, httpServer)
	endpoint := "http://127.0.0.1:1/p"
	wakeOf := func(id string, wake []any) triggers {
		t.Helper()
		a.result(t, "push_register", id, webpushParams(t, endpoint, map[string]any{"triggers": wake}))
		app.mu.RLock()
		defer app.mu.RUnlock()
		return app.pushes.Get(a.userID, endpoint).Triggers
	}
	many := make([]any, maxTriggers+4)
	for i := range many {
		many[i] = "ext:filler"
	}
	many[0], many[maxTriggers] = "replies", "mentions"
	if got := wakeOf("many", many); got != triggerReplies {
		t.Fatalf("wake of %d names: %v", len(many), got)
	}
	if got := wakeOf("long", []any{"mentions" + strings.Repeat(" ", maxTriggerBytes), "private"}); got != triggerPrivate {
		t.Fatalf("wake with a long name: %v", got)
	}
}

// private wakes the members of a private room for messages in its threads,
// joined or not (§4.9).
func TestPrivateWakesForThreadsOfJoinedRooms(t *testing.T) {
	relay := newTestRelay(t)
	app, httpServer := pushTestServer(t)
	a := dialTestClient(t, httpServer)
	carol := addAccount(t, app, "carol", a)
	addPush(app, carol, pushRegistration{URL: relay.URL + "/private", Triggers: triggerPrivate})
	addAccount(t, app, "dave", a)
	addPush(app, app.users.Get("dave"), pushRegistration{URL: relay.URL + "/dave", Triggers: triggerPrivate | triggerJoined})
	secret, _ := saveRoom(t, a, "secret", map[string]any{"title": "Secret", "private": true})
	a.request(t, "room_join", "add-carol", map[string]any{"room_id": secret, "user_id": "carol"})
	thread, _ := saveRoom(t, a, "thread", map[string]any{"parent_room_id": secret, "private": false})
	nested, _ := saveRoom(t, a, "nested", map[string]any{"parent_room_id": thread})
	relay.pushes(t, app, a)
	for i, room := range []string{thread, nested} {
		save(t, a, fmt.Sprint("post-", i), map[string]any{"room_id": room, "body": map[string]any{"text": "in a thread"}})
		got := relay.pushes(t, app, a)
		if !reflect.DeepEqual(paths(got), []string{"/private"}) || got[0].header.Get("Urgency") != "high" {
			t.Fatalf("a message in a thread of a private room carol joined woke %v", paths(got))
		}
	}
	// A public room's thread wakes no one for private.
	public, _ := saveRoom(t, a, "public-thread", map[string]any{"parent_room_id": "general"})
	save(t, a, "post-public", map[string]any{"room_id": public, "body": map[string]any{"text": "public"}})
	if got := relay.pushes(t, app, a); len(got) != 0 {
		t.Fatalf("a public thread woke %v", paths(got))
	}
}

// A mention in a private room wakes a member who wakes for mentions alone,
// and never someone outside it, mentioned or not (§4.9, §4.2.4).
func TestMentionsWakeInPrivateRooms(t *testing.T) {
	relay := newTestRelay(t)
	app, httpServer := pushTestServer(t)
	a := dialTestClient(t, httpServer)
	carol := addAccount(t, app, "carol", a)
	addPush(app, carol, pushRegistration{URL: relay.URL + "/carol", Triggers: triggerMentions})
	dave := addAccount(t, app, "dave", a)
	addPush(app, dave, pushRegistration{URL: relay.URL + "/dave", Triggers: triggerMentions})
	dm, _ := saveRoom(t, a, "dm", map[string]any{"private": true})
	a.request(t, "room_join", "add-carol", map[string]any{"room_id": dm, "user_id": "carol"})
	relay.pushes(t, app, a)
	save(t, a, "plain", map[string]any{"room_id": dm, "body": map[string]any{"text": "no mention"}})
	if got := relay.pushes(t, app, a); len(got) != 0 {
		t.Fatalf("a message without a mention woke %v", paths(got))
	}
	save(t, a, "mention", map[string]any{"room_id": dm, "body": map[string]any{"text": "@carol @dave look", "mentions": []any{"carol", "dave"}}})
	got := relay.pushes(t, app, a)
	if !reflect.DeepEqual(paths(got), []string{"/carol"}) || got[0].header.Get("Urgency") != "high" {
		t.Fatalf("a mention in a private room woke %v", paths(got))
	}
	if message, _ := got[0].payload["message"].(map[string]any); message["room_id"] != dm {
		t.Fatalf("pushed %#v", got[0].payload)
	}
}

// unreadState is u's unread count as kept, and as counted again from the
// log.
func unreadState(app *Server, u *userState) (kept, fresh int) {
	app.mu.Lock()
	defer app.unlock()
	now := time.Now()
	kept = app.unreadLocked(u, now)
	u.unread = nil
	return kept, app.unreadLocked(u, now)
}

// Muting or unmuting a room takes the unread counts of its threads again,
// which the mute silences too (§4.9, §4.5).
func TestRoomMuteRecountsThreads(t *testing.T) {
	relay := newTestRelay(t)
	app, httpServer := pushTestServer(t)
	a := dialTestClient(t, httpServer)
	carol := addAccount(t, app, "carol", a)
	addPush(app, carol, pushRegistration{URL: relay.URL + "/carol", Triggers: triggerMentions})
	thread, _ := saveRoom(t, a, "thread", map[string]any{"parent_room_id": "general", "title": "T"})
	a.request(t, "room_join", "add-carol", map[string]any{"room_id": thread, "user_id": "carol"})
	save(t, a, "p1", map[string]any{"room_id": thread, "body": map[string]any{"text": "one"}})
	save(t, a, "p2", map[string]any{"room_id": thread, "body": map[string]any{"text": "two"}})
	relay.pushes(t, app, a)
	if kept, fresh := unreadState(app, carol); kept != 2 || fresh != 2 {
		t.Fatalf("before the mute: kept %d, counted %d", kept, fresh)
	}
	for _, mute := range []apron.Mute{apron.MuteFor(0), {State: apron.Unmuted}} {
		app.mu.Lock()
		app.applyStatusLocked(nil, carol, statusUpdate{roomID: "general", scoped: true, set: mute})
		app.unlock()
		want := 2
		if mute.State == apron.Muted {
			want = 0
		}
		if got := relay.pushes(t, app, a); len(got) != 0 {
			t.Fatalf("pushes after mute %v: %#v", mute, got)
		}
		if kept, fresh := unreadState(app, carol); kept != want || fresh != want {
			t.Fatalf("after mute %v: kept %d, counted %d, want %d", mute, kept, fresh, want)
		}
	}
}

// Leaving a private room takes the unread counts of its threads again: a
// thread the user could see there, and was mentioned in without joining,
// no longer counts (§4.9).
func TestLeavingPrivateRoomRecountsThreads(t *testing.T) {
	relay := newTestRelay(t)
	app, httpServer := pushTestServer(t)
	a := dialTestClient(t, httpServer)
	carol := addAccount(t, app, "carol", a)
	addPush(app, carol, pushRegistration{URL: relay.URL + "/carol", Triggers: triggerReplies})
	secret, _ := saveRoom(t, a, "secret", map[string]any{"title": "Secret", "private": true})
	a.request(t, "room_join", "add-carol", map[string]any{"room_id": secret, "user_id": "carol"})
	thread, _ := saveRoom(t, a, "thread", map[string]any{"parent_room_id": secret, "private": false})
	save(t, a, "ping", map[string]any{"room_id": thread, "body": map[string]any{"text": "@carol", "mentions": []any{"carol"}}})
	relay.pushes(t, app, a)
	if kept, fresh := unreadState(app, carol); kept != 1 || fresh != 1 {
		t.Fatalf("before leaving: kept %d, counted %d", kept, fresh)
	}
	a.request(t, "room_leave", "remove-carol", map[string]any{"room_id": secret, "user_id": "carol"})
	if got := relay.pushes(t, app, a); len(got) != 0 {
		t.Fatalf("pushes after leaving: %#v", got)
	}
	if kept, fresh := unreadState(app, carol); kept != 0 || fresh != 0 {
		t.Fatalf("after leaving: kept %d, counted %d", kept, fresh)
	}
}

// Shutdown stops the timers that end timed mutes and send coalesced
// statuses.
func TestShutdownStopsTimers(t *testing.T) {
	relay := newTestRelay(t)
	app, httpServer := pushTestServer(t)
	a := dialTestClient(t, httpServer)
	dora := addAccount(t, app, "dora", a)
	addPush(app, dora, pushRegistration{URL: relay.URL + "/dora", Triggers: triggerMentions})
	app.mu.Lock()
	now := time.Now()
	app.users.SetMute(dora, "", muteState{Until: now.Add(time.Hour)})
	app.users.SetMute(dora, "general", muteState{Until: now.Add(time.Hour)})
	dora.Presence.SetPublishLimit(rate.NewLimiter(rate.Every(time.Hour), 0))
	dora.Presence.Chosen = statusNone
	app.announceStatusLocked(dora)
	pending := app.users.Pending(dora.id) == 3
	app.unlock()
	if !pending {
		t.Fatal("timers not pending")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := app.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown with pending timers: %v", err)
	}
	app.mu.Lock()
	defer app.mu.Unlock()
	app.users.ScheduleMutes(dora)
	if pending := app.users.Pending(dora.id); pending != 0 {
		t.Fatalf("timers after shutdown: %d", pending)
	}
}

// A stored registration of a kind the server does not implement, such as
// one a newer server stored, is not loaded, and stays in the store for a
// server that implements it again; one of a kind the server retired,
// relay, is deleted.
func TestStoredRegistrationOfUnknownKind(t *testing.T) {
	memory := store.NewMemory()
	if err := memory.Apply([]store.Entry{
		{Kind: entryUser, ID: "erin", Value: encodeJSON(users.Stored{Name: "Erin", Passkey: jsontext.Value(`{"handle":"aA=="}`)})},
	}); err != nil {
		t.Fatal(err)
	}
	if err := memory.Apply(pushEntries(
		&pushRegistration{User: "erin", Kind: push.WebPush, URL: "https://push.example/erin", Keys: newTestKeys(), Triggers: defaultTriggers, Renewed: time.Now()},
		&pushRegistration{User: "erin", Kind: "relay", URL: "https://relay.example/erin", Triggers: defaultTriggers, Renewed: time.Now()},
		&pushRegistration{User: "erin", Kind: "future", URL: "https://future.example/erin", Triggers: defaultTriggers, Renewed: time.Now()},
	)); err != nil {
		t.Fatal(err)
	}
	app, _, stop := startWith(t, memory, t.TempDir(), func(*Config) {})
	app.mu.RLock()
	loaded := app.pushes.Len()
	app.mu.RUnlock()
	if loaded != 1 {
		t.Fatalf("%d registrations loaded", loaded)
	}
	stop()
	var stored []string
	if err := memory.Load(func(e store.Entry) error {
		if e.Kind == entryPush {
			stored = append(stored, e.ID)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(stored)
	want := []string{push.Key("erin", "https://future.example/erin"), push.Key("erin", "https://push.example/erin")}
	if !slices.Equal(stored, want) {
		t.Fatalf("stored registrations: %v, want %v", stored, want)
	}
}

// unreadTestServer is a server in a synctest bubble that pushes to relay,
// whose connections are not pinged for as long as a test waits, and two
// guests, a and b: b has registered relay's /badge with the trigger
// unread, and push_id badge, and its /mentions with mentions. configure
// changes the config first.
func unreadTestServer(t *testing.T, configure ...func(*Config)) (app *Server, relay *testRelay, a, b *testClient) {
	t.Helper()
	config := DefaultConfig()
	config.AllowInsecurePush = true
	config.PingInterval, config.PingTimeout = time.Hour, time.Hour
	for _, f := range configure {
		f(&config)
	}
	app, httpServer := newMemoryServer(t, config)
	relay = newMemoryRelay(t, app)
	clients := dialGroup(t, httpServer, 2)
	a, b = clients[0], clients[1]
	b.result(t, "push_register", "badge", webpushParams(t, relay.URL+"/badge", map[string]any{"push_id": "badge", "triggers": []any{"unread"}}))
	b.result(t, "push_register", "mentions", webpushParams(t, relay.URL+"/mentions", map[string]any{"triggers": []any{"mentions"}}))
	return app, relay, a, b
}

// unreadPushes waits d, then returns the pushes made since the last call
// (relay.pushes), after a's and b's requests. It takes what a and b were
// sent first: the server closes a connection that does not take a frame
// within its WriteTimeout, and net.Pipe holds none.
func unreadPushes(t *testing.T, app *Server, relay *testRelay, a, b *testClient, d time.Duration) []relayRequest {
	t.Helper()
	a.drain(t)
	b.drain(t)
	time.Sleep(d)
	synctest.Wait()
	b.drain(t)
	return relay.pushes(t, app, a)
}

// readIn moves c's read cursor in a room to a message (§4.6), and takes
// the activity that echoes it to c.
func readIn(t *testing.T, c *testClient, roomID, messageID string) {
	t.Helper()
	c.write(t, map[string]any{"method": "activity", "params": map[string]any{"room_id": roomID, "read_message_id": messageID}})
	c.notification(t, "activity")
}

// The trigger unread (§4.9.2) pushes each change of the user's unread
// count, without a message and with Urgency normal, whether or not the
// user attends a connection, and the read cursors that move (§4.9.3):
// changes are coalesced, at most one look every unreadPushInterval, which
// pushes only the latest count, and the latest cursor of each room. A
// registration without the trigger gets none of them.
func TestPushUnreadTrigger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app, relay, a, b := unreadTestServer(t)
		post := func(roomID, text string) string {
			t.Helper()
			id, _ := save(t, a, a.nextID("post"), map[string]any{"room_id": roomID, "body": map[string]any{"text": text}})
			if roomID == "general" {
				b.notification(t, "message")
			}
			return id
		}
		// expect checks the pushes made since: all to /badge, with
		// Urgency normal, and their payloads, in any order.
		expect := func(d time.Duration, want ...map[string]any) {
			t.Helper()
			var payloads []map[string]any
			for _, request := range unreadPushes(t, app, relay, a, b, d) {
				if request.path != "/badge" || request.header.Get("Urgency") != "normal" {
					t.Fatalf("a push to %s with Urgency %q: %#v", request.path, request.header.Get("Urgency"), request.payload)
				}
				payloads = append(payloads, request.payload)
			}
			key := func(p map[string]any) string { return fmt.Sprint(p["read"]) }
			slices.SortFunc(payloads, func(x, y map[string]any) int { return strings.Compare(key(x), key(y)) })
			slices.SortFunc(want, func(x, y map[string]any) int { return strings.Compare(key(x), key(y)) })
			if len(payloads) != len(want) || len(want) > 0 && !reflect.DeepEqual(payloads, want) {
				t.Fatalf("payloads %#v, want %#v", payloads, want)
			}
		}
		count := func(n float64) map[string]any { return map[string]any{"push_id": "badge", "unread": n} }
		read := func(n float64, roomID, messageID string) map[string]any {
			return map[string]any{"push_id": "badge", "unread": n, "read": map[string]any{"room_id": roomID, "read_message_id": messageID}}
		}

		// A new message, while b attends a connection: after
		// unreadPushDelay, the count alone.
		post("general", "one")
		expect(0)
		expect(unreadPushDelay, count(1))
		// Changes within unreadPushInterval wait for its end, and push
		// only the latest count.
		post("general", "two")
		three := post("general", "three")
		expect(unreadPushDelay)
		expect(unreadPushInterval, count(3))
		// A read on another device: its cursor, with the count.
		readIn(t, b, "general", three)
		a.notification(t, "activity")
		expect(unreadPushInterval, read(0, "general", three))
		// A count that did not change is not pushed again: b's own
		// message moves its read position, which is past every message.
		save(t, b, "own", map[string]any{"body": map[string]any{"text": "mine"}})
		a.notification(t, "message")
		expect(unreadPushInterval)

		// Cursors moved in quick succession: the latest of each room is
		// pushed, each in a push of its own, and none is lost.
		four := post("general", "four")
		five := post("general", "five")
		ops, _ := saveRoom(t, a, "ops", map[string]any{"title": "Ops"})
		elsewhere := post(ops, "elsewhere")
		readIn(t, b, "general", four)
		readIn(t, b, ops, elsewhere)
		readIn(t, b, "general", five)
		expect(unreadPushInterval, read(0, "general", five), read(0, ops, elsewhere))
		expect(unreadPushInterval)
	})
}

// A user who moves read cursors in many rooms at once is pushed at most
// unreadPushesPerLook of them at each look, every unreadPushInterval, and
// the cursors left at later looks: none is dropped.
func TestPushUnreadReadsOfManyRooms(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app, relay, a, b := unreadTestServer(t)
		want := make(map[string]string)
		for i := range unreadPushesPerLook + 2 {
			roomID, _ := saveRoom(t, a, a.nextID("room"), map[string]any{"title": "Room " + formatID(int64(i))})
			id, _ := save(t, a, a.nextID("post"), map[string]any{"room_id": roomID, "body": map[string]any{"text": "hi"}})
			want[roomID] = id
		}
		for roomID, id := range want {
			readIn(t, b, roomID, id)
		}
		got := make(map[string]string)
		take := func(d time.Duration) int {
			t.Helper()
			pushes := unreadPushes(t, app, relay, a, b, d)
			for _, request := range pushes {
				read, _ := request.payload["read"].(map[string]any)
				if request.path != "/badge" || read == nil || request.payload["unread"] != float64(0) {
					t.Fatalf("push to %s: %#v", request.path, request.payload)
				}
				got[read["room_id"].(string)] = read["read_message_id"].(string)
			}
			return len(pushes)
		}
		if n := take(unreadPushDelay); n != unreadPushesPerLook {
			t.Fatalf("first look: %d pushes", n)
		}
		if n := take(unreadPushDelay); n != 0 {
			t.Fatalf("pushes before unreadPushInterval: %d", n)
		}
		if n := take(unreadPushInterval); n != 2 {
			t.Fatalf("second look: %d pushes", n)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("cursors pushed %v, want %v", got, want)
		}
	})
}

// A message's push to a registration with unread carries the count, which
// its look does not push again; other registrations with unread get it
// alone. Pushes of the count stop once the user's pushes today reach
// maxUnreadPushesPerUserDay, and the pushes of messages go on.
func TestPushUnreadWithMessages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app, relay, a, b := unreadTestServer(t)
		b.result(t, "push_register", "both", webpushParams(t, relay.URL+"/both", map[string]any{"triggers": []any{"mentions", "unread"}}))
		goIdle(t, b)
		mention := func() {
			t.Helper()
			save(t, a, a.nextID("mention"), map[string]any{"body": map[string]any{"text": "@guest_2", "mentions": []any{"guest_2"}}})
			b.notification(t, "message")
		}
		mention()
		got := unreadPushes(t, app, relay, a, b, 0)
		if len(got) != 2 || got[0].path != "/both" || got[1].path != "/mentions" || got[0].header.Get("Urgency") != "high" ||
			got[0].payload["message"] == nil || got[0].payload["unread"] != float64(1) {
			t.Fatalf("pushes of a mention: %#v", got)
		}
		got = unreadPushes(t, app, relay, a, b, unreadPushDelay)
		if len(got) != 1 || got[0].path != "/badge" || !reflect.DeepEqual(got[0].payload, map[string]any{"push_id": "badge", "unread": float64(1)}) {
			t.Fatalf("pushes of the count: %#v", got)
		}
		app.mu.Lock()
		user := app.users.Get(b.userID)
		for range maxUnreadPushesPerUserDay - user.pushDay.Count(time.Now()) {
			user.pushDay.Accepted(time.Now())
		}
		app.unlock()
		mention()
		got = unreadPushes(t, app, relay, a, b, unreadPushInterval)
		if !reflect.DeepEqual(paths(got), []string{"/both", "/mentions"}) || got[0].payload["unread"] != float64(2) {
			t.Fatalf("pushes past the day's pushes of the count: %#v", got)
		}
	})
}

// A push of the unread trigger that the endpoint fails does not count as
// the registration's count, which the next look pushes again; its read
// cursor waits for the next look, until it failed maxUnreadReadFailures
// times.
func TestPushUnreadFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app, relay, a, b := unreadTestServer(t)
		b.result(t, "push_unregister", "no-badge", map[string]any{"url": relay.URL + "/badge"})
		b.result(t, "push_register", "flaky", webpushParams(t, relay.URL+"/flaky", map[string]any{"triggers": []any{"unread"}}))
		relay.failing.Store(true)
		id, _ := save(t, a, "post", map[string]any{"body": map[string]any{"text": "one"}})
		b.notification(t, "message")
		readIn(t, b, "general", id)
		want := map[string]any{"unread": float64(0), "read": map[string]any{"room_id": "general", "read_message_id": id}}
		for i := range maxUnreadReadFailures {
			d := unreadPushInterval
			if i == 0 {
				d = unreadPushDelay
			}
			if got := unreadPushes(t, app, relay, a, b, d); len(got) != 1 || !reflect.DeepEqual(got[0].payload, want) {
				t.Fatalf("attempt %d: %#v", i, got)
			}
		}
		if got := unreadPushes(t, app, relay, a, b, unreadPushInterval); len(got) != 0 {
			t.Fatalf("pushes after %d failures: %#v", maxUnreadReadFailures, got)
		}
		// The count was never accepted: a look pushes it, once accepted.
		relay.failing.Store(false)
		own := func(id string) {
			t.Helper()
			save(t, b, id, map[string]any{"body": map[string]any{"text": "mine"}})
			a.notification(t, "message")
		}
		own("own-1")
		if got := unreadPushes(t, app, relay, a, b, unreadPushInterval); len(got) != 1 || !reflect.DeepEqual(got[0].payload, map[string]any{"unread": float64(0)}) {
			t.Fatalf("the count after the failures: %#v", got)
		}
		own("own-2")
		if got := unreadPushes(t, app, relay, a, b, unreadPushInterval); len(got) != 0 {
			t.Fatalf("the count again: %#v", got)
		}
	})
}

// A read cursor whose push was dropped before it reached the endpoint
// waits for the next look however often that happens; one that failed
// there, until it failed maxUnreadReadFailures times; neither once the
// user's cursor in the room moved past it, nor when a later one of the
// room's is pending.
func TestPushUnreadReadSettled(t *testing.T) {
	app, httpServer := pushTestServer(t)
	clients := dialGroup(t, httpServer, 2)
	a, b := clients[0], clients[1]
	b.result(t, "push_register", "badge", webpushParams(t, "http://push.example/badge", map[string]any{"triggers": []any{"unread"}}))
	first, _ := save(t, a, "first", map[string]any{"body": map[string]any{"text": "one"}})
	second, _ := save(t, a, "second", map[string]any{"body": map[string]any{"text": "two"}})
	b.drain(t)
	readIn(t, b, "general", first)
	app.mu.Lock()
	defer app.unlock()
	u := app.users.Get(b.userID)
	pending := func() (pendingRead, bool) {
		read, ok := u.unreadPush.reads["general"]
		u.unreadPush = unreadPushState{}
		return read, ok
	}
	if read, ok := pending(); !ok || read != (pendingRead{messageID: first}) {
		t.Fatalf("pending after a read: %#v", read)
	}
	read := pendingRead{messageID: first}
	for range 10 {
		app.readSettledLocked(u, read, "general", webpush.Dropped)
		if got, ok := pending(); !ok || got != read {
			t.Fatalf("pending after a drop: %#v", got)
		}
	}
	for i := range maxUnreadReadFailures {
		app.readSettledLocked(u, read, "general", http.StatusServiceUnavailable)
		got, ok := pending()
		if i == maxUnreadReadFailures-1 {
			if ok {
				t.Fatalf("pending after %d failures: %#v", i+1, got)
			}
			break
		}
		if !ok || got.failures != i+1 {
			t.Fatalf("pending after %d failures: %#v", i+1, got)
		}
		read = got
	}
	for _, status := range []int{http.StatusCreated, http.StatusGone, http.StatusNotFound} {
		app.readSettledLocked(u, pendingRead{messageID: first}, "general", status)
		if got, ok := pending(); ok {
			t.Fatalf("pending after %d: %#v", status, got)
		}
	}
	u.unreadPush.add("general", pendingRead{messageID: second})
	app.readSettledLocked(u, pendingRead{messageID: first}, "general", webpush.Dropped)
	if got, ok := pending(); !ok || got.messageID != second {
		t.Fatalf("a later cursor pending: %#v", got)
	}
	logID, _ := strconv.ParseInt(second, 10, 64)
	app.rooms.Read(app.rooms.Get("general"), u.id, rooms.Cursor{From: u.from(), MessageID: second, ID: logID})
	app.readSettledLocked(u, pendingRead{messageID: first}, "general", webpush.Dropped)
	if got, ok := pending(); ok {
		t.Fatalf("pending after the cursor moved past it: %#v", got)
	}
}

// A user whose pushes today reached maxUnreadPushesPerUserDay gets the
// read cursors left on the next UTC day, within unreadPushJitter of its
// start.
func TestPushUnreadNextDay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app, relay, a, b := unreadTestServer(t, func(c *Config) { c.PingInterval = 48 * time.Hour })
		id, _ := save(t, a, "post", map[string]any{"body": map[string]any{"text": "one"}})
		b.notification(t, "message")
		app.mu.Lock()
		user := app.users.Get(b.userID)
		for range maxUnreadPushesPerUserDay {
			user.pushDay.Accepted(time.Now())
		}
		app.unlock()
		readIn(t, b, "general", id)
		if got := unreadPushes(t, app, relay, a, b, unreadPushDelay); len(got) != 0 {
			t.Fatalf("pushes past the day's: %#v", got)
		}
		midnight := time.Now().UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
		if got := unreadPushes(t, app, relay, a, b, time.Until(midnight)-time.Second); len(got) != 0 {
			t.Fatalf("pushes before the next day: %#v", got)
		}
		got := unreadPushes(t, app, relay, a, b, unreadPushJitter+2*time.Second)
		if len(got) != 1 || got[0].path != "/badge" || got[0].payload["read"] == nil {
			t.Fatalf("pushes on the next day: %#v", got)
		}
	})
}

// History retention changes the counts, which a look pushes.
func TestPushUnreadAfterRetention(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app, relay, a, b := unreadTestServer(t, func(c *Config) {
			c.HistoryRecords = 3
			c.pace.Interval = 24 * time.Hour
		})
		for i := range 6 {
			save(t, a, a.nextID("post"), map[string]any{"body": map[string]any{"text": "post " + formatID(int64(i))}})
			b.notification(t, "message")
		}
		got := unreadPushes(t, app, relay, a, b, unreadPushDelay)
		if len(got) != 1 || got[0].payload["unread"] != float64(6) {
			t.Fatalf("pushes of six messages: %#v", got)
		}
		retainNow(app, time.Now())
		got = unreadPushes(t, app, relay, a, b, unreadPushInterval)
		if len(got) != 1 || got[0].payload["unread"] != float64(3) {
			t.Fatalf("pushes after retention: %#v", got)
		}
	})
}

// A new message that does not count toward a user's unread, such as one in
// a room they muted, holds no look at their count.
func TestPushUnreadOnlyWhatCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app, relay, a, b := unreadTestServer(t)
		pending := func() int {
			app.mu.RLock()
			defer app.mu.RUnlock()
			return app.users.Pending(b.userID)
		}
		if frames := b.status(t, map[string]any{"room_id": "general", "mute": true}); len(frames) != 1 {
			t.Fatalf("room mute echo: %#v", frames)
		}
		unreadPushes(t, app, relay, a, b, unreadPushInterval)
		if n := pending(); n != 0 {
			t.Fatalf("timers pending after the look: %d", n)
		}
		save(t, a, "muted", map[string]any{"body": map[string]any{"text": "chatter"}})
		b.notification(t, "message")
		if n := pending(); n != 0 {
			t.Fatalf("a message in a muted room held a look: %d", n)
		}
		save(t, a, "mention", map[string]any{"body": map[string]any{"text": "@guest_2", "mentions": []any{"guest_2"}}})
		b.notification(t, "message")
		if n := pending(); n != 1 {
			t.Fatalf("a mention held no look: %d", n)
		}
	})
}
