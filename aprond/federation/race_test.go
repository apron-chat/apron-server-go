package federation

import (
	"context"
	"encoding/json/v2"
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
		if !s.Stopped {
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

// connectHeld runs Dave's /remote connect of A's room, and, while the
// owner's result that holds each of texts is on its way to it, meanwhile.
func (c *chaos) connectHeld(ownerRoom string, meanwhile func(), texts ...string) {
	c.t.Helper()
	invite := c.inviteTo(ownerRoom)
	c.caughtUp(c.carol, ownerRoom)
	came, release := c.relay.hold(true, append(texts, `"result"`)...)
	connected := make(chan struct{})
	var err error
	go func() {
		defer close(connected)
		_, err = c.dave.Command("general", "/remote connect "+invite)
	}()
	wait(c.t, "the owner's result", came)
	meanwhile()
	release()
	wait(c.t, "/remote connect", connected)
	if err != nil {
		c.t.Fatal(err)
	}
}

// Races that need no hold on what the owner sends share one mirror. Those
// that do, below, mostly have their own: a mirror waits longer each time
// that it connects again, which would add up on a shared one.
func TestMirrorRaces(t *testing.T) {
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

	// A join that a session's flush has not sent as the session ends goes on
	// the next one, though that one's flush starts before the last has ended.
	t.Run("flush", func(t *testing.T) {
		w.b.Member("fay")
		flushing := func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.flushing
		}
		eventually(t, "Bob's join is sent", func() bool {
			return w.nameOnA("bob") != "" && len(w.fb.host.Store().Keys(m.key("pending", ""))) == 0 && !flushing()
		})
		conn, err := m.connection(testContext(t))
		if err != nil {
			t.Fatal(err)
		}
		unblock := sync.OnceFunc(m.profileMu.Unlock)
		m.profileMu.Lock()
		t.Cleanup(unblock)
		if err := m.queueMembership(pending{User: "fay", Room: w.ownerRoom, Joined: true, LogID: w.fb.host.LastLogID()}); err != nil {
			t.Fatal(err)
		}
		last, end := context.WithCancel(testContext(t))
		go m.flush(last, conn)
		eventually(t, "the last session's flush", flushing)
		end()
		m.flush(testContext(t), conn)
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
		eventually(t, "the records read again", func() bool {
			m.f.mu.Lock()
			defer m.f.mu.Unlock()
			return len(m.rewinds) == 0
		})
		if after := roomOf(t, w.dave, w.mirrorRoom).LatestLogID; after != before {
			t.Fatalf("the first room's log went from %s to %s", before, after)
		}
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
			record := apron.Room{RoomID: fmt.Sprintf("owner-thread-%d", i), ParentRoomID: w.ownerRoom, Title: "At once"}
			_, err := m.makeThread(testContext(t), record, &parent, 0, nil, nil)
			close(made)
			wg.Wait()
			if err != nil {
				t.Fatal(err)
			}
			if bound, mirrored := w.boundRooms(); !slices.Equal(bound, mirrored) {
				t.Fatalf("round %d: the link is bound with %v, and %v mirror", i, bound, mirrored)
			}
		}
	})

	// A room that stops while a thread of it is made stops the thread too,
	// whether it stops before the mirror thread is made or as it is.
	t.Run("stop", func(t *testing.T) {
		room, _ := w.carol.CreateRoom("Another", false)
		w.share(room)
		parent, _ := m.share(room)
		m.stop(testContext(t), room, "This room stops.")
		record := apron.Room{RoomID: "owner-thread", ParentRoomID: room, Title: "Late"}
		if _, err := m.makeThread(testContext(t), record, &parent, 0, nil, nil); err != nil {
			t.Fatal(err)
		}
		if s, ok := m.share(record.RoomID); ok {
			t.Fatalf("a thread of a room that stopped mirrors: %+v", s)
		}

		// Threads made in a loop as the room stops.
		for i := range 20 {
			room, _ := w.carol.CreateRoom("Another", false)
			w.share(room)
			parent, _ := m.share(room)
			var wg sync.WaitGroup
			wg.Go(func() {
				for j := range 20 {
					record := apron.Room{RoomID: fmt.Sprintf("late-%d-%d", i, j), ParentRoomID: room, Title: "Late"}
					if _, err := m.makeThread(testContext(t), record, &parent, 0, nil, nil); err != nil {
						t.Error(err)
					}
				}
			})
			m.stop(testContext(t), room, "This room stops.")
			wg.Wait()
			for _, s := range m.sharesList() {
				if s.Parent == room && !s.Stopped {
					t.Fatalf("round %d: a thread of a room that stopped mirrors: %+v", i, s)
				}
			}
		}
	})
}

// What the owner logs in a room's thread while /remote connect lists the
// threads, which the mirror's connection has before the thread has its
// mirror thread, reaches it: a message, and a member's leave, over the
// listing's older members.
func TestThreadWritesDuringConnect(t *testing.T) {
	c := setUpChaos(t)
	room, _ := c.carol.CreateRoom("Second", false)
	thread := c.thread(room, "Early")
	hank := c.a.Member("hank")
	for _, id := range []string{room, thread} {
		if err := hank.Call("room_join", map[string]string{"room_id": id}, nil); err != nil {
			t.Fatal(err)
		}
	}
	var during apron.LogID
	c.connectHeld(room, func() {
		var err error
		if during, err = c.carol.Post(thread, "during the connect"); err != nil {
			t.Fatal(err)
		}
		if err := hank.Call("room_leave", map[string]string{"room_id": thread}, nil); err != nil {
			t.Fatal(err)
		}
		c.caughtUp(c.carol, thread)
	}, `"Early"`, `"members"`)
	mirrorThread := c.mirrorThread(thread)
	copied := find(t, c.dave, mirrorThread, withText("during the connect"))
	if remoteOf(copied.Ext).MessageID != during.String() {
		t.Fatalf("the copy: %+v", copied)
	}
	eventually(t, "Hank's leave", func() bool {
		return !slices.Contains(memberIDs(t, c.dave, mirrorThread), "hank@a.example")
	})
}

// A thread that the owner's records had mirrored before /remote connect
// got to it, such as one renamed meanwhile, gets the mirror threads of its
// own threads all the same.
func TestThreadMadeDuringConnect(t *testing.T) {
	c := setUpChaos(t)
	room, _ := c.carol.CreateRoom("Second", false)
	thread := c.thread(room, "Early")
	below := c.thread(thread, "Below")
	c.connectHeld(room, func() {
		if err := c.carol.Call("room_set", map[string]any{"room_id": thread, "title": "Early (renamed)"}, nil); err != nil {
			t.Fatal(err)
		}
		c.mirrorThread(thread)
	}, `"Early"`, `"members"`)
	c.mirrorThread(below)
}

// A record that the mirror passed over just before /remote connect kept
// the share of its room, and has not moved its place past yet, is read
// again: the mirror's place alone does not say what it has seen.
func TestRecordAppliedDuringConnect(t *testing.T) {
	c := setUpChaos(t)
	m := c.mirror()
	room, _ := c.carol.CreateRoom("Second", false)
	link := c.linkConn()
	unblock := sync.OnceFunc(m.threadMu.Unlock)
	var page apron.HistoryResult
	c.connectHeld(room, func() {
		// The mirror's goroutine waits to make a thread of the first room,
		// and the test applies the page that follows in its place.
		m.threadMu.Lock()
		t.Cleanup(unblock)
		held := roomOf(t, c.carol, c.thread(c.ownerRoom, "Held")).LogID
		eventually(t, "the mirror applies the thread", func() bool {
			// From a history page, or live.
			m.f.mu.Lock()
			reached := m.reached
			m.f.mu.Unlock()
			if reached >= held {
				return true
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			m.queue.mu.Lock()
			defer m.queue.mu.Unlock()
			return m.applied+uint64(len(m.queue.frames)) < m.queue.pushed
		})
		after := m.position() + 1
		if _, err := c.carol.Post(room, "during the connect"); err != nil {
			t.Fatal(err)
		}
		raw, err := link.Call(testContext(t), "history", apron.HistoryParams{After: apron.At(after)})
		if err != nil || json.Unmarshal(raw, &page) != nil || len(page.Messages) != 1 {
			t.Fatalf("the page: %s, %v", raw, err)
		}
		page.Rooms, page.Memberships = nil, nil
		if err := m.applyPage(testContext(t), page, false); err != nil {
			t.Fatal(err)
		}
	}, `"Second"`, `"members"`)
	if err := m.advance(page.LastLogID); err != nil {
		t.Fatal(err)
	}
	unblock()
	m.wakeUp()
	second, _ := m.share(room)
	find(t, c.dave, second.MirrorRoom, withText("during the connect"))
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
	c := setUpChaos(t)
	room, _ := c.carol.CreateRoom("Second", false)
	came, release := c.relay.hold(true, `"result"`, `"joined"`)
	c.relay.cut()
	wait(t, "the owner's list", came)
	if _, err := c.dave.Command("general", "/remote connect "+c.inviteTo(room)); err != nil {
		t.Fatal(err)
	}
	release()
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
}

// What a mirror's admin and users do while it signs in to the owner, and
// sends what waited.
func TestSessionRaces(t *testing.T) {
	c := setUpChaos(t)

	// A user who changes their name while the mirror sends the one before to
	// the owner has the new one there, for the first name it sends, for a
	// later one, and for one they had before; and also when the connection
	// ends before the owner's answer, which leaves open whether it took the
	// name.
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
		during(func() {
			if err := erin.Call("room_join", map[string]string{"room_id": c.mirrorRoom}, nil); err != nil {
				t.Fatal(err)
			}
		}, "Erin Two", false)
		during(func() { rename("Erin Three") }, "Erin Four", false)
		during(func() { rename("Erin Five") }, "Erin Four", false)
		during(func() { rename("Erin Six") }, "Erin Four", true)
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
			return state == MirrorRefused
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
	m := newMirror(&Federation{}, &peer{address: addressA})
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
}

// The owner's verification of a webhook registered anew, which comes
// before the registration's result here, waits for the result, rather
// than being answered for the webhook that the owner removed.
func TestVerificationBeforeResult(t *testing.T) {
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
