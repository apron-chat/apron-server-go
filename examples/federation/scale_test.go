package main

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
	"github.com/apron-chat/apron-server-go/store"
)

// Scale measurements of the federation prototype: what a mirror keeps
// for each message relayed (its store keys, which go with the copies that
// history retention discards), what the owner pays for S mirrors of one room, and what
// catching up costs after an outage. Every server runs in this process,
// over loopback WebSockets, so times are of the whole system, not one
// server, and CPU is the process's. They are slow, and run only with
// FED_SCALE=1:
//
//	FED_SCALE=1 go test ./examples/federation -run 'TestScale' -v

func scaleOnly(t *testing.T) {
	if os.Getenv("FED_SCALE") == "" {
		t.Skip("set FED_SCALE=1")
	}
}

func cpuNow() time.Duration {
	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// countingMemory counts what a server writes to its store.
type countingMemory struct {
	*store.Memory
	batches, entries, bytes atomic.Int64
}

func (c *countingMemory) Apply(batch []store.Entry) error {
	c.batches.Add(1)
	c.entries.Add(int64(len(batch)))
	for _, e := range batch {
		c.bytes.Add(int64(len(e.Kind) + len(e.ID) + len(e.Value)))
	}
	return c.Memory.Apply(batch)
}

func (c *countingMemory) reset() { c.batches.Store(0); c.entries.Store(0); c.bytes.Store(0) }

// keyCensus groups the federation extension's keys in a store by their
// kind: the word after the mirror's or owner's address.
func keyCensus(t *testing.T, m *store.Memory) (counts, bytes map[string]int) {
	t.Helper()
	counts, bytes = map[string]int{}, map[string]int{}
	_ = m.Load(func(e store.Entry) error {
		kind := e.Kind
		if kind == "ext/federation" {
			key := e.ID
			switch {
			case strings.HasPrefix(key, "apron:follow/"):
				kind = "followby-place"
			case strings.HasPrefix(key, "apron:"):
				kind = key
			case strings.HasPrefix(key, mirrorPrefix):
				fields := strings.Fields(strings.TrimPrefix(key, mirrorPrefix))
				kind = "mirror " + fields[1]
			case strings.HasPrefix(key, ownerPrefix):
				fields := strings.Fields(strings.TrimPrefix(key, ownerPrefix))
				kind = "owner " + fields[0]
				if !strings.Contains(fields[0], "token") && !strings.Contains(fields[0], "acted") {
					kind = "owner rooms"
				}
			}
		}
		counts[kind]++
		bytes[kind] += len(e.ID) + len(e.Value)
		return nil
	})
	return counts, bytes
}

func logCensus(t *testing.T, what string, m *store.Memory) map[string]int {
	counts, bytes := keyCensus(t, m)
	var kinds []string
	for k := range counts {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, k := range kinds {
		t.Logf("%s store: %-22s %6d entries %8d bytes", what, k, counts[k], bytes[k])
	}
	return counts
}

// scaleWorld is an owner A and one mirror B of one room, B's store
// counted, B configured by configure.
func scaleWorld(t *testing.T, configure func(*aprond.Config)) (*chaos, *countingMemory) {
	c := &chaos{world: &world{t: t, memory: store.NewMemory()}, ownerMemory: store.NewMemory()}
	w := c.world
	w.a, w.owner = serveOwnerStore(t, c.ownerMemory, nil)
	c.relay = newRelay(t, strings.TrimPrefix(w.a.URL, "http://"))
	w.carol = w.a.Member("carol", aprond.RoleAdmin)
	var err error
	if w.ownerRoom, err = w.carol.CreateRoom("Ops", false); err != nil {
		t.Fatal(err)
	}
	w.invite = inviteFor(t, w.carol, w.ownerRoom, mirrorAddress)
	counting := &countingMemory{Memory: w.memory}
	f := &Federation{least: 50 * time.Millisecond}
	f.Settings.Self = mirrorAddress
	f.Settings.Dial = []string{ownerAddress + "=" + c.relay.url()}
	config := aprond.DefaultConfig()
	config.Store = counting
	config.Delegation = []string{"federation"}
	if configure != nil {
		configure(&config)
	}
	w.b, w.mirror = aprondtest.Serve(t, config, f), f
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
	return c, counting
}

// TestScaleMirrorState relays M of Carol's messages to B, a fifth of them
// edited, some deleted, some reacted to, and Bob's messages and reactions
// to A; then counts each side's store keys by kind, and B's writes for
// each record it applied; then runs B's history retention down to 50
// records, and counts again: the per-message keys go with the messages.
func TestScaleMirrorState(t *testing.T) {
	scaleOnly(t)
	for _, m := range []int{200, 800} {
		t.Run(fmt.Sprintf("M=%d", m), func(t *testing.T) {
			c, counting := scaleWorld(t, func(config *aprond.Config) { config.HistoryRecords = 50 })
			// Three users of A's, each under the 120 changes a user may make
			// at once.
			carols := []*aprondtest.Client{c.carol, c.a.Member("carol2"), c.a.Member("carol3")}
			for _, u := range carols[1:] {
				if err := u.Call("room_join", map[string]string{"room_id": c.ownerRoom}, nil); err != nil {
					t.Fatal(err)
				}
			}
			c.b.Settle()
			counting.reset()
			start, cpu := time.Now(), cpuNow()
			var ids []apron.LogID
			for i := range m {
				id, err := carols[i%3].Post(c.ownerRoom, fmt.Sprintf("carol %d", i))
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, id)
			}
			changes := 0
			for i := 0; i < m && changes < 100; i += 5 {
				u := carols[i%3]
				if err := u.Edit(c.ownerRoom, ids[i], fmt.Sprintf("carol %d, edited", i)); err != nil {
					t.Fatal(err)
				}
				if err := carols[(i+1)%3].Call("reactions", map[string]any{"message_id": ids[i+1], "emojis": []string{"👍"}}, nil); err != nil {
					t.Fatal(err)
				}
				changes++
			}
			for i := 2; i < m && i < 200; i += 10 {
				if err := carols[i%3].Delete(c.ownerRoom, ids[i]); err != nil {
					t.Fatal(err)
				}
			}
			bobs := 0
			var bobIDs []apron.LogID
			for i := range m / 4 {
				id, err := c.bob.Post(c.mirrorRoom, fmt.Sprintf("bob %d", i))
				if err != nil {
					t.Fatal(err)
				}
				bobIDs = append(bobIDs, id)
				bobs++
			}
			// Bob edits some of his, and reacts to some of Carol's copies.
			copies := messages(t, c.bob, c.mirrorRoom)
			bobChanges := 0
			for i := 0; i < len(bobIDs) && bobChanges < 50; i += 2 {
				if err := c.bob.Edit(c.mirrorRoom, bobIDs[i], fmt.Sprintf("bob %d, edited", i)); err != nil {
					t.Fatal(err)
				}
				bobChanges++
			}
			reacted := 0
			for _, msg := range copies {
				if reacted == 50 || !strings.HasPrefix(msg.Body.Text, "carol") || msg.Deleted {
					continue
				}
				if err := c.bob.Call("reactions", map[string]any{"message_id": msg.MessageID, "emojis": []string{"🎉"}}, nil); err != nil {
					t.Fatal(err)
				}
				reacted++
			}
			c.caughtUp(c.carol, c.ownerRoom)
			eventually(t, "A has Bob's messages", func() bool {
				n := 0
				for _, msg := range messages(t, c.carol, c.ownerRoom) {
					if strings.HasPrefix(msg.Body.Text, "bob ") {
						n++
					}
				}
				return n == bobs
			})
			eventually(t, "A has Bob's edits", func() bool {
				n := 0
				for _, msg := range messages(t, c.carol, c.ownerRoom) {
					if strings.HasPrefix(msg.Body.Text, "bob ") && strings.HasSuffix(msg.Body.Text, "edited") {
						n++
					}
				}
				return n == bobChanges
			})
			c.a.Settle()
			c.b.Settle()
			records := m + changes*2 + 20 + bobs + bobChanges + reacted
			t.Logf("relay: %d records in %v (%.0f µs/record, %.0f µs CPU/record, all servers)", records, time.Since(start),
				float64(time.Since(start).Microseconds())/float64(records), float64(cpuNow().Microseconds()-cpu.Microseconds())/float64(records))
			t.Logf("B's store writes: %.2f batches, %.2f entries, %.0f bytes per record of A's (or Bob's)",
				float64(counting.batches.Load())/float64(records), float64(counting.entries.Load())/float64(records), float64(counting.bytes.Load())/float64(records))
			before := logCensus(t, "B", c.memory)
			logCensus(t, "A", c.ownerMemory)
			c.b.RetainHistory()
			c.b.Settle()
			if err := c.b.Sync(t.Context()); err != nil {
				t.Fatal(err)
			}
			after := logCensus(t, "B after retention to 50 records", c.memory)
			t.Logf("B, retention to 50 records: messages %d -> %d; seen keys %d -> %d; reactions keys %d -> %d; sent keys %d -> %d",
				before["message"], after["message"], before["mirror seen"], after["mirror seen"], before["mirror reactions"], after["mirror reactions"], before["mirror sent"], after["mirror sent"])
		})
	}
}

// fanWorld is an owner A sharing one room with S mirrors, each a server
// of its own, with a user in its mirror room.
type fanWorld struct {
	a       *aprondtest.Server
	carol   *aprondtest.Client
	room    string
	mirrors []*aprondtest.Server
	users   []*aprondtest.Client
	rooms   []string
}

func newFanWorld(t *testing.T, s int) *fanWorld {
	var addresses []string
	for i := range s {
		addresses = append(addresses, fmt.Sprintf("wss://m%d.example/ws", i))
	}
	fw := &fanWorld{}
	fw.a, _ = serveServer(t, store.NewMemory(), ownerAddress, addresses)
	fw.carol = fw.a.Member("carol", aprond.RoleAdmin)
	var err error
	if fw.room, err = fw.carol.CreateRoom("Ops", false); err != nil {
		t.Fatal(err)
	}
	for i, address := range addresses {
		invite := inviteFor(t, fw.carol, fw.room, address)
		m, f := serveServer(t, store.NewMemory(), address, nil, ownerAddress+"="+fw.a.WebSocketURL())
		admin := m.Member("admin", aprond.RoleAdmin)
		room, err := admin.CreateRoom(fmt.Sprintf("Ops at m%d", i), false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := admin.Command(room, "/federation connect `"+invite+"`"); err != nil {
			t.Fatal(err)
		}
		u := m.Member("user")
		if err := u.Call("room_join", map[string]string{"room_id": room}, nil); err != nil {
			t.Fatal(err)
		}
		mirrorConnected(t, f, ownerAddress)
		fw.mirrors, fw.users, fw.rooms = append(fw.mirrors, m), append(fw.users, u), append(fw.rooms, room)
	}
	return fw
}

// TestScaleFanout: S mirrors of one room. Carol posts N messages on A, and
// each mirror's user waits for the last; then the first mirror's user
// posts N, and A and the other mirrors wait for the last. Reports the
// time and the CPU (of every server here) per message, and Carol's own
// latency for a post on A.
func TestScaleFanout(t *testing.T) {
	scaleOnly(t)
	const n = 300
	for _, s := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprintf("S=%d", s), func(t *testing.T) {
			fw := newFanWorld(t, s)
			start, cpu := time.Now(), cpuNow()
			var posting time.Duration
			for i := range n {
				t0 := time.Now()
				if _, err := fw.carol.Post(fw.room, fmt.Sprintf("carol %d", i)); err != nil {
					t.Fatal(err)
				}
				posting += time.Since(t0)
			}
			last := fmt.Sprintf("carol %d", n-1)
			for _, u := range fw.users {
				u.Message(func(m apron.Message) bool { return m.Body.Text == last })
			}
			for _, m := range fw.mirrors {
				m.Settle()
			}
			elapsed, used := time.Since(start), cpuNow()-cpu
			t.Logf("S=%d A->mirrors: %.0f µs/message wall, %.0f µs CPU/message (all servers), %.0f µs CPU/message/mirror; Carol's post on A %.0f µs",
				s, float64(elapsed.Microseconds())/n, float64(used.Microseconds())/n, float64(used.Microseconds())/n/float64(s), float64(posting.Microseconds())/n)

			start, cpu = time.Now(), cpuNow()
			for i := range n {
				if _, err := fw.users[0].Post(fw.rooms[0], fmt.Sprintf("m0 %d", i)); err != nil {
					t.Fatal(err)
				}
			}
			last = fmt.Sprintf("m0 %d", n-1)
			fw.carol.Message(func(m apron.Message) bool { return m.Body.Text == last })
			for _, u := range fw.users[1:] {
				u.Message(func(m apron.Message) bool { return m.Body.Text == last })
			}
			elapsed, used = time.Since(start), cpuNow()-cpu
			t.Logf("S=%d mirror0->A->others: %.0f µs/message wall, %.0f µs CPU/message (all servers)",
				s, float64(elapsed.Microseconds())/n, float64(used.Microseconds())/n)
		})
	}
}

// TestScaleCatchUp: B is away while A's users write K messages over R
// shared rooms, and U in a room A does not share; once B is back, the
// time until its cursor is at A's latest record, and B's store writes,
// per shared record.
func TestScaleCatchUp(t *testing.T) {
	scaleOnly(t)
	for _, shape := range []struct{ k, r, u int }{{300, 1, 0}, {1200, 1, 0}, {1200, 4, 0}, {1200, 1, 3000}} {
		t.Run(fmt.Sprintf("K=%d/R=%d/U=%d", shape.k, shape.r, shape.u), func(t *testing.T) {
			c, counting := scaleWorld(t, nil)
			owners, mirrors := []string{c.ownerRoom}, []string{c.mirrorRoom}
			for i := 1; i < shape.r; i++ {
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
				owners, mirrors = append(owners, room), append(mirrors, mirrorRoom)
			}
			unshared, err := c.carol.CreateRoom("Not shared", false)
			if err != nil {
				t.Fatal(err)
			}
			c.caughtUp(c.carol, c.ownerRoom)
			c.b.Settle()
			c.relay.set(func(r *relay) { r.down = true })
			c.relay.cut()
			c.disconnected()
			for i := range shape.k {
				if _, err := c.carol.Post(owners[i%shape.r], fmt.Sprintf("carol %d", i)); err != nil {
					t.Fatal(err)
				}
			}
			for i := range shape.u {
				if _, err := c.carol.Post(unshared, fmt.Sprintf("elsewhere %d", i)); err != nil {
					t.Fatal(err)
				}
			}
			latest := c.ownerLatest(c.carol, owners[(shape.k-1)%shape.r])
			counting.reset()
			start, cpu := time.Now(), cpuNow()
			c.relay.set(func(r *relay) { r.down = false })
			deadline := time.Now().Add(5 * time.Minute)
			for c.mirrorOf().position() < latest {
				if time.Now().After(deadline) {
					t.Fatalf("B is at %s of %s", c.mirrorOf().position(), latest)
				}
				time.Sleep(5 * time.Millisecond)
			}
			elapsed, used := time.Since(start), cpuNow()-cpu
			t.Logf("catch-up of %d records over %d rooms (%d elsewhere on A): %v, %.0f µs/record wall, %.0f µs CPU/record; B's writes %.2f batches, %.2f entries, %.0f bytes per record",
				shape.k, shape.r, shape.u, elapsed, float64(elapsed.Microseconds())/float64(shape.k), float64(used.Microseconds())/float64(shape.k),
				float64(counting.batches.Load())/float64(shape.k), float64(counting.entries.Load())/float64(shape.k), float64(counting.bytes.Load())/float64(shape.k))
		})
	}
}
