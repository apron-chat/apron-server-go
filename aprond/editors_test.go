package aprond

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/apron-chat/apron-server-go/apron"
)

// ext:editors (apron's EXTENSIONS.md): a sender who sets ext.editors
// {"body.text": "mentioned"} lets each user in body.mentions save body.text.
// Such a save changes only the text, the server keeps every other field,
// and it marks the snapshot with edited_by, which it removes on the
// sender's saves and ignores in requests.
func TestEditorsShareText(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	clients := dialGroup(t, httpServer, 3)
	alice, bob, carol := clients[0], clients[1], clients[2]
	quiet := func() {
		t.Helper()
		bob.drain(t)
		carol.drain(t)
		alice.drain(t)
	}

	_, reply := save(t, alice, "reply-target", map[string]any{"body": map[string]any{"text": "lunch?"}})
	quiet()
	grant := map[string]any{"body.text": "mentioned"}
	id, created := save(t, alice, "create", map[string]any{
		"reply_to": map[string]any{"message_id": reply["message_id"]},
		"body":     map[string]any{"text": "Lunch, @bob:\n- [ ] soup", "format": "markdown", "mentions": []any{bob.userID}},
		"ext":      map[string]any{"editors": map[string]any{"body.text": "mentioned", "edited_by": carol.userID}, "irc": "x"},
	})
	if want := map[string]any{"editors": grant, "irc": "x"}; !reflect.DeepEqual(created["ext"], any(want)) {
		t.Fatalf("created ext %#v, want %#v: requests do not set edited_by", created["ext"], want)
	}
	quiet()

	// Bob saves the text. Everything else in his request is ignored: the
	// room, the format, the mentions, the reply, and ext.
	_, saved := save(t, bob, "bob-save", map[string]any{
		"message_id": id,
		"body":       map[string]any{"text": "Lunch, @bob:\n- [x] soup", "mentions": []any{bob.userID, carol.userID}},
		"ext":        map[string]any{"editors": map[string]any{"body.text": "mentioned", "edited_by": alice.userID}, "irc": ""},
	})
	wantBody := map[string]any{"text": "Lunch, @bob:\n- [x] soup", "format": "markdown", "mentions": []any{bob.userID}}
	if !reflect.DeepEqual(saved["body"], any(wantBody)) {
		t.Fatalf("body after bob's save %#v, want %#v", saved["body"], wantBody)
	}
	wantExt := map[string]any{"editors": map[string]any{"body.text": "mentioned", "edited_by": bob.userID}, "irc": "x"}
	if !reflect.DeepEqual(saved["ext"], any(wantExt)) {
		t.Fatalf("ext after bob's save %#v, want %#v", saved["ext"], wantExt)
	}
	if saved["from"].(map[string]any)["user_id"] != alice.userID {
		t.Fatalf("from after bob's save %#v, want alice", saved["from"])
	}
	if ref, _ := saved["reply_to"].(map[string]any); ref["message_id"] != reply["message_id"] {
		t.Fatalf("reply_to after bob's save %#v", saved["reply_to"])
	}
	quiet()

	// Carol is not mentioned, so she may not save it.
	carol.expectError(t, "message", "carol-save", map[string]any{"message_id": id, "room_id": "general", "body": map[string]any{"text": "mine"}}, CodeDenied)
	// Bob may not delete it.
	bob.expectError(t, "message", "bob-delete", map[string]any{"message_id": id, "room_id": "general", "deleted": true}, CodeDenied)
	quiet()

	// Alice's save removes edited_by, and keeps the grant.
	_, own := save(t, alice, "alice-save", map[string]any{
		"message_id": id,
		"body":       map[string]any{"text": "Lunch, @bob @carol:\n- [x] soup", "mentions": []any{bob.userID, carol.userID}},
	})
	if want := map[string]any{"editors": grant, "irc": "x"}; !reflect.DeepEqual(own["ext"], any(want)) {
		t.Fatalf("ext after alice's save %#v, want %#v", own["ext"], want)
	}
	quiet()
	// Now that she is mentioned, Carol may save it.
	_, saved = save(t, carol, "carol-save-2", map[string]any{"message_id": id, "body": map[string]any{"text": "Lunch, @bob @carol:\n- [x] soup\n- [ ] salad"}})
	if editors := saved["ext"].(map[string]any)["editors"].(map[string]any); editors["edited_by"] != carol.userID {
		t.Fatalf("editors after carol's save %#v", editors)
	}
	quiet()

	// Without the grant, mentions share nothing; nor does a value the server
	// does not know.
	for i, ext := range []map[string]any{{"editors": ""}, {"editors": map[string]any{"body.text": "everyone"}}} {
		save(t, alice, fmt.Sprint("revoke-", i), map[string]any{
			"message_id": id,
			"body":       map[string]any{"text": "closed", "mentions": []any{bob.userID, carol.userID}},
			"ext":        ext,
		})
		quiet()
		bob.expectError(t, "message", fmt.Sprint("bob-after-revoke-", i), map[string]any{"message_id": id, "room_id": "general", "body": map[string]any{"text": "open"}}, CodeDenied)
	}
}

// Filters see a save of shared text as it will be saved: in the message's
// room, with its reply and the rest of its body, whatever room the request
// names. A message with an append embed is refused to its editors.
func TestEditorsFilteredAsSaved(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	_, httpServer := newTestServer(t, extensionConfig(testExtension{"guard", func(r *Registrar) error {
		r.FilterMessage(func(_ context.Context, d *Draft) error {
			mu.Lock()
			seen = append(seen, fmt.Sprint(d.RoomID, "|", d.ReplyTo, "|", d.Body.Format))
			mu.Unlock()
			if d.RoomID == "general" && strings.Contains(d.Text(), "spam") {
				return Denied("No spam in general")
			}
			return nil
		})
		return nil
	}}))
	clients := dialGroup(t, httpServer, 2)
	alice, bob := clients[0], clients[1]
	quiet := func() {
		t.Helper()
		alice.drain(t)
		bob.drain(t)
	}
	other, _ := saveRoom(t, alice, "room", map[string]any{"title": "Elsewhere"})
	quiet()
	_, target := save(t, alice, "target", map[string]any{"body": map[string]any{"text": "lunch?"}})
	id, _ := save(t, alice, "create", map[string]any{
		"reply_to": map[string]any{"message_id": target["message_id"]},
		"body":     map[string]any{"text": "- [ ] soup", "format": "markdown", "mentions": []any{bob.userID}},
		"ext":      map[string]any{"editors": map[string]any{"body.text": "mentioned"}},
	})
	quiet()
	mu.Lock()
	seen = nil
	mu.Unlock()

	// Naming another room doesn't take the save past a filter of the
	// message's own room.
	bob.expectError(t, "message", "elsewhere", map[string]any{"message_id": id, "room_id": other, "body": map[string]any{"text": "spam"}}, CodeDenied)
	mu.Lock()
	want := fmt.Sprint("general|", target["message_id"], "|markdown")
	if len(seen) != 1 || seen[0] != want {
		t.Fatalf("filter saw %q, want %q", seen, want)
	}
	mu.Unlock()
	// And a save there lands in the message's room.
	_, saved := save(t, bob, "fine", map[string]any{"message_id": id, "body": map[string]any{"text": "- [x] soup"}})
	if saved["room_id"] != "general" {
		t.Fatalf("saved in %v", saved["room_id"])
	}
	quiet()

	// A message with an append embed is its sender's while its text may
	// still be written.
	_, result := alice.request(t, "message", "append", map[string]any{
		"room_id": "general",
		"body":    map[string]any{"text": "plan:", "mentions": []any{bob.userID}, "embeds": []any{map[string]any{"kind": "append"}}},
		"ext":     map[string]any{"editors": map[string]any{"body.text": "mentioned"}},
	})
	appended := result["message_id"].(string)
	quiet()
	bob.expectError(t, "message", "append-save", map[string]any{"message_id": appended, "room_id": "general", "body": map[string]any{"text": "mine"}}, CodeDenied)
}

// An editor's save that comes while the sender's filters run waits for
// the sender's save, and is then filtered on the sender's snapshot:
// edited_by never names the editor on the sender's text, and names him on
// his.
func TestEditorsSenderSaveOvertaken(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var runs atomic.Int32
	app, httpServer := newTestServer(t, extensionConfig(testExtension{"slow", func(r *Registrar) error {
		r.FilterMessage(func(_ context.Context, d *Draft) error {
			runs.Add(1)
			if d.Text() == "alice's text" {
				once.Do(func() {
					close(entered)
					<-release
				})
			}
			return nil
		})
		return nil
	}}))
	clients := dialGroup(t, httpServer, 2)
	alice, bob := clients[0], clients[1]
	id, _ := save(t, alice, "create", map[string]any{
		"body": map[string]any{"text": "@bob", "mentions": []any{bob.userID}},
		"ext":  map[string]any{"editors": map[string]any{"body.text": "mentioned"}},
	})
	alice.drain(t)
	bob.drain(t)

	// Alice's save waits in her filters, and Bob's waits for it.
	alice.write(t, map[string]any{"method": "message", "id": "alice-save", "params": map[string]any{
		"room_id": "general", "message_id": id, "body": map[string]any{"text": "alice's text", "mentions": []any{bob.userID}},
	}})
	<-entered
	bob.write(t, map[string]any{"method": "message", "id": "bob-save", "params": map[string]any{"message_id": id, "body": map[string]any{"text": "bob's text"}}})
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		app.saving.mu.Lock()
		lock := app.saving.held[apron.LogID(parseID(t, id))]
		waiting := lock != nil && lock.refs == 2
		app.saving.mu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("bob's save never waited for alice's")
		}
	}
	close(release)

	// Each snapshot as Bob receives it, by its text; then his reply.
	snapshots := map[string]map[string]any{}
	reply := bob.readUntil(t, func(frame map[string]any) bool {
		if params, _ := frame["params"].(map[string]any); frame["method"] == "message" && params["message_id"] == id {
			snapshots[params["body"].(map[string]any)["text"].(string)] = params
		}
		return frame["id"] == "bob-save"
	})
	if reply["result"] == nil {
		t.Fatalf("bob's save: %#v", reply)
	}
	want := map[string]any{"editors": map[string]any{"body.text": "mentioned"}}
	if got := snapshots["alice's text"]; got == nil || !reflect.DeepEqual(got["ext"], any(want)) {
		t.Fatalf("alice's snapshot %#v, want ext %#v", got, want)
	}
	want = map[string]any{"editors": map[string]any{"body.text": "mentioned", "edited_by": bob.userID}}
	if got := snapshots["bob's text"]; got == nil || !reflect.DeepEqual(got["ext"], any(want)) {
		t.Fatalf("bob's snapshot %#v, want ext %#v", got, want)
	}
	// The filter ran once for each save: the creation, Alice's, and Bob's.
	if n := runs.Load(); n != 3 {
		t.Fatalf("the filter ran %d times, want 3", n)
	}
}

// A sender's request that spells edited_by with an escape sets it no more
// than one that spells it plainly.
func TestEditorsEscapedEditedBy(t *testing.T) {
	_, httpServer := newTestServer(t, DefaultConfig())
	clients := dialGroup(t, httpServer, 2)
	alice, bob := clients[0], clients[1]
	bob.drain(t)
	// saveRaw sends a message request whose encoding spells edited_by
	// edited\u005fby, and returns the snapshot it makes.
	saveRaw := func(id string, params map[string]any) map[string]any {
		t.Helper()
		params["room_id"] = "general"
		frame, err := json.Marshal(map[string]any{"method": "message", "id": id, "params": params})
		if err != nil {
			t.Fatal(err)
		}
		frame = bytes.ReplaceAll(frame, []byte(`"edited_by"`), []byte(`"edited\u005fby"`))
		ctx, cancel := context.WithTimeout(context.Background(), ioTimeout)
		defer cancel()
		if err := alice.ws.Write(ctx, websocket.MessageText, frame); err != nil {
			t.Fatal(err)
		}
		return bob.notification(t, "message")
	}
	forged := map[string]any{"body.text": "mentioned", "edited_by": bob.userID}
	created := saveRaw("create", map[string]any{
		"body": map[string]any{"text": "Lunch, @bob", "mentions": []any{bob.userID}},
		"ext":  map[string]any{"editors": forged},
	})
	want := map[string]any{"editors": map[string]any{"body.text": "mentioned"}}
	if !reflect.DeepEqual(created["ext"], any(want)) {
		t.Fatalf("created ext %#v, want %#v", created["ext"], want)
	}
	edited := saveRaw("edit", map[string]any{"message_id": created["message_id"], "body": map[string]any{"text": "Lunch?", "mentions": []any{bob.userID}}, "ext": map[string]any{"editors": forged}})
	if !reflect.DeepEqual(edited["ext"], any(want)) {
		t.Fatalf("edited ext %#v, want %#v", edited["ext"], want)
	}
}
