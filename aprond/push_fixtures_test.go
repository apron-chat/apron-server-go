package aprond

import (
	"context"
	"encoding/json/v2"
	"errors"
	"maps"
	"net"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/apron-chat/apron-server-go/apron/conformance"
	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
)

// The protocol's push fixtures (testdata/apron/tests/fixtures/push.json):
// webpush payloads, push_register params, server frames that advertise
// push, and the bodies of webhook calls and verifications (§4.9), each
// valid or breaking one rule.
const pushFixtureFile = "../testdata/apron/tests/fixtures/push.json"

type pushFixtureCase struct {
	Name    string         `json:"name"`
	Valid   bool           `json:"valid"`
	Why     string         `json:"why"`
	Payload map[string]any `json:"payload"`
	Params  map[string]any `json:"params"`
	Frame   map[string]any `json:"frame"`
}

type pushFixtures struct {
	Payloads      []pushFixtureCase `json:"payloads"`
	Registrations []pushFixtureCase `json:"registrations"`
	// Unregistrations are push_unregister params.
	Unregistrations []pushFixtureCase `json:"unregistrations"`
	Servers         []pushFixtureCase `json:"servers"`
	Webhooks        []pushFixtureCase `json:"webhooks"`
}

func loadPushFixtures(t *testing.T) pushFixtures {
	t.Helper()
	raw, err := os.ReadFile(pushFixtureFile)
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("no testdata/apron: run git submodule update --init testdata/apron")
	}
	if err != nil {
		t.Fatal(err)
	}
	var fixtures pushFixtures
	if err := json.Unmarshal(raw, &fixtures); err != nil {
		t.Fatal(err)
	}
	if len(fixtures.Registrations) == 0 || len(fixtures.Servers) == 0 || len(fixtures.Webhooks) == 0 {
		t.Fatalf("push.json of version 10: %d registrations, %d servers, %d webhooks", len(fixtures.Registrations), len(fixtures.Servers), len(fixtures.Webhooks))
	}
	return fixtures
}

// The fixtures conform to the schema the conformance checks use, or break
// it, as they say: so the schema that checks this server's frames below is
// the protocol's.
func TestPushFixturesAgainstTheSchema(t *testing.T) {
	fixtures := loadPushFixtures(t)
	check := func(what string, c pushFixtureCase, value any, definition string) {
		t.Helper()
		violations := conformance.ValidateSchema(value, definition)
		if c.Valid && len(violations) > 0 {
			t.Errorf("%s %s: %v", what, c.Name, violations)
		}
		// Some cases break a rule the schema cannot state, which
		// tests/schema/validate.py checks: a payload over 2048 bytes, and a
		// name that the protocol retired. TestPushFixtureRegistrations
		// checks that the server refuses the latter.
		if !c.Valid && len(violations) == 0 && !strings.Contains(c.Why, "bytes") && !strings.Contains(c.Why, "no longer") {
			t.Errorf("%s %s conforms, but %s", what, c.Name, c.Why)
		}
	}
	for _, c := range fixtures.Payloads {
		check("payload", c, c.Payload, "PushPayload")
		if size := len(encodeJSON(c.Payload)); c.Valid && size > maxPushPayloadBytes {
			t.Errorf("payload %s: %d bytes", c.Name, size)
		}
	}
	for _, c := range fixtures.Registrations {
		check("registration", c, c.Params, "PushRegisterParams")
	}
	for _, c := range fixtures.Unregistrations {
		check("unregistration", c, c.Params, "PushUnregisterParams")
	}
	for _, c := range fixtures.Servers {
		check("server", c, c.Frame, "ServerFrame")
	}
	for _, c := range fixtures.Webhooks {
		check("webhook", c, c.Frame, "ServerNotification")
	}
}

// The server takes each valid registration of a kind it offers, as it says
// it does, and refuses each invalid one with invalid_params (§4.9.1,
// §4.9.2), and every result carries the state. A kind it does not offer,
// such as an extension's, is invalid_params too (§1). The fixtures' keys
// are placeholders, so a webpush registration gets a real subscription's.
func TestPushFixtureRegistrations(t *testing.T) {
	fixtures := loadPushFixtures(t)
	app, httpServer, _, _, token := webhookTestServer(t)
	// The fixtures' urls are on hosts that do not exist: their
	// verifications go nowhere.
	app.hookClient.DialWith(func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("no network in this test")
	})
	robo, _ := signInBot(t, httpServer, token)
	guest := dialTestClient(t, httpServer)
	robo.drain(t)
	for i, c := range fixtures.Registrations {
		params := maps.Clone(c.Params)
		if _, has := params["subscription_keys"]; has {
			_, keys := testSubscription(t)
			params["subscription_keys"] = keys
		}
		// A service token's connection registers only a webhook: other
		// kinds go from a guest's.
		client := guest
		if params["kind"] == "webhook" {
			client = robo
		}
		id := "fixture-" + c.Name + "-" + formatID(int64(i))
		offered := params["kind"] == "webpush" || params["kind"] == "webhook"
		if !c.Valid || !offered {
			client.expectError(t, "push_register", id, params, CodeInvalidParams)
			continue
		}
		result := client.result(t, "push_register", id, params)
		for _, violation := range conformance.ValidateSchema(result, "PushRegisterResult") {
			t.Errorf("%s: %s", c.Name, violation)
		}
		switch params["kind"] {
		case "webpush":
			if !reflect.DeepEqual(result, map[string]any{"state": "on"}) {
				t.Errorf("%s: webpush result %#v", c.Name, result)
			}
		case "webhook":
			if result["state"] != "verifying" || !strings.HasPrefix(result["endpoint_id"].(string), "wh_") {
				t.Errorf("%s: webhook result %#v", c.Name, result)
			}
		}
	}
	// The valid webhook registrations were the bot's, with the fixtures'
	// triggers and mode.
	app.mu.RLock()
	defer app.mu.RUnlock()
	hook := app.pushes.Get("robo", "https://bot.example/apron")
	if hook == nil || hook.Mode != "full" || hook.Triggers != triggerMentions|triggerReplies|triggerPrivate {
		t.Fatalf("the defaults registration, registered last of its url: %#v", hook)
	}
}

// The server takes each valid unregistration, by url or of every
// registration of a kind, and refuses each invalid one with invalid_params
// (§4.9.1).
func TestPushFixtureUnregistrations(t *testing.T) {
	fixtures := loadPushFixtures(t)
	if len(fixtures.Unregistrations) == 0 {
		t.Fatal("push.json has no unregistrations")
	}
	_, httpServer := pushTestServer(t)
	c := dialTestClient(t, httpServer)
	for i, f := range fixtures.Unregistrations {
		id := "fixture-" + f.Name + "-" + formatID(int64(i))
		if f.Valid {
			c.result(t, "push_unregister", id, f.Params)
		} else {
			c.expectError(t, "push_unregister", id, f.Params, CodeInvalidParams)
		}
	}
}

// The server frame advertises push as the fixtures do (§4.9): each kind's
// configuration with its triggers, and the webhook's modes.
func TestPushFixtureServers(t *testing.T) {
	fixtures := loadPushFixtures(t)
	_, httpServer := newTestServer(t, DefaultConfig())
	_, frame := dialRaw(t, httpServer)
	for _, violation := range conformance.ValidateSchema(frame, "ServerFrame") {
		t.Errorf("server frame: %s", violation)
	}
	ours := frame["params"].(map[string]any)["push"].(map[string]any)
	// compat_v10: version 10's names, which compat_v10_test.go checks.
	delete(ours, "wake")
	delete(ours["webpush"].(map[string]any), "key")
	byName := make(map[string]map[string]any)
	for _, c := range fixtures.Servers {
		byName[c.Name] = c.Frame["params"].(map[string]any)["push"].(map[string]any)
	}
	both := byName["webpush-and-webhook"]
	if !reflect.DeepEqual(keysOf(ours["webhook"]), keysOf(both["webhook"])) || !reflect.DeepEqual(keysOf(ours["webpush"]), keysOf(both["webpush"])) {
		t.Fatalf("push.webhook %v, push.webpush %v", keysOf(ours["webhook"]), keysOf(ours["webpush"]))
	}
	if !reflect.DeepEqual(keysOf(ours), []string{"webhook", "webpush"}) {
		t.Fatalf("push: %#v", ours)
	}
}

// The calls and verifications the server makes carry what the fixtures'
// do (§4.9.4), and conform to the schema, which the test bot checks of
// every request.
func TestPushFixtureWebhooks(t *testing.T) {
	fixtures := loadPushFixtures(t)
	cases := make(map[string]map[string]any)
	for _, c := range fixtures.Webhooks {
		cases[c.Name] = c.Frame["params"].(map[string]any)
	}
	app, httpServer, _, _, token := webhookTestServer(t)
	robo, config := signInBot(t, httpServer, token)
	bot := newTestBot(t, config["signature_keys"].([]any))
	full := registerHook(t, robo, bot, "/full", map[string]any{"triggers": []any{"mentions", "replies"}})["endpoint_id"].(string)
	verification := next(t, bot.verifications, "verification")
	if !reflect.DeepEqual(keysOf(verification.params), keysOf(cases["verification"])) {
		t.Fatalf("verification %v, fixture %v", keysOf(verification.params), keysOf(cases["verification"]))
	}
	thin := registerHook(t, robo, bot, "/thin", map[string]any{"triggers": []any{"mentions"}, "mode": "thin"})["endpoint_id"].(string)
	next(t, bot.verifications, "verification")
	waitHook(t, app, full, "on")
	waitHook(t, app, thin, "on")
	// The fixture's call: Alice replies to the bot's message, mentioning
	// it.
	alice := dialTestClient(t, httpServer)
	robo.drain(t)
	sunny, _ := save(t, robo, "sunny", map[string]any{"body": map[string]any{"text": "Sunny today, 21°C."}})
	alice.notification(t, "message")
	_ = robo.ws.CloseNow()
	// One earlier call carried a log_id, so the next has since.
	save(t, alice, "first", map[string]any{"body": map[string]any{"text": "@robo hello", "mentions": []any{"robo"}}})
	next(t, bot.calls, "call")
	next(t, bot.calls, "call")
	save(t, alice, "reply", map[string]any{"body": map[string]any{"text": "@robo and tomorrow?", "mentions": []any{"robo"}}, "reply_to": map[string]any{"message_id": sunny}})
	calls := map[string]botCall{}
	for range 2 {
		call := next(t, bot.calls, "call")
		calls[call.path] = call
	}
	// Every key of the fixture's full call, and rooms, which the fixture
	// leaves out; the message and its reply_to with the same keys.
	got, want := calls["/full"].params, cases["full"]
	extra := slices.DeleteFunc(keysOf(got), func(k string) bool { return slices.Contains(keysOf(want), k) })
	missing := slices.DeleteFunc(keysOf(want), func(k string) bool { return slices.Contains(keysOf(got), k) })
	if len(missing) > 0 || !reflect.DeepEqual(extra, []string{"rooms"}) {
		t.Fatalf("full call: missing %v, extra %v", missing, extra)
	}
	message, wantMessage := got["messages"].([]any)[0].(map[string]any), want["messages"].([]any)[0].(map[string]any)
	if !reflect.DeepEqual(keysOf(message), keysOf(wantMessage)) || !reflect.DeepEqual(keysOf(message["reply_to"]), keysOf(wantMessage["reply_to"])) {
		t.Fatalf("message %v, fixture %v", keysOf(message), keysOf(wantMessage))
	}
	// matches lists every trigger the message matches, as the fixture's:
	// joined too, which the registration did not choose, and records, as
	// the message is in a room the bot joined (§4.9.2), which the fixture
	// leaves out.
	if !reflect.DeepEqual(got["matches"], []any{map[string]any{"message_id": message["message_id"], "triggers": []any{"mentions", "replies", "joined", "records"}}}) {
		t.Fatalf("matches: %#v, fixture %#v", got["matches"], want["matches"])
	}
	// A thin call carries the fixture's keys, and since and a token; its
	// rooms the keys of the fixture's.
	gotThin := keysOf(calls["/thin"].params)
	if wantThin := append(keysOf(cases["thin"]), "since", "token", "token_expires"); !reflect.DeepEqual(gotThin, slices.Sorted(slices.Values(wantThin))) {
		t.Fatalf("thin %v, fixture %v", gotThin, keysOf(cases["thin"]))
	}
	if room := calls["/thin"].params["rooms"].([]any)[0]; !reflect.DeepEqual(keysOf(room), keysOf(cases["thin"]["rooms"].([]any)[0])) {
		t.Fatalf("thin room %v, fixture %v", room, cases["thin"]["rooms"])
	}
	// An error call carries the fixture's keys, and its errors those of the
	// fixture's: a refused request's with its id, a line that is not a
	// frame's without.
	bot.answer("/full", botAnswer{status: 200, body: `{"method":"room_set","id":"x1","params":{"room_id":"general","title":"Mine"}}` + "\nnope\n"})
	save(t, alice, "errors", map[string]any{"body": map[string]any{"text": "@robo", "mentions": []any{"robo"}}})
	var errorCall map[string]any
	for range 3 {
		if call := next(t, bot.calls, "call"); call.params["errors"] != nil {
			errorCall = call.params
		}
	}
	wantErrors := cases["error-call"]["errors"].([]any)
	if gotErrors, _ := errorCall["errors"].([]any); !reflect.DeepEqual(keysOf(errorCall), keysOf(cases["error-call"])) || len(gotErrors) != 2 ||
		!reflect.DeepEqual(keysOf(gotErrors[0]), keysOf(wantErrors[0])) || !reflect.DeepEqual(keysOf(gotErrors[1]), keysOf(wantErrors[2])) {
		t.Fatalf("error call %v, fixture %v", errorCall, cases["error-call"])
	}
}

// The payloads the server pushes conform to the schema of a webpush
// payload (§4.9.3), as the fixtures do, and fit: of a message, and of the
// count alone, with a read cursor or without.
func TestPushFixturePayloads(t *testing.T) {
	fixtures := loadPushFixtures(t)
	for _, c := range fixtures.Payloads {
		if !c.Valid {
			continue
		}
		pushID, _ := c.Payload["push_id"].(string)
		if _, has := c.Payload["message"]; !has {
			var read *pushRead
			if r, ok := c.Payload["read"].(map[string]any); ok {
				read = &pushRead{RoomID: r["room_id"].(string), ReadMessageID: r["read_message_id"].(string)}
			}
			unread := int(c.Payload["unread"].(float64))
			var decoded map[string]any
			if err := json.Unmarshal(unreadPayload(pushID, unread, read), &decoded); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(decoded, c.Payload) {
				t.Errorf("%s: %#v", c.Name, decoded)
			}
			if violations := conformance.ValidateSchema(decoded, "PushPayload"); len(violations) > 0 {
				t.Errorf("%s: %v", c.Name, violations)
			}
			continue
		}
		message := maps.Clone(c.Payload["message"].(map[string]any))
		message["log_id"] = message["message_id"]
		message["body"] = maps.Clone(map[string]any{"text": "x", "format": "markdown"})
		if body, ok := c.Payload["message"].(map[string]any)["body"].(map[string]any); ok {
			maps.Copy(message["body"].(map[string]any), body)
		}
		payload := pushPayload(pushID, 2, roomlog.DecodeMessage(encodeJSON(message)))
		var decoded map[string]any
		if err := json.Unmarshal(payload, &decoded); err != nil {
			t.Fatal(err)
		}
		if violations := conformance.ValidateSchema(decoded, "PushPayload"); len(violations) > 0 || len(payload) > maxPushPayloadBytes {
			t.Errorf("%s: %d bytes, %v", c.Name, len(payload), violations)
		}
	}
}
