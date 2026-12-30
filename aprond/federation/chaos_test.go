package federation

import (
	"bytes"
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
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
	"github.com/apron-chat/apron-server-go/store"
)

// Chaos tests: restarts of either server mid-traffic, lost results, the
// record/result race, conflicting writes, several mirrors, a server in
// both roles, long catch-ups and retention, and a misbehaving mirror. The
// mirror dials the owner through a TCP proxy (relay), so that the owner
// can restart on another port, and the connection can be cut, refused,
// or lose the owner's frames.

// relay forwards TCP connections to target, the owner's test server: it
// can cut every connection, refuse new ones (down), and swallow what the
// owner sends (deaf), as a connection whose results were lost, or hold
// back one thing it sends (hold).
type relay struct {
	t  *testing.T
	ln net.Listener

	mu     sync.Mutex
	target string
	down   bool
	deaf   bool
	conns  map[net.Conn]struct{}
	// held, if set, matches what the owner sends that hold holds back, on
	// the connection made as the made-th.
	held func(made int, sent []byte) (wait <-chan struct{})
	made int
}

func newRelay(t *testing.T, target string) *relay {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &relay{t: t, ln: ln, target: listenerOf(target), conns: make(map[net.Conn]struct{})}
	go r.serve()
	t.Cleanup(func() { _ = ln.Close(); r.cut() })
	return r
}

// listenerOf is the host:port of a test server's URL.
func listenerOf(url string) string {
	return strings.TrimPrefix(strings.TrimPrefix(url, "http://"), "ws://")
}

// url is the WebSocket URL of the relay, for --remote.dial.
func (r *relay) url() string { return "ws://" + r.ln.Addr().String() + "/ws" }

func (r *relay) serve() {
	for {
		downstream, err := r.ln.Accept()
		if err != nil {
			return
		}
		r.mu.Lock()
		target, down := r.target, r.down
		r.mu.Unlock()
		if down {
			_ = downstream.Close()
			continue
		}
		upstream, err := net.Dial("tcp", target)
		if err != nil {
			_ = downstream.Close()
			continue
		}
		r.mu.Lock()
		if r.target != target {
			// The owner restarted, and cut missed this connection, on which
			// its old server would answer 503 for good.
			r.mu.Unlock()
			_ = upstream.Close()
			_ = downstream.Close()
			continue
		}
		r.conns[downstream], r.conns[upstream] = struct{}{}, struct{}{}
		r.made++
		made := r.made
		r.mu.Unlock()
		go func() {
			_, _ = io.Copy(upstream, downstream)
			_ = upstream.Close()
			_ = downstream.Close()
		}()
		go func() {
			buf := make([]byte, 32<<10)
			for {
				n, err := upstream.Read(buf)
				r.mu.Lock()
				deaf, held := r.deaf, r.held
				r.mu.Unlock()
				if held != nil {
					if wait := held(made, buf[:n]); wait != nil {
						<-wait
					}
				}
				if n > 0 && !deaf {
					if _, err := downstream.Write(buf[:n]); err != nil {
						break
					}
				}
				if err != nil {
					break
				}
			}
			_ = upstream.Close()
			_ = downstream.Close()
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

// hold holds back the first thing the owner sends from now on that holds
// each of texts, such as the result of one request, and what follows it on
// its connection, one made from now on if next is set: came is closed once
// it came, and release, which the test's end calls too, lets it go.
func (r *relay) hold(next bool, texts ...string) (came <-chan struct{}, release func()) {
	arrived, released := make(chan struct{}), make(chan struct{})
	var once sync.Once
	r.set(func(r *relay) {
		before := r.made
		r.held = func(made int, sent []byte) <-chan struct{} {
			if next && made <= before {
				return nil
			}
			for _, text := range texts {
				if !bytes.Contains(sent, []byte(text)) {
					return nil
				}
			}
			var wait <-chan struct{}
			once.Do(func() { close(arrived); wait = released })
			return wait
		}
	})
	release = sync.OnceFunc(func() { close(released) })
	r.t.Cleanup(release)
	return arrived, release
}

func (r *relay) set(f func(r *relay)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f(r)
}

// chaos is a world whose owner keeps its state in storeA, so that it
// restarts, and whose mirror dials it through a relay.
type chaos struct {
	*world
	storeA     *store.Memory
	relay      *relay
	carolToken string
	// dial is where the mirror dials A: the relay, unless a test changes it.
	dial string
	// configure, if set, changes A's config at each start, and tuneA its
	// Federation.
	configure func(*aprond.Config)
	tuneA     func(*Federation)
}

// setUpChaos is setUp with an owner that restarts, and a relay between
// the two.
func setUpChaos(t *testing.T) *chaos { return setUpChaosWith(t, nil) }

// setUpChaosWith is setUpChaos with A's config changed by configure.
func setUpChaosWith(t *testing.T, configure func(*aprond.Config)) *chaos {
	c := &chaos{world: &world{t: t, storeB: store.NewMemory()}, storeA: store.NewMemory(), configure: configure}
	w := c.world
	w.a, w.fa = serveWith(t, addressA, c.storeA, configure)
	c.relay = newRelay(t, w.a.URL)
	c.dial = c.relay.url()
	w.carol = w.a.Member("carol", aprond.RoleAdmin)
	c.carolToken = w.carol.Token
	var err error
	if w.ownerRoom, err = w.carol.CreateRoom("Ops", false); err != nil {
		t.Fatal(err)
	}
	w.b, w.fb = serveTuned(t, addressB, w.storeB, nil, tuneMirror, addressA+"="+c.relay.url())
	w.fa.dial[addressB] = w.b.WebSocketURL()
	w.dave = w.b.Member("dave", aprond.RoleAdmin)
	w.mirrorRoom = w.share(w.ownerRoom)
	w.bob = w.b.Member("bob")
	if err := w.dave.Call("room_join", map[string]string{"room_id": w.mirrorRoom, "user_id": "bob"}, nil); err != nil {
		t.Fatal(err)
	}
	return c
}

// restartOwnerTuned is restartOwner with A's Federation changed by tune
// from then on.
func (c *chaos) restartOwnerTuned(tune func(*Federation)) {
	c.t.Helper()
	c.tuneA = tune
	c.restartOwner(nil)
}

// restartOwner stops A and starts it again on its store, on another
// port, which the relay forwards to from then on; Carol signs in again.
// meanwhile, if set, runs while A is down.
func (c *chaos) restartOwner(meanwhile func()) {
	c.t.Helper()
	c.relay.set(func(r *relay) { r.down = true })
	if err := c.a.Shutdown(testContext(c.t)); err != nil {
		c.t.Fatal(err)
	}
	c.relay.cut()
	if meanwhile != nil {
		meanwhile()
	}
	c.a, c.fa = serveTuned(c.t, addressA, c.storeA, c.configure, c.tuneA)
	c.fa.dial[addressB] = c.b.WebSocketURL()
	c.relay.set(func(r *relay) { r.target, r.down = listenerOf(c.a.URL), false })
	c.carol = c.a.Dial()
	if err := c.carol.SignInWithToken(c.carolToken); err != nil {
		c.t.Fatal(err)
	}
}

// tuneMirror has a chaos test's mirror give up on an owner it cannot
// reach sooner.
func tuneMirror(f *Federation) { f.waitConn = 2 * time.Second }

// restartMirror stops B and starts it again on its store; Bob and Dave
// sign in again. meanwhile, if set, runs while B is down.
func (c *chaos) restartMirror(meanwhile func()) {
	c.t.Helper()
	bobToken, daveToken := c.bob.Token, c.dave.Token
	if err := c.b.Shutdown(testContext(c.t)); err != nil {
		c.t.Fatal(err)
	}
	if meanwhile != nil {
		meanwhile()
	}
	c.b, c.fb = serveTuned(c.t, addressB, c.storeB, nil, tuneMirror, addressA+"="+c.dial)
	c.bob, c.dave = c.b.Dial(), c.b.Dial()
	if err := c.bob.SignInWithToken(bobToken); err != nil {
		c.t.Fatal(err)
	}
	if err := c.dave.SignInWithToken(daveToken); err != nil {
		c.t.Fatal(err)
	}
}

// callID sends a request of method with the request id id on conn, as a
// client that resends it does.
func callID(t *testing.T, conn *client.Conn, id, method string, params any) (jsontext.Value, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	return conn.CallID(ctx, id, method, params)
}

// as is params with ext.remote.user_id, as the mirror sends a write of
// its user's on its link.
func as(userID string, params map[string]any) map[string]any {
	params["ext"] = map[string]any{remote.Key: map[string]any{"user_id": userID}}
	return params
}

// records is every record of a room of A's, as c reads them, all pages.
func records(t *testing.T, c *aprondtest.Client, roomID string) apron.HistoryResult {
	t.Helper()
	var all apron.HistoryResult
	after := apron.LogID(0)
	for {
		var page apron.HistoryResult
		if err := c.Call("history", apron.HistoryParams{RoomID: roomID, After: apron.At(after), Limit: 500}, &page); err != nil {
			t.Fatal(err)
		}
		all.Messages = append(all.Messages, page.Messages...)
		all.Reactions = append(all.Reactions, page.Reactions...)
		all.Rooms = append(all.Rooms, page.Rooms...)
		all.Memberships = append(all.Memberships, page.Memberships...)
		if !page.More {
			return all
		}
		after = page.LastLogID + 1
	}
}

// A link's writes as its remote users, each resent with its request id
// after the owner restarted, as a mirror resends one whose result it did
// not get: each answers as it did, and A records nothing new; the same id
// with other params is refused.
func TestOwnerRestartResent(t *testing.T) {
	t.Parallel()
	c := setUpChaos(t)
	conn := c.linkConn()
	type sent struct {
		id, method string
		params     map[string]any
		result     jsontext.Value
	}
	var all []*sent
	send := func(id, method string, params map[string]any) jsontext.Value {
		t.Helper()
		raw, err := callID(t, conn, id, method, params)
		if err != nil {
			t.Fatalf("%s %s: %v", method, id, err)
		}
		all = append(all, &sent{id, method, params, raw})
		return raw
	}
	messageID := func(raw jsontext.Value) string {
		var result struct {
			MessageID string `json:"message_id"`
		}
		if err := json.Unmarshal(raw, &result); err != nil || result.MessageID == "" {
			t.Fatalf("no message_id in %s", raw)
		}
		return result.MessageID
	}
	posted := messageID(send("eve:1", "message", as("eve", map[string]any{"room_id": c.ownerRoom, "body": map[string]any{"text": "v1"}})))
	send("eve:2", "message", as("eve", map[string]any{"room_id": c.ownerRoom, "message_id": posted, "body": map[string]any{"text": "v2"}}))
	send("eve:3", "reactions", as("eve", map[string]any{"message_id": posted, "emojis": []string{"👍"}}))
	gone := messageID(send("eve:4", "message", as("eve", map[string]any{"room_id": c.ownerRoom, "body": map[string]any{"text": "gone"}})))
	send("eve:5", "message", as("eve", map[string]any{"room_id": c.ownerRoom, "message_id": gone, "deleted": true}))
	var thread struct {
		RoomID string `json:"room_id"`
	}
	if err := json.Unmarshal(send("eve:6", "room_set", as("eve", map[string]any{"parent_room_id": c.ownerRoom, "title": "A thread"})), &thread); err != nil || thread.RoomID == "" {
		t.Fatalf("the thread: %+v, %v", thread, err)
	}
	send("eve:7", "room_leave", as("eve", map[string]any{"room_id": thread.RoomID}))
	send("eve:8", "room_join", as("eve", map[string]any{"room_id": thread.RoomID}))
	before, beforeThread := records(t, c.carol, c.ownerRoom), records(t, c.carol, thread.RoomID)

	c.restartOwner(nil)
	conn = c.linkConn()
	for _, s := range all {
		raw, err := callID(t, conn, s.id, s.method, s.params)
		if err != nil {
			t.Fatalf("%s %s again after the restart: %v", s.method, s.id, err)
		}
		if string(raw) != string(s.result) {
			t.Errorf("%s %s again after the restart: %s, want %s", s.method, s.id, raw, s.result)
		}
	}
	// The same id, for another write.
	_, err := callID(t, conn, "eve:1", "message", as("eve", map[string]any{"room_id": c.ownerRoom, "body": map[string]any{"text": "not v1"}}))
	if e, ok := err.(*apron.Error); !ok || e.Code != apron.CodeInvalidParams {
		t.Errorf("another write with a kept id: %v", err)
	}
	after, afterThread := records(t, c.carol, c.ownerRoom), records(t, c.carol, thread.RoomID)
	count := func(h apron.HistoryResult) [4]int {
		return [4]int{len(h.Messages), len(h.Reactions), len(h.Rooms), len(h.Memberships)}
	}
	if count(after) != count(before) || count(afterThread) != count(beforeThread) {
		t.Fatalf("A recorded the resends: the room's records %v, then %v; the thread's %v, then %v", count(before), count(after), count(beforeThread), count(afterThread))
	}
	// A new write after the restart is carried out.
	if _, err := callID(t, conn, "eve:9", "message", as("eve", map[string]any{"room_id": c.ownerRoom, "body": map[string]any{"text": "new"}})); err != nil {
		t.Fatal(err)
	}
}

// dialAs connects to server as the user of cl, a second connection, which
// sends requests with ids of its own, as a client resending one does.
func dialAs(t *testing.T, server *aprondtest.Server, cl *aprondtest.Client) *client.Conn {
	t.Helper()
	conn, err := client.Dial(t.Context(), server.WebSocketURL(), apron.AuthParams{Scheme: "token", Token: cl.Token})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// codeOf is the code of err, an *apron.Error, or 0.
func codeOf(err error) int {
	if e, ok := errors.AsType[*apron.Error](err); ok {
		return e.Code
	}
	return 0
}

// summary is each message as "from: text", "(deleted)" for a tombstone.
func summary(list []apron.Message) []string {
	var lines []string
	for _, m := range list {
		text := m.Body.Text
		if m.Deleted {
			text = "(deleted)"
		}
		lines = append(lines, m.From.UserID+": "+text)
	}
	return lines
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

// onB maps a user_id of A's to B's: B's own users' are bob@b.example on
// A, and bob on B; A's are carol on A, and carol@a.example on B.
func onB(userID string) string {
	if id, ok := strings.CutSuffix(userID, "@b.example"); ok {
		return id
	}
	return userID + "@a.example"
}

// converge waits until A's room and B's mirror room hold the same
// messages, each side's users' as written there, and returns them as A
// shows them, sorted.
func (w *world) converge(carol, bob *aprondtest.Client) []string {
	w.t.Helper()
	return w.convergeRooms(carol, bob, w.ownerRoom, w.mirrorRoom, false)
}

// convergeRooms is converge for A's room ownerRoom and B's mirrorRoom,
// without comparing tombstones if skipTombstones: a message posted and
// deleted on A while B was away is never copied.
func (w *world) convergeRooms(carol, bob *aprondtest.Client, ownerRoom, mirrorRoom string, skipTombstones bool) []string {
	w.t.Helper()
	normalize := func(lines []string, mapped bool) []string {
		var out []string
		for _, line := range lines {
			if skipTombstones && strings.HasSuffix(line, ": (deleted)") {
				continue
			}
			if mapped {
				from, text, _ := strings.Cut(line, ": ")
				line = onB(from) + ": " + text
			}
			out = append(out, line)
		}
		slices.Sort(out)
		return out
	}
	var onA, onBLines []string
	deadline := time.Now().Add(30 * time.Second)
	for {
		onA = summary(messages(w.t, carol, ownerRoom))
		onBLines = summary(messages(w.t, bob, mirrorRoom))
		if slices.Equal(normalize(onA, true), normalize(onBLines, false)) {
			slices.Sort(onA)
			return onA
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("A and B do not converge:\nA: %q\nB: %q", onA, onBLines)
		}
		time.Sleep(20 * time.Millisecond)
	}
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

// disconnected waits until the mirror has no connection to the owner.
func (w *world) disconnected() {
	w.t.Helper()
	eventually(w.t, "the mirror is disconnected", func() bool {
		state, _ := w.fb.Mirroring(addressA)
		return state != MirrorConnected
	})
}

// indexed waits until B's index maps each of Bob's messages in the
// mirror room, tombstones too, to exactly one message of A's.
func (w *world) indexed(bob *aprondtest.Client) {
	w.t.Helper()
	eventually(w.t, "B's index maps each of Bob's messages", func() bool {
		link := w.mirror().p.link
		for _, m := range messages(w.t, bob, w.mirrorRoom) {
			if m.From.UserID == "bob" && len(link.Remotes(m.MessageID)) != 1 {
				return false
			}
		}
		return true
	})
}

// caughtUp waits until B's place in A's log is at A's latest record.
func (w *world) caughtUp(carol *aprondtest.Client, ownerRoom string) {
	w.t.Helper()
	var top apron.HistoryResult
	if err := carol.Call("history", apron.HistoryParams{RoomID: ownerRoom, Limit: 1}, &top); err != nil {
		w.t.Fatal(err)
	}
	eventually(w.t, "the mirror catches up", func() bool { return w.mirror().position() >= top.LatestLogID })
}

// TestOwnerRestart: A stops and starts again on its store, mid-traffic:
// Carol and Bob write before, after, and around the restart, and Bob
// while A is down, which B refuses with retry_after, and his client sends
// again once A is back. Every message is on both sides once, B's index
// maps each of Bob's, and B's later writes reach A.
func TestOwnerRestart(t *testing.T) {
	t.Parallel()
	c := setUpChaos(t)
	bob := dialAs(t, c.b, c.bob)
	for i := range 5 {
		if _, err := c.carol.Post(c.ownerRoom, fmt.Sprintf("carol %d", i)); err != nil {
			t.Fatal(err)
		}
		if _, err := c.bob.Post(c.mirrorRoom, fmt.Sprintf("bob %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	down := map[string]any{"room_id": c.mirrorRoom, "body": map[string]any{"text": "bob while a is down"}}
	c.restartOwner(func() {
		if _, err := callID(t, bob, "down", "message", down); codeOf(err) != apron.CodeRetryAfter {
			t.Fatalf("Bob's write while A is down: %v", err)
		}
	})
	c.connected()
	if _, err := callID(t, bob, "down", "message", down); err != nil {
		t.Fatalf("Bob's write again: %v", err)
	}
	if _, err := c.carol.Post(c.ownerRoom, "carol after the restart"); err != nil {
		t.Fatal(err)
	}
	find(t, c.bob, c.mirrorRoom, withText("carol after the restart"))
	if _, err := c.bob.Post(c.mirrorRoom, "bob after the restart"); err != nil {
		t.Fatal(err)
	}
	c.a.Settle()
	c.b.Settle()
	if n := notices(c.bob); len(n) != 0 {
		t.Errorf("Bob got notices: %q", n)
	}
	c.indexed(c.bob)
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

// TestRelay: the connection to A is cut, refused, and deaf in turn. A
// write while it is refused gets retry_after within the mirror's wait,
// one while it is deaf too, once the mirror gives up on the owner's
// result; the resend of each lands once, and both sides converge.
func TestRelay(t *testing.T) {
	t.Parallel()
	c := setUpChaos(t)
	bob := dialAs(t, c.b, c.bob)
	post := func(text string) map[string]any {
		return map[string]any{"room_id": c.mirrorRoom, "body": map[string]any{"text": text}}
	}
	// Cut: the mirror connects again, and writes go on.
	c.relay.cut()
	if _, err := callID(t, bob, "cut", "message", post("after a cut")); err != nil {
		t.Fatalf("a write after a cut: %v", err)
	}
	// Refused.
	c.relay.set(func(r *relay) { r.down = true })
	c.relay.cut()
	c.disconnected()
	started := time.Now()
	if _, err := callID(t, bob, "refused", "message", post("while refused")); codeOf(err) != apron.CodeRetryAfter {
		t.Fatalf("a write while the owner is unreachable: %v", err)
	}
	if waited := time.Since(started); waited > 5*time.Second {
		t.Errorf("Bob waited %s for retry_after", waited)
	}
	c.relay.set(func(r *relay) { r.down = false })
	c.connected()
	if _, err := callID(t, bob, "refused", "message", post("while refused")); err != nil {
		t.Fatalf("the write again: %v", err)
	}
	// Deaf: A gets the write, and its result is lost.
	c.relay.set(func(r *relay) { r.deaf = true })
	started = time.Now()
	_, err := callID(t, bob, "deaf", "message", post("while deaf"))
	if codeOf(err) != apron.CodeRetryAfter {
		t.Fatalf("a write whose result is lost: %v", err)
	}
	t.Logf("a write whose result was lost: retry_after after %s", time.Since(started))
	find(t, c.carol, c.ownerRoom, withText("while deaf"))
	c.relay.set(func(r *relay) { r.deaf = false })
	c.relay.cut()
	c.connected()
	if _, err := callID(t, bob, "deaf", "message", post("while deaf")); err != nil {
		t.Fatalf("the write again: %v", err)
	}
	c.indexed(c.bob)
	got := c.converge(c.carol, c.bob)
	want := []string{"bob@b.example: after a cut", "bob@b.example: while deaf", "bob@b.example: while refused"}
	if !slices.Equal(got, want) {
		t.Fatalf("A's room: %q, want %q", got, want)
	}
}

// TestMirrorRestart: B restarts while A cannot be reached: Bob's write
// meanwhile gets retry_after, and a join Dave made in the mirror room is
// kept, and reaches A once B is back; Bob's resend lands once.
func TestMirrorRestartWhileOwnerAway(t *testing.T) {
	t.Parallel()
	c := setUpChaos(t)
	erin := c.b.Member("erin")
	_ = erin
	c.relay.set(func(r *relay) { r.down = true })
	c.relay.cut()
	c.disconnected()
	bob := dialAs(t, c.b, c.bob)
	post := map[string]any{"room_id": c.mirrorRoom, "body": map[string]any{"text": "while away"}}
	if _, err := callID(t, bob, "away", "message", post); codeOf(err) != apron.CodeRetryAfter {
		t.Fatalf("Bob's write while A is away: %v", err)
	}
	if err := c.dave.Call("room_join", map[string]string{"room_id": c.mirrorRoom, "user_id": "erin"}, nil); err != nil {
		t.Fatal(err)
	}
	c.restartMirror(func() { c.relay.set(func(r *relay) { r.down = false }) })
	c.connected()
	bob = dialAs(t, c.b, c.bob)
	if _, err := callID(t, bob, "away", "message", post); err != nil {
		t.Fatalf("Bob's write again: %v", err)
	}
	eventually(t, "Erin's join reaches A", func() bool {
		return slices.Contains(memberIDs(t, c.carol, c.ownerRoom), "erin@b.example")
	})
	got := c.converge(c.carol, c.bob)
	if !slices.Equal(got, []string{"bob@b.example: while away"}) {
		t.Fatalf("A's room: %q", got)
	}
}

// TestSharedAgainWhileAway: the owner invites the mirror again while it is
// away, and so shares a thread again that it had stopped sharing, which the
// mirror mirrors, in a new mirror thread, from then on, as it does when it is
// told of it live; and the room, which it stopped sharing meanwhile, whose
// mirror room goes on.
func TestSharedAgainWhileAway(t *testing.T) {
	t.Parallel()
	c := setUpChaos(t)
	thread := c.thread(c.ownerRoom, "Deploys")
	stopped := c.mirrorThread(thread)
	if err := c.carol.Call("room_leave", map[string]string{"room_id": thread, "user_id": "link-b.example"}, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the thread stops", func() bool { _, ok := c.mirror().share(thread); return !ok })
	c.relay.set(func(r *relay) { r.down = true })
	c.relay.cut()
	c.disconnected()
	if err := c.carol.Call("room_leave", map[string]string{"room_id": c.ownerRoom, "user_id": "link-b.example"}, nil); err != nil {
		t.Fatal(err)
	}
	c.inviteTo(c.ownerRoom)
	for _, room := range []string{c.ownerRoom, thread} {
		if _, err := c.carol.Post(room, "shared again"); err != nil {
			t.Fatal(err)
		}
	}
	c.relay.set(func(r *relay) { r.down = false })
	find(t, c.dave, c.mirrorRoom, withText("shared again"))
	again := c.mirrorThread(thread)
	find(t, c.dave, again, withText("shared again"))
	if again == stopped {
		t.Fatal("the thread that stopped mirrors again")
	}

	// And as the mirror that comes back reads the log, before it has a list
	// of what is shared: both go on, with what they got meanwhile.
	c.relay.set(func(r *relay) { r.down = true })
	c.relay.cut()
	c.disconnected()
	if _, err := c.carol.Post(c.ownerRoom, "while away"); err != nil {
		t.Fatal(err)
	}
	came, release := c.relay.hold(true, `"result"`, "while away")
	c.relay.set(func(r *relay) { r.down = false })
	wait(t, "the owner's log", came)
	for _, room := range []string{c.ownerRoom, thread} {
		for _, method := range []string{"room_leave", "room_join"} {
			if err := c.carol.Call(method, map[string]string{"room_id": room, "user_id": "link-b.example"}, nil); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := c.carol.Post(room, "shared at once"); err != nil {
			t.Fatal(err)
		}
	}
	// The mirror stops a room that it reads the link left, unless the joining
	// is there too: it applies the log once both rooms' are.
	m := c.mirror()
	func() {
		c.fb.mu.Lock()
		defer c.fb.mu.Unlock()
		release()
		eventually(t, "the link's joinings", func() bool {
			m.mu.Lock()
			q := m.queue
			m.mu.Unlock()
			if q == nil {
				return false
			}
			q.mu.Lock()
			defer q.mu.Unlock()
			return joinsAgain(c.ownerRoom, q.queued) && joinsAgain(thread, q.queued)
		})
	}()
	for _, room := range []string{c.mirrorRoom, again} {
		find(t, c.dave, room, withText("shared at once"))
	}
}

// TestBackBeforeTheList: the link is out of a thread for a while, as the
// mirror is away, and in it again by the next connection, before which the
// owner put off the list that says so each time: the thread is read again
// from where it may lack what the owner said, and has it in the owner's
// order, before what arrives.
func TestBackBeforeTheList(t *testing.T) {
	t.Parallel()
	c := setUpChaos(t)
	owner := &refusals{}
	c.dial = owner.proxy(t, c.relay.url())
	c.restartMirror(nil)
	thread := c.thread(c.ownerRoom, "Deploys")
	mirrorThread := c.mirrorThread(thread)
	away := func(meanwhile func()) {
		c.relay.set(func(r *relay) { r.down = true })
		c.relay.cut()
		c.disconnected()
		meanwhile()
		c.relay.set(func(r *relay) { r.down = false })
		c.connected()
	}
	owner.set(func(method string, _ jsontext.Value) *apron.Error {
		if method == "room_list" {
			return apron.RetryAfter("Slow down", time.Second)
		}
		return nil
	})
	away(func() {
		if err := c.carol.Call("room_leave", map[string]string{"room_id": thread, "user_id": "link-b.example"}, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := c.carol.Post(thread, "while out"); err != nil {
			t.Fatal(err)
		}
		if _, err := c.carol.Post(c.ownerRoom, "past it"); err != nil {
			t.Fatal(err)
		}
	})
	c.caughtUp(c.carol, c.ownerRoom)
	away(func() {
		if err := c.carol.Call("room_join", map[string]string{"room_id": thread, "user_id": "link-b.example"}, nil); err != nil {
			t.Fatal(err)
		}
	})
	if _, err := c.carol.Post(thread, "back"); err != nil {
		t.Fatal(err)
	}
	c.caughtUp(c.carol, thread)
	owner.set(nil)
	eventually(t, "both in the mirror thread, in order", func() bool {
		got := summary(messages(t, c.dave, mirrorThread))
		return slices.Equal(got, []string{"carol@a.example: while out", "carol@a.example: back"})
	})
}

// TestOwnerWritesDuringShutdown: the link's writes that A answers as it
// shuts down are answered with an error that a mirror sends again
// (retry_after, internal_error), or by the connection's end, never as a
// refusal of the write itself, which the mirror passes on to its user.
func TestOwnerWritesDuringShutdown(t *testing.T) {
	t.Parallel()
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
				// A new remote user each time, as a user's first write is.
				id := fmt.Sprintf("u%d-%d", g, i)
				_, err := callID(t, conn, id+":1", "message", as(id, map[string]any{"room_id": c.ownerRoom, "body": map[string]any{"text": id}}))
				if code := codeOf(err); code != 0 && code != apron.CodeRetryAfter && code != apron.CodeInternalError {
					mu.Lock()
					refused = append(refused, fmt.Sprintf("%s: %v", id, err))
					mu.Unlock()
				}
				if err != nil && errors.Is(err, apron.ErrClosed) {
					return
				}
			}
		})
	}
	time.Sleep(100 * time.Millisecond)
	if err := c.a.Shutdown(testContext(t)); err != nil {
		t.Fatal(err)
	}
	close(stop)
	wg.Wait()
	if len(refused) > 0 {
		t.Fatalf("A refused %d writes as it shut down, such as %q", len(refused), refused[0])
	}
}

// raceWrites has Bob post, edit at once, and delete some of his messages
// on B, while Carol posts on A, and checks both sides converge: each
// message once, as its author's, B's index mapping each of Bob's
// messages, no notice, and no message of Bob's on B going back to an
// older text.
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
	got := c.converge(c.carol, c.bob)
	if live := n + n - (n+2)/3; len(got) != n+n {
		t.Fatalf("A's room: %d messages, want %d (%d live): %q", len(got), n+n, live, got)
	}
	for i := range n {
		if i%3 != 0 && count(got, fmt.Sprintf("bob %d v2", i)) != 1 {
			t.Fatalf("%q on A %d times", fmt.Sprintf("bob %d v2", i), count(got, fmt.Sprintf("bob %d v2", i)))
		}
	}
	c.indexed(c.bob)
	if n := notices(c.bob); len(n) != 0 {
		t.Fatalf("Bob got notices: %q", n)
	}
	texts := make(map[apron.LogID][]string)
	for _, m := range records(t, c.bob, c.mirrorRoom).Messages {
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
// while Carol writes: A's record of each of Bob's writes reaches B before
// or after its result, and B writes each copy once, applies no stale
// snapshot over a newer one, and sends nothing back.
func TestRecordResultRace(t *testing.T) {
	t.Parallel()
	raceWrites(t, setUpChaos(t), 30)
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
	for _, r := range records(t, c, room).Reactions {
		for _, reaction := range r.Reactions {
			k := key{r.MessageID, reaction.From.UserID}
			if r.LogID >= latest[k] {
				latest[k], sets[k] = r.LogID, reaction.Emojis
			}
		}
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

// reactionsConverge waits until both sides show the same reactions.
func (c *chaos) reactionsConverge() {
	c.t.Helper()
	var onA, onBState map[string]map[string]string
	deadline := time.Now().Add(45 * time.Second)
	for {
		onA = reactionState(c.t, c.carol, c.ownerRoom, onB)
		onBState = reactionState(c.t, c.bob, c.mirrorRoom, func(u string) string { return u })
		if fmt.Sprint(onA) == fmt.Sprint(onBState) {
			return
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("the reactions do not converge:\nA: %v\nB: %v", onA, onBState)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestConflictingWrites: both sides at once, on the same messages: Carol
// deletes her message while Bob reacts to its copy; Bob deletes his
// while Carol reacts to it; each edits theirs in a burst; both toggle
// reactions on the same messages. Each side ends in the same state.
func TestConflictingWrites(t *testing.T) {
	t.Parallel()
	c := setUpChaos(t)
	hers, err := c.carol.Post(c.ownerRoom, "hers")
	if err != nil {
		t.Fatal(err)
	}
	his, err := c.bob.Post(c.mirrorRoom, "his")
	if err != nil {
		t.Fatal(err)
	}
	burstA, err := c.carol.Post(c.ownerRoom, "burst a")
	if err != nil {
		t.Fatal(err)
	}
	burstB, err := c.bob.Post(c.mirrorRoom, "burst b")
	if err != nil {
		t.Fatal(err)
	}
	hersCopy := find(t, c.bob, c.mirrorRoom, withText("hers"))
	hisOnA := find(t, c.carol, c.ownerRoom, withText("his"))
	burstACopy := find(t, c.bob, c.mirrorRoom, withText("burst a"))
	burstBOnA := find(t, c.carol, c.ownerRoom, withText("burst b"))
	c.indexed(c.bob)
	c.a.Settle()
	c.b.Settle()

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
		// Carol's reaction to his may be refused, once Bob deleted it.
		_ = call(c.carol, "reactions", map[string]any{"message_id": hisOnA.MessageID, "emojis": []string{"👀"}})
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
				errs <- fmt.Errorf("carol's reactions: %w", err)
				return
			}
		}
	})
	wg.Go(func() {
		// Bob's reaction to hers may be refused, once Carol deleted it.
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
				errs <- fmt.Errorf("bob's reactions: %w", err)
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
	want := []string{"bob@b.example: (deleted)", "bob@b.example: burst b 19", "carol: (deleted)", "carol: burst a 19"}
	if !slices.Equal(got, want) {
		t.Fatalf("A's room: %q, want %q", got, want)
	}
	c.reactionsConverge()
}

const addressC = "wss://c.example/ws"

// shareWith has admin of the owner invite the server at address to
// ownerRoom, and mirrorAdmin connect it there, and returns the mirror
// room.
func shareWith(t *testing.T, admin *aprondtest.Client, ownerRoom, address string, mirrorAdmin *aprondtest.Client) string {
	t.Helper()
	notices, err := admin.Command(ownerRoom, "/remote invite "+address)
	if err != nil || len(notices) != 1 {
		t.Fatalf("/remote invite: %q, %v", notices, err)
	}
	invite := regexp.MustCompile("`(https://link\\.apron\\.chat/#[^`]+)`").FindStringSubmatch(notices[0])
	if invite == nil {
		t.Fatalf("no invite in %q", notices[0])
	}
	notices, err = mirrorAdmin.Command("general", "/remote connect "+invite[1])
	if err != nil || len(notices) != 1 || !strings.HasPrefix(notices[0], "Connected") {
		t.Fatalf("/remote connect: %q, %v", notices, err)
	}
	return regexp.MustCompile("room `([^`]+)`").FindStringSubmatch(notices[0])[1]
}

// TestTwoMirrors: B and C both mirror A's room. Carol's messages reach
// both; Bob's (B) and Erin's (C) reach A, as bob@b.example and
// erin@c.example, and C's own "bob" is bob@c.example on A, not B's Bob.
// Each mirror writes only its own users' records as them; the other's
// users are relayed users of its link to A.
func TestTwoMirrors(t *testing.T) {
	t.Parallel()
	c := setUpChaos(t)
	cServer, _ := serveTuned(t, addressC, store.NewMemory(), nil, tuneMirror, addressA+"="+c.relay.url())
	frank := cServer.Member("frank", aprond.RoleAdmin)
	cRoom := shareWith(t, c.carol, c.ownerRoom, addressC, frank)
	erin := cServer.Member("erin")
	otherBob := cServer.Member("bob")
	for _, u := range []string{"erin", "bob"} {
		if err := frank.Call("room_join", map[string]string{"room_id": cRoom, "user_id": u}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.carol.Post(c.ownerRoom, "carol to all"); err != nil {
		t.Fatal(err)
	}
	find(t, c.bob, c.mirrorRoom, withText("carol to all"))
	find(t, erin, cRoom, withText("carol to all"))
	for _, w := range []struct {
		cl         *aprondtest.Client
		room, text string
	}{{c.bob, c.mirrorRoom, "from bob of b"}, {erin, cRoom, "from erin of c"}, {otherBob, cRoom, "from bob of c"}} {
		if _, err := w.cl.Post(w.room, w.text); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.carol.Post(c.ownerRoom, "last"); err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"A": {"bob@b.example: from bob of b", "bob@c.example: from bob of c", "carol: carol to all", "carol: last", "erin@c.example: from erin of c"},
		"B": {"bob: from bob of b", "bob@c.example: from bob of c", "carol@a.example: carol to all", "carol@a.example: last", "erin@c.example: from erin of c"},
		"C": {"bob: from bob of c", "bob@b.example: from bob of b", "carol@a.example: carol to all", "carol@a.example: last", "erin: from erin of c"},
	}
	rooms := map[string]func() []string{
		"A": func() []string { return summary(messages(t, c.carol, c.ownerRoom)) },
		"B": func() []string { return summary(messages(t, c.bob, c.mirrorRoom)) },
		"C": func() []string { return summary(messages(t, erin, cRoom)) },
	}
	for name, read := range rooms {
		var got []string
		ok := false
		deadline := time.Now().Add(20 * time.Second)
		for !ok && time.Now().Before(deadline) {
			got = read()
			slices.Sort(got)
			ok = slices.Equal(got, want[name])
			if !ok {
				time.Sleep(50 * time.Millisecond)
			}
		}
		if !ok {
			t.Errorf("%s's room: %q, want %q", name, got, want[name])
		}
	}
}

// TestBothRoles: A owns room R1, shared with B, and B owns room R2,
// shared with A: each server is the other's owner and mirror at once, on
// one link to the other's address. Writes on both sides in both rooms
// reach the other once, and survive a restart of each.
func TestBothRoles(t *testing.T) {
	t.Parallel()
	aStore, bStore := store.NewMemory(), store.NewMemory()
	toA, toB := newRelay(t, ""), newRelay(t, "")
	serveA := func() *aprondtest.Server {
		a, _ := serveTuned(t, addressA, aStore, nil, tuneMirror, addressB+"="+toB.url())
		toA.set(func(r *relay) { r.target = listenerOf(a.URL) })
		toA.cut()
		return a
	}
	serveB := func() *aprondtest.Server {
		b, _ := serveTuned(t, addressB, bStore, nil, tuneMirror, addressA+"="+toA.url())
		toB.set(func(r *relay) { r.target = listenerOf(b.URL) })
		toB.cut()
		return b
	}
	a, b := serveA(), serveB()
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
	m1 := shareWith(t, carol, r1, addressB, dave)
	m2 := shareWith(t, dave, r2, addressA, carol)
	for _, room := range []string{m1, r2} {
		if err := dave.Call("room_join", map[string]string{"room_id": room, "user_id": "bob"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string][]string{}
	check := func(stage string, carol, bob *aprondtest.Client) {
		t.Helper()
		rooms := map[string]func() []string{
			"r1 on a": func() []string { return summary(messages(t, carol, r1)) },
			"r1 on b": func() []string { return summary(messages(t, bob, m1)) },
			"r2 on b": func() []string { return summary(messages(t, bob, r2)) },
			"r2 on a": func() []string { return summary(messages(t, carol, m2)) },
		}
		for name, read := range rooms {
			var got []string
			eventually(t, stage+": "+name+fmt.Sprintf(" (want %q)", want[name]), func() bool {
				got = read()
				slices.Sort(got)
				return slices.Equal(got, want[name])
			})
		}
	}
	// Each round writes on new connections, whose request ids are new
	// (§1.2), as aprondtest's are not across connections.
	write := func(a, b *aprondtest.Server, carol, bob *aprondtest.Client, suffix string) {
		t.Helper()
		carolConn, bobConn := dialAs(t, a, carol), dialAs(t, b, bob)
		for _, p := range []struct {
			conn       *client.Conn
			room, text string
		}{{carolConn, r1, "carol in r1" + suffix}, {bobConn, m1, "bob in r1" + suffix}, {carolConn, m2, "carol in r2" + suffix}, {bobConn, r2, "bob in r2" + suffix}} {
			if _, err := p.conn.Call(t.Context(), "message", map[string]any{"room_id": p.room, "body": map[string]any{"text": p.text}}); err != nil {
				t.Fatalf("%s: %v", p.text, err)
			}
		}
		want["r1 on a"] = append(want["r1 on a"], "bob@b.example: bob in r1"+suffix, "carol: carol in r1"+suffix)
		want["r1 on b"] = append(want["r1 on b"], "bob: bob in r1"+suffix, "carol@a.example: carol in r1"+suffix)
		want["r2 on b"] = append(want["r2 on b"], "bob: bob in r2"+suffix, "carol@a.example: carol in r2"+suffix)
		want["r2 on a"] = append(want["r2 on a"], "bob@b.example: bob in r2"+suffix, "carol: carol in r2"+suffix)
		for _, s := range want {
			slices.Sort(s)
		}
	}
	write(a, b, carol, bob, "")
	check("before the restarts", carol, bob)

	// B restarts, then A; each writes again.
	carolToken, bobToken := carol.Token, bob.Token
	members := memberIDs(t, bob, m1)
	if !slices.Contains(members, "carol@a.example") {
		t.Fatalf("the mirror room's members: %v", members)
	}
	if err := b.Shutdown(testContext(t)); err != nil {
		t.Fatal(err)
	}
	b = serveB()
	if err := a.Shutdown(testContext(t)); err != nil {
		t.Fatal(err)
	}
	a = serveA()
	carol, bob = a.Dial(), b.Dial()
	if err := carol.SignInWithToken(carolToken); err != nil {
		t.Fatal(err)
	}
	if err := bob.SignInWithToken(bobToken); err != nil {
		t.Fatal(err)
	}
	// A's users are in B's mirror room still, though B's link to A is also
	// its mirror's.
	if after := memberIDs(t, bob, m1); !slices.Equal(after, members) {
		t.Fatalf("the mirror room's members were %v, and are %v after the restart", members, after)
	}
	write(a, b, carol, bob, " again")
	check("after the restarts", carol, bob)
}

// TestRetentionDropsBacklog: while B is away, A's history retention drops
// the start of what B missed: Carol's message posted then, and edited
// later, keeps only its edit in A's history. B logs the gap, and its
// catching up shows what A's history still holds: the message as edited,
// once.
func TestRetentionDropsBacklog(t *testing.T) {
	t.Parallel()
	c := setUpChaosWith(t, func(config *aprond.Config) { config.HistoryRecords = 20 })
	if _, err := c.carol.Post(c.ownerRoom, "seen"); err != nil {
		t.Fatal(err)
	}
	find(t, c.bob, c.mirrorRoom, withText("seen"))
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
	find(t, c.bob, c.mirrorRoom, withText("early, edited"))
	if onB := summary(messages(t, c.bob, c.mirrorRoom)); count(onB, "early, edited") != 1 || count(onB, "filler 29") != 1 {
		t.Fatalf("B's room: %q", onB)
	}
}

// TestMisbehavingMirror: what a mirror's link sends A that no
// well-behaved mirror does: user_ids that are no user's, writes outside
// the shared rooms, others' messages, a spoofed ext.remote, and methods
// it may not use as a remote user. A refuses each, or keeps it within
// the link's users, and its scope holds.
func TestMisbehavingMirror(t *testing.T) {
	t.Parallel()
	c := setUpChaos(t)
	conn := c.linkConn()
	n := 0
	write := func(userID, method string, params map[string]any) (jsontext.Value, error) {
		n++
		return callID(t, conn, fmt.Sprintf("x:%d", n), method, as(userID, params))
	}
	post := func(text string) map[string]any {
		return map[string]any{"room_id": c.ownerRoom, "body": map[string]any{"text": text}}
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
	link := func() *aprond.Link {
		c.fa.mu.Lock()
		defer c.fa.mu.Unlock()
		return c.fa.peers[addressB].link
	}

	t.Run("user_ids", func(t *testing.T) {
		for _, id := range []string{"", "carol", "carol@a.example", "x@b.example", "~server", "~private", "-x", "a b", "a\nb", "Ünïcode", "link-b.example"} {
			_, err := write(id, "message", post("as "+id))
			t.Logf("user_id %q: %v", id, err)
		}
		if _, err := write("bob", "message", post("as bob")); err != nil {
			t.Fatal(err)
		}
		for _, m := range messages(t, c.carol, c.ownerRoom) {
			if !strings.HasSuffix(m.From.UserID, "@b.example") && m.From.UserID != "carol" {
				t.Errorf("a message from %q: %q", m.From.UserID, m.Body.Text)
			}
			if m.From.UserID == "carol" && m.Body.Text != "hers" {
				t.Errorf("a message as Carol: %q", m.Body.Text)
			}
		}
	})

	t.Run("huge user_id", func(t *testing.T) {
		id := strings.Repeat("a", 100_000)
		_, err := write(id, "message", post("huge"))
		t.Logf("a 100,000-byte user_id: %v", err)
		if userID, ok := link().UserID(aprond.RemoteUserKey{ID: id}); ok {
			t.Errorf("A made a remote user with a %d-byte user_id", len(userID))
		}
		big := strings.Repeat("b", 50_000)
		_, err = write(big, "me", map[string]any{"name": "Big"})
		t.Logf("me with a 50,000-byte user_id: %v", err)
		if userID, ok := link().UserID(aprond.RemoteUserKey{ID: big}); ok {
			t.Errorf("A made a remote user with a %d-byte user_id", len(userID))
		}
	})

	t.Run("scope", func(t *testing.T) {
		if _, err := write("bob", "message", map[string]any{"room_id": other, "body": map[string]any{"text": "outside"}}); codeOf(err) == 0 {
			t.Error("a post outside the shared rooms")
		}
		if _, err := write("bob", "reactions", map[string]any{"message_id": elsewhere, "emojis": []string{"👍"}}); codeOf(err) == 0 {
			t.Error("a reaction to a message outside the shared rooms")
		}
		if _, err := write("bob", "message", map[string]any{"room_id": c.ownerRoom, "message_id": hers, "body": map[string]any{"text": "hers, by bob"}}); codeOf(err) != apron.CodeDenied {
			t.Errorf("an edit of Carol's message: %v", err)
		}
		if _, err := write("bob", "message", map[string]any{"room_id": c.ownerRoom, "message_id": hers, "deleted": true}); codeOf(err) != apron.CodeDenied {
			t.Errorf("a deletion of Carol's message: %v", err)
		}
		if _, err := write("bob", "room_join", map[string]any{"room_id": other}); codeOf(err) == 0 {
			t.Error("a join of a room outside the shared rooms")
		}
		if _, err := write("bob", "room_set", map[string]any{"room_id": c.ownerRoom, "title": "Renamed by a mirror"}); codeOf(err) == 0 {
			t.Error("a room_set of the shared room itself")
		}
		if _, err := write("bob", "room_set", map[string]any{"parent_room_id": other, "title": "A thread outside"}); codeOf(err) == 0 {
			t.Error("a thread of a room outside the shared rooms")
		}
		if room := roomOf(t, c.carol, c.ownerRoom); room.Title != "Ops" {
			t.Errorf("the shared room's title: %q", room.Title)
		}
	})

	t.Run("spoofed ext.remote", func(t *testing.T) {
		raw, err := callID(t, conn, "spoof:1", "message", map[string]any{
			"room_id": c.ownerRoom, "body": map[string]any{"text": "spoofed"},
			"ext": map[string]any{remote.Key: map[string]any{"server": addressA, "user_id": "carol"}},
		})
		if codeOf(err) != apron.CodeDenied {
			t.Errorf("a write as A's own carol: %v", err)
		}
		if err == nil {
			var result apron.MessageResult
			_ = json.Unmarshal(raw, &result)
			m := find(t, c.carol, c.ownerRoom, func(m apron.Message) bool { return m.MessageID == result.MessageID })
			t.Logf("from %q, remote %+v", m.From.UserID, remoteOf(m.From.Ext))
			t.Errorf("the mirror wrote as a user of A's own, %s", m.From.UserID)
		}
	})
}

// TestMirrorFlood: with a limit on each user's posts on A
// (MessagesPerMinute), a mirror's flood as one remote user is held to it,
// and as many new remote users, each with a limit of its own, to the
// mirror's own limit (--remote.mirror-messages).
func TestMirrorFlood(t *testing.T) {
	t.Parallel()
	c := setUpChaosWith(t, func(config *aprond.Config) { config.MessagesPerMinute = 20 })
	c.restartOwnerTuned(func(f *Federation) { f.Settings.MirrorMessages = 50 })
	conn := c.linkConn()
	posted := func(prefix string, user func(i int) string) int {
		n := 0
		for i := range 100 {
			if _, err := callID(t, conn, fmt.Sprintf("%s:%d", prefix, i), "message", as(user(i), map[string]any{"room_id": c.ownerRoom, "body": map[string]any{"text": fmt.Sprintf("flood %d", i)}})); err == nil {
				n++
			}
		}
		return n
	}
	start := time.Now()
	one := posted("one", func(int) string { return "one" })
	many := posted("many", func(i int) string { return fmt.Sprintf("u%d", i) })
	// A limit of n a minute gives a post back every minute/n meanwhile.
	refilled := func(perMinute int) int { return int(time.Since(start) / (time.Minute / time.Duration(perMinute))) }
	t.Logf("one remote user: %d of 100 posts; 100 new remote users: %d of 100", one, many)
	if one > 20+refilled(20) {
		t.Errorf("one remote user posted %d of 100 at once, past the limit of 20", one)
	}
	if one+many > 50+refilled(50) {
		t.Errorf("a mirror posted %d of 100 messages at once, as as many new remote users: no limit holds for the link", many)
	}
}
