//go:build slow

package federation

import (
	"encoding/json/v2"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/client"
)

// Long chaos tests, which the slow CI job runs (go test -tags slow).

// TestLongCatchUp: B is away while Carol writes hundreds of messages in
// three shared rooms, edits some, reacts to some, and deletes one; once B
// is back, Bob writes in each mirror room while B catches up, and each
// room converges.
func TestLongCatchUp(t *testing.T) {
	c := setUpChaos(t)
	ownerRooms, mirrorRooms := []string{c.ownerRoom}, []string{c.mirrorRoom}
	for i := range 2 {
		room, err := c.carol.CreateRoom(fmt.Sprintf("Room %d", i), false)
		if err != nil {
			t.Fatal(err)
		}
		mirrorRoom := shareWith(t, c.carol, room, addressB, c.dave)
		if err := c.dave.Call("room_join", map[string]string{"room_id": mirrorRoom, "user_id": "bob"}, nil); err != nil {
			t.Fatal(err)
		}
		ownerRooms, mirrorRooms = append(ownerRooms, room), append(mirrorRooms, mirrorRoom)
	}
	c.relay.set(func(r *relay) { r.down = true })
	c.relay.cut()
	c.disconnected()
	const n = 200
	for i, room := range ownerRooms {
		var ids []apron.LogID
		for j := range n {
			id, err := c.carol.Post(room, fmt.Sprintf("r%d carol %d", i, j))
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		for j := 0; j < n; j += 10 {
			if err := c.carol.Edit(room, ids[j], fmt.Sprintf("r%d carol %d, edited", i, j)); err != nil {
				t.Fatal(err)
			}
			if err := c.carol.Call("reactions", map[string]any{"message_id": ids[j+1], "emojis": []string{"👍"}}, nil); err != nil {
				t.Fatal(err)
			}
		}
		if err := c.carol.Delete(room, ids[n-1]); err != nil {
			t.Fatal(err)
		}
	}
	c.relay.set(func(r *relay) { r.down = false })
	bob := dialAs(t, c.b, c.bob)
	for i, room := range mirrorRooms {
		for j := range 20 {
			if err := postRetrying(t, bob, room, fmt.Sprintf("r%d bob %d", i, j)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i := range ownerRooms {
		got := c.convergeRooms(c.carol, c.bob, ownerRooms[i], mirrorRooms[i], true)
		// A shows the tombstone too, which B never copied.
		if len(got) != n+20 {
			t.Fatalf("room %d: %d messages on A, want %d", i, len(got), n+20)
		}
		if count(got, fmt.Sprintf("r%d carol 0, edited", i)) != 1 || count(got, fmt.Sprintf("r%d bob 19", i)) != 1 {
			t.Fatalf("room %d: %q", i, got)
		}
	}
	c.reactionsConverge()
}

// postRetrying posts text in room on conn, sending it again, with its
// request id, while the answer is retry_after, as a client does.
func postRetrying(t *testing.T, conn *client.Conn, room, text string) error {
	t.Helper()
	id := fmt.Sprintf("post %s %s", room, text)
	deadline := time.Now().Add(60 * time.Second)
	for {
		_, err := callID(t, conn, id, "message", map[string]any{"room_id": room, "body": map[string]any{"text": text}})
		if codeOf(err) != apron.CodeRetryAfter || time.Now().After(deadline) {
			return err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestCatchUpPastActionLimit: while B is away, Carol changes more
// reaction sets than a user may at once: B writes them as
// carol@a.example, past her limit here, which answers retry_after, and
// the mirror catches up again later. B converges, at the limit's pace.
func TestCatchUpPastActionLimit(t *testing.T) {
	c := setUpChaos(t)
	var ids []apron.LogID
	for i := range 128 {
		id, err := c.carol.Post(c.ownerRoom, fmt.Sprintf("m%d", i))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	c.caughtUp(c.carol, c.ownerRoom)
	c.relay.set(func(r *relay) { r.down = true })
	c.relay.cut()
	c.disconnected()
	for i, id := range ids {
		if i == 118 {
			// Carol's own limit on A: she waits for it to refill.
			time.Sleep(6 * time.Second)
		}
		if err := c.carol.Call("reactions", map[string]any{"message_id": id, "emojis": []string{"👍"}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	started := time.Now()
	c.relay.set(func(r *relay) { r.down = false })
	c.connected()
	c.reactionsConverge()
	t.Logf("converged in %s", time.Since(started))
}

// TestLostResultMirrorRestart: A carries out Bob's post, edit, and
// deletion, but each result, and record, is lost on the way to B, which
// restarts: Bob's client sends each again, which A answers as before,
// and B's copy follows A's records once; nothing is twice on either
// side.
func TestLostResultMirrorRestart(t *testing.T) {
	c := setUpChaos(t)
	kept, err := c.bob.Post(c.mirrorRoom, "kept")
	if err != nil {
		t.Fatal(err)
	}
	c.indexed(c.bob)
	var lost apron.LogID
	phases := []struct {
		id     string
		params func() map[string]any
		onA    func(apron.Message) bool
	}{
		{"post", func() map[string]any {
			return map[string]any{"room_id": c.mirrorRoom, "body": map[string]any{"text": "lost result"}}
		}, withText("lost result")},
		{"edit", func() map[string]any {
			return map[string]any{"room_id": c.mirrorRoom, "message_id": lost, "body": map[string]any{"text": "lost result, edited"}}
		}, withText("lost result, edited")},
		{"delete", func() map[string]any {
			return map[string]any{"room_id": c.mirrorRoom, "message_id": kept, "deleted": true}
		}, func(m apron.Message) bool { return m.Deleted }},
	}
	for _, phase := range phases {
		bob := dialAs(t, c.b, c.bob)
		c.relay.set(func(r *relay) { r.deaf = true })
		params := phase.params()
		if _, err := callID(t, bob, phase.id, "message", params); codeOf(err) != apron.CodeRetryAfter {
			t.Fatalf("%s: %v, want retry_after", phase.id, err)
		}
		find(t, c.carol, c.ownerRoom, phase.onA)
		c.restartMirror(func() {
			c.relay.set(func(r *relay) { r.deaf = false })
			c.relay.cut()
		})
		c.connected()
		bob = dialAs(t, c.b, c.bob)
		raw, err := callID(t, bob, phase.id, "message", params)
		if err != nil {
			t.Fatalf("%s again: %v", phase.id, err)
		}
		if phase.id == "post" {
			var result apron.MessageResult
			if err := json.Unmarshal(raw, &result); err != nil {
				t.Fatal(err)
			}
			lost = result.MessageID
		}
	}
	// Bob's client after B's restart, whose request ids are new (§1.2).
	if _, err := dialAs(t, c.b, c.bob).Call(t.Context(), "message", map[string]any{"room_id": c.mirrorRoom, "body": map[string]any{"text": "after"}}); err != nil {
		t.Fatal(err)
	}
	c.a.Settle()
	c.b.Settle()
	c.indexed(c.bob)
	got := c.converge(c.carol, c.bob)
	want := []string{"bob@b.example: (deleted)", "bob@b.example: after", "bob@b.example: lost result, edited"}
	if !slices.Equal(got, want) {
		t.Fatalf("A's room: %q, want %q", got, want)
	}
	if n := notices(c.bob); len(n) != 0 {
		t.Fatalf("Bob got notices: %q", n)
	}
}

// TestLostResultOwnerRestart: A carries out Bob's edit, deletion, and
// reactions, their results are lost, and A restarts, which forgets what
// it deduplicates in memory: Bob's client sends each again, which A
// answers from what it keeps of the link's requests, and records nothing
// new.
func TestLostResultOwnerRestart(t *testing.T) {
	c := setUpChaos(t)
	first, err := c.bob.Post(c.mirrorRoom, "first")
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.bob.Post(c.mirrorRoom, "second")
	if err != nil {
		t.Fatal(err)
	}
	hello, err := c.carol.Post(c.ownerRoom, "hello")
	if err != nil {
		t.Fatal(err)
	}
	copied := find(t, c.bob, c.mirrorRoom, withText("hello"))
	c.indexed(c.bob)
	phases := []struct {
		id, method string
		params     map[string]any
		onA        func() bool
	}{
		{"edit", "message", map[string]any{"room_id": c.mirrorRoom, "message_id": first, "body": map[string]any{"text": "first, edited"}},
			func() bool { return count(summary(messages(t, c.carol, c.ownerRoom)), "first, edited") == 1 }},
		{"delete", "message", map[string]any{"room_id": c.mirrorRoom, "message_id": second, "deleted": true},
			func() bool { return count(summary(messages(t, c.carol, c.ownerRoom)), "(deleted)") == 1 }},
		{"react", "reactions", map[string]any{"message_id": copied.MessageID, "emojis": []string{"👍"}},
			func() bool { return len(reactionSets(t, c.carol, c.ownerRoom, hello)["bob@b.example"]) == 1 }},
	}
	for _, phase := range phases {
		bob := dialAs(t, c.b, c.bob)
		c.relay.set(func(r *relay) { r.deaf = true })
		if _, err := callID(t, bob, phase.id, phase.method, phase.params); codeOf(err) != apron.CodeRetryAfter {
			t.Fatalf("%s: %v, want retry_after", phase.id, err)
		}
		eventually(t, phase.id+" on A", phase.onA)
		c.restartOwner(func() { c.relay.set(func(r *relay) { r.deaf = false }) })
		c.connected()
		if _, err := callID(t, bob, phase.id, phase.method, phase.params); err != nil {
			t.Fatalf("%s again: %v", phase.id, err)
		}
	}
	if _, err := c.bob.Post(c.mirrorRoom, "after"); err != nil {
		t.Fatal(err)
	}
	c.a.Settle()
	c.b.Settle()
	got := c.converge(c.carol, c.bob)
	want := []string{"bob@b.example: (deleted)", "bob@b.example: after", "bob@b.example: first, edited", "carol: hello"}
	if !slices.Equal(got, want) {
		t.Fatalf("A's room: %q, want %q", got, want)
	}
	// One snapshot of each write on A.
	snapshots := 0
	for _, m := range records(t, c.carol, c.ownerRoom).Messages {
		if m.Body.Text == "first, edited" {
			snapshots++
		}
	}
	if snapshots != 1 {
		t.Fatalf("%d snapshots of Bob's edit on A", snapshots)
	}
	if n := notices(c.bob); len(n) != 0 {
		t.Fatalf("Bob got notices: %q", n)
	}
}
