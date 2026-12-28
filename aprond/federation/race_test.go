package federation

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/client"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
)

// Races between what one mirror has under way at once: /remote's
// commands, on their connections' goroutines, the mirror's goroutine,
// which applies the owner's records, and its users' writes.

// boundRooms are the rooms here that the mirror's link is bound with, and
// those of its shares that mirror now, both sorted.
func (w *world) boundRooms() (bound, mirrored []string) {
	m := w.mirror()
	for _, room := range m.p.link.Options().Rooms {
		bound = append(bound, room.Room)
	}
	for _, s := range m.sharesList() {
		if !s.stopped() {
			mirrored = append(mirrored, s.MirrorRoom)
		}
	}
	slices.Sort(bound)
	slices.Sort(mirrored)
	return bound, mirrored
}

// inviteTo has Carol invite B to A's room, and returns the invite.
func (w *world) inviteTo(ownerRoom string) string {
	w.t.Helper()
	notices, err := w.carol.Command(ownerRoom, "/remote invite "+addressB)
	if err != nil {
		w.t.Fatal(err)
	}
	return regexp.MustCompile("`(https://link\\.apron\\.chat/#[^`]+)`").FindStringSubmatch(notices[0])[1]
}

// wait waits until done is closed, or fails the test.
func wait(t *testing.T, what string, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out: %s", what)
	}
}

// thread makes a thread of A's room, which every member of it sees.
func (w *world) thread(ownerRoom, title string) string {
	w.t.Helper()
	var made apron.RoomSetResult
	if err := w.carol.Call("room_set", map[string]any{"parent_room_id": ownerRoom, "title": title, "private": false}, &made); err != nil {
		w.t.Fatal(err)
	}
	return made.RoomID
}

// connecting starts Dave's /remote connect of A's room with invite, and
// returns what waits for its notice.
func (w *world) connecting(invite string) (notice func() string) {
	w.t.Helper()
	done := make(chan struct{})
	var notices []string
	var err error
	go func() {
		defer close(done)
		notices, err = w.dave.Command("general", "/remote connect "+invite)
	}()
	return func() string {
		w.t.Helper()
		wait(w.t, "/remote connect", done)
		if err != nil || len(notices) != 1 {
			w.t.Fatalf("/remote connect: %q, %v", notices, err)
		}
		return notices[0]
	}
}

// Races that need no hold on what the owner sends share one mirror. Those
// that do, below, mostly have their own: a mirror waits longer each time
// that it connects again, which would add up on a shared one.
func TestMirrorRaces(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	m := w.mirror()

	// A copy that an admin hides as the mirror applies the owner's edit of it
	// stays hidden, though the edit's save comes after the hide.
	t.Run("hide", func(t *testing.T) {
		id, err := w.carol.Post(w.ownerRoom, "to be hidden")
		if err != nil {
			t.Fatal(err)
		}
		copied := find(t, w.bob, w.mirrorRoom, withText("to be hidden"))
		edit := find(t, w.carol, w.ownerRoom, withText("to be hidden"))
		edit.Body.Text = "edited as it was hidden"
		// What applyMessage found before the hide, and applies after it.
		dest, _ := m.share(w.ownerRoom)
		linked, ok := m.findCopy(id, w.ownerRoom)
		if !ok || m.f.hidden(linked.MessageID) {
			t.Fatalf("the copy: %+v, %v", linked, ok)
		}
		if err := w.dave.Delete(w.mirrorRoom, copied.MessageID); err != nil {
			t.Fatal(err)
		}
		if err := m.changeCopy(testContext(t), linked, edit, dest, true); err != nil {
			t.Fatal(err)
		}
		if now := find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool { return m.MessageID == copied.MessageID }); !now.Deleted {
			t.Fatalf("the hidden copy: %+v", now)
		}
		// The hide's delete may come after the mirror's as well.
		if err := w.dave.Delete(w.mirrorRoom, copied.MessageID); err != nil {
			t.Fatal(err)
		}
	})

	// A join that a session has not sent as its connection ends goes on the
	// next one.
	t.Run("flush", func(t *testing.T) {
		fay := w.b.Member("fay")
		// Every slot for a request taken, the join waits to be sent.
		for range cap(m.slots) {
			m.slots <- struct{}{}
		}
		unblock := sync.OnceFunc(func() {
			for range cap(m.slots) {
				<-m.slots
			}
		})
		t.Cleanup(unblock)
		if err := fay.Call("room_join", map[string]string{"room_id": w.mirrorRoom}, nil); err != nil {
			t.Fatal(err)
		}
		// Settled: what it reads of the owner's log is not what is under way.
		eventually(t, "the join is about to be sent", func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.busy > 0 && len(w.fb.host.Store().Keys(m.prefix(kindPending))) > 0
		})
		conn, err := m.connection(testContext(t))
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
		unblock()
		eventually(t, "Fay's join on A", func() bool { return w.nameOnA("fay") != "" })
	})

	// /remote connect reads again only what the owner logged as it ran, not
	// what the mirror applied since the invite was made: old joins, leaves and
	// titles of its other rooms would be made again.
	t.Run("connect old records", func(t *testing.T) {
		room, _ := w.carol.CreateRoom("Second", false)
		invite := w.inviteTo(room)
		hank := w.a.Member("hank")
		for _, method := range []string{"room_join", "room_leave"} {
			if err := hank.Call(method, map[string]string{"room_id": w.ownerRoom}, nil); err != nil {
				t.Fatal(err)
			}
		}
		last, err := w.carol.Post(w.ownerRoom, "after Hank left")
		if err != nil {
			t.Fatal(err)
		}
		find(t, w.dave, w.mirrorRoom, withText("after Hank left"))
		eventually(t, "the mirror's place", func() bool { return m.position() >= last })
		before := roomOf(t, w.dave, w.mirrorRoom).LatestLogID
		if _, err := w.dave.Command("general", "/remote connect "+invite); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the records read again", func() bool { s, _ := m.share(room); return s.State == shareMirrors })
		if after := roomOf(t, w.dave, w.mirrorRoom).LatestLogID; after != before {
			t.Fatalf("the first room's log went from %s to %s", before, after)
		}
	})

	// The mirror fills a room that /remote connect kept and has not bound the
	// link with yet, which the owner's members join only then.
	t.Run("fill before bind", func(t *testing.T) {
		room, err := w.carol.CreateRoom("Second", false)
		if err != nil {
			t.Fatal(err)
		}
		w.inviteTo(room)
		mirrorRoom, err := m.p.link.CreateRoom(testContext(t), aprond.LinkRoomOptions{Title: "Second", Members: []string{"dave"}})
		if err != nil {
			t.Fatal(err)
		}
		s := &share{OwnerRoom: room, MirrorRoom: mirrorRoom, Start: roomOf(t, w.carol, room).LatestLogID, State: shareListing, m: m}
		m.f.mu.Lock()
		m.shares[room], m.f.rooms[mirrorRoom] = s, s
		m.f.mu.Unlock()
		m.wakeUp()
		eventually(t, "the owner's members", func() bool { return slices.Contains(memberIDs(t, w.dave, mirrorRoom), "carol@a.example") })
	})

	// Two admins who connect one room at once make one mirror room of it: the
	// other is told so.
	t.Run("connect at once", func(t *testing.T) {
		room, err := w.carol.CreateRoom("Second", false)
		if err != nil {
			t.Fatal(err)
		}
		invite := w.inviteTo(room)
		admins := []*aprondtest.Client{w.dave, w.b.Member("erin", aprond.RoleAdmin)}
		errs := make([]error, len(admins))
		var wg sync.WaitGroup
		for i, admin := range admins {
			wg.Go(func() { _, errs[i] = admin.Command("general", "/remote connect "+invite) })
		}
		wg.Wait()
		refused := 0
		for _, err := range errs {
			if err != nil {
				refused++
				if !strings.Contains(err.Error(), "already") {
					t.Fatal(err)
				}
			}
		}
		made := 0
		w.fb.mu.Lock()
		for _, s := range w.fb.rooms {
			if s.OwnerRoom == room {
				made++
			}
		}
		w.fb.mu.Unlock()
		if made != 1 || refused != 1 {
			t.Fatalf("%d mirror rooms of one room, and %d of %d refused", made, refused, len(admins))
		}
	})

	// The link is bound with every room that mirrors, whoever binds it at
	// once: a bind that listed the rooms before a thread was mirrored does
	// not land after the thread's, and take it from the link.
	t.Run("bind", func(t *testing.T) {
		parent, _ := m.share(w.ownerRoom)
		for i := range 100 {
			made := make(chan struct{})
			var wg sync.WaitGroup
			for range 4 {
				wg.Go(func() {
					for {
						if err := w.fb.bind(m.p); err != nil {
							t.Error(err)
						}
						select {
						case <-made:
							return
						default:
						}
					}
				})
			}
			thread := apron.RoomView{Room: apron.Room{RoomID: fmt.Sprintf("owner-thread-%d", i), ParentRoomID: w.ownerRoom, Title: "At once"}}
			err := m.makeThread(testContext(t), thread, parent, 0, nil)
			close(made)
			wg.Wait()
			if err != nil {
				t.Fatal(err)
			}
			// In time, as the owner's list may stop such a thread meanwhile.
			eventually(t, "the link is bound with what mirrors", func() bool {
				bound, mirrored := w.boundRooms()
				return slices.Equal(bound, mirrored)
			})
		}
	})

	// A room that stops while a thread of it is made stops the thread too,
	// whether it stops before the mirror thread is made or as it is.
	t.Run("stop", func(t *testing.T) {
		room, _ := w.carol.CreateRoom("Another", false)
		w.share(room)
		parent, _ := m.share(room)
		m.stop(parent, "This room stops.")
		thread := apron.RoomView{Room: apron.Room{RoomID: "owner-thread", ParentRoomID: room, Title: "Late"}}
		if err := m.makeThread(testContext(t), thread, parent, 0, nil); err != nil {
			t.Fatal(err)
		}
		if s, ok := m.share(thread.RoomID); ok {
			t.Fatalf("a thread of a room that stopped mirrors: %+v", s)
		}

		// Threads made in a loop as the room stops, by a mirror that does not
		// pace what connecting so many rooms asks the owner.
		m.pace.SetLimit(rate.Inf)
		for i := range 20 {
			room, _ := w.carol.CreateRoom("Another", false)
			w.share(room)
			parent, _ := m.share(room)
			var wg sync.WaitGroup
			wg.Go(func() {
				for j := range 20 {
					thread := apron.RoomView{Room: apron.Room{RoomID: fmt.Sprintf("late-%d-%d", i, j), ParentRoomID: room, Title: "Late"}}
					if err := m.makeThread(testContext(t), thread, parent, 0, nil); err != nil {
						t.Error(err)
					}
				}
			})
			m.stop(parent, "This room stops.")
			wg.Wait()
			for _, s := range m.sharesList() {
				if s.Parent == room && !s.stopped() {
					t.Fatalf("round %d: a thread of a room that stopped mirrors: %+v", i, s)
				}
			}
		}
	})
}

// What the owner logs while /remote connect makes a mirror room, and gives
// it its members and threads, reaches it, though the mirror's session has
// passed it by then; and neither the end of the connection nor a restart of
// the mirror meanwhile leaves any out. Each case connects a room of its own,
// with a thread.
func TestConnectRaces(t *testing.T) {
	t.Parallel()
	c := setUpChaos(t)
	setUp := func(t *testing.T) (room, thread, invite string) {
		t.Helper()
		room, err := c.carol.CreateRoom("Second", false)
		if err != nil {
			t.Fatal(err)
		}
		thread = c.thread(room, "Early")
		invite = c.inviteTo(room)
		c.caughtUp(c.carol, room)
		return room, thread, invite
	}
	copied := func(t *testing.T, room, text string) {
		t.Helper()
		find(t, c.dave, c.mirrorThread(room), withText(text))
	}

	// Logged before the mirror room is kept: a message in each, and one moved
	// there from a room mirrored already.
	t.Run("room", func(t *testing.T) {
		room, thread, invite := setUp(t)
		moved, err := c.carol.Post(c.ownerRoom, "about to move")
		if err != nil {
			t.Fatal(err)
		}
		find(t, c.dave, c.mirrorRoom, withText("about to move"))
		elsewhere, err := c.carol.CreateRoom("Not shared", false)
		if err != nil {
			t.Fatal(err)
		}
		came, release := c.relay.hold(true, `"joined":[`, `"Second"`)
		notice := c.connecting(invite)
		wait(t, "the owner's record of the room", came)
		for _, id := range []string{room, thread} {
			// One that moves out of the shared rooms does not come.
			out, err := c.carol.Post(id, "in the wrong room")
			if err != nil {
				t.Fatal(err)
			}
			if err := c.carol.Call("message", map[string]any{"message_id": out, "room_id": elsewhere, "body": map[string]string{"text": "in the wrong room"}}, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := c.carol.Post(id, "as it connected"); err != nil {
				t.Fatal(err)
			}
			c.caughtUp(c.carol, id)
		}
		if err := c.carol.Call("message", map[string]any{"message_id": moved, "room_id": room, "body": map[string]string{"text": "about to move"}}, nil); err != nil {
			t.Fatal(err)
		}
		c.caughtUp(c.carol, room)
		release()
		notice()
		copied(t, room, "as it connected")
		copied(t, room, "about to move")
		copied(t, thread, "as it connected")
		for _, id := range []string{room, thread} {
			for _, m := range messages(t, c.dave, c.mirrorThread(id)) {
				if m.Body.Text == "in the wrong room" && !m.Deleted {
					t.Fatalf("room %s has a message that moved out of the shared rooms", id)
				}
			}
		}
	})

	// Logged after the owner listed the threads, before the thread has its
	// mirror thread: a message, and the leave of a member it listed; and
	// threads that it listed and shares no more, or again.
	t.Run("thread", func(t *testing.T) {
		room, thread, invite := setUp(t)
		hank := c.a.Member("hank")
		for _, id := range []string{room, thread} {
			if err := hank.Call("room_join", map[string]string{"room_id": id}, nil); err != nil {
				t.Fatal(err)
			}
		}
		gone, back := c.thread(room, "Gone"), c.thread(room, "Back")
		c.caughtUp(c.carol, back)
		came, release := c.relay.hold(false, `"joined":[`, `"Early"`, `"members"`)
		notice := c.connecting(invite)
		wait(t, "the owner's list of the threads", came)
		if _, err := c.carol.Post(thread, "as it was listed"); err != nil {
			t.Fatal(err)
		}
		if err := hank.Call("room_leave", map[string]string{"room_id": thread}, nil); err != nil {
			t.Fatal(err)
		}
		for _, change := range [][2]string{{"room_leave", gone}, {"room_leave", back}, {"room_join", back}} {
			if err := c.carol.Call(change[0], map[string]string{"room_id": change[1], "user_id": "link-b.example"}, nil); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := c.carol.Post(back, "shared again"); err != nil {
			t.Fatal(err)
		}
		release()
		notice()
		copied(t, thread, "as it was listed")
		copied(t, back, "shared again")
		eventually(t, "the thread not shared stops", func() bool { _, ok := c.mirror().share(gone); return !ok })
		eventually(t, "Hank's leave", func() bool {
			return !slices.Contains(memberIDs(t, c.dave, c.mirrorThread(thread)), "hank@a.example")
		})
	})

	// The connection ends before the owner's list of the threads comes: the
	// admin's notice waits for the next one's.
	t.Run("cut", func(t *testing.T) {
		_, thread, invite := setUp(t)
		came, release := c.relay.hold(false, `"joined":[`, `"Early"`, `"members"`)
		notice := c.connecting(invite)
		wait(t, "the owner's list of the threads", came)
		c.relay.cut()
		release()
		if text := notice(); !strings.HasSuffix(text, "from now on.") {
			t.Fatalf("the notice: %q", text)
		}
		if _, ok := c.mirror().share(thread); !ok {
			t.Fatal("connected, without the thread")
		}
	})

	// The mirror restarts before it has the threads.
	t.Run("restart", func(t *testing.T) {
		_, thread, invite := setUp(t)
		came, release := c.relay.hold(false, `"joined":[`, `"Early"`, `"members"`)
		conn := dialAs(t, c.b, c.dave)
		go conn.Command(testContext(t), apron.CommandParams{RoomID: "general", Body: apron.Body{Text: "/remote connect " + invite}})
		wait(t, "the owner's list of the threads", came)
		c.relay.set(func(r *relay) { r.down = true })
		c.relay.cut()
		release()
		c.restartMirror(func() { c.relay.set(func(r *relay) { r.down = false }) })
		if _, err := c.carol.Post(thread, "after the restart"); err != nil {
			t.Fatal(err)
		}
		copied(t, thread, "after the restart")
	})

	// The mirror starts on what a version before shareState kept: the records
	// after one, of every room, are to be read again.
	t.Run("rewind", func(t *testing.T) {
		thread := c.thread(c.ownerRoom, "Rewound")
		c.mirrorThread(thread)
		c.caughtUp(c.carol, c.ownerRoom)
		c.relay.set(func(r *relay) { r.down = true })
		c.relay.cut()
		c.disconnected()
		kv, from := c.fb.host.Store(), c.mirror().position()
		last, err := c.carol.Post(thread, "passed")
		if err != nil {
			t.Fatal(err)
		}
		var state map[string]any
		if _, err := kv.Get(mirrorKey(addressA), &state); err != nil {
			t.Fatal(err)
		}
		state["rewinds"] = []any{map[string]any{"room": "", "from": from}}
		if err := kv.Put(mirrorKey(addressA), state); err != nil {
			t.Fatal(err)
		}
		if err := kv.Put(c.mirror().cursorKey(), last); err != nil {
			t.Fatal(err)
		}
		c.restartMirror(func() { c.relay.set(func(r *relay) { r.down = false }) })
		copied(t, thread, "passed")
	})
}

// nameOnA is the name A has of B's user userID, as a member of the shared
// room.
func (w *world) nameOnA(userID string) string {
	w.t.Helper()
	var listed apron.RoomListResult
	if err := w.carol.Call("room_list", apron.RoomListParams{RoomID: w.ownerRoom, Members: true}, &listed); err != nil {
		w.t.Fatal(err)
	}
	for _, u := range listed.Users {
		if u.UserID == userID+"@b.example" {
			return u.Name
		}
	}
	return ""
}

// A room connected while the owner's list of the link's rooms, from
// before it was shared, is on its way to a mirror that connects again
// goes on mirroring.
func TestConnectWhileSharesAreChecked(t *testing.T) {
	t.Parallel()
	c := setUpChaos(t)
	room, _ := c.carol.CreateRoom("Second", false)
	came, release := c.relay.hold(true, `"result"`, `"joined"`)
	c.relay.cut()
	wait(t, "the owner's list", came)
	notice := c.connecting(c.inviteTo(room))
	eventually(t, "the mirror room", func() bool { _, ok := c.mirror().share(room); return ok })
	release()
	notice()
	id, err := c.carol.Post(room, "after the check")
	if err != nil {
		t.Fatal(err)
	}
	c.caughtUp(c.carol, room)
	s, ok := c.mirror().share(room)
	if !ok {
		t.Fatal("the room connected meanwhile stopped")
	}
	find(t, c.dave, s.MirrorRoom, func(m apron.Message) bool { return remoteOf(m.Ext).MessageID == id.String() })

	// A list that the owner made before a frame that comes ahead of it, or
	// before a mirror room was made, does not undo what they say: applied by
	// hand, as the mirror is away.
	thread := c.thread(c.ownerRoom, "Deploys")
	first := c.mirrorThread(thread)
	c.relay.set(func(r *relay) { r.down = true })
	c.relay.cut()
	c.disconnected()
	m := c.mirror()
	view := roomOf(t, c.carol, thread)
	view.Members = []apron.CurrentUser{}
	left := apron.RoomUpdate{Left: []apron.RoomRef{{RoomID: thread}}}
	joined := apron.RoomUpdate{Joined: []apron.RoomView{view}}
	push := func(q *frameQueue, method string, params any) {
		t.Helper()
		encoded, err := apron.Marshal(map[string]any{"method": method, "params": params})
		if err != nil {
			t.Fatal(err)
		}
		q.push(encoded)
	}
	queue := func(frames ...apron.RoomUpdate) *frameQueue {
		t.Helper()
		q := newFrameQueue()
		for _, frame := range frames {
			push(q, "room_update", frame)
		}
		return q
	}
	apply := func(shared, asked bool, frames ...apron.RoomUpdate) (share, bool) {
		t.Helper()
		q, l := queue(frames...), newListing(0)
		for _, s := range m.sharesList() {
			l.shares[s.MirrorRoom] = asked || s.OwnerRoom != thread
		}
		for _, room := range []string{c.ownerRoom, room} {
			l.joined = append(l.joined, roomOf(t, c.carol, room))
		}
		if shared {
			l.joined = append(l.joined, view)
		}
		q.add(queued{list: l})
		if err := m.applyQueued(testContext(t), q); err != nil {
			t.Fatal(err)
		}
		return m.share(thread)
	}
	if s, ok := apply(false, true, left, joined); !ok || s.MirrorRoom != first || s.State != shareReading {
		t.Fatalf("a thread shared again at once: %+v, %v", s, ok)
	}

	// A record of the thread from before the mirror's place, which waited while
	// the mirror read the log, changes nothing.
	older := view
	older.Title = "Before"
	if err := m.applyQueued(testContext(t), queue(apron.RoomUpdate{Updated: []apron.RoomView{older}})); err != nil {
		t.Fatal(err)
	}
	if title := roomOf(t, c.dave, first).Title; title != "Deploys" {
		t.Fatalf("the thread has the title %q", title)
	}

	// A page of the log that the owner made while the link was out of the thread
	// lacks its records, which are read again once the link is back.
	id, err = c.carol.Post(thread, "to be read again")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.advance(id); err != nil {
		t.Fatal(err)
	}
	conn, err := client.Dial(testContext(t), c.a.WebSocketURL(), apron.AuthParams{Scheme: "token", Token: m.token})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	member := map[string]string{"room_id": thread, "user_id": conn.UserID()}
	if err := c.carol.Call("room_leave", member, nil); err != nil {
		t.Fatal(err)
	}
	q := queue(left, joined)
	if _, _, err := m.readAgain(testContext(t), conn, q); err != nil {
		t.Fatal(err)
	}
	if err := c.carol.Call("room_join", member, nil); err != nil {
		t.Fatal(err)
	}
	if err := m.applyQueued(testContext(t), q); err != nil {
		t.Fatal(err)
	}
	if more, _, err := m.readAgain(testContext(t), conn, q); more || err != nil {
		t.Fatalf("the thread is not read again whole: %v, %v", more, err)
	}
	find(t, c.dave, first, withText("to be read again"))

	if s, ok := apply(true, true, left); ok {
		t.Fatalf("a thread not shared since the list mirrors: %+v", s)
	}
	// From then on, however long the mirror has wanted a list.
	c.fb.mu.Lock()
	m.look = 1
	c.fb.mu.Unlock()
	if s, ok := apply(false, true, joined); !ok || s.MirrorRoom == first || s.Start != view.LatestLogID {
		t.Fatalf("a thread shared since the list: %+v, %v", s, ok)
	}
	if _, ok := apply(false, false); !ok {
		t.Fatal("a thread that is mirrored since the list was asked for stopped")
	}
	if s, ok := apply(false, true); ok {
		t.Fatalf("a thread that the list lacks mirrors: %+v", s)
	}
	if _, ok := apply(true, true); !ok {
		t.Fatal("a thread that the list has does not mirror")
	}
	// Nor does one that stopped before the mirror had read all of it go back
	// for that: what was said since, while it was not shared, would come too.
	c.fb.mu.Lock()
	m.shares[thread].State, m.shares[thread].Start = shareReading, 1
	c.fb.mu.Unlock()
	if s, ok := apply(true, true, left); ok {
		t.Fatalf("a thread not shared any more mirrors: %+v", s)
	}
	if s, ok := apply(false, true, joined); !ok || s.Start < view.LatestLogID {
		t.Fatalf("a thread that stopped unread and is shared again: %+v, %v", s, ok)
	}
	if _, ok := m.share(room); !ok {
		t.Fatal("the other room stopped")
	}

	// A list with many members is applied in pieces, between which the mirror
	// applies what arrives, such as a member's new name. As a room was connected since it was asked for,
	// whose threads it may lack, the mirror's look stays.
	c.fb.mu.Lock()
	m.shares[room].State, m.look = shareListing, 1
	// Short enough that 500 members take more than one, as members are
	// made fast.
	c.fb.piece = time.Millisecond
	c.fb.mu.Unlock()
	view.RoomID = "a-large-thread"
	for i := range 500 {
		view.Members = append(view.Members, apron.CurrentUser{User: apron.User{UserID: fmt.Sprintf("member%d", i)}})
	}
	q, l := newFrameQueue(), newListing(0)
	l.joined = []apron.RoomView{roomOf(t, c.carol, c.ownerRoom), view}
	parent, _ := m.share(c.ownerRoom)
	// What was on its way as the room was connected makes none of its threads,
	// which may have changed before the place that the room comes up from.
	before := view
	before.LatestLogID = parent.Start - 1
	push(q, "room_update", apron.RoomUpdate{Joined: []apron.RoomView{before}})
	early := newListing(0)
	early.joined = slices.Clone(l.joined)
	for _, list := range []*listing{nil, early} {
		if list != nil {
			q.add(queued{list: list})
		}
		if err := m.applyQueued(testContext(t), q); err != nil {
			t.Fatal(err)
		}
		if _, ok := m.share(view.RoomID); ok {
			t.Fatalf("made its thread: a list: %v", list != nil)
		}
	}
	l.shares[parent.MirrorRoom] = true
	l.users["member499"] = apron.User{UserID: "member499", Name: "Before"}
	q.add(queued{list: l})
	pieces := 0
	for ; pieces == 0 || q.list != nil; pieces++ {
		if pieces == 1 {
			push(q, "user", map[string]any{"new": map[string]string{"user_id": "member499", "name": "After"}})
		}
		if err := m.applyQueued(testContext(t), q); err != nil {
			t.Fatal(err)
		}
	}
	large, _ := m.share(view.RoomID)
	if members := memberIDs(t, c.dave, large.MirrorRoom); pieces < 2 || len(members) < 500 {
		t.Fatalf("%d members in %d pieces", len(members), pieces)
	}
	if u, _ := c.fb.host.User("member499@a.example"); u.Name != "After" {
		t.Fatalf("the member renamed since the list is %q", u.Name)
	}
	if m.look != 1 {
		t.Fatalf("the mirror looks from %v on", m.look)
	}
}

// What a mirror's admin and users do while it signs in to the owner, and
// sends what waited.
func TestSessionRaces(t *testing.T) {
	t.Parallel()
	c := setUpChaos(t)

	// A user who changes their name while the mirror sends the one before to
	// the owner has the new one there, for a later one, and for one they had
	// before; and also when the connection ends before the owner's answer,
	// which leaves open whether it took the name.
	t.Run("rename", func(t *testing.T) {
		erin := c.b.Member("erin")
		rename := func(name string) {
			t.Helper()
			if err := erin.Call("me", map[string]any{"name": name}, nil); err != nil {
				t.Fatal(err)
			}
			c.b.Settle()
		}
		during := func(first func(), second string, lost bool) {
			t.Helper()
			came, release := c.relay.hold(false, `"result"`, `"you"`, "erin@b.example")
			first()
			wait(t, "the owner's answer to the name", came)
			if lost {
				c.relay.cut()
			}
			rename(second)
			release()
			eventually(t, "the name "+second+" on A", func() bool { return c.nameOnA("erin") == second })
		}
		rename("Erin")
		if err := erin.Call("room_join", map[string]string{"room_id": c.mirrorRoom}, nil); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the name Erin on A", func() bool { return c.nameOnA("erin") == "Erin" })
		during(func() { rename("Erin Two") }, "Erin Three", false)
		during(func() { rename("Erin Three") }, "Erin Four", false)
		during(func() { rename("Erin Five") }, "Erin Four", false)
		during(func() { rename("Erin Six") }, "Erin Four", true)
	})

	// A user who makes a thread is a member of it, also when the connection
	// ends before the owner's word that the link joined it, so that the mirror
	// has it from the owner's list.
	t.Run("thread", func(t *testing.T) {
		came, release := c.relay.hold(false, `"joined":[`, `"Bob's"`)
		var made apron.RoomSetResult
		done := make(chan error)
		go func() {
			done <- c.bob.Call("room_set", map[string]any{"parent_room_id": c.mirrorRoom, "title": "Bob's", "private": false}, &made)
		}()
		wait(t, "the link's joining", came)
		c.relay.cut()
		release()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if members := memberIDs(t, c.bob, made.RoomID); !slices.Contains(members, "bob") {
			t.Fatalf("Bob's thread has the members %v", members)
		}
	})

	// A /remote revoke while the mirror signs in to the owner, before it has a
	// connection to close, ends the connection all the same.
	t.Run("revoke", func(t *testing.T) {
		came, release := c.relay.hold(true, `"result"`, `"you"`)
		c.relay.cut()
		wait(t, "the owner's answer to the sign-in", came)
		if _, err := c.dave.Command("general", "/remote revoke "+addressA); err != nil {
			t.Fatal(err)
		}
		release()
		eventually(t, "the mirror forgets its token", func() bool {
			state, _ := c.fb.Mirroring(addressA)
			return state == MirrorRevoked
		})
		eventually(t, "the owner sees the connection end", func() bool {
			return strings.HasSuffix(c.fa.mirrorState(c.fa.peer(addressB)), "not connected")
		})
	})
}

// A mirror lets go of its connection to sleep in one step with the look
// at whether it was idle, so that a webhook call of the owner's either
// keeps it, or finds none and wakes the mirror; and a write that waits for
// the next connection from then on gets it.
func TestSleepLetsGo(t *testing.T) {
	t.Parallel()
	_, f := serve(t, addressB, nil)
	m := newMirror(f, &peer{address: addressA})
	conn := new(client.Conn)
	m.setConn(conn, newFrameQueue())
	idle := func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.active = time.Now().Add(-time.Hour)
	}
	m.mu.Lock()
	m.active = time.Now()
	m.mu.Unlock()
	if m.sleep(time.Minute) || m.conn != conn {
		t.Fatal("a mirror just called slept")
	}
	idle()
	if !m.sleep(time.Minute) || m.conn != nil {
		t.Fatal("an idle mirror did not sleep")
	}
	next := m.connected
	// The session lets go of its connection as it ends, too.
	m.setConn(nil, nil)
	m.setConn(conn, newFrameQueue())
	select {
	case <-next:
	default:
		t.Fatal("a write that waited since the mirror slept missed the next connection")
	}

	// A wake from then on is for the next connection, also when the work
	// beside the one that ends takes it first.
	ended := make(chan struct{})
	m.wakeUp()
	go func() { defer close(ended); m.work(testContext(t), conn, newFrameQueue()) }()
	eventually(t, "the work takes a wake", func() bool { return len(m.wake) == 0 })
	eventually(t, "the mirror sleeps", func() bool { idle(); return m.sleep(time.Minute) })
	m.wakeUp()
	wait(t, "the work ends", ended)
	if len(m.wake) != 1 {
		t.Fatal("the work kept a wake for the next connection")
	}
}

// The owner's verification of a webhook registered anew, which comes
// before the registration's result here, waits for the result, rather
// than being answered for the webhook that the owner removed.
func TestVerificationBeforeResult(t *testing.T) {
	t.Parallel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	selfB := "ws://" + listener.Addr().String() + "/ws"
	w := &world{t: t}
	w.a, w.fa = serve(t, addressA, nil)
	relay := newRelay(t, w.a.URL)
	w.carol = w.a.Member("carol", aprond.RoleAdmin)
	w.ownerRoom, _ = w.carol.CreateRoom("Ops", false)
	f := &Federation{least: 50 * time.Millisecond, within: 5 * time.Second}
	f.Settings.Self, f.Settings.Linger = selfB, time.Hour
	f.Settings.Dial = []string{addressA + "=" + relay.url()}
	w.b, w.fb = aprondtest.Serve(t, aprond.DefaultConfig(), f), f
	// The owner's calls go on to B, with the verifications, and the
	// statuses B answers them with, told to the test.
	target, _ := url.Parse(w.b.URL)
	called, statuses := make(chan struct{}, 100), make(chan int, 100)
	proxy := httputil.NewSingleHostReverseProxy(target)
	verifies := func(r *http.Request) bool { return r.Header.Get("webhook-challenge") != "" }
	proxy.ModifyResponse = func(r *http.Response) error {
		if verifies(r.Request) {
			statuses <- r.StatusCode
		}
		return nil
	}
	server := &http.Server{Handler: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if verifies(r) {
			called <- struct{}{}
		}
		proxy.ServeHTTP(rw, r)
	})}
	go server.Serve(listener)
	t.Cleanup(func() { _ = server.Close() })
	w.dave = w.b.Member("dave", aprond.RoleAdmin)
	account := "link-" + strings.ReplaceAll(listener.Addr().String(), ":", "-")
	verified := func() bool {
		hooks := w.fa.host.Webhooks(account)
		return len(hooks) == 1 && hooks[0].State == "on"
	}
	notices, err := w.carol.Command(w.ownerRoom, "/remote invite "+selfB)
	if err != nil {
		t.Fatal(err)
	}
	invite := regexp.MustCompile("`(https://link\\.apron\\.chat/#[^`]+)`").FindStringSubmatch(notices[0])[1]
	if _, err := w.dave.Command("general", "/remote connect "+invite); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the webhook is on", verified)
	for len(called) > 0 {
		<-called
	}
	for len(statuses) > 0 {
		<-statuses
	}

	// The owner loses the webhook, and the mirror registers another.
	hook := w.fa.host.Webhooks(account)[0]
	if !w.fa.host.RemoveWebhook(account, hook.EndpointID) {
		t.Fatal("no webhook to remove")
	}
	came, release := relay.hold(true, `"result"`, `"endpoint_id"`)
	relay.cut()
	wait(t, "the registration's result", came)
	wait(t, "the owner's verification", called)
	select {
	case status := <-statuses:
		t.Fatalf("the verification got %d before the result came", status)
	case <-time.After(200 * time.Millisecond):
	}
	release()
	if status := <-statuses; status != http.StatusOK {
		t.Fatalf("the verification got %d", status)
	}
	eventually(t, "the new webhook is on", verified)
}
