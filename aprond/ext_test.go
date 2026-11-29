package aprond

import (
	"encoding/json/jsontext"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/apron-chat/apron-server-go/aprond/internal/messages"
)

// bigNumber is above 2^53, so a float64 cannot hold it exactly.
const bigNumber = "12345678901234567891"

// Writes merge ext one level deep (§4.12): each key a write carries replaces
// the kept value whole, an empty value ("", [], {}) removes the key, keys it
// leaves out stay, null is an ordinary value, and "ext": {} changes nothing.
// A message save leaves ext out to keep it.
func TestMessageSavesMergeExt(t *testing.T) {
	app, httpServer := newTestServer(t, DefaultConfig())
	a := dialTestClient(t, httpServer)

	id, created := save(t, a, "create", map[string]any{
		"body": map[string]any{"text": "hi"},
		"ext":  map[string]any{"irc": map[string]any{"nick": "ada_"}, "big": jsontext.Value(bigNumber), "gone": ""},
	})
	if want := map[string]any{"irc": map[string]any{"nick": "ada_"}, "big": 12345678901234567891.0}; !reflect.DeepEqual(created["ext"], any(want)) {
		t.Fatalf("created ext: %#v", created["ext"])
	}
	steps := []struct {
		ext  any // nil: the save leaves ext out
		want map[string]any
	}{
		{nil, map[string]any{"irc": map[string]any{"nick": "ada_"}, "big": 12345678901234567891.0}},
		{map[string]any{}, map[string]any{"irc": map[string]any{"nick": "ada_"}, "big": 12345678901234567891.0}},
		{map[string]any{"irc": map[string]any{"msgid": "a1"}, "matrix": nil}, map[string]any{"irc": map[string]any{"msgid": "a1"}, "big": 12345678901234567891.0, "matrix": nil}},
		{map[string]any{"irc": "", "matrix": []any{}, "never": map[string]any{}}, map[string]any{"big": 12345678901234567891.0}},
		{map[string]any{"big": map[string]any{}}, nil},
	}
	for i, step := range steps {
		params := map[string]any{"message_id": id, "body": map[string]any{"text": fmt.Sprint("edit ", i)}}
		if step.ext != nil {
			params["ext"] = step.ext
		}
		_, snapshot := save(t, a, fmt.Sprint("edit-", i), params)
		got, has := snapshot["ext"]
		if step.want == nil {
			if has {
				t.Fatalf("step %d: ext %#v, want none", i, got)
			}
			continue
		}
		if !reflect.DeepEqual(got, any(step.want)) {
			t.Fatalf("step %d: ext %#v, want %#v", i, got, step.want)
		}
		// Values are kept as they arrived, integers past 2^53 included.
		app.mu.RLock()
		records := app.rooms.Message(id).Records()
		raw := string(records[len(records)-1].Raw)
		app.mu.RUnlock()
		if !strings.Contains(raw, `"big":`+bigNumber) {
			t.Fatalf("step %d: stored snapshot lost the exact number: %s", i, raw)
		}
	}

	// The limit applies to the merged ext: keys that fit one at a time are
	// too_large together, and the refused save changes nothing.
	half := strings.Repeat("x", messages.MaxExtBytes/2)
	save(t, a, "first-half", map[string]any{"message_id": id, "body": map[string]any{"text": "x"}, "ext": map[string]any{"a": half}})
	a.expectError(t, "message", "second-half", map[string]any{"message_id": id, "room_id": "general", "body": map[string]any{"text": "x"}, "ext": map[string]any{"b": half}}, CodeTooLarge)
	_, kept := save(t, a, "after", map[string]any{"message_id": id, "body": map[string]any{"text": "x"}})
	if ext := kept["ext"].(map[string]any); len(ext) != 1 || ext["a"] != half {
		t.Fatalf("a refused save changed ext: %v keys", len(ext))
	}
	a.expectError(t, "message", "new-too-large", map[string]any{"room_id": "general", "body": map[string]any{"text": "x"}, "ext": map[string]any{"a": half, "b": half}}, CodeTooLarge)
	a.expectError(t, "message", "bad-ext", map[string]any{"room_id": "general", "body": map[string]any{"text": "x"}, "ext": []any{}}, CodeInvalidParams)
	a.expectQuiet(t)

	// A tombstone carries no ext, and a save of a tombstone merges into an
	// empty ext (§4.12).
	_, tombstone := save(t, a, "delete", map[string]any{"message_id": id, "deleted": true, "ext": map[string]any{"irc": "x"}})
	if _, has := tombstone["ext"]; has {
		t.Fatalf("tombstone: %#v", tombstone)
	}
	_, restored := save(t, a, "restore", map[string]any{"message_id": id, "body": map[string]any{"text": "back"}, "ext": map[string]any{"irc": "x"}})
	if want := map[string]any{"irc": "x"}; !reflect.DeepEqual(restored["ext"], any(want)) {
		t.Fatalf("a save of a tombstone merged into %#v, want an empty ext", restored["ext"])
	}
}

// Concurrent saves of different ext keys of one message, from two
// connections of its author, both survive: each merges into the snapshot
// current when the server applies it (§4.4).
func TestConcurrentSavesOfDifferentExtKeysBothSurvive(t *testing.T) {
	_, httpServer := passkeyTestServer(t)
	first, _ := dialOrigin(t, httpServer, testPasskeyOrigin)
	registered := registerTestPasskey(t, first, newTestAuthenticator(t))
	second, _ := dialOrigin(t, httpServer, testPasskeyOrigin)
	second.result(t, "auth", "resume", map[string]any{"scheme": "token", "token": registered["token"]})
	first.drain(t)
	second.drain(t)
	id, _ := save(t, first, "create", map[string]any{"body": map[string]any{"text": "hi"}})
	second.notification(t, "message")

	const rounds = 20
	clients := map[string]*testClient{"left": first, "right": second}
	for i := range rounds {
		for key, c := range clients {
			c.write(t, map[string]any{"method": "message", "id": fmt.Sprint(key, i), "params": map[string]any{
				"message_id": id, "room_id": "general", "body": map[string]any{"text": "hi"},
				"ext": map[string]any{key: i},
			}})
		}
	}
	// Each connection receives every snapshot, then its own replies; the
	// last snapshot either receives carries both keys at their last values.
	want := map[string]any{"left": float64(rounds - 1), "right": float64(rounds - 1)}
	for _, c := range clients {
		var last map[string]any
		snapshots, replies := 0, 0
		for snapshots < 2*rounds || replies < rounds {
			frame := c.read(t)
			switch {
			case frame["method"] == "message":
				last = frame["params"].(map[string]any)
				snapshots++
			case frame["result"] != nil:
				replies++
			default:
				t.Fatalf("unexpected frame: %#v", frame)
			}
		}
		if !reflect.DeepEqual(last["ext"], any(want)) {
			t.Fatalf("last snapshot's ext: %#v, want %#v", last["ext"], want)
		}
	}
}

// room_set merges the client fields of a room, ext one level into its keys
// (§4.2.4, §4.12); the limit applies to the merged ext.
func TestRoomSetMergesExt(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	a := dialTestClient(t, httpServer)
	roomID, created := saveRoom(t, a, "create", map[string]any{"title": "Ops", "ext": map[string]any{"irc": map[string]any{"channel": "#ops"}, "none": []any{}}})
	if want := map[string]any{"irc": map[string]any{"channel": "#ops"}}; !reflect.DeepEqual(created["ext"], any(want)) {
		t.Fatalf("created ext: %#v", created["ext"])
	}
	_, kept := saveRoom(t, a, "rename", map[string]any{"room_id": roomID, "title": "Ops 2"})
	if want := map[string]any{"irc": map[string]any{"channel": "#ops"}}; !reflect.DeepEqual(kept["ext"], any(want)) || kept["title"] != "Ops 2" {
		t.Fatalf("an edit without ext: %#v", kept)
	}
	_, merged := saveRoom(t, a, "merge", map[string]any{"room_id": roomID, "title": "Ops 2", "ext": map[string]any{"matrix": nil}})
	if want := map[string]any{"irc": map[string]any{"channel": "#ops"}, "matrix": nil}; !reflect.DeepEqual(merged["ext"], any(want)) {
		t.Fatalf("merged ext: %#v", merged["ext"])
	}
	_, untitled := saveRoom(t, a, "describe", map[string]any{"room_id": roomID, "description": "About"})
	if untitled["title"] != "Ops 2" || untitled["description"] != "About" {
		t.Fatalf("an edit without title: %#v", untitled)
	}
	_, cleared := saveRoom(t, a, "clear", map[string]any{"room_id": roomID, "title": "", "description": "", "ext": map[string]any{"irc": "", "matrix": map[string]any{}}})
	if _, has := cleared["ext"]; has || cleared["title"] != nil || cleared["description"] != nil {
		t.Fatalf("cleared: %#v", cleared)
	}
	half := strings.Repeat("x", maxRoomExtBytes/2)
	saveRoom(t, a, "half", map[string]any{"room_id": roomID, "ext": map[string]any{"a": half}})
	a.expectError(t, "room_set", "over", map[string]any{"room_id": roomID, "ext": map[string]any{"b": half}}, CodeTooLarge)
	a.expectQuiet(t)
}

// A profile's ext limit applies to the merged ext, and a refused `me`
// changes nothing.
func TestProfileExtLimitAppliesToTheMergedExt(t *testing.T) {
	app, httpServer := newTestServer(t, DefaultConfig())
	a := dialTestClient(t, httpServer)
	half := strings.Repeat("x", maxProfileExtBytes/2)
	a.result(t, "me", "a", map[string]any{"ext": map[string]any{"a": half, "big": jsontext.Value(bigNumber)}})
	a.expectError(t, "me", "b", map[string]any{"name": "Ada", "ext": map[string]any{"b": half}}, CodeTooLarge)
	you := a.result(t, "me", "same", map[string]any{})["you"].(map[string]any)
	if ext := you["ext"].(map[string]any); len(ext) != 2 || you["name"] != nil {
		t.Fatalf("a refused me changed the profile: %#v", you)
	}
	app.mu.RLock()
	raw := string(app.users.Get(a.userID).Ext["big"])
	app.mu.RUnlock()
	if raw != bigNumber {
		t.Fatalf("stored ext value %s, want %s", raw, bigNumber)
	}
}

// A request cannot write an ext key that only the server writes
// (serverExtKeys): me, message, and room_set drop it from their writes and
// keep the rest, and the value the server set stays, neither replaced nor
// cleared.
func TestRequestsCannotWriteServerExtKeys(t *testing.T) {
	reserved := serverExtKeys
	serverExtKeys = []string{"server"}
	t.Cleanup(func() { serverExtKeys = reserved })
	app, httpServer := newTestServer(t, DefaultConfig())
	a := dialTestClient(t, httpServer)

	write := map[string]any{"server": map[string]any{"user_id": "forged"}, "irc": "x"}
	want := map[string]any{"irc": "x"}
	if ext := a.result(t, "me", "me", map[string]any{"ext": write})["you"].(map[string]any)["ext"]; !reflect.DeepEqual(ext, any(want)) {
		t.Fatalf("me's ext: %#v, want %#v", ext, want)
	}
	if _, message := save(t, a, "message", map[string]any{"body": map[string]any{"text": "hi"}, "ext": write}); !reflect.DeepEqual(message["ext"], any(want)) {
		t.Fatalf("message's ext: %#v, want %#v", message["ext"], want)
	}
	if _, room := saveRoom(t, a, "room_set", map[string]any{"title": "Ops", "ext": write}); !reflect.DeepEqual(room["ext"], any(want)) {
		t.Fatalf("room's ext: %#v, want %#v", room["ext"], want)
	}

	app.mu.Lock()
	u := app.users.Get(a.userID)
	u.Ext = mergeExt(u.Ext, extObject{"server": jsontext.Value(`"set"`)})
	app.unlock()
	for i, write := range []map[string]any{{"server": "forged"}, {"server": ""}} {
		you := a.result(t, "me", fmt.Sprint("overwrite-", i), map[string]any{"ext": write})["you"].(map[string]any)
		if want := map[string]any{"irc": "x", "server": "set"}; !reflect.DeepEqual(you["ext"], any(want)) {
			t.Fatalf("write %d: ext %#v, want %#v", i, you["ext"], want)
		}
	}
	a.expectQuiet(t)
}
