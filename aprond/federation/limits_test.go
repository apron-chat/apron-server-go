package federation

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond"
)

// Limits that differ between the two servers: requests that the owner
// refuses, or puts off, by limits that aprond has none of, and records of
// the owner's that this server does not take.

// refusals answers the mirror's requests in the owner's place, where refuse
// returns an error, on every connection the mirror makes.
type refusals struct {
	mu     sync.Mutex
	refuse func(method string) *apron.Error
}

func (r *refusals) set(refuse func(method string) *apron.Error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refuse = refuse
}

func (r *refusals) of(method string) *apron.Error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.refuse == nil {
		return nil
	}
	return r.refuse(method)
}

// proxy serves r in front of the owner at target, and returns its address.
func (r *refusals) proxy(t *testing.T, target string) string {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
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
				if err != nil || mirror.Write(ctx, kind, frame) != nil {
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
				ID     string `json:"id"`
				Method string `json:"method"`
			}
			_ = json.Unmarshal(frame, &request)
			to := owner
			if e := r.of(request.Method); e != nil {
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

// setUpRefusing is setUp with an owner that refuses as refusals says.
func setUpRefusing(t *testing.T) (*world, *refusals) {
	w, r := &world{t: t}, new(refusals)
	w.a, w.fa = serve(t, addressA, nil)
	w.carol = w.a.Member("carol", aprond.RoleAdmin)
	w.ownerRoom, _ = w.carol.CreateRoom("Ops", false)
	w.b, w.fb = serve(t, addressB, nil, addressA+"="+r.proxy(t, w.a.WebSocketURL()))
	w.fa.dial[addressB] = w.b.WebSocketURL()
	w.dave = w.b.Member("dave", aprond.RoleAdmin)
	w.mirrorRoom = w.share(w.ownerRoom)
	return w, r
}

func TestOwnerRefuses(t *testing.T) {
	t.Parallel()
	w, owner := setUpRefusing(t)

	// A user whose name the owner refuses writes all the same.
	t.Run("name", func(t *testing.T) {
		owner.set(func(method string) *apron.Error {
			if method == "me" {
				return apron.InvalidParams("That name is too long")
			}
			return nil
		})
		defer owner.set(nil)
		gwen := w.b.Member("gwen")
		if err := gwen.Call("room_join", map[string]string{"room_id": w.mirrorRoom}, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := gwen.Post(w.mirrorRoom, "from someone with a long name"); err != nil {
			t.Fatal(err)
		}
		find(t, w.carol, w.ownerRoom, withText("from someone with a long name"))
	})

	// A join that the owner puts off is sent again on the same connection.
	t.Run("join put off", func(t *testing.T) {
		// For long enough that what else has the mirror send again is over.
		var first time.Time
		owner.set(func(method string) *apron.Error {
			if method == "room_join" && first.IsZero() {
				first = time.Now()
			}
			if method == "room_join" && time.Since(first) < 500*time.Millisecond {
				return apron.RetryAfter("Slow down", time.Second)
			}
			return nil
		})
		defer owner.set(nil)
		fay := w.b.Member("fay")
		if err := fay.Call("room_join", map[string]string{"room_id": w.mirrorRoom}, nil); err != nil {
			t.Fatal(err)
		}
		eventually(t, "Fay's join on A", func() bool { return slices.Contains(memberIDs(t, w.carol, w.ownerRoom), "fay@b.example") })
	})

	// An owner that puts off every other list, where a mirror asks for one for
	// each room with threads, holds up neither the owner's messages nor, but
	// for a while, a room connected meanwhile.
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
		owner.set(func(method string) *apron.Error {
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
	})
}

// A record that this server can never take, such as a thread with a title
// longer than it allows, does not hold back those after it.
func TestRecordPastLimits(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	thread := apron.Room{RoomID: "owner-thread", ParentRoomID: w.ownerRoom, Title: strings.Repeat("long ", 1000)}
	if err := w.mirror().apply(testContext(t), record{room: &thread}, false); err != nil {
		t.Fatalf("the session ends, and the next one at the same record: %v", err)
	}
}
