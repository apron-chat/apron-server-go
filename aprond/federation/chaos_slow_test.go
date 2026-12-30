//go:build slow

package federation

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/time/rate"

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

// TestRandomWrites: Carol posts, edits, moves, and deletes messages, makes
// and renames threads, and takes the link out of some and into them again, at
// random, while Dave connects rooms, A puts off or fails at some of the
// mirror's lists and history, and leaves the members out of its lists in every
// other run, and B's connection ends, and B restarts, now and then. In the end
// each room and thread shared has the messages A's has, from its start on, in
// A's order, and its title, and no other mirrors.
func TestRandomWrites(t *testing.T) {
	for range 5 {
		seed := rand.Uint64()
		t.Run(fmt.Sprint(seed), func(t *testing.T) { randomWrites(t, seed) })
	}
}

func randomWrites(t *testing.T, seed uint64) {
	c := setUpChaos(t)
	refusing := rand.New(rand.NewPCG(seed, 3))
	owner := &refusals{brief: seed%2 == 0}
	c.dial = owner.proxy(t, c.relay.url())
	c.restartMirror(nil)
	c.mirror().pace.SetLimit(rate.Inf)
	owner.set(func(method string, params jsontext.Value) *apron.Error {
		k := refusing.IntN(20)
		switch {
		case k < 4 && (method == "room_list" || method == "history"):
			return apron.RetryAfter("Slow down", time.Second)
		case k < 8 && method == "room_list" && strings.Contains(string(params), `"members"`):
			return apron.ErrInternalError
		}
		return nil
	})
	unshared, err := c.carol.CreateRoom("Not shared", false)
	if err != nil {
		t.Fatal(err)
	}
	rooms := []string{c.ownerRoom}
	var threads []string
	for i := range 3 {
		room, err := c.carol.CreateRoom(fmt.Sprintf("Room %d", i), false)
		if err != nil {
			t.Fatal(err)
		}
		threads = append(threads, c.thread(room, "Early"))
		rooms = append(rooms, room)
	}
	left := make(map[string]bool)
	moved := make(map[apron.LogID]bool)

	type message struct {
		id   apron.LogID
		room string
		text string
	}
	carol := dialAs(t, c.a, c.carol)
	call := func(method string, params map[string]any, into any) {
		raw, err := carol.Call(testContext(t), method, params)
		if err == nil && into != nil {
			err = json.Unmarshal(raw, into)
		}
		if err != nil {
			t.Errorf("%s: %v", method, err)
		}
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	end := sync.OnceFunc(func() { close(stop); wg.Wait() })
	defer end()
	wg.Go(func() {
		rng := rand.New(rand.NewPCG(seed, 1))
		var written []message
		save := func(m message, more map[string]any) (saved apron.MessageResult) {
			params := map[string]any{"room_id": m.room, "body": map[string]string{"text": m.text}}
			for key, value := range more {
				params[key] = value
			}
			call("message", params, &saved)
			return saved
		}
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(time.Duration(rng.IntN(20)) * time.Millisecond):
			}
			all := slices.Concat(rooms, threads, []string{unshared})
			room := all[rng.IntN(len(all))]
			var m *message
			if len(written) > 0 {
				m = &written[rng.IntN(len(written))]
			}
			switch k := rng.IntN(22); {
			case k < 9 || m == nil:
				posted := message{room: room, text: fmt.Sprintf("m%d", i)}
				posted.id = save(posted, nil).MessageID
				written = append(written, posted)
			case k < 12:
				m.text += "e"
				save(*m, map[string]any{"message_id": m.id})
			case k < 15:
				m.room, moved[m.id] = room, true
				save(*m, map[string]any{"message_id": m.id})
			case k < 16:
				call("message", map[string]any{"room_id": m.room, "message_id": m.id, "deleted": true}, nil)
				*m = written[len(written)-1]
				written = written[:len(written)-1]
			case k < 18:
				var made apron.RoomSetResult
				call("room_set", map[string]any{"parent_room_id": rooms[rng.IntN(len(rooms))], "title": fmt.Sprintf("Thread %d", i), "private": false}, &made)
				threads = append(threads, made.RoomID)
			case len(threads) == 0:
			case k < 20:
				call("room_set", map[string]any{"room_id": threads[rng.IntN(len(threads))], "title": fmt.Sprintf("Title %d", i)}, nil)
			default:
				thread := threads[rng.IntN(len(threads))]
				method := "room_leave"
				if left[thread] {
					method = "room_join"
				}
				// It is in the threads of the rooms connected by now alone.
				if _, err := carol.Call(testContext(t), method, map[string]any{"room_id": thread, "user_id": "link-b.example"}); err == nil {
					left[thread] = !left[thread]
				}
			}
		}
	})

	rng := rand.New(rand.NewPCG(seed, 2))
	pause := func(most int) { time.Sleep(time.Duration(rng.IntN(most)) * time.Millisecond) }
	for i, room := range rooms[1:] {
		pause(300)
		dave := dialAs(t, c.b, c.dave)
		command := apron.CommandParams{RoomID: "general", Body: apron.Body{Text: "/remote connect " + c.inviteTo(room)}}
		done := make(chan struct{})
		go func() {
			defer close(done)
			// Again when its own connection to A was the one that ended.
			eventually(t, "/remote connect", func() bool {
				_, err := dave.Command(testContext(t), command)
				return err == nil || strings.Contains(err.Error(), "already") || dave.Err() != nil
			})
		}()
		for range rng.IntN(4) {
			pause(100)
			c.relay.cut()
		}
		if err := postRetrying(t, dialAs(t, c.b, c.bob), c.mirrorRoom, fmt.Sprintf("bob %d", i)); err != nil {
			t.Error(err)
		}
		if rng.IntN(3) == 0 {
			eventually(t, "the share", func() bool { _, ok := c.mirror().share(room); return ok })
			c.restartMirror(nil)
			c.mirror().pace.SetLimit(rate.Inf)
		} else {
			<-done
		}
	}
	pause(500)
	end()
	owner.set(nil)

	last := make(map[string]apron.LogID)
	for _, room := range rooms {
		if last[room], err = c.carol.Post(room, "last"); err != nil {
			t.Fatal(err)
		}
	}
	m := c.mirror()
	eventually(t, "B catches up", func() bool {
		for _, s := range m.sharesList() {
			if s.State == shareListing || s.State == shareReading {
				return false
			}
		}
		m.f.mu.Lock()
		defer m.f.mu.Unlock()
		return m.look == 0 && m.cursor >= last[rooms[len(rooms)-1]]
	})
	for _, room := range slices.Concat(rooms, threads) {
		shared := hasMember(t, c.carol, room, "link-b.example")
		s, mirrored := m.share(room)
		if mirrored != shared {
			t.Errorf("room %s is shared: %v, and mirrored: %v", room, shared, mirrored)
		}
		if !mirrored {
			continue
		}
		if want, got := roomOf(t, c.carol, room).Title, roomOf(t, c.dave, s.MirrorRoom).Title; s.Parent != "" && got != want {
			t.Errorf("thread %s has the title %q, want %q", room, got, want)
		}
		// What the mirror copied to a thread that stopped, as the owner stopped
		// sharing it for a while, is there.
		before := make(map[apron.LogID]bool)
		for _, old := range m.sharesList() {
			if old.OwnerRoom != room || !old.stopped() {
				continue
			}
			for _, m := range messages(t, c.dave, old.MirrorRoom) {
				before[remoteOf(m.Ext).At] = m.RoomID == old.MirrorRoom && !m.Deleted
			}
		}
		start := s.Start
		if _, ever := left[room]; s.Parent != "" && !ever {
			// Shared since it was made, it comes up with its room.
			parent, _ := m.share(s.Parent)
			start = parent.Start
		}
		var want, got []string
		var order []apron.LogID
		for _, m := range messages(t, c.carol, room) {
			if m.RoomID == room && !m.Deleted && m.Body.Text != "" && m.MessageID > start && !before[m.MessageID] {
				want = append(want, m.MessageID.String()+" "+m.Body.Text)
			}
		}
		for _, m := range messages(t, c.dave, s.MirrorRoom) {
			if at := remoteOf(m.Ext).At; m.RoomID == s.MirrorRoom && !m.Deleted && at > start {
				got = append(got, at.String()+" "+m.Body.Text)
				if !moved[at] {
					order = append(order, at)
				}
			}
		}
		if !slices.IsSorted(order) {
			t.Errorf("room %s is out of order: %v", room, order)
		}
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(want, got) {
			t.Errorf("room %s (%+v) has\n%q\nwant\n%q", room, s, got, want)
		}
	}
	eventually(t, "the joins that wait", func() bool { return len(c.fb.host.Store().Keys(m.prefix(kindPending))) == 0 })
}
