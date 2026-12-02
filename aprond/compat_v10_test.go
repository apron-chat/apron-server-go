package aprond

// compat_v10: this file tests what the server does for clients of protocol
// version 10 with Config.V10Compat (SERVER.md, Version 10
// compatibility), and that version 11 is the same either way. It goes with
// the compatibility.

import (
	"maps"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/apron-chat/apron-server-go/apron/conformance"
)

// v10TestServer is a push test server with the version 10 compatibility,
// or without it, the default.
func v10TestServer(t *testing.T, disable bool) (*Server, *httptest.Server) {
	t.Helper()
	config := DefaultConfig()
	config.AllowInsecurePush = true
	config.V10Compat = !disable
	return newTestServer(t, config)
}

// The server frame carries version 10's push.webpush.key and push.wake
// unless the compatibility is off, beside version 11's fields, which are
// the same either way; with them, it still conforms to the schema.
func TestV10CompatServerFrame(t *testing.T) {
	v11 := func(push map[string]any) map[string]any {
		web := push["webpush"].(map[string]any)
		hook := push["webhook"].(map[string]any)
		return map[string]any{
			"webpush": []any{keysOf(web), web["triggers"], len(web["vapid_key"].(string))},
			"webhook": []any{keysOf(hook), hook["triggers"], hook["modes"], len(hook["signature_keys"].([]any))},
		}
	}
	frames := make(map[bool]map[string]any)
	for _, disable := range []bool{false, true} {
		_, httpServer := v10TestServer(t, disable)
		_, frame := dialRaw(t, httpServer)
		for _, violation := range conformance.ValidateSchema(frame, "ServerFrame") {
			t.Errorf("server frame, disable %v: %s", disable, violation)
		}
		frames[disable] = frame["params"].(map[string]any)["push"].(map[string]any)
	}
	on, off := frames[false], frames[true]
	web := on["webpush"].(map[string]any)
	// wake is webpush's triggers but unread, which version 10 did not
	// have.
	if web["key"] != web["vapid_key"] || !reflect.DeepEqual(on["wake"], []any{"mentions", "replies", "private", "joined"}) ||
		!reflect.DeepEqual(web["triggers"], []any{"mentions", "replies", "private", "joined", "unread"}) || !reflect.DeepEqual(keysOf(on), []string{"wake", "webhook", "webpush"}) {
		t.Fatalf("push with version 10's names: %#v", on)
	}
	if !reflect.DeepEqual(keysOf(off), []string{"webhook", "webpush"}) || !reflect.DeepEqual(keysOf(off["webpush"]), []string{"triggers", "vapid_key"}) {
		t.Fatalf("push without version 10's names: %#v", off)
	}
	delete(on, "wake")
	delete(web, "key")
	if !reflect.DeepEqual(v11(on), v11(off)) {
		t.Fatalf("version 11's push: %#v with version 10's names, %#v without", v11(on), v11(off))
	}

	// The protocol's fixture with version 10's names still conforms.
	fixtures := loadPushFixtures(t)
	for _, c := range fixtures.Servers {
		if c.Name != "webpush-and-webhook" {
			continue
		}
		push := maps.Clone(c.Frame["params"].(map[string]any)["push"].(map[string]any))
		webpush := maps.Clone(push["webpush"].(map[string]any))
		webpush["key"] = webpush["vapid_key"]
		push["webpush"], push["wake"] = webpush, webpush["triggers"]
		withExtras := map[string]any{"method": "server", "params": map[string]any{"apron": 11.0, "auth": []any{"token"}, "push": push}}
		if violations := conformance.ValidateSchema(withExtras, "ServerFrame"); len(violations) > 0 {
			t.Fatalf("the fixture with version 10's names: %v", violations)
		}
	}
}

// With the compatibility, the default, push_register reads version 10's
// keys and wake when subscription_keys and triggers are absent, and ignores
// them beside them; such a registration is pushed to, signed with the key
// webpush.key names. A webpush registration whose wake selects nothing the
// server supports removes the caller's registration of its url and answers
// {"state": "on"}; triggers that select nothing stay invalid_params.
func TestV10CompatPushRegister(t *testing.T) {
	relay := newTestRelay(t)
	app, httpServer := v10TestServer(t, false)
	c, frame := dialRaw(t, httpServer)
	guestAuth(t, c)
	key := frame["params"].(map[string]any)["push"].(map[string]any)["webpush"].(map[string]any)["key"].(string)
	browser, keys := testSubscription(t)
	endpoint := relay.URL + "/v10"
	registration := func() *pushRegistration {
		app.mu.RLock()
		defer app.mu.RUnlock()
		return app.pushes.Get(c.userID, endpoint)
	}
	on := map[string]any{"state": "on"}

	if result := c.result(t, "push_register", "v10", map[string]any{"kind": "webpush", "url": endpoint, "push_id": "v10-1", "keys": keys, "wake": []any{"mentions"}}); !reflect.DeepEqual(result, on) {
		t.Fatalf("result with version 10's names: %#v", result)
	}
	if p := registration(); p == nil || p.Keys == nil || p.Triggers != triggerMentions {
		t.Fatalf("a registration with version 10's names: %#v", p)
	}
	goIdle(t, c)
	poster := dialTestClient(t, httpServer)
	expectMembership(t, c, "general", poster.userID, true)
	mention := func(id string) {
		t.Helper()
		save(t, poster, id, map[string]any{"body": map[string]any{"text": "@guest_1", "mentions": []any{"guest_1"}}})
		c.notification(t, "message")
	}
	mention("mention")
	got := relay.pushes(t, app, poster)
	if !reflect.DeepEqual(paths(got), []string{"/v10"}) {
		t.Fatalf("deliveries: %v", paths(got))
	}
	if _, k, _ := strings.Cut(got[0].header.Get("Authorization"), ", k="); k != key {
		t.Fatalf("Authorization %q, not signed with webpush.key %q", got[0].header.Get("Authorization"), key)
	}
	if payload := decryptPush(t, got[0].body, browser, mustDecode(t, keys["auth"].(string))); !strings.Contains(string(payload), `"push_id":"v10-1"`) {
		t.Fatalf("payload: %s", payload)
	}

	// Beside the new names, the old ones are ignored.
	c.result(t, "push_register", "both", map[string]any{"kind": "webpush", "url": endpoint, "subscription_keys": keys, "keys": "ignored", "triggers": []any{"replies"}, "wake": "ignored"})
	if p := registration(); p == nil || p.Keys == nil || p.Triggers != triggerReplies {
		t.Fatalf("a registration with both names: %#v", p)
	}
	c.result(t, "push_register", "both-wake-empty", map[string]any{"kind": "webpush", "url": endpoint, "subscription_keys": keys, "triggers": []any{"mentions"}, "wake": []any{}})
	if p := registration(); p == nil || p.Triggers != triggerMentions {
		t.Fatalf("a registration with triggers beside an empty wake: %#v", p)
	}

	// Triggers that select nothing are invalid_params, and so is a wake
	// that selects nothing with what a registration may not have: either
	// leaves the registration.
	for i, params := range []map[string]any{
		{"kind": "webpush", "url": endpoint, "subscription_keys": keys, "triggers": []any{}},
		{"kind": "webpush", "url": endpoint, "keys": keys, "triggers": []any{"badge"}, "wake": []any{"mentions"}},
		{"kind": "webpush", "url": endpoint, "keys": keys, "wake": nil},
		{"kind": "webpush", "url": endpoint, "keys": keys, "wake": "mentions"},
		{"kind": "webpush", "url": endpoint, "wake": []any{}},
		{"kind": "webpush", "url": endpoint, "keys": "abc", "wake": []any{}},
		{"kind": "webpush", "url": endpoint, "keys": keys, "push_id": "dot.ted", "wake": []any{}},
		{"kind": "webpush", "url": "ftp://push.example/v10", "keys": keys, "wake": []any{}},
	} {
		c.expectError(t, "push_register", "bad-"+formatID(int64(i)), params, CodeInvalidParams)
	}
	if registration() == nil {
		t.Fatal("a refused registration removed the url's")
	}

	// A wake that selects nothing the server supports woke for nothing in
	// version 10: it removes the registration, whichever names made it, and
	// nothing is pushed to the url.
	// Version 10 had no unread, which wake does not select.
	for i, wake := range [][]any{{}, {"badge"}, {"ext:foo"}, {"badge", "records", "unknown"}, {"unread"}} {
		id := formatID(int64(i))
		if i%2 == 0 {
			c.result(t, "push_register", "again-"+id, map[string]any{"kind": "webpush", "url": endpoint, "subscription_keys": keys, "triggers": []any{"mentions"}})
		} else {
			c.result(t, "push_register", "again-"+id, map[string]any{"kind": "webpush", "url": endpoint, "keys": keys, "wake": []any{"mentions"}})
		}
		if registration() == nil {
			t.Fatalf("registered again %d: none", i)
		}
		if result := c.result(t, "push_register", "nothing-"+id, map[string]any{"kind": "webpush", "url": endpoint, "push_id": "v10-1", "keys": keys, "wake": wake}); !reflect.DeepEqual(result, on) {
			t.Fatalf("result of wake %v: %#v", wake, result)
		}
		if p := registration(); p != nil {
			t.Fatalf("wake %v kept the registration: %#v", wake, p)
		}
	}
	// Of a wake with unread, the other triggers are kept.
	c.result(t, "push_register", "with-unread", map[string]any{"kind": "webpush", "url": endpoint, "keys": keys, "wake": []any{"unread", "mentions"}})
	if p := registration(); p == nil || p.Triggers != triggerMentions {
		t.Fatalf("triggers of wake [unread mentions]: %#v", p)
	}
	// Another spelling of the url is the same registration; without one,
	// the result is the same, and nothing is registered.
	c.result(t, "push_register", "spelled", map[string]any{"kind": "webpush", "url": endpoint, "keys": keys, "wake": []any{"mentions"}})
	if result := c.result(t, "push_register", "spelled-nothing", map[string]any{"kind": "webpush", "url": strings.ToUpper(relay.URL[:8]) + relay.URL[8:] + "/v10", "keys": keys, "wake": []any{}}); !reflect.DeepEqual(result, on) || registration() != nil {
		t.Fatalf("another spelling: %#v, registration %#v", result, registration())
	}
	if result := c.result(t, "push_register", "none", map[string]any{"kind": "webpush", "url": endpoint, "keys": keys, "wake": []any{}}); !reflect.DeepEqual(result, on) || registration() != nil {
		t.Fatalf("no registration: %#v, registration %#v", result, registration())
	}
	mention("after")
	if got := relay.pushes(t, app, poster); len(got) != 0 {
		t.Fatalf("pushed after a wake for nothing: %v", paths(got))
	}
}

// A webhook, a kind version 10 did not have, takes wake for triggers too,
// but a wake that selects nothing is invalid_params, as triggers are.
func TestV10CompatWebhookWake(t *testing.T) {
	app, httpServer, _, _, token := webhookTestServer(t, func(c *Config) { c.V10Compat = true })
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	robo.drain(t)
	robo.expectError(t, "push_register", "empty", map[string]any{"kind": "webhook", "url": bot.URL + "/a", "wake": []any{}}, CodeInvalidParams)
	none(t, bot.verifications, "verification")
	v10 := registerHook(t, robo, bot, "/v10", map[string]any{"wake": []any{"joined"}})
	next(t, bot.verifications, "verification")
	both := registerHook(t, robo, bot, "/both", map[string]any{"triggers": []any{"replies"}, "wake": []any{"joined"}})
	next(t, bot.verifications, "verification")
	app.mu.RLock()
	v, b := app.pushes.Endpoint(v10["endpoint_id"].(string)), app.pushes.Endpoint(both["endpoint_id"].(string))
	app.mu.RUnlock()
	if v.Triggers != triggerJoined || b.Triggers != triggerReplies {
		t.Fatalf("triggers from wake %v, from triggers beside wake %v", v.Triggers.Names(), b.Triggers.Names())
	}
}

// Without the compatibility, push_register reads version 11's names alone:
// keys is no subscription_keys, so invalid_params, and wake an unknown
// field, ignored, so that a wake for nothing replaces the registration
// with the default triggers rather than removing it.
func TestV10CompatOff(t *testing.T) {
	relay := newTestRelay(t)
	app, httpServer := v10TestServer(t, true)
	c := dialTestClient(t, httpServer)
	_, keys := testSubscription(t)
	endpoint := relay.URL + "/v11"
	registration := func() *pushRegistration {
		app.mu.RLock()
		defer app.mu.RUnlock()
		return app.pushes.Get(c.userID, endpoint)
	}
	for i, params := range []map[string]any{
		{"kind": "webpush", "url": endpoint, "keys": keys},
		{"kind": "webpush", "url": endpoint, "keys": keys, "wake": []any{"mentions"}},
		{"kind": "webpush", "url": endpoint, "keys": keys, "triggers": []any{"mentions"}},
		{"kind": "webpush", "url": endpoint, "keys": keys, "wake": []any{}},
	} {
		c.expectError(t, "push_register", "v10-"+formatID(int64(i)), params, CodeInvalidParams)
	}
	if registration() != nil {
		t.Fatal("registered with version 10's names")
	}
	c.result(t, "push_register", "v11", map[string]any{"kind": "webpush", "url": endpoint, "subscription_keys": keys, "triggers": []any{"joined"}})
	for i, wake := range []any{[]any{}, []any{"private"}, "not a list"} {
		if result := c.result(t, "push_register", "wake-"+formatID(int64(i)), map[string]any{"kind": "webpush", "url": endpoint, "subscription_keys": keys, "wake": wake}); !reflect.DeepEqual(result, map[string]any{"state": "on"}) {
			t.Fatalf("result with wake %v: %#v", wake, result)
		}
		if p := registration(); p == nil || p.Triggers != defaultTriggers {
			t.Fatalf("a registration with wake %v: %#v", wake, p)
		}
	}
}

// Version 11's push is the same with the compatibility and without it: a
// registration with its names is pushed to, signed with vapid_key, and
// triggers that select nothing the server supports are invalid_params.
func TestV10CompatKeepsV11(t *testing.T) {
	for _, disable := range []bool{false, true} {
		relay := newTestRelay(t)
		app, httpServer := v10TestServer(t, disable)
		c, frame := dialRaw(t, httpServer)
		guestAuth(t, c)
		key := frame["params"].(map[string]any)["push"].(map[string]any)["webpush"].(map[string]any)["vapid_key"].(string)
		browser, keys := testSubscription(t)
		for i, triggers := range [][]any{{}, {"badge"}, {"ext:foo"}, {"records"}} {
			c.expectError(t, "push_register", "nothing-"+formatID(int64(i)), map[string]any{"kind": "webpush", "url": relay.URL + "/web", "subscription_keys": keys, "triggers": triggers}, CodeInvalidParams)
		}
		if result := c.result(t, "push_register", "web", map[string]any{"kind": "webpush", "url": relay.URL + "/web", "push_id": "web-1", "subscription_keys": keys, "triggers": []any{"mentions", "badge"}}); !reflect.DeepEqual(result, map[string]any{"state": "on"}) {
			t.Fatalf("disable %v: result %#v", disable, result)
		}
		goIdle(t, c)
		poster := dialTestClient(t, httpServer)
		expectMembership(t, c, "general", poster.userID, true)
		save(t, poster, "mention", map[string]any{"body": map[string]any{"text": "@guest_1", "mentions": []any{"guest_1"}}})
		c.notification(t, "message")
		got := relay.pushes(t, app, poster)
		if !reflect.DeepEqual(paths(got), []string{"/web"}) {
			t.Fatalf("disable %v: deliveries %v", disable, paths(got))
		}
		if _, k, _ := strings.Cut(got[0].header.Get("Authorization"), ", k="); k != key {
			t.Fatalf("disable %v: Authorization %q", disable, got[0].header.Get("Authorization"))
		}
		if payload := decryptPush(t, got[0].body, browser, mustDecode(t, keys["auth"].(string))); !strings.Contains(string(payload), `"push_id":"web-1"`) {
			t.Fatalf("disable %v: payload %s", disable, payload)
		}
		c.result(t, "push_unregister", "unregister", map[string]any{"url": relay.URL + "/web"})
		app.mu.RLock()
		left := app.pushes.Count(c.userID)
		app.mu.RUnlock()
		if left != 0 {
			t.Fatalf("disable %v: %d registrations left after unregistering", disable, left)
		}
	}
}
