package federation

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/aprond"
)

// Limits that differ between the two servers: requests that the owner
// refuses, or puts off, by limits that aprond has none of, and records of
// the owner's that this server does not take.

// refusals answers the mirror's requests in the owner's place, where refuse
// returns an error, on every connection the mirror makes, which it makes none
// of while down is set. brief has the owner's lists of several rooms lack
// their members, as those of an owner that bounds its frames do.
type refusals struct {
	mu          sync.Mutex
	refuse      func(method string, params jsontext.Value) *apron.Error
	down, brief bool
}

// shorten is the owner's frame as the mirror gets it (brief).
func (r *refusals) shorten(frame []byte) []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	var reply struct {
		ID     string `json:"id"`
		Result struct {
			Joined []map[string]jsontext.Value `json:"joined"`
		} `json:"result"`
	}
	if !r.brief || json.Unmarshal(frame, &reply) != nil || len(reply.Result.Joined) < 2 {
		return frame
	}
	for _, room := range reply.Result.Joined {
		delete(room, "members")
	}
	short, _ := json.Marshal(reply)
	return short
}

func (r *refusals) away(down bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.down = down
}

func (r *refusals) set(refuse func(method string, params jsontext.Value) *apron.Error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refuse = refuse
}

func (r *refusals) of(method string, params jsontext.Value) *apron.Error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.refuse == nil {
		return nil
	}
	return r.refuse(method, params)
}

// proxy serves r in front of the owner at target, and returns its address.
func (r *refusals) proxy(t *testing.T, target string) string {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		down := r.down
		r.mu.Unlock()
		if down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		mirror, err := websocket.Accept(w, req, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer mirror.CloseNow()
		mirror.SetReadLimit(-1)
		ctx, cancel := context.WithCancel(req.Context())
		defer cancel()
		owner, _, err := websocket.Dial(ctx, target, nil)
		if err != nil {
			return
		}
		defer owner.CloseNow()
		owner.SetReadLimit(-1)
		go func() {
			defer cancel()
			for {
				kind, frame, err := owner.Read(ctx)
				if err != nil || mirror.Write(ctx, kind, r.shorten(frame)) != nil {
					return
				}
			}
		}()
		for {
			kind, frame, err := mirror.Read(ctx)
			if err != nil {
				return
			}
			var request struct {
				ID     string         `json:"id"`
				Method string         `json:"method"`
				Params jsontext.Value `json:"params"`
			}
			_ = json.Unmarshal(frame, &request)
			to := owner
			if e := r.of(request.Method, request.Params); e != nil {
				to = mirror
				frame, _ = json.Marshal(map[string]any{"id": request.ID, "error": e})
			}
			if to.Write(ctx, kind, frame) != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	return "ws" + strings.TrimPrefix(server.URL, "http")
}

// setUpRefusing is setUp with an owner that refuses as refusals says, and a
// mirror that asks again soon.
func setUpRefusing(t *testing.T) (*world, *refusals) {
	w, r := &world{t: t}, new(refusals)
	w.a, w.fa = serve(t, addressA, nil)
	w.carol = w.a.Member("carol", aprond.RoleAdmin)
	w.ownerRoom, _ = w.carol.CreateRoom("Ops", false)
	tune := func(f *Federation) { f.least = time.Millisecond }
	w.b, w.fb = serveTuned(t, addressB, nil, nil, tune, addressA+"="+r.proxy(t, w.a.WebSocketURL()))
	w.fa.dial[addressB] = w.b.WebSocketURL()
	w.dave = w.b.Member("dave", aprond.RoleAdmin)
	w.mirrorRoom = w.share(w.ownerRoom)
	return w, r
}

func TestOwnerRefuses(t *testing.T) {
	t.Parallel()
	w, owner := setUpRefusing(t)

	// A user's name goes with each of the user's requests, in ext.remote,
	// and with no me, which the owner could refuse or put off.
	t.Run("name", func(t *testing.T) {
		var mu sync.Mutex
		names, carried := 0, 0
		owner.set(func(method string, params jsontext.Value) *apron.Error {
			mu.Lock()
			defer mu.Unlock()
			if method == "me" {
				names++
			}
			if strings.Contains(string(params), `"name":"Gwen"`) {
				carried++
			}
			return nil
		})
		defer owner.set(nil)
		gwen := w.b.Member("gwen")
		if err := gwen.Call("me", map[string]any{"name": "Gwen"}, nil); err != nil {
			t.Fatal(err)
		}
		if err := gwen.Call("room_join", map[string]string{"room_id": w.mirrorRoom}, nil); err != nil {
			t.Fatal(err)
		}
		for i := range 3 {
			if _, err := gwen.Post(w.mirrorRoom, fmt.Sprintf("from Gwen %d", i)); err != nil {
				t.Fatal(err)
			}
		}
		find(t, w.carol, w.ownerRoom, withText("from Gwen 2"))
		owner.set(nil)
		mu.Lock()
		defer mu.Unlock()
		// The rename may still reach its queue after the join, as one me
		// that carries the name too.
		if names > 1 || carried != 4+names || w.nameOnA("gwen") != "Gwen" {
			t.Fatalf("me sent %d times, the name carried %d times, Gwen on A as %q", names, carried, w.nameOnA("gwen"))
		}
	})

	// A name that the owner puts off holds up neither the user's writes, joins,
	// and leaves nor, for good, the name; and one that it fails at has no part
	// in how often the mirror tries a join or a leave.
	t.Run("name put off", func(t *testing.T) {
		names := 0
		owner.set(func(method string, _ jsontext.Value) *apron.Error {
			if method != "me" {
				return nil
			}
			if names++; names < 3 {
				return apron.RetryAfter("Slow down", time.Second)
			}
			return nil
		})
		defer owner.set(nil)
		hal := w.b.Member("hal")
		if err := w.dave.Call("room_join", map[string]string{"room_id": w.mirrorRoom, "user_id": "hal"}, nil); err != nil {
			t.Fatal(err)
		}
		if err := hal.Call("me", map[string]any{"name": "Hal"}, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := hal.Post(w.mirrorRoom, "from Hal"); err != nil {
			t.Fatal(err)
		}
		eventually(t, "Hal's name on A", func() bool { return w.nameOnA("hal") == "Hal" })

		var failed atomic.Int32
		left := false
		owner.set(func(method string, _ jsontext.Value) *apron.Error {
			if method == "me" {
				failed.Add(1)
				return apron.ErrInternalError
			}
			if first := method == "room_leave" && !left; first {
				left = true
				return apron.ErrInternalError
			}
			return nil
		})
		isOnA := func() bool { return slices.Contains(memberIDs(t, w.carol, w.ownerRoom), "hal@b.example") }
		if err := hal.Call("me", map[string]any{"name": "Hal Two"}, nil); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the last try but one of the name", func() bool { return failed.Load() >= mostTries-1 })
		if err := hal.Call("room_leave", map[string]string{"room_id": w.mirrorRoom}, nil); err != nil {
			t.Fatal(err)
		}
		eventually(t, "Hal's leaving on A", func() bool { return !isOnA() })
		owner.set(func(method string, _ jsontext.Value) *apron.Error {
			if method == "me" {
				return apron.RetryAfter("Slow down", time.Hour)
			}
			return nil
		})
		if err := hal.Call("me", map[string]any{"name": "Hal Three"}, nil); err != nil {
			t.Fatal(err)
		}
		if err := hal.Call("room_join", map[string]string{"room_id": w.mirrorRoom}, nil); err != nil {
			t.Fatal(err)
		}
		eventually(t, "Hal's join on A", isOnA)
	})

	// A join that the owner fails at each time holds up nobody else's, one
	// that it puts off is sent again on the same connection, and a user whose
	// join failed leaves all the same, in the end. None has the mirror read
	// the owner's log, which an owner limits.
	t.Run("joins", func(t *testing.T) {
		var first time.Time
		failed, history := 0, 0
		owner.set(func(method string, params jsontext.Value) *apron.Error {
			switch {
			case method == "history":
				history++
			case method == "room_join" && strings.Contains(string(params), `"ann"`):
				failed++
				return apron.ErrInternalError
			case method == "room_join":
				// For long enough that what else has the mirror send again is over.
				if first.IsZero() {
					first = time.Now()
				}
				if time.Since(first) < 500*time.Millisecond {
					return apron.RetryAfter("Slow down", time.Second)
				}
			}
			return nil
		})
		defer owner.set(nil)
		for _, name := range []string{"ann", "fay"} {
			if err := w.b.Member(name).Call("room_join", map[string]string{"room_id": w.mirrorRoom}, nil); err != nil {
				t.Fatal(err)
			}
		}
		eventually(t, "Fay's join on A", func() bool { return slices.Contains(memberIDs(t, w.carol, w.ownerRoom), "fay@b.example") })
		m := w.mirror()
		eventually(t, "the mirror gives up on Ann's join", func() bool { return len(w.fb.host.Store().Keys(m.prefix(kindPending))) == 0 })
		owner.set(nil)
		if failed != mostTries || history > 0 {
			t.Fatalf("%d joins of Ann's sent, and %d history pages read", failed, history)
		}
	})

	// A write that the owner puts off, as by its rate limit, is put off for
	// the user as the owner says, not as one that could not reach it.
	t.Run("write put off", func(t *testing.T) {
		owner.set(func(method string, _ jsontext.Value) *apron.Error {
			if method == "message" {
				return apron.RetryAfter("Too many messages; slow down", 7*time.Second)
			}
			return nil
		})
		defer owner.set(nil)
		_, err := w.dave.Post(w.mirrorRoom, "too soon")
		e, _ := errors.AsType[*apron.Error](err)
		if delay, ok := apron.RetryDelay(err); !ok || delay != 7*time.Second || e.Message != "Too many messages; slow down" {
			t.Fatalf("a write that the owner put off: %v", err)
		}
	})

	// The owner invites the mirror to a room with many threads while it is
	// away, and stops sharing a thread of another: the mirror asks for one
	// list of it all, also when the owner fails at it at first, which holds up
	// nothing meanwhile.
	t.Run("lists", func(t *testing.T) {
		thread := w.thread(w.ownerRoom, "Soon not shared")
		mirrorThread := w.mirrorThread(thread)
		m := w.mirror()
		conn, err := m.connection(testContext(t))
		if err != nil {
			t.Fatal(err)
		}
		owner.away(true)
		conn.Close()
		w.disconnected()
		if err := w.carol.Call("room_leave", map[string]string{"room_id": thread, "user_id": "link-b.example"}, nil); err != nil {
			t.Fatal(err)
		}
		room, err := w.carol.CreateRoom("Not connected", false)
		if err != nil {
			t.Fatal(err)
		}
		for i := range 25 {
			w.thread(room, fmt.Sprintf("Thread %d", i))
		}
		w.inviteTo(room)
		if _, err := w.carol.Post(w.ownerRoom, "while away"); err != nil {
			t.Fatal(err)
		}
		lists := 0
		owner.set(func(method string, _ jsontext.Value) *apron.Error {
			if method == "room_list" {
				return apron.ErrInternalError
			}
			return nil
		})
		defer owner.set(nil)
		owner.away(false)
		w.connected()
		if _, err := w.dave.Post(w.mirrorRoom, "as the lists fail"); err != nil {
			t.Fatal(err)
		}
		find(t, w.dave, w.mirrorRoom, withText("while away"))
		if _, ok := m.share(thread); !ok {
			t.Fatal("the thread stopped before the list came")
		}
		owner.set(func(method string, _ jsontext.Value) *apron.Error {
			if method == "room_list" {
				lists++
			}
			return nil
		})
		eventually(t, "the thread that is shared no more stops", func() bool { s, _ := w.fb.shareOf(mirrorThread); return s.stopped() })
		if _, ok := m.share(room); ok {
			t.Fatal("a room that nobody connected mirrors")
		}
		owner.set(nil)
		if lists != 1 {
			t.Fatalf("%d lists asked for", lists)
		}
	})

	// An owner whose list would be too long with the members leaves them out
	// (§4.2.1): the mirror asks for those of the rooms that it needs, as fast
	// as the owner gives them. One that the owner fails at each time holds up
	// no other, and what happens in a thread whose turn is still to come is in
	// its mirror thread.
	t.Run("lists without members", func(t *testing.T) {
		bad, err := w.carol.CreateRoom("Bad", false)
		if err != nil {
			t.Fatal(err)
		}
		badInvite := w.inviteTo(bad)
		room, err := w.carol.CreateRoom("Many", false)
		if err != nil {
			t.Fatal(err)
		}
		one := w.thread(room, "One")
		deep := w.thread(one, "Deep")
		rooms := []string{room, one, w.thread(room, "Two"), deep}
		hank := w.a.Member("hank")
		for _, id := range rooms {
			if err := hank.Call("room_join", map[string]string{"room_id": id}, nil); err != nil {
				t.Fatal(err)
			}
		}
		owner.mu.Lock()
		owner.brief = true
		owner.mu.Unlock()
		var asked []string
		lists, came := 0, false
		owner.set(func(method string, params jsontext.Value) *apron.Error {
			if method != "room_list" || !strings.Contains(string(params), `"members"`) {
				return nil
			}
			var of apron.RoomListParams
			_ = json.Unmarshal(params, &of)
			if _, both := w.mirror().share(room); !both {
				if of.RoomID == bad {
					return apron.ErrInternalError
				}
				return nil
			}
			if of.RoomID == "" {
				lists++
			} else if len(asked) < 2 && lists == len(asked) {
				// One room for each of the first two lists.
				return apron.RetryAfter("Slow down", time.Second)
			} else {
				asked = append(asked, of.RoomID)
			}
			if of.RoomID == bad {
				return apron.ErrInternalError
			}
			if !came && of.RoomID == deep {
				came = true
				if _, err := w.carol.Post(deep, "said meanwhile"); err != nil {
					t.Error(err)
				}
				if err := w.carol.Call("room_set", map[string]any{"room_id": deep, "title": "Deeper"}, nil); err != nil {
					t.Error(err)
				}
			}
			return nil
		})
		defer func() {
			owner.set(nil)
			owner.mu.Lock()
			owner.brief = false
			owner.mu.Unlock()
		}()
		// The bad room is the first on the list, as the latest active.
		invite := w.inviteTo(room)
		if _, err := w.carol.Post(bad, "the latest"); err != nil {
			t.Fatal(err)
		}
		other := dialAs(t, w.b, w.dave)
		connected := make(chan error)
		go func() {
			_, err := other.Command(testContext(t), apron.CommandParams{RoomID: "general", Body: apron.Body{Text: "/remote connect " + badInvite}})
			connected <- err
		}()
		eventually(t, "the bad room's mirror room", func() bool { _, ok := w.mirror().share(bad); return ok })
		if notices, err := w.dave.Command("general", "/remote connect "+invite); err != nil {
			t.Fatalf("/remote connect: %q, %v", notices, err)
		}
		for _, id := range rooms {
			mirrorRoom := w.mirrorThread(id)
			eventually(t, "Hank in "+id, func() bool { return slices.Contains(memberIDs(t, w.dave, mirrorRoom), "hank@a.example") })
		}
		if !came || asked[0] == bad && asked[1] == bad {
			t.Fatalf("the rooms asked for, in order, of which %s is bad: %v", bad, asked)
		}
		find(t, w.dave, w.mirrorThread(deep), withText("said meanwhile"))
		eventually(t, "the thread's new title", func() bool { return roomOf(t, w.dave, w.mirrorThread(deep)).Title == "Deeper" })
		if err := <-connected; err != nil {
			t.Fatal(err)
		}
		m := w.mirror()
		eventually(t, "the mirror gives up on the bad room's members", func() bool {
			s, _ := m.share(bad)
			m.f.mu.Lock()
			defer m.f.mu.Unlock()
			return s.State == shareMirrors && m.look == 0
		})
	})

	// The link is out of two threads for one connection, on which the owner
	// puts off its list, so that nothing says so, and in them again on the next:
	// the mirror threads have what was said, and deleted, meanwhile, and one
	// that the mirror had not read yet what was said before.
	t.Run("out for one connection", func(t *testing.T) {
		away := func(meanwhile func()) {
			t.Helper()
			conn, err := w.mirror().connection(testContext(t))
			if err != nil {
				t.Fatal(err)
			}
			owner.away(true)
			conn.Close()
			w.disconnected()
			meanwhile()
			owner.away(false)
		}
		post := func(room, text string) apron.LogID {
			t.Helper()
			id, err := w.carol.Post(room, text)
			if err != nil {
				t.Fatal(err)
			}
			return id
		}
		thread := w.thread(w.ownerRoom, "Out")
		mirrorThread := w.mirrorThread(thread)
		gone := post(thread, "to be deleted")
		find(t, w.dave, mirrorThread, withText("to be deleted"))
		defer owner.set(nil)
		limit := func(limited, params string) {
			owner.set(func(method string, p jsontext.Value) *apron.Error {
				if method == limited && strings.Contains(string(p), params) {
					return apron.RetryAfter("Slow down", time.Second)
				}
				return nil
			})
		}

		limit("history", `"before"`)
		var unread string
		away(func() {
			unread = w.thread(w.ownerRoom, "Not read yet")
			post(unread, "not read yet")
		})
		eventually(t, "a mirror thread to read again", func() bool { s, _ := w.mirror().share(unread); return s.State == shareReading })
		link := func(method string) {
			t.Helper()
			for _, thread := range []string{thread, unread} {
				if err := w.carol.Call(method, map[string]string{"room_id": thread, "user_id": "link-b.example"}, nil); err != nil {
					t.Fatal(err)
				}
			}
		}
		away(func() { link("room_leave"); limit("room_list", "") })
		post(thread, "while out")
		if err := w.carol.Call("message", map[string]any{"message_id": gone, "deleted": true}, nil); err != nil {
			t.Fatal(err)
		}
		// The last comes after the mirror could read a page.
		for _, text := range []string{"past that", "and that", "and all"} {
			post(w.ownerRoom, text)
			find(t, w.dave, w.mirrorRoom, withText(text))
		}
		away(func() { link("room_join"); owner.set(nil) })
		find(t, w.dave, w.mirrorThread(unread), withText("not read yet"))
		find(t, w.dave, mirrorThread, withText("while out"))
		eventually(t, "the deletion", func() bool {
			return !slices.ContainsFunc(messages(t, w.dave, mirrorThread), func(m apron.Message) bool { return withText("to be deleted")(m) && !m.Deleted })
		})
	})

	// An owner that puts off every other list holds up neither its messages
	// nor, but for a while, a room connected meanwhile.
	t.Run("lists put off", func(t *testing.T) {
		more, err := w.carol.CreateRoom("More", false)
		if err != nil {
			t.Fatal(err)
		}
		w.share(more)
		for _, room := range []string{w.ownerRoom, more} {
			w.mirrorThread(w.thread(room, "Deploys"))
		}
		late, err := w.carol.CreateRoom("Late", false)
		if err != nil {
			t.Fatal(err)
		}
		early := w.thread(late, "Early")
		lists := 0
		owner.set(func(method string, _ jsontext.Value) *apron.Error {
			if method != "room_list" {
				return nil
			}
			if lists++; lists%2 == 0 {
				return apron.RetryAfter("Slow down", time.Second)
			}
			return nil
		})
		defer owner.set(nil)
		conn, err := w.mirror().connection(testContext(t))
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
		if _, err := w.carol.Post(w.ownerRoom, "after the reconnect"); err != nil {
			t.Fatal(err)
		}
		find(t, w.dave, w.mirrorRoom, withText("after the reconnect"))
		w.share(late)
		w.mirrorThread(early)

		// For long, but a room connected since is asked for at once.
		owner.set(func(method string, _ jsontext.Value) *apron.Error {
			if method == "room_list" {
				lists = -1
				return apron.RetryAfter("Slow down", time.Hour)
			}
			return nil
		})
		conn, err = w.mirror().connection(testContext(t))
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
		eventually(t, "the list put off", func() bool {
			owner.mu.Lock()
			defer owner.mu.Unlock()
			return lists == -1
		})
		owner.set(nil)
		later, err := w.carol.CreateRoom("Later", false)
		if err != nil {
			t.Fatal(err)
		}
		w.share(later)
		w.mirrorThread(later)
	})
}

// A record that this server can never take, such as a thread with a title
// longer than it allows, does not hold back those after it.
func TestRecordPastLimits(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	parent, _ := w.mirror().share(w.ownerRoom)
	thread := apron.RoomView{Room: apron.Room{RoomID: "owner-thread", ParentRoomID: w.ownerRoom, Title: strings.Repeat("long ", 1000)}}
	if err := w.mirror().makeThread(testContext(t), thread, parent, 0, nil); err != nil {
		t.Fatalf("the session ends, and the next one at the same record: %v", err)
	}
}

// A mirror whose sign-in the owner refuses, with any error it would get
// again, such as ssh-chat's unsupported Invalid invite, stops dialing, as
// for denied; its auth names it in ext.remote.server.
func TestOwnerRefusesSignIn(t *testing.T) {
	t.Parallel()
	w, owner := setUpRefusing(t)
	var mu sync.Mutex
	var named string
	owner.set(func(method string, params jsontext.Value) *apron.Error {
		if method != "auth" {
			return nil
		}
		var auth apron.AuthParams
		_ = json.Unmarshal(params, &auth)
		origin, _ := remote.Of(auth.Ext)
		mu.Lock()
		named = origin.Server
		mu.Unlock()
		return apron.Unsupported("Invalid invite")
	})
	m := w.mirror()
	m.mu.Lock()
	m.conn.Close()
	m.mu.Unlock()
	eventually(t, "the mirror is refused", func() bool {
		state, _ := w.fb.Mirroring(addressA)
		return state == MirrorRefused
	})
	mu.Lock()
	defer mu.Unlock()
	if named != addressB {
		t.Errorf("the auth's ext.remote.server: %q, want %s", named, addressB)
	}
}

// The mirror's rejoin joins no user that the owner removed from the room
// once its join is refused as removed, until the user joins the mirror
// room again.
func TestRejoinPassesOverRemoved(t *testing.T) {
	t.Parallel()
	w, owner := setUpRefusing(t)
	var mu sync.Mutex
	joins := map[string]int{}
	owner.set(func(method string, params jsontext.Value) *apron.Error {
		if method != "room_join" {
			return nil
		}
		mu.Lock()
		defer mu.Unlock()
		for _, user := range []string{"frank", "ivy"} {
			if strings.Contains(string(params), `"user_id":"`+user+`"`) {
				joins[user]++
			}
		}
		if strings.Contains(string(params), `"user_id":"ivy"`) {
			// Ivy, whom the owner always lacks, has rejoin send her join
			// with each connection, after Frank's, if any.
			return apron.Denied("Not Ivy")
		}
		return nil
	})
	joinsOf := func(user string) int {
		mu.Lock()
		defer mu.Unlock()
		return joins[user]
	}
	join := func(user string) {
		t.Helper()
		if err := w.dave.Call("room_join", map[string]string{"room_id": w.mirrorRoom, "user_id": user}, nil); err != nil {
			t.Fatal(err)
		}
	}
	reconnect := func() {
		t.Helper()
		ivy := joinsOf("ivy")
		m := w.mirror()
		m.mu.Lock()
		m.conn.Close()
		m.mu.Unlock()
		eventually(t, "the mirror joins Ivy again", func() bool { return joinsOf("ivy") > ivy })
	}
	w.b.Member("frank")
	w.b.Member("ivy")
	join("frank")
	join("ivy")
	eventually(t, "frank is a member on A", func() bool { return slices.Contains(memberIDs(t, w.carol, w.ownerRoom), "frank@b.example") })
	// Ivy's own join, which the owner refuses, reaches it before the first
	// reconnect, so that reconnect waits for the rejoin's, not for this one.
	eventually(t, "the mirror sent Ivy's join", func() bool { return joinsOf("ivy") == 1 })
	if err := w.carol.Call("room_leave", map[string]string{"room_id": w.ownerRoom, "user_id": "frank@b.example"}, nil); err != nil {
		t.Fatal(err)
	}
	reconnect()
	if n := joinsOf("frank"); n != 2 {
		t.Fatalf("%d joins of frank, want 2", n)
	}
	reconnect()
	if n := joinsOf("frank"); n != 2 {
		t.Fatalf("%d joins of frank, want 2", n)
	}
	if err := w.dave.Call("room_leave", map[string]string{"room_id": w.mirrorRoom, "user_id": "frank"}, nil); err != nil {
		t.Fatal(err)
	}
	join("frank")
	eventually(t, "frank's own join goes", func() bool { return joinsOf("frank") == 3 })

	// The mark goes with the rest of the owner's state once it revokes.
	kv, m := w.fb.host.Store(), w.mirror()
	eventually(t, "the owner refuses frank's join again", func() bool { return len(kv.Keys(m.prefix(kindRemoved))) == 1 })
	if _, err := w.carol.Command("general", "/remote revoke "+addressB); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the mirror forgets the removal", func() bool { return len(kv.Keys(m.prefix(kindRemoved))) == 0 })
}
