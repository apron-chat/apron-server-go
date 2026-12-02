package federation

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"net"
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

// Chaos tests: restarts of either server mid-traffic, lost results, the
// record/result race, conflicting writes, several mirrors, a server in
// both roles, long catch-ups and retention, and a misbehaving mirror. The
// mirror dials the owner through a TCP proxy (relay), so that the owner
// can restart on another port, and the connection can be cut, refused,
// or lose the owner's frames.

// relay forwards TCP connections to target, the owner's test server: it
// can cut every connection, refuse new ones (down), and swallow what the
// owner sends (deaf), as a connection whose results were lost.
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
		r.conns[downstream], r.conns[upstream] = struct{}{}, struct{}{}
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
				deaf := r.deaf
				r.mu.Unlock()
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
	// configure, if set, changes A's config at each start.
	configure func(*aprond.Config)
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
	w.carol = w.a.Member("carol", aprond.RoleAdmin)
	c.carolToken = w.carol.Token
	var err error
	if w.ownerRoom, err = w.carol.CreateRoom("Ops", false); err != nil {
		t.Fatal(err)
	}
	w.b, w.fb = serve(t, addressB, w.storeB, addressA+"="+c.relay.url())
	w.fa.dial[addressB] = w.b.WebSocketURL()
	w.dave = w.b.Member("dave", aprond.RoleAdmin)
	w.mirrorRoom = w.share(w.ownerRoom)
	w.bob = w.b.Member("bob")
	if err := w.dave.Call("room_join", map[string]string{"room_id": w.mirrorRoom, "user_id": "bob"}, nil); err != nil {
		t.Fatal(err)
	}
	return c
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
	c.a, c.fa = serveWith(c.t, addressA, c.storeA, c.configure)
	c.fa.dial[addressB] = c.b.WebSocketURL()
	c.relay.set(func(r *relay) { r.target, r.down = listenerOf(c.a.URL), false })
	c.carol = c.a.Dial()
	if err := c.carol.SignInWithToken(c.carolToken); err != nil {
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
	params["ext"] = map[string]any{apron.RemoteExt: map[string]any{"user_id": userID}}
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
