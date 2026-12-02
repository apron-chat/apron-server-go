package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/client"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
	"github.com/apron-chat/apron-server-go/store"
)

// Chaos tests: restarts of either server mid-traffic, crashes between a
// mirror's commit, its act, and its Link.Record, the record-vs-result
// race, concurrent writes, several mirrors, load, and a misbehaving
// mirror. The mirror dials the owner through a TCP proxy (relay), so
// that the owner can restart on another port, and the connection can be
// cut, refused, or lose the owner's replies.

// relay forwards TCP connections to target, the owner's test server:
// it can cut every connection, refuse new ones, and swallow what the
// owner sends (deaf), as a connection whose replies were lost.
type relay struct {
	t  *testing.T
	ln net.Listener

	mu     sync.Mutex
	target string
	down   bool
	deaf   bool
	conns  map[net.Conn]struct{}
}

func newRelay(t *testing.T, target string) *relay {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &relay{t: t, ln: ln, target: target, conns: make(map[net.Conn]struct{})}
	go r.serve()
	t.Cleanup(func() { _ = ln.Close(); r.cut() })
	return r
}

// url is the WebSocket URL of the relay, for --federation.dial.
func (r *relay) url() string { return "ws://" + r.ln.Addr().String() + "/ws" }

func (r *relay) serve() {
	for {
		client, err := r.ln.Accept()
		if err != nil {
			return
		}
		r.mu.Lock()
		target, down := r.target, r.down
		r.mu.Unlock()
		if down {
			_ = client.Close()
			continue
		}
		upstream, err := net.Dial("tcp", target)
		if err != nil {
			_ = client.Close()
			continue
		}
		r.mu.Lock()
		r.conns[client], r.conns[upstream] = struct{}{}, struct{}{}
		r.mu.Unlock()
		go func() {
			_, _ = io.Copy(upstream, client)
			_ = upstream.Close()
			_ = client.Close()
		}()
		go func() {
			buf := make([]byte, 32<<10)
			for {
				n, err := upstream.Read(buf)
				r.mu.Lock()
				deaf := r.deaf
				r.mu.Unlock()
				if n > 0 && !deaf {
					if _, werr := client.Write(buf[:n]); werr != nil {
						break
					}
				}
				if err != nil {
					break
				}
			}
			_ = upstream.Close()
			_ = client.Close()
		}()
	}
}

// cut closes every connection through the relay.
func (r *relay) cut() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for c := range r.conns {
		_ = c.Close()
	}
	clear(r.conns)
}

func (r *relay) set(f func(r *relay)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f(r)
}

// chaos is a world whose owner keeps its state in ownerMemory, so that it
// restarts, and whose mirror dials it through a relay.
type chaos struct {
	*world
	ownerMemory *store.Memory
	relay       *relay
	carolToken  string
	// configure, if set, changes A's config at each start.
	configure func(*aprond.Config)
}

func serveOwnerStore(t *testing.T, memory *store.Memory, configure func(*aprond.Config), mirrors ...string) (*aprondtest.Server, *Federation) {
	f := &Federation{}
	f.Settings.Self = ownerAddress
	f.Settings.Mirrors = append([]string{mirrorAddress}, mirrors...)
	config := aprond.DefaultConfig()
	config.Store = memory
	if configure != nil {
		configure(&config)
	}
	return aprondtest.Serve(t, config, f), f
}

// setUpChaos is setUp with an owner that restarts and a relay between
// the two.
func setUpChaos(t *testing.T) *chaos { return setUpChaosWith(t, nil) }

// setUpChaosWith is setUpChaos with A's config changed by configure.
func setUpChaosWith(t *testing.T, configure func(*aprond.Config)) *chaos {
	c := &chaos{world: &world{t: t, memory: store.NewMemory()}, ownerMemory: store.NewMemory(), configure: configure}
	w := c.world
	w.a, w.owner = serveOwnerStore(t, c.ownerMemory, configure)
	c.relay = newRelay(t, strings.TrimPrefix(w.a.URL, "http://"))
	w.carol = w.a.Member("carol", aprond.RoleAdmin)
	c.carolToken = w.carol.Token
	var err error
	if w.ownerRoom, err = w.carol.CreateRoom("Ops", false); err != nil {
		t.Fatal(err)
	}
	w.invite = inviteFor(t, w.carol, w.ownerRoom, mirrorAddress)
	w.b, w.mirror = serveMirror(t, w.memory, c.relay.url())
	w.dave = w.b.Member("dave", aprond.RoleAdmin)
	if w.mirrorRoom, err = w.dave.CreateRoom("Ops on a.example", false); err != nil {
		t.Fatal(err)
	}
	if _, err := w.dave.Command(w.mirrorRoom, "/federation connect `"+w.invite+"`"); err != nil {
		t.Fatalf("/federation connect: %v", err)
	}
	w.bob = w.b.Member("bob")
	if err := w.bob.Call("room_join", map[string]string{"room_id": w.mirrorRoom}, nil); err != nil {
		t.Fatal(err)
	}
	w.connected()
	return c
}

var inviteRE = regexp.MustCompile("`(https://link\\.apron\\.chat/#[^`]+)`")

// inviteFor shares room with the mirror at address, as admin, and
// returns the invite.
func inviteFor(t *testing.T, admin *aprondtest.Client, room, address string) string {
	t.Helper()
	notices, err := admin.Command(room, "/federation invite "+address)
	if err != nil || len(notices) != 1 {
		t.Fatalf("/federation invite: %q, %v", notices, err)
	}
	invite := inviteRE.FindStringSubmatch(notices[0])
	if invite == nil {
		t.Fatalf("no invite in %q", notices[0])
	}
	return invite[1]
}

// restartOwner stops A and starts it again on its store, on another
// port, which the relay forwards to from now on; Carol signs in again.
func (c *chaos) restartOwner(meanwhile func()) {
	c.t.Helper()
	c.relay.set(func(r *relay) { r.down = true })
	if err := c.a.Shutdown(c.t.Context()); err != nil {
		c.t.Fatal(err)
	}
	c.relay.cut()
	if meanwhile != nil {
		meanwhile()
	}
	c.a, c.owner = serveOwnerStore(c.t, c.ownerMemory, c.configure)
	c.relay.set(func(r *relay) { r.target, r.down = strings.TrimPrefix(c.a.URL, "http://"), false })
	c.carol = c.a.Dial()
	if err := c.carol.SignInWithToken(c.carolToken); err != nil {
		c.t.Fatal(err)
	}
}

// restartMirror stops B and starts it again on its store; Bob signs in
// again.
func (c *chaos) restartMirror(meanwhile func()) {
	c.t.Helper()
	bobToken := c.bob.Token
	if err := c.b.Shutdown(c.t.Context()); err != nil {
		c.t.Fatal(err)
	}
	if meanwhile != nil {
		meanwhile()
	}
	c.b, c.mirror = serveMirror(c.t, c.memory, c.relay.url())
	c.bob = c.b.Dial()
	if err := c.bob.SignInWithToken(bobToken); err != nil {
		c.t.Fatal(err)
	}
}

// ownerLatest is the latest log_id of A's room.
func (w *world) ownerLatest(c *aprondtest.Client, room string) apron.LogID {
	w.t.Helper()
	var top apron.HistoryResult
	if err := c.Call("history", apron.HistoryParams{RoomID: room, Limit: 1}, &top); err != nil {
		w.t.Fatal(err)
	}
	return top.LatestLogID
}

// caughtUp waits until B's cursor is at A's room's latest record.
func (w *world) caughtUp(carol *aprondtest.Client, ownerRoom string) {
	w.t.Helper()
	latest := w.ownerLatest(carol, ownerRoom)
	eventually(w.t, "the mirror catches up", func() bool {
		m := w.mirrorOf()
		if m == nil {
			return false
		}
		return m.position() >= latest
	})
}

// converge waits until A's room and B's mirror room hold the same
// messages, each side's own users' as written there, and returns them as
// A shows them. A's users are carol..., and B's bob...: on B, carol is
// carol@a.example; on A, bob is bob@b.example.
func (w *world) converge(carol, bob *aprondtest.Client) []string {
	w.t.Helper()
	return w.convergeRooms(carol, bob, w.ownerRoom, w.mirrorRoom, false)
}

// convergeRooms is converge for A's room ownerRoom and B's mirrorRoom,
// without comparing tombstones if skipTombstones: a message posted and
// deleted on A while B was away is never copied.
func (w *world) convergeRooms(carol, bob *aprondtest.Client, ownerRoom, mirrorRoom string, skipTombstones bool) []string {
	w.t.Helper()
	var onA, onB []string
	live := func(lines []string) []string {
		if !skipTombstones {
			return lines
		}
		return slices.DeleteFunc(slices.Clone(lines), func(line string) bool { return strings.HasSuffix(line, ": (deleted)") })
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		onA = summary(messages(w.t, carol, ownerRoom))
		onB = summary(messages(w.t, bob, mirrorRoom))
		if slices.Equal(normalizeA(live(onA)), normalizeB(live(onB))) {
			return onA
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("A and B do not converge:\nA: %q\nB: %q", onA, onB)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// normalizeA maps A's lines to the IDs as B shows them, sorted.
func normalizeA(lines []string) []string {
	var out []string
	for _, line := range lines {
		from, text, _ := strings.Cut(line, ": ")
		if id, ok := strings.CutSuffix(from, "@b.example"); ok {
			from = id
		} else {
			from += "@a.example"
		}
		out = append(out, from+": "+text)
	}
	slices.Sort(out)
	return out
}

func normalizeB(lines []string) []string {
	out := slices.Clone(lines)
	slices.Sort(out)
	return out
}

// count is how many of lines end with ": "+text.
func count(lines []string, text string) int {
	n := 0
	for _, line := range lines {
		if strings.HasSuffix(line, ": "+text) {
			n++
		}
	}
	return n
}

// notices are the ~private notices c got so far.
func notices(c *aprondtest.Client) []string {
	var found []string
	for _, f := range c.Conn.Pending() {
		var m apron.Message
		if f.Method == "message" && json.Unmarshal(f.Params, &m) == nil && m.From.UserID == "~private" {
			found = append(found, m.Body.Text)
		}
	}
	return found
}

// TestOwnerRestart: A stops and starts again on its store, mid-traffic:
// Carol and Bob each write while A is down and around its restart. Every
// message is on both sides once, the link's bot signs in again with the
// invite's token, Bob's remote user and its index on A hold, and B's
// later writes reach A.
func TestOwnerRestart(t *testing.T) {
	c := setUpChaos(t)
	for i := range 5 {
		if _, err := c.carol.Post(c.ownerRoom, fmt.Sprintf("carol %d", i)); err != nil {
			t.Fatal(err)
		}
		if _, err := c.bob.Post(c.mirrorRoom, fmt.Sprintf("bob %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	// Restart A while Bob's last writes may still be on their way.
	c.restartOwner(func() {
		if _, err := c.bob.Post(c.mirrorRoom, "bob while a is down"); err != nil {
			t.Fatal(err)
		}
	})
	if _, err := c.carol.Post(c.ownerRoom, "carol after the restart"); err != nil {
		t.Fatal(err)
	}
	c.bob.Message(func(m apron.Message) bool { return m.Body.Text == "carol after the restart" })
	if _, err := c.bob.Post(c.mirrorRoom, "bob after the restart"); err != nil {
		t.Fatal(err)
	}
	c.carol.Message(func(m apron.Message) bool { return m.Body.Text == "bob after the restart" })
	c.a.Settle()
	c.b.Settle()
	if n := notices(c.bob); len(n) != 0 {
		t.Errorf("Bob got notices: %q", n)
	}
	link := c.mirrorOf().p.link
	for _, m := range messages(t, c.bob, c.mirrorRoom) {
		if m.From.UserID == "bob" && len(link.Remotes(m.MessageID)) != 1 {
			t.Errorf("B's index of %q: %+v", m.Body.Text, link.Remotes(m.MessageID))
		}
	}
	got := c.converge(c.carol, c.bob)
	for _, text := range []string{"carol 0", "bob 4", "bob while a is down", "carol after the restart", "bob after the restart"} {
		if count(got, text) != 1 {
			t.Fatalf("%q on A %d times: %q", text, count(got, text), got)
		}
	}
	if len(got) != 13 {
		t.Fatalf("A's room: %d messages, want 13: %q", len(got), got)
	}
}

// disconnected waits until the mirror has no connection to the owner.
func (w *world) disconnected() {
	w.t.Helper()
	m := w.mirrorOf()
	eventually(w.t, "the mirror is disconnected", func() bool {
		m.connMu.Lock()
		defer m.connMu.Unlock()
		return m.conn == nil
	})
}

// indexed waits until B's index maps each of Bob's messages in the
// mirror room, but tombstones, to exactly one message of A's.
func (w *world) indexed(bob *aprondtest.Client) {
	w.t.Helper()
	eventually(w.t, "B's index maps each of Bob's messages", func() bool {
		link := w.mirrorOf().p.link
		for _, m := range messages(w.t, bob, w.mirrorRoom) {
			if m.From.UserID == "bob" && !m.Deleted && len(link.Remotes(m.MessageID)) != 1 {
				return false
			}
		}
		return true
	})
}

// TestMirrorCrashBeforeSend: B commits Bob's writes while it cannot reach
// A, and crashes before sending them; once it starts again, each reaches A
// once: a post, an edit of it, a deletion of an earlier one, and a
// reaction.
func TestMirrorCrashBeforeSend(t *testing.T) {
	c := setUpChaos(t)
	early, err := c.bob.Post(c.mirrorRoom, "early")
	if err != nil {
		t.Fatal(err)
	}
	hello, err := c.carol.Post(c.ownerRoom, "hello")
	if err != nil {
		t.Fatal(err)
	}
	copied := c.bob.Message(func(m apron.Message) bool { return m.Body.Text == "hello" })
	c.carol.Message(func(m apron.Message) bool { return m.Body.Text == "early" })
	c.indexed(c.bob)

	c.relay.set(func(r *relay) { r.down = true })
	c.relay.cut()
	c.disconnected()
	unsent, err := c.bob.Post(c.mirrorRoom, "unsent")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.bob.Edit(c.mirrorRoom, unsent, "unsent, edited"); err != nil {
		t.Fatal(err)
	}
	if err := c.bob.Delete(c.mirrorRoom, early); err != nil {
		t.Fatal(err)
	}
	if err := c.bob.Call("reactions", map[string]any{"message_id": copied.MessageID, "emojis": []string{"👍"}}, nil); err != nil {
		t.Fatal(err)
	}
	c.restartMirror(func() { c.relay.set(func(r *relay) { r.down = false }) })
	c.connected()
	c.carol.Message(func(m apron.Message) bool { return m.Body.Text == "unsent, edited" })
	reactionsOf(t, c.carol, func(r apron.Reactions) bool { return r.MessageID == hello })
	c.b.Settle()
	c.a.Settle()
	c.indexed(c.bob)
	got := c.converge(c.carol, c.bob)
	want := []string{"bob@b.example: (deleted)", "bob@b.example: unsent, edited", "carol: hello"}
	if slices.Sort(got); !slices.Equal(got, want) {
		t.Fatalf("A's room: %q, want %q", got, want)
	}
	if n := notices(c.bob); len(n) != 0 {
		t.Fatalf("Bob got notices: %q", n)
	}
	var page apron.HistoryResult
	if err := c.carol.Call("history", apron.HistoryParams{RoomID: c.ownerRoom, After: apron.At(0)}, &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Reactions) != 1 || page.Reactions[0].Reactions[0].From.UserID != "bob@b.example" {
		t.Fatalf("reactions on A: %+v", page.Reactions)
	}
}

// TestMirrorCrashLostResult: A carries out Bob's writes, but its results
// (and records) never reach B, which crashes before Link.Record, and
// starts again: B sends each again, which A answers as before (its
// deduplication, its index), and B records the message once; nothing is
// twice on either side, and Bob gets no notice.
func TestMirrorCrashLostResult(t *testing.T) {
	c := setUpChaos(t)
	kept, err := c.bob.Post(c.mirrorRoom, "kept")
	if err != nil {
		t.Fatal(err)
	}
	c.carol.Message(func(m apron.Message) bool { return m.Body.Text == "kept" })
	c.indexed(c.bob)
	// B's index may have the message from A's record before B has the
	// act's result: B handles it before the relay goes deaf.
	c.b.Settle()

	c.relay.set(func(r *relay) { r.deaf = true })
	lost, err := c.bob.Post(c.mirrorRoom, "lost result")
	if err != nil {
		t.Fatal(err)
	}
	onA := c.carol.Message(func(m apron.Message) bool { return m.Body.Text == "lost result" })
	c.restartMirror(func() {
		c.relay.cut()
		c.relay.set(func(r *relay) { r.deaf = false })
	})
	c.connected()
	c.b.Settle()
	c.indexed(c.bob)
	if remotes := c.mirrorOf().p.link.Remotes(lost); len(remotes) != 1 || remotes[0].Message != onA.MessageID.String() {
		t.Fatalf("B's index of the message: %+v, want %s", remotes, onA.MessageID)
	}
	// An edit, then a deletion, each of whose results is lost, then B
	// restarts.
	phases := []struct {
		write func() error
		onA   func(apron.Message) bool
	}{
		{func() error { return c.bob.Edit(c.mirrorRoom, lost, "lost result, edited") },
			func(m apron.Message) bool { return m.Body.Text == "lost result, edited" }},
		{func() error { return c.bob.Delete(c.mirrorRoom, kept) },
			func(m apron.Message) bool { return m.Deleted }},
	}
	for _, phase := range phases {
		c.relay.set(func(r *relay) { r.deaf = true })
		if err := phase.write(); err != nil {
			t.Fatal(err)
		}
		c.carol.Message(phase.onA)
		c.restartMirror(func() {
			c.relay.cut()
			c.relay.set(func(r *relay) { r.deaf = false })
		})
		c.connected()
		// B sends the write again before the next phase.
		c.b.Settle()
	}
	if _, err := c.bob.Post(c.mirrorRoom, "after"); err != nil {
		t.Fatal(err)
	}
	c.carol.Message(func(m apron.Message) bool { return m.Body.Text == "after" })
	c.a.Settle()
	c.b.Settle()
	got := c.converge(c.carol, c.bob)
	want := []string{"bob@b.example: (deleted)", "bob@b.example: lost result, edited", "bob@b.example: after"}
	if !slices.Equal(got, want) {
		t.Fatalf("A's room: %q, want %q", got, want)
	}
	if n := notices(c.bob); len(n) != 0 {
		t.Fatalf("Bob got notices: %q", n)
	}
}

// TestLostResultOwnerRestart: A carries out Bob's edit, deletion, and
// reaction, their results are lost, and A restarts, which forgets the
// request ids it deduplicates by: B sends each again to the new A.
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
	copied := c.bob.Message(func(m apron.Message) bool { return m.Body.Text == "hello" })
	c.carol.Message(func(m apron.Message) bool { return m.Body.Text == "second" })
	c.indexed(c.bob)
	c.b.Settle()

	phases := []struct {
		write func() error
		onA   func()
	}{
		{func() error { return c.bob.Edit(c.mirrorRoom, first, "first, edited") },
			func() { c.carol.Message(func(m apron.Message) bool { return m.Body.Text == "first, edited" }) }},
		{func() error { return c.bob.Delete(c.mirrorRoom, second) },
			func() { c.carol.Message(func(m apron.Message) bool { return m.Deleted }) }},
		{func() error {
			return c.bob.Call("reactions", map[string]any{"message_id": copied.MessageID, "emojis": []string{"👍"}}, nil)
		}, func() { reactionsOf(t, c.carol, func(r apron.Reactions) bool { return r.MessageID == hello }) }},
	}
	for _, phase := range phases {
		c.relay.set(func(r *relay) { r.deaf = true })
		if err := phase.write(); err != nil {
			t.Fatal(err)
		}
		phase.onA()
		c.restartOwner(func() { c.relay.set(func(r *relay) { r.deaf = false }) })
		c.connected()
		// B sends the write again before the next phase.
		c.b.Settle()
	}
	if _, err := c.bob.Post(c.mirrorRoom, "after"); err != nil {
		t.Fatal(err)
	}
	c.carol.Message(func(m apron.Message) bool { return m.Body.Text == "after" })
	c.a.Settle()
	c.b.Settle()
	got := c.converge(c.carol, c.bob)
	want := []string{"bob@b.example: (deleted)", "bob@b.example: after", "bob@b.example: first, edited", "carol: hello"}
	if slices.Sort(got); !slices.Equal(got, want) {
		t.Fatalf("A's room: %q, want %q", got, want)
	}
	if n := notices(c.bob); len(n) != 0 {
		t.Fatalf("Bob got notices: %q", n)
	}
}

// linkConn signs in to A as the mirror's link, with the invite's token,
// as a misbehaving or replaying mirror would.
func (c *chaos) linkConn() *client.Conn {
	c.t.Helper()
	_, _, token, _ := parseInvite(c.invite)
	conn, err := client.Dial(c.t.Context(), c.a.WebSocketURL(), apron.AuthParams{Scheme: "token", Token: token})
	if err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// actOn sends federation.act on conn with the request id id.
func actOn(t *testing.T, conn *client.Conn, id string, params map[string]any) (jsontext.Value, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	return conn.CallID(ctx, id, "federation.act", params)
}

// TestOwnerRestartResentEdit: the same edit act, with the same request
// id, before and after A restarts, as B sends it when A's result was lost
// in A's restart (TestLostResultOwnerRestart): A forgets the request ids
// it deduplicates by as it restarts, but keeps the mirror's IDs of the
// edits it carried out, so it does not carry out the edit again, a second
// snapshot of the same text, broadcast to every member and mirror.
func TestOwnerRestartResentEdit(t *testing.T) {
	c := setUpChaos(t)
	conn := c.linkConn()
	post := map[string]any{"user_id": "eve", "name": "Eve", "method": "message", "params": map[string]any{
		"room_id": c.ownerRoom, "body": map[string]string{"text": "v1"},
		"ext": map[string]any{"remote": map[string]string{"room_id": c.mirrorRoom, "message_id": "1"}},
	}}
	raw, err := actOn(t, conn, "eve:1", post)
	if err != nil {
		t.Fatal(err)
	}
	var posted apron.MessageResult
	if err := json.Unmarshal(raw, &posted); err != nil {
		t.Fatal(err)
	}
	// As the mirror sends it: with its own ID of the write (actParams.ID).
	edit := map[string]any{"user_id": "eve", "name": "Eve", "id": "2", "method": "message", "params": map[string]any{
		"room_id": c.ownerRoom, "message_id": posted.MessageID, "body": map[string]string{"text": "v2"},
	}}
	if _, err := actOn(t, conn, "eve:2", edit); err != nil {
		t.Fatal(err)
	}
	// The same request again, on the same A: a duplicate.
	if _, err := actOn(t, conn, "eve:2", edit); err != nil {
		t.Fatal(err)
	}
	c.restartOwner(nil)
	conn = c.linkConn()
	if _, err := actOn(t, conn, "eve:2", edit); err != nil {
		t.Fatalf("the edit again after the restart: %v", err)
	}
	var page apron.HistoryResult
	if err := c.carol.Call("history", apron.HistoryParams{RoomID: c.ownerRoom, After: apron.At(0)}, &page); err != nil {
		t.Fatal(err)
	}
	var snapshots []string
	for _, m := range page.Messages {
		if m.MessageID == posted.MessageID {
			snapshots = append(snapshots, m.Body.Text)
		}
	}
	if !slices.Equal(snapshots, []string{"v1", "v2"}) {
		t.Fatalf("Eve's message's snapshots on A: %q, want [v1 v2]", snapshots)
	}
}

// TestOwnerActDuringShutdown: acts that A answers as it shuts down are
// answered with an error that a mirror sends again (retry_after,
// internal_error), or by the connection's end, never as a refusal of the
// act itself: B drops a write A refuses, for good, and tells its writer
// (TestOwnerRestart lost Bob's message so, about once in 20 runs).
func TestOwnerActDuringShutdown(t *testing.T) {
	c := setUpChaos(t)
	conn := c.linkConn()
	var (
		mu      sync.Mutex
		refused []string
		wg      sync.WaitGroup
	)
	stop := make(chan struct{})
	for g := range 8 {
		wg.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				// A new user each time, as Bob's first write is.
				id := fmt.Sprintf("u%d-%d", g, i)
				_, err := actOn(t, conn, id+":1", map[string]any{"user_id": id, "method": "message", "params": map[string]any{
					"room_id": c.ownerRoom, "body": map[string]string{"text": id},
				}})
				if e, ok := errors.AsType[*apron.Error](err); ok && e.Code != apron.CodeRetryAfter && e.Code != apron.CodeInternalError {
					mu.Lock()
					refused = append(refused, fmt.Sprintf("%s: %d %s", id, e.Code, e.Message))
					mu.Unlock()
				}
				if err != nil && errors.Is(err, apron.ErrClosed) {
					return
				}
			}
		})
	}
	time.Sleep(100 * time.Millisecond)
	if err := c.a.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	close(stop)
	wg.Wait()
	if len(refused) > 0 {
		t.Fatalf("A refused %d acts as it shut down, such as %q", len(refused), refused[0])
	}
}

// raceWrites has Bob post, edit at once, and delete some of his messages
// on B, while Carol posts on A, and checks both sides converge: each
// message once, as its author's, no echo, B's index mapping each of Bob's
// messages, and no notice.
func raceWrites(t *testing.T, c *chaos, n int) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		for i := range n {
			if _, err := c.carol.Conn.Call(t.Context(), "message", map[string]any{"room_id": c.ownerRoom, "body": map[string]string{"text": fmt.Sprintf("carol %d", i)}}); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for i := range n {
		id, err := c.bob.Post(c.mirrorRoom, fmt.Sprintf("bob %d", i))
		if err != nil {
			t.Fatal(err)
		}
		if err := c.bob.Edit(c.mirrorRoom, id, fmt.Sprintf("bob %d v2", i)); err != nil {
			t.Fatal(err)
		}
		if i%3 == 0 {
			if err := c.bob.Delete(c.mirrorRoom, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	c.b.Settle()
	c.a.Settle()
	// Tombstones are not compared: a message Bob deleted before B's
	// follower read the log as far as his post is never sent, as the event
	// of the post carries its tombstone by then (a deletion redacts the
	// earlier records), so A never has it, as B never has a message posted
	// and deleted on A while B was away. Under load (CI) this happens to
	// one of the deleted messages now and then.
	got := c.convergeRooms(c.carol, c.bob, c.ownerRoom, c.mirrorRoom, true)
	if live := (n + n - (n+2)/3); len(got) < live {
		t.Fatalf("A's room: %d messages, want at least %d: %q", len(got), live, got)
	}
	for i := range n {
		want := fmt.Sprintf("bob %d v2", i)
		if i%3 == 0 {
			want = "(deleted)"
		}
		if i%3 != 0 && count(got, want) != 1 {
			t.Fatalf("%q on A %d times", want, count(got, want))
		}
	}
	c.indexed(c.bob)
	if n := notices(c.bob); len(n) != 0 {
		t.Fatalf("Bob got notices: %q", n)
	}
	// No message of Bob's on B goes back to an older text: B applies no
	// stale snapshot of A's over Bob's newer one.
	var page apron.HistoryResult
	if err := c.bob.Call("history", apron.HistoryParams{RoomID: c.mirrorRoom, After: apron.At(0), Limit: 1000}, &page); err != nil {
		t.Fatal(err)
	}
	texts := make(map[apron.LogID][]string)
	for _, m := range page.Messages {
		if !m.Deleted {
			texts[m.MessageID] = append(texts[m.MessageID], m.Body.Text)
		}
	}
	for _, seq := range texts {
		for i := 1; i < len(seq); i++ {
			if strings.HasSuffix(seq[i-1], " v2") && !strings.HasSuffix(seq[i], " v2") {
				t.Fatalf("a message on B went back from %q to %q: %q", seq[i-1], seq[i], seq)
			}
		}
	}
}

// TestRecordResultRace: Bob's writes, each edited at once, some deleted,
// while Carol writes: A's record of each of Bob's acts reaches B before
// or after the act's result, in either order, and B records each message
// once, applies no stale snapshot over Bob's newer one, and echoes none.
func TestRecordResultRace(t *testing.T) {
	c := setUpChaos(t)
	raceWrites(t, c, 30)
}

// TestRecordResultRaceDelegated: as TestRecordResultRace, with Bob's grant
// to the link to act as him (/delegate), so that B can apply A's
// snapshots of his messages, the stale ones too.
func TestRecordResultRaceDelegated(t *testing.T) {
	c := setUpChaos(t)
	if _, err := c.bob.Command(c.mirrorRoom, "/delegate "+ownerAddress); err != nil {
		t.Fatalf("/delegate: %v", err)
	}
	raceWrites(t, c, 30)
}

// reactionState is the room's reactions as c reads them: for each message,
// by its latest text, each user's latest set, but empty ones, with the
// user_ids mapped by normalize.
func reactionState(t *testing.T, c *aprondtest.Client, room string, normalize func(string) string) map[string]map[string]string {
	t.Helper()
	text := make(map[apron.LogID]string)
	for _, m := range messages(t, c, room) {
		text[m.MessageID] = m.Body.Text
		if m.Deleted {
			text[m.MessageID] = "(deleted)"
		}
	}
	type key struct {
		message apron.LogID
		user    string
	}
	latest := make(map[key]apron.LogID)
	sets := make(map[key][]string)
	after := apron.LogID(0)
	for {
		var page apron.HistoryResult
		if err := c.Call("history", apron.HistoryParams{RoomID: room, After: apron.At(after)}, &page); err != nil {
			t.Fatal(err)
		}
		for _, r := range page.Reactions {
			for _, reaction := range r.Reactions {
				k := key{r.MessageID, reaction.From.UserID}
				if r.LogID >= latest[k] {
					latest[k], sets[k] = r.LogID, reaction.Emojis
				}
			}
		}
		if !page.More {
			break
		}
		after = page.LastLogID + 1
	}
	state := make(map[string]map[string]string)
	for k, emojis := range sets {
		if len(emojis) == 0 || text[k.message] == "(deleted)" {
			continue
		}
		m := state[text[k.message]]
		if m == nil {
			m = make(map[string]string)
			state[text[k.message]] = m
		}
		sorted := slices.Clone(emojis)
		slices.Sort(sorted)
		m[normalize(k.user)] = strings.Join(sorted, " ")
	}
	return state
}

func onAsB(user string) string {
	if id, ok := strings.CutSuffix(user, "@b.example"); ok {
		return id
	}
	return user + "@a.example"
}

// reactionsConverge waits until both sides show the same reactions.
func (c *chaos) reactionsConverge() {
	c.t.Helper()
	var onA, onB map[string]map[string]string
	deadline := time.Now().Add(45 * time.Second)
	for {
		onA = reactionState(c.t, c.carol, c.ownerRoom, onAsB)
		onB = reactionState(c.t, c.bob, c.mirrorRoom, func(u string) string { return u })
		if fmt.Sprint(onA) == fmt.Sprint(onB) {
			return
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("the reactions do not converge:\nA: %v\nB: %v", onA, onB)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestConflictingWrites: both sides at once, on the same messages: Carol
// deletes her message while Bob reacts to its copy; Bob deletes his
// while Carol reacts to it; Carol and Bob each edit theirs in a burst;
// both toggle reactions on the same messages. Each side ends in the same
// state.
func TestConflictingWrites(t *testing.T) {
	c := setUpChaos(t)
	hers, err := c.carol.Post(c.ownerRoom, "hers")
	if err != nil {
		t.Fatal(err)
	}
	his, err := c.bob.Post(c.mirrorRoom, "his")
	if err != nil {
		t.Fatal(err)
	}
	hersCopy := c.bob.Message(func(m apron.Message) bool { return m.Body.Text == "hers" })
	hisOnA := c.carol.Message(func(m apron.Message) bool { return m.Body.Text == "his" })
	burstA, err := c.carol.Post(c.ownerRoom, "burst a")
	if err != nil {
		t.Fatal(err)
	}
	burstB, err := c.bob.Post(c.mirrorRoom, "burst b")
	if err != nil {
		t.Fatal(err)
	}
	burstACopy := c.bob.Message(func(m apron.Message) bool { return m.Body.Text == "burst a" })
	burstBOnA := c.carol.Message(func(m apron.Message) bool { return m.Body.Text == "burst b" })
	c.indexed(c.bob)
	c.a.Settle()
	c.b.Settle()

	// Carol's side runs on its own goroutine, with the raw connection.
	call := func(cl *aprondtest.Client, method string, params any) error {
		_, err := cl.Conn.Call(t.Context(), method, params)
		return err
	}
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	wg.Go(func() {
		if err := call(c.carol, "message", map[string]any{"room_id": c.ownerRoom, "message_id": hers, "deleted": true}); err != nil {
			errs <- err
		}
		if err := call(c.carol, "reactions", map[string]any{"message_id": hisOnA.MessageID, "emojis": []string{"👀"}}); err != nil {
			errs <- fmt.Errorf("carol reacting to his: %w", err)
		}
		for i := range 20 {
			if err := call(c.carol, "message", map[string]any{"room_id": c.ownerRoom, "message_id": burstA, "body": map[string]string{"text": fmt.Sprintf("burst a %d", i)}}); err != nil {
				errs <- err
				return
			}
			emojis := []string{"👍"}
			if i%2 == 1 {
				emojis = []string{}
			}
			if err := call(c.carol, "reactions", map[string]any{"message_id": burstBOnA.MessageID, "emojis": emojis}); err != nil {
				errs <- err
				return
			}
		}
	})
	wg.Go(func() {
		// Bob's reaction to hers may be refused by A, once deleted there.
		_ = call(c.bob, "reactions", map[string]any{"message_id": hersCopy.MessageID, "emojis": []string{"🎉"}})
		if err := call(c.bob, "message", map[string]any{"room_id": c.mirrorRoom, "message_id": his, "deleted": true}); err != nil {
			errs <- err
		}
		for i := range 20 {
			if err := call(c.bob, "message", map[string]any{"room_id": c.mirrorRoom, "message_id": burstB, "body": map[string]string{"text": fmt.Sprintf("burst b %d", i)}}); err != nil {
				errs <- err
				return
			}
			emojis := []string{"❤️", "👍"}
			if i%3 == 2 {
				emojis = []string{}
			}
			if err := call(c.bob, "reactions", map[string]any{"message_id": burstACopy.MessageID, "emojis": emojis}); err != nil {
				errs <- err
				return
			}
		}
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	c.a.Settle()
	c.b.Settle()
	got := c.converge(c.carol, c.bob)
	slices.Sort(got)
	want := []string{"bob@b.example: (deleted)", "bob@b.example: burst b 19", "carol: (deleted)", "carol: burst a 19"}
	if !slices.Equal(got, want) {
		t.Fatalf("A's room: %q, want %q", got, want)
	}
	c.reactionsConverge()
}

// serveServer serves a server at the address self, with its state in
// memory, that trusts mirrors, and dials each owner address=url in dials.
func serveServer(t *testing.T, memory *store.Memory, self string, mirrors []string, dials ...string) (*aprondtest.Server, *Federation) {
	f := &Federation{least: 50 * time.Millisecond}
	f.Settings.Self = self
	f.Settings.Mirrors = mirrors
	f.Settings.Dial = dials
	config := aprond.DefaultConfig()
	config.Store = memory
	config.Delegation = []string{"federation"}
	return aprondtest.Serve(t, config, f), f
}

// mirrorConnected waits until f's mirror role for the owner at address is
// connected.
func mirrorConnected(t *testing.T, f *Federation, address string) {
	t.Helper()
	eventually(t, "the mirror connects to "+address, func() bool {
		f.mu.Lock()
		p := f.peers[address]
		f.mu.Unlock()
		if p == nil || p.mirror == nil {
			return false
		}
		p.mirror.connMu.Lock()
		defer p.mirror.connMu.Unlock()
		return p.mirror.conn != nil
	})
}

const thirdAddress = "wss://c.example/ws"

// TestTwoMirrors: B and C both mirror A's room. Carol's messages reach
// both; Bob's (B) and Erin's (C) reach A, as bob@b.example and
// erin@c.example, and C's own "bob" is bob@c.example on A, not B's Bob.
// Each mirror recognizes only its own users' records as its own; the
// other mirror's users are relayed users of its link to A, of the other
// mirror's server, bob@c.example on B and bob@b.example on C.
func TestTwoMirrors(t *testing.T) {
	c := setUpChaos(t)
	// A trusts C too, from its next start.
	c.restartOwnerWith(thirdAddress)
	invite := inviteFor(t, c.carol, c.ownerRoom, thirdAddress)
	cServer, _ := serveServer(t, store.NewMemory(), thirdAddress, nil, ownerAddress+"="+c.relay.url())
	frank := cServer.Member("frank", aprond.RoleAdmin)
	cRoom, err := frank.CreateRoom("Ops on a.example, at c", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := frank.Command(cRoom, "/federation connect `"+invite+"`"); err != nil {
		t.Fatalf("/federation connect on C: %v", err)
	}
	erin := cServer.Member("erin")
	otherBob := cServer.Member("bob")
	for _, u := range []*aprondtest.Client{erin, otherBob} {
		if err := u.Call("room_join", map[string]string{"room_id": cRoom}, nil); err != nil {
			t.Fatal(err)
		}
	}
	c.connected()

	if _, err := c.carol.Post(c.ownerRoom, "carol to all"); err != nil {
		t.Fatal(err)
	}
	c.bob.Message(func(m apron.Message) bool { return m.Body.Text == "carol to all" })
	erin.Message(func(m apron.Message) bool { return m.Body.Text == "carol to all" })
	for _, w := range []struct {
		cl   *aprondtest.Client
		room string
		text string
	}{{c.bob, c.mirrorRoom, "from bob of b"}, {erin, cRoom, "from erin of c"}, {otherBob, cRoom, "from bob of c"}} {
		if _, err := w.cl.Post(w.room, w.text); err != nil {
			t.Fatal(err)
		}
	}
	for _, text := range []string{"from bob of b", "from erin of c", "from bob of c"} {
		c.carol.Message(func(m apron.Message) bool { return m.Body.Text == text })
	}
	if _, err := c.carol.Post(c.ownerRoom, "last"); err != nil {
		t.Fatal(err)
	}
	c.bob.Message(func(m apron.Message) bool { return m.Body.Text == "last" })
	erin.Message(func(m apron.Message) bool { return m.Body.Text == "last" })
	c.a.Settle()
	c.b.Settle()
	cServer.Settle()

	onA := summary(messages(t, c.carol, c.ownerRoom))
	slices.Sort(onA)
	wantA := []string{"bob@b.example: from bob of b", "bob@c.example: from bob of c", "carol: carol to all", "carol: last", "erin@c.example: from erin of c"}
	if !slices.Equal(onA, wantA) {
		t.Fatalf("A's room: %q, want %q", onA, wantA)
	}
	onB := summary(messages(t, c.bob, c.mirrorRoom))
	slices.Sort(onB)
	wantB := []string{"bob: from bob of b", "bob@c.example: from bob of c", "carol@a.example: carol to all", "carol@a.example: last", "erin@c.example: from erin of c"}
	if !slices.Equal(onB, wantB) {
		t.Fatalf("B's room: %q, want %q", onB, wantB)
	}
	onC := summary(messages(t, erin, cRoom))
	slices.Sort(onC)
	wantC := []string{"bob: from bob of c", "bob@b.example: from bob of b", "carol@a.example: carol to all", "carol@a.example: last", "erin: from erin of c"}
	if !slices.Equal(onC, wantC) {
		t.Fatalf("C's room: %q, want %q", onC, wantC)
	}
}

// restartOwnerWith restarts A trusting mirrors besides B.
func (c *chaos) restartOwnerWith(mirrors ...string) {
	c.t.Helper()
	c.relay.set(func(r *relay) { r.down = true })
	if err := c.a.Shutdown(c.t.Context()); err != nil {
		c.t.Fatal(err)
	}
	c.relay.cut()
	c.a, c.owner = serveOwnerStore(c.t, c.ownerMemory, c.configure, mirrors...)
	c.relay.set(func(r *relay) { r.target, r.down = strings.TrimPrefix(c.a.URL, "http://"), false })
	c.carol = c.a.Dial()
	if err := c.carol.SignInWithToken(c.carolToken); err != nil {
		c.t.Fatal(err)
	}
}

// TestBothRoles: A owns room R1, shared with B, and B owns room R2,
// shared with A: each server is the other's owner and mirror at once, on
// one link to the other's address (README gap 18). Writes on both sides
// in both rooms reach the other once, and survive a restart of each.
func TestBothRoles(t *testing.T) {
	aMemory, bMemory := store.NewMemory(), store.NewMemory()
	// Each dials the other through a relay, which a restart re-targets.
	a, _ := serveServer(t, aMemory, ownerAddress, []string{mirrorAddress})
	toA := newRelay(t, strings.TrimPrefix(a.URL, "http://"))
	b, _ := serveServer(t, bMemory, mirrorAddress, []string{ownerAddress}, ownerAddress+"="+toA.url())
	toB := newRelay(t, strings.TrimPrefix(b.URL, "http://"))
	// A's dial to B is set at A's start: restart A with it.
	if err := a.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	a, af := serveServer(t, aMemory, ownerAddress, []string{mirrorAddress}, mirrorAddress+"="+toB.url())
	toA.set(func(r *relay) { r.target = strings.TrimPrefix(a.URL, "http://") })

	carol := a.Member("carol", aprond.RoleAdmin)
	dave := b.Member("dave", aprond.RoleAdmin)
	bob := b.Member("bob")
	r1, err := carol.CreateRoom("R1 of a", false)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := dave.CreateRoom("R2 of b", false)
	if err != nil {
		t.Fatal(err)
	}
	m1, err := dave.CreateRoom("R1 on b", false)
	if err != nil {
		t.Fatal(err)
	}
	m2, err := carol.CreateRoom("R2 on a", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dave.Command(m1, "/federation connect `"+inviteFor(t, carol, r1, mirrorAddress)+"`"); err != nil {
		t.Fatalf("B connects R1: %v", err)
	}
	if _, err := carol.Command(m2, "/federation connect `"+inviteFor(t, dave, r2, ownerAddress)+"`"); err != nil {
		t.Fatalf("A connects R2: %v", err)
	}
	for _, room := range []string{m1, r2} {
		if err := bob.Call("room_join", map[string]string{"room_id": room}, nil); err != nil {
			t.Fatal(err)
		}
	}
	mirrorConnected(t, af, mirrorAddress)

	// Each writes in each room, on its own server.
	posts := []struct {
		cl         *aprondtest.Client
		room, text string
	}{
		{carol, r1, "carol in r1"}, {bob, m1, "bob in r1"},
		{carol, m2, "carol in r2"}, {bob, r2, "bob in r2"},
	}
	for _, p := range posts {
		if _, err := p.cl.Post(p.room, p.text); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string][]string{
		"r1 on a": {"bob@b.example: bob in r1", "carol: carol in r1"},
		"r1 on b": {"bob: bob in r1", "carol@a.example: carol in r1"},
		"r2 on b": {"bob: bob in r2", "carol@a.example: carol in r2"},
		"r2 on a": {"bob@b.example: bob in r2", "carol: carol in r2"},
	}
	check := func(stage string) {
		t.Helper()
		rooms := map[string]func() []string{
			"r1 on a": func() []string { return summary(messages(t, carol, r1)) },
			"r1 on b": func() []string { return summary(messages(t, bob, m1)) },
			"r2 on b": func() []string { return summary(messages(t, bob, r2)) },
			"r2 on a": func() []string { return summary(messages(t, carol, m2)) },
		}
		for name, read := range rooms {
			var got []string
			eventually(t, stage+": "+name, func() bool {
				got = read()
				slices.Sort(got)
				return slices.Equal(got, want[name])
			})
		}
	}
	check("before the restarts")

	// B restarts, then A; each writes again.
	bobToken, carolToken := bob.Token, carol.Token
	if err := b.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	b, _ = serveServer(t, bMemory, mirrorAddress, []string{ownerAddress}, ownerAddress+"="+toA.url())
	toB.set(func(r *relay) { r.target = strings.TrimPrefix(b.URL, "http://") })
	toB.cut()
	if err := a.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	a, _ = serveServer(t, aMemory, ownerAddress, []string{mirrorAddress}, mirrorAddress+"="+toB.url())
	toA.set(func(r *relay) { r.target = strings.TrimPrefix(a.URL, "http://") })
	toA.cut()
	carol, bob = a.Dial(), b.Dial()
	if err := carol.SignInWithToken(carolToken); err != nil {
		t.Fatal(err)
	}
	if err := bob.SignInWithToken(bobToken); err != nil {
		t.Fatal(err)
	}
	for _, p := range []struct {
		cl         *aprondtest.Client
		room, text string
	}{{carol, r1, "carol in r1 again"}, {bob, m1, "bob in r1 again"}, {carol, m2, "carol in r2 again"}, {bob, r2, "bob in r2 again"}} {
		if _, err := p.cl.Post(p.room, p.text); err != nil {
			t.Fatal(err)
		}
	}
	want["r1 on a"] = append(want["r1 on a"], "bob@b.example: bob in r1 again", "carol: carol in r1 again")
	want["r1 on b"] = append(want["r1 on b"], "bob: bob in r1 again", "carol@a.example: carol in r1 again")
	want["r2 on b"] = append(want["r2 on b"], "bob: bob in r2 again", "carol@a.example: carol in r2 again")
	want["r2 on a"] = append(want["r2 on a"], "bob@b.example: bob in r2 again", "carol: carol in r2 again")
	for _, s := range want {
		slices.Sort(s)
	}
	check("after the restarts")
}

// TestRetentionDropsBacklog: while B is away, A's history retention drops
// the start of what B missed: Carol's message posted then, and edited
// later, keeps only its edit in A's history. B logs the gap (README gap
// 16), and its catching up shows what A's history still holds: the
// message as edited, as A shows it, and the messages after the gap.
func TestRetentionDropsBacklog(t *testing.T) {
	c := setUpChaosWith(t, func(config *aprond.Config) { config.HistoryRecords = 20 })
	if _, err := c.carol.Post(c.ownerRoom, "seen"); err != nil {
		t.Fatal(err)
	}
	c.bob.Message(func(m apron.Message) bool { return m.Body.Text == "seen" })
	c.caughtUp(c.carol, c.ownerRoom)

	c.relay.set(func(r *relay) { r.down = true })
	c.relay.cut()
	c.disconnected()
	early, err := c.carol.Post(c.ownerRoom, "early")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 30 {
		if _, err := c.carol.Post(c.ownerRoom, fmt.Sprintf("filler %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.carol.Edit(c.ownerRoom, early, "early, edited"); err != nil {
		t.Fatal(err)
	}
	c.a.RetainHistory()
	var page apron.HistoryResult
	if err := c.carol.Call("history", apron.HistoryParams{RoomID: c.ownerRoom, After: apron.At(0)}, &page); err != nil {
		t.Fatal(err)
	}
	if page.LowerBound() <= early {
		t.Fatalf("retention kept the post of %s: lower bound %s", early, page.LowerBound())
	}
	c.relay.set(func(r *relay) { r.down = false })
	c.connected()
	c.caughtUp(c.carol, c.ownerRoom)
	onA := summary(messages(t, c.carol, c.ownerRoom))
	onB := summary(messages(t, c.bob, c.mirrorRoom))
	if count(onA, "early, edited") != 1 {
		t.Fatalf("A's room: %q", onA)
	}
	if count(onB, "early, edited") != 1 {
		t.Fatalf("A's history holds Carol's message as edited, which B never shows: %q", onB)
	}
}

// TestLongCatchUp: B is away while Carol writes hundreds of messages in
// three shared rooms, edits some, and reacts to some, and Bob writes in
// each mirror room; once B is back, each room converges.
func TestLongCatchUp(t *testing.T) {
	c := setUpChaos(t)
	ownerRooms, mirrorRooms := []string{c.ownerRoom}, []string{c.mirrorRoom}
	for i := range 2 {
		room, err := c.carol.CreateRoom(fmt.Sprintf("Room %d", i), false)
		if err != nil {
			t.Fatal(err)
		}
		invite := inviteFor(t, c.carol, room, mirrorAddress)
		mirrorRoom, err := c.dave.CreateRoom(fmt.Sprintf("Room %d on a.example", i), false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.dave.Command(mirrorRoom, "/federation connect `"+invite+"`"); err != nil {
			t.Fatal(err)
		}
		if err := c.bob.Call("room_join", map[string]string{"room_id": mirrorRoom}, nil); err != nil {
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
		for j := range 20 {
			if _, err := c.bob.Post(mirrorRooms[i], fmt.Sprintf("r%d bob %d", i, j)); err != nil {
				t.Fatal(err)
			}
		}
	}
	c.relay.set(func(r *relay) { r.down = false })
	c.connected()
	for i := range ownerRooms {
		got := c.convergeRooms(c.carol, c.bob, ownerRooms[i], mirrorRooms[i], true)
		if len(got) != n+20 {
			t.Fatalf("room %d: %d messages on A, want %d", i, len(got), n+20)
		}
		if count(got, fmt.Sprintf("r%d carol 0, edited", i)) != 1 || count(got, fmt.Sprintf("r%d bob 19", i)) != 1 {
			t.Fatalf("room %d: %q", i, got)
		}
	}
	c.reactionsConverge()
}

// TestCatchUpPastActionLimit: while B is away, Carol changes more
// reaction sets than a user may at once (120, then 2 a second): B writes
// them as carol@a.example, whose limit answers retry_after, which ends
// the session and catches up again. B converges, at the limit's pace.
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

// TestOutboundBacklog: Bob writes more messages while A is unreachable
// than FollowBy keeps in memory for a partition (1024): it lets go of the
// rest, and reads them from the log again once A is back. Each reaches A
// once, in Bob's order.
func TestOutboundBacklog(t *testing.T) {
	const n = 1100
	c := setUpChaos(t)
	// A's own limit on the link's posts (600 a minute, which TestMirrorFlood
	// checks) would pace the catch-up past its burst at 10 a second, for most
	// of a minute: lifted, the test waits only for what it checks.
	c.owner.mu.Lock()
	c.owner.Settings.LinkMessagesPerMinute = 100 * n
	p := c.owner.peers[mirrorAddress]
	c.owner.mu.Unlock()
	if err := c.owner.bind(p); err != nil {
		t.Fatal(err)
	}
	c.relay.set(func(r *relay) { r.down = true })
	c.relay.cut()
	c.disconnected()
	for i := range n {
		if _, err := c.bob.Post(c.mirrorRoom, fmt.Sprintf("bob %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	c.relay.set(func(r *relay) { r.down = false })
	c.connected()
	var got []string
	deadline := time.Now().Add(60 * time.Second)
	for {
		got = summary(messages(t, c.carol, c.ownerRoom))
		if len(got) >= n || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(got) != n {
		t.Fatalf("A has %d of Bob's %d messages", len(got), n)
	}
	for i, line := range got {
		if want := fmt.Sprintf("bob@b.example: bob %d", i); line != want {
			t.Fatalf("A's message %d: %q, want %q", i, line, want)
		}
	}
	c.b.Settle()
	c.indexed(c.bob)
}

// errCode is the code of err, an *apron.Error, 0 for none, and its data.
func errCode(err error) (int, string) {
	if e, ok := errors.AsType[*apron.Error](err); ok {
		data := ""
		if raw, ok := e.Data.(jsontext.Value); ok {
			data = string(raw)
		}
		return e.Code, data
	}
	return 0, ""
}

// TestMisbehavingMirror: what a mirror's link sends A that no well-behaved
// mirror does: user_ids that are no remote user's, writes outside the
// shared rooms, others' messages, spoofed ext.remote, and methods it may
// not use. A refuses each, and its scope and limits hold.
func TestMisbehavingMirror(t *testing.T) {
	c := setUpChaos(t)
	conn := c.linkConn()
	n := 0
	act := func(userID, method string, params map[string]any) (jsontext.Value, error) {
		n++
		return actOn(t, conn, fmt.Sprintf("x:%d", n), map[string]any{"user_id": userID, "name": "X", "method": method, "params": params})
	}
	post := func(text string) map[string]any {
		return map[string]any{"room_id": c.ownerRoom, "body": map[string]string{"text": text}}
	}
	other, err := c.carol.CreateRoom("Not shared", false)
	if err != nil {
		t.Fatal(err)
	}
	elsewhere, err := c.carol.Post(other, "not shared")
	if err != nil {
		t.Fatal(err)
	}
	hers, err := c.carol.Post(c.ownerRoom, "hers")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("user_ids", func(t *testing.T) {
		for _, id := range []string{"", "carol", "carol@a.example", "x@b.example", "~server", "~private", "-x", "a b", "a\nb", "Ünïcode", "link-b.example"} {
			_, err := act(id, "message", post("as "+id))
			code, _ := errCode(err)
			switch id {
			case "carol", "link-b.example":
				// carol@b.example, and link-b.example@b.example: remote
				// users of B's, as any id of B's.
				if err != nil {
					t.Errorf("user_id %q: %v", id, err)
				}
			default:
				if code != apron.CodeInvalidParams && code != apron.CodeDenied {
					t.Errorf("user_id %q: %v", id, err)
				}
			}
		}
		if _, err := act("bob", "message", post("as bob")); err != nil {
			t.Fatal(err)
		}
		// Bob, which B, whose user_ids ignore case, would not have beside
		// bob, is another user, whose user_id A tells apart with a suffix.
		if _, err := act("Bob", "message", post("as Bob")); err != nil {
			t.Errorf("user_id Bob, once bob is: %v", err)
		}
		c.owner.mu.Lock()
		link := c.owner.peers[mirrorAddress].link
		c.owner.mu.Unlock()
		if userID, _ := link.UserID(aprond.RemoteUserKey{ID: "Bob"}); userID != "Bob-2@b.example" {
			t.Errorf("user_id Bob is %q here", userID)
		}
		for _, m := range messages(t, c.carol, c.ownerRoom) {
			if !strings.HasSuffix(m.From.UserID, "@b.example") && m.From.UserID != "carol" {
				t.Errorf("a message from %q", m.From.UserID)
			}
		}
	})

	t.Run("huge user_id", func(t *testing.T) {
		id := strings.Repeat("a", 100_000)
		_, err := act(id, "message", post("huge"))
		t.Logf("a 100,000-byte user_id: %v", err)
		if u, ok := c.owner.host.User(id + "@b.example"); ok {
			t.Errorf("A refused the post, but made a remote user with a %d-byte user_id, for good", len(u.ID))
		}
		// A me, which carries no ext, with a 50,000-byte user_id.
		big := strings.Repeat("b", 50_000)
		_, err = act(big, "me", map[string]any{"name": "Big"})
		if u, ok := c.owner.host.User(big + "@b.example"); ok {
			t.Errorf("A made a remote user with a %d-byte user_id (me: %v)", len(u.ID), err)
		}
		if code, _ := errCode(err); code != apron.CodeInvalidParams && code != apron.CodeDenied && code != apron.CodeTooLarge {
			if u, ok := c.owner.host.User(id + "@b.example"); ok {
				t.Errorf("A made a remote user with a %d-byte user_id: %v", len(u.ID), err)
			} else {
				t.Errorf("a 100,000-byte user_id: %v", err)
			}
		}
	})

	t.Run("scope", func(t *testing.T) {
		_, err := act("bob", "message", map[string]any{"room_id": other, "body": map[string]string{"text": "outside"}})
		if code, data := errCode(err); code != apron.CodeDenied || !strings.Contains(data, "not_joined") {
			t.Errorf("a post outside the shared rooms: %v %s", err, data)
		}
		_, err = act("bob", "reactions", map[string]any{"message_id": elsewhere, "emojis": []string{"👍"}})
		if code, data := errCode(err); code == 0 {
			t.Errorf("a reaction to a message outside the shared rooms: %v %s", err, data)
		}
		_, err = act("bob", "message", map[string]any{"room_id": c.ownerRoom, "message_id": hers, "body": map[string]string{"text": "hers, by bob"}})
		if code, _ := errCode(err); code != apron.CodeDenied {
			t.Errorf("an edit of Carol's message: %v", err)
		}
		_, err = act("bob", "message", map[string]any{"room_id": c.ownerRoom, "message_id": hers, "deleted": true})
		if code, _ := errCode(err); code != apron.CodeDenied {
			t.Errorf("a deletion of Carol's message: %v", err)
		}
		for _, method := range []string{"room_join", "room_leave", "room_set", "auth", "history", "account.delete", "federation.act", "command"} {
			_, err := act("bob", method, map[string]any{"room_id": other})
			if code, _ := errCode(err); code != apron.CodeInvalidParams {
				t.Errorf("method %s: %v", method, err)
			}
		}
		if _, err := act("bob", "message", nil); err == nil {
			t.Error("no params")
		}
		_, err = act("bob", "me", map[string]any{"name": "Bob", "ext": map[string]any{"remote": map[string]string{"server": "wss://evil.example/ws", "user_id": "root"}}})
		if err != nil {
			t.Logf("me with ext.remote: %v", err)
		}
		if u, _ := c.owner.host.User("bob@b.example"); u.Remote.Server != mirrorAddress || u.Remote.UserID != "bob" {
			t.Errorf("bob@b.example's remote: %+v", u.Remote)
		}
	})

	t.Run("spoofed ext.remote", func(t *testing.T) {
		raw, err := act("bob", "message", map[string]any{
			"room_id": c.ownerRoom, "body": map[string]string{"text": "spoofed"},
			"ext": map[string]any{"remote": map[string]string{"server": "wss://evil.example/ws", "user_id": "carol", "room_id": c.mirrorRoom, "message_id": "77"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		var result apron.MessageResult
		_ = json.Unmarshal(raw, &result)
		m := c.carol.Message(func(m apron.Message) bool { return m.MessageID == result.MessageID })
		if remote, _ := m.Ext.Remote(); m.From.UserID != "bob@b.example" || remote.Server != mirrorAddress || remote.UserID != "bob" {
			t.Errorf("the spoofed message on A: from %s, remote %+v", m.From.UserID, remote)
		}
		// The same mirror message as another user's: refused, not taken
		// over.
		_, err = act("eve", "message", map[string]any{
			"room_id": c.ownerRoom, "body": map[string]string{"text": "taken over"},
			"ext": map[string]any{"remote": map[string]string{"room_id": c.mirrorRoom, "message_id": "77"}},
		})
		if code, _ := errCode(err); code != apron.CodeDenied {
			t.Errorf("another user's mirror message: %v", err)
		}
	})
}

// TestMirrorFlood: with a limit on each user's posts on A
// (MessagesPerMinute), a mirror's flood as one remote user is held to it;
// as many remote users, each new, it is not: the link binds no limit of
// its own (LinkOptions.MessagesPerMinute), so a mirror makes as many
// remote users, accounts kept for good, and messages as it sends.
func TestMirrorFlood(t *testing.T) {
	c := setUpChaosWith(t, func(config *aprond.Config) { config.MessagesPerMinute = 20 })
	c.owner.Settings.LinkMessagesPerMinute = 20
	c.owner.mu.Lock()
	p := c.owner.peers[mirrorAddress]
	c.owner.mu.Unlock()
	if err := c.owner.bind(p); err != nil {
		t.Fatal(err)
	}
	conn := c.linkConn()
	post := func(id, user string, i int) error {
		_, err := actOn(t, conn, id, map[string]any{"user_id": user, "method": "message", "params": map[string]any{
			"room_id": c.ownerRoom, "body": map[string]string{"text": fmt.Sprintf("flood %d", i)},
		}})
		return err
	}
	one := 0
	for i := range 100 {
		if post(fmt.Sprintf("one:%d", i), "one", i) == nil {
			one++
		}
	}
	if one > 20 {
		t.Fatalf("one remote user posted %d of 100 at once, past the limit of 20", one)
	}
	many := 0
	for i := range 100 {
		if post(fmt.Sprintf("u%d:1", i), fmt.Sprintf("u%d", i), i) == nil {
			many++
		}
	}
	t.Logf("one remote user: %d of 100 posts; 100 new remote users: %d of 100", one, many)
	if many > 20 {
		t.Fatalf("a mirror posted %d of 100 messages at once on A, as as many new remote users: no limit holds for the link", many)
	}
}

// linkTags records, of each message record of a room, whether a link's
// act wrote it (Event.Link), by its log_id.
type linkTags struct {
	mu   sync.Mutex
	tags map[apron.LogID]string
	msgs map[apron.LogID]apron.Message
}

func (*linkTags) Name() string { return "linktags" }
func (l *linkTags) Init(r *aprond.Registrar) error {
	r.OnEvent(func(_ context.Context, e aprond.Event) {
		m, ok := aprond.DecodeMessage(e)
		if !ok {
			return
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		l.tags[e.LogID], l.msgs[e.LogID] = e.Link, m
	})
	return nil
}

// TestDelegatedOwnWritesNotLinks: with Bob's grant to the link
// (/delegate), B's link writes A's snapshots of his messages as him
// (TestRecordResultRaceDelegated) while he writes his own: none of his
// own new messages or deletions may be tagged as the link's (Event.Link),
// or B never sends it to A (Link.Outbound skips the link's own writes).
// A hypothesis for TestRecordResultRaceDelegated's rare divergence (one
// of Bob's messages, posted, edited, and deleted, never on A), which this
// test has not confirmed.
func TestDelegatedOwnWritesNotLinks(t *testing.T) {
	c := setUpChaos(t)
	tags := &linkTags{tags: make(map[apron.LogID]string), msgs: make(map[apron.LogID]apron.Message)}
	bobToken := c.bob.Token
	if err := c.b.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	f := &Federation{least: 50 * time.Millisecond}
	f.Settings.Self = mirrorAddress
	f.Settings.Dial = []string{ownerAddress + "=" + c.relay.url()}
	config := aprond.DefaultConfig()
	config.Store = c.memory
	config.Delegation = []string{"federation"}
	c.b = aprondtest.Serve(t, config, f, tags)
	c.mirror = f
	c.bob = c.b.Dial()
	if err := c.bob.SignInWithToken(bobToken); err != nil {
		t.Fatal(err)
	}
	c.connected()
	if _, err := c.bob.Command(c.mirrorRoom, "/delegate "+ownerAddress); err != nil {
		t.Fatalf("/delegate: %v", err)
	}
	for round := range 4 {
		for i := range 30 {
			id, err := c.bob.Post(c.mirrorRoom, fmt.Sprintf("bob %d.%d", round, i))
			if err != nil {
				t.Fatal(err)
			}
			if err := c.bob.Edit(c.mirrorRoom, id, fmt.Sprintf("bob %d.%d v2", round, i)); err != nil {
				t.Fatal(err)
			}
			if err := c.bob.Delete(c.mirrorRoom, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	c.b.Settle()
	tags.mu.Lock()
	defer tags.mu.Unlock()
	for logID, link := range tags.tags {
		m := tags.msgs[logID]
		if link != "" && m.From.UserID == "bob" && (m.PrevLogID == 0 || m.Deleted) {
			t.Errorf("Bob's own %s at %s (%q, deleted %v) is tagged as written by the link %s", map[bool]string{true: "post", false: "deletion"}[m.PrevLogID == 0], logID, m.Body.Text, m.Deleted, link)
		}
	}
}
