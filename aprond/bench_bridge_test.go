// Benchmarks of what bridging costs as it grows: R bridged rooms per link,
// L links per server, and M messages (see bench_test.go for the harness).
// They measure the server's side of a bridge: a link's posts (the index,
// ext.remote), Link.Outbound as FollowBy's partition, FollowBy's places,
// room records with ext.remote.links, and what each link, room, remote
// user, and index entry keeps, in memory and in the store.
//
//	go test ./aprond -run '^$' -bench 'Bridge' -benchmem
//
// The memory and restore benchmarks report their own metrics (B/link,
// B/room, B/user, B/entry, ...) and are meant for -benchtime=1x.
package aprond

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"runtime/pprof"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond/internal/users"
	"github.com/apron-chat/apron-server-go/store"
)

// bridgeExt is a bridge extension that binds its links at run time and,
// if follow, follows the log with FollowBy partitioned by each link's
// Outbound, as aprond/bridge's examples do, prefixed by the link's
// address.
type bridgeExt struct {
	host   *Host
	bot    *Bot
	follow bool
	// record makes the handler record each message it is handed as sent
	// (Link.Record), as bridge.Outbox.Post does.
	record bool
	// stall, if set, is a partition whose handler waits for release;
	// stallAll makes every partition's wait.
	stall    atomic.Pointer[string]
	stallAll atomic.Bool
	release  chan struct{}
	// retry makes a stalled partition hand its event back to be handed
	// again later (RetryEventAfter), rather than wait in fn.
	retry bool

	// delegation lets the extension's links act as people who grant them.
	delegation bool

	links   atomic.Pointer[[]*Link]
	byAddr  sync.Map
	handled atomic.Int64
	calls   atomic.Int64
}

func (*bridgeExt) Name() string { return "bridge" }

func (x *bridgeExt) Init(r *Registrar) error {
	x.host = r.Host
	x.release = make(chan struct{})
	bot, err := r.Bot("bridgebot", BotOptions{Name: "Bridge bot"})
	if err != nil {
		return err
	}
	x.bot = bot
	if x.follow {
		r.FollowBy(x.partition, x.handle)
	}
	return nil
}

func (x *bridgeExt) partition(e Event) []string {
	x.calls.Add(1)
	links := x.links.Load()
	if links == nil {
		return nil
	}
	var names []string
	for _, l := range *links {
		for _, room := range l.Outbound(e) {
			names = append(names, l.Address()+" "+room)
		}
	}
	return names
}

func (x *bridgeExt) handle(ctx context.Context, partition string, e Event) error {
	if stall := x.stall.Load(); x.stallAll.Load() || stall != nil && *stall == partition {
		if x.retry {
			select {
			case <-x.release:
			default:
				return RetryEventAfter(10*time.Millisecond, errors.New("stalled"))
			}
		}
		select {
		case <-x.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if x.record && e.Kind == EventMessage {
		address, room := splitPartition(partition)
		l, _ := x.byAddr.Load(address)
		if m, ok := DecodeMessage(e); ok && m.PrevLogID == 0 && !m.Deleted {
			if err := l.(*Link).Record(ctx, m.MessageID, RemoteMessage{Room: room, Message: "out-" + m.MessageID.String()}); err != nil {
				return SkipEvent(err)
			}
		}
	}
	x.handled.Add(1)
	return nil
}

func splitPartition(p string) (string, string) {
	for i := range len(p) {
		if p[i] == ' ' {
			return p[:i], p[i+1:]
		}
	}
	return p, ""
}

// bridgeWorld is a server with the bridge extension, an admin guest who
// made the rooms, and L links of R rooms each (disjoint), every one
// bridged both ways.
type bridgeWorld struct {
	b     *testing.B
	bs    *benchServer
	x     *bridgeExt
	st    *countingStore
	admin *benchClient
	links []*Link
	// rooms[l] are link l's rooms here; remote rooms are "#<i>".
	rooms [][]string
}

func linkAddress(l int) string { return fmt.Sprintf("irc://net%d.example", l) }

const allCaps = CapEdits | CapDeletes | CapReactions | CapMemberships

func newBridgeWorld(b *testing.B, x *bridgeExt, st store.Store, links, rooms int) *bridgeWorld {
	b.Helper()
	if st == nil {
		st = store.NewMemory()
	}
	cs := &countingStore{Store: st}
	config := Config{Store: cs, Extensions: []Extension{x}, OutgoingQueue: 8192}
	if x.delegation {
		config.Delegation = []string{x.Name()}
	}
	bs := newBenchServer(b, config)
	w := &bridgeWorld{b: b, bs: bs, x: x, st: cs}
	w.admin = bs.guest()
	bs.unlimit(w.admin)
	w.rooms = make([][]string, links)
	for l := range links {
		w.rooms[l] = w.makeRooms(rooms, fmt.Sprintf("l%d", l))
	}
	w.bindAll(func(l int) []string { return w.rooms[l] }, LinkBoth)
	return w
}

// makeRooms makes n rooms, pipelined.
func (w *bridgeWorld) makeRooms(n int, prefix string) []string {
	ids := make([]string, n)
	for start := 0; start < n; start += 32 {
		end := min(n, start+32)
		sent := make([]string, end-start)
		for i := range sent {
			sent[i] = w.admin.send("room_set", map[string]any{"title": fmt.Sprintf("%s room %d", prefix, start+i)})
		}
		for i, id := range sent {
			ids[start+i] = stringField(w.admin.wait(w.b, id), "room_id")
		}
	}
	return ids
}

// bindAll binds link l, for each l of w.rooms, to rooms(l).
func (w *bridgeWorld) bindAll(rooms func(l int) []string, d Direction) {
	w.links = w.links[:0]
	for l := range w.rooms {
		var options LinkOptions
		options.Capabilities = allCaps
		for i, id := range rooms(l) {
			options.Rooms = append(options.Rooms, LinkRoom{Room: id, Remote: "#" + strconv.Itoa(i), Direction: d})
		}
		link, err := w.x.host.Remote(linkAddress(l), options)
		if err != nil {
			w.b.Fatal(err)
		}
		w.links = append(w.links, link)
		w.x.byAddr.Store(link.Address(), link)
	}
	links := append([]*Link(nil), w.links...)
	w.x.links.Store(&links)
}

// unlimitAll lifts every user's limit on changes (remote users' joins).
func (w *bridgeWorld) unlimitAll() {
	s := w.bs.s
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, u := range s.users.All() {
		u.actions = rate.NewLimiter(rate.Inf, 1)
	}
}

// cpuTime is the process's user and system CPU time: every goroutine's,
// the followers' too.
func cpuTime() time.Duration {
	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

func heapInUse() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// BenchmarkBridgeInbound posts as a link's remote user with WithRemote
// (an index entry and ext.remote each), round robin over the link's R
// rooms, with L links bound and a FollowBy bridge that partitions every
// event by each link's Outbound; against a bot's posts to an unbridged
// room with the same links and follower ("unbridged").
func BenchmarkBridgeInbound(b *testing.B) {
	shapes := []struct{ links, rooms int }{{1, 1}, {1, 10}, {1, 100}, {1, 1000}, {10, 10}, {50, 10}}
	for _, kind := range []string{"bridged", "unbridged"} {
		for _, shape := range shapes {
			b.Run(fmt.Sprintf("%s/L=%d/R=%d", kind, shape.links, shape.rooms), func(b *testing.B) {
				x := &bridgeExt{follow: true}
				w := newBridgeWorld(b, x, nil, shape.links, shape.rooms)
				ctx := w.bs.ctx
				plain := w.makeRooms(1, "plain")[0]
				if err := x.bot.Join(ctx, plain); err != nil {
					b.Fatal(err)
				}
				alice, err := w.links[0].User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{Name: "Alice"})
				if err != nil {
					b.Fatal(err)
				}
				// Alice joins every room before the timing.
				for i, room := range w.rooms[0] {
					if _, err := alice.Post(ctx, room, "hello", WithRemote(apron.Remote{RoomID: "#" + strconv.Itoa(i), MessageID: "warm" + strconv.Itoa(i)})); err != nil {
						b.Fatal(err)
					}
				}
				w.unlimitAll()
				if err := w.bs.settle(); err != nil {
					b.Fatal(err)
				}
				w.st.reset()
				calls := x.calls.Load()
				before := heapInUse()
				cpu := cpuTime()
				b.ReportAllocs()
				b.ResetTimer()
				for i := range b.N {
					var err error
					if kind == "bridged" {
						r := i % shape.rooms
						_, err = alice.Post(ctx, w.rooms[0][r], text200, WithRemote(apron.Remote{RoomID: "#" + strconv.Itoa(r), MessageID: "m" + strconv.Itoa(i)}))
					} else {
						_, err = x.bot.Post(ctx, plain, text200)
					}
					if err != nil {
						b.Fatal(err)
					}
				}
				if err := w.bs.settle(); err != nil {
					b.Fatal(err)
				}
				b.StopTimer()
				b.ReportMetric(float64((cpuTime()-cpu).Nanoseconds())/float64(b.N), "cpu-ns/op")
				w.st.report(b)
				b.ReportMetric(float64(w.st.entries.Load())/float64(b.N), "entries/op")
				b.ReportMetric(float64(heapInUse()-before)/float64(b.N), "retainedB/op")
				b.ReportMetric(float64(x.calls.Load()-calls)/float64(b.N), "partition-calls/op")
			})
		}
	}
}

// BenchmarkBridgeOutbound posts as a person here in bridged rooms, round
// robin over every link's rooms (P = L×R partitions), and waits for the
// FollowBy bridge to hand each to its partition, which records it as
// sent (Link.Record), as bridge.Outbox.Post does. stalled=1 holds one
// partition up, as a remote channel that is down, so that the others'
// places stay above FollowBy's floor.
func BenchmarkBridgeOutbound(b *testing.B) {
	shapes := []struct{ links, rooms int }{{1, 1}, {1, 10}, {1, 100}, {1, 1000}, {10, 10}, {50, 10}, {10, 100}}
	for _, stalled := range []int{0, 1} {
		for _, shape := range shapes {
			b.Run(fmt.Sprintf("stalled=%d/L=%d/R=%d", stalled, shape.links, shape.rooms), func(b *testing.B) {
				x := &bridgeExt{follow: true, record: true}
				w := newBridgeWorld(b, x, nil, shape.links, shape.rooms)
				var all []string
				for _, rooms := range w.rooms {
					all = append(all, rooms...)
				}
				// The admin made the rooms and is in each.
				poster := w.admin
				// What making the world logged is handled first: a partition
				// held up on it would keep settle waiting.
				if err := w.bs.settle(); err != nil {
					b.Fatal(err)
				}
				if stalled > 0 {
					p := linkAddress(0) + " #0"
					x.stall.Store(&p)
					// Its first event holds the partition, and the floor.
					poster.call(b, "message", map[string]any{"room_id": w.rooms[0][0], "body": map[string]any{"text": "held"}})
				}
				if err := w.bs.sync(); err != nil {
					b.Fatal(err)
				}
				waitHandled := func(want int64) {
					deadline := time.Now().Add(120 * time.Second)
					for x.handled.Load() < want {
						if time.Now().After(deadline) {
							b.Fatalf("handled %d of %d", x.handled.Load(), want)
						}
						time.Sleep(100 * time.Microsecond)
					}
				}
				w.st.reset()
				start := x.handled.Load()
				calls := x.calls.Load()
				cpu := cpuTime()
				b.ReportAllocs()
				b.ResetTimer()
				var want int64
				for i := 0; i < b.N; {
					// Pipelined, 64 at a time, skipping the stalled room.
					var ids []string
					for ; i < b.N && len(ids) < 64; i++ {
						room := all[i%len(all)]
						if stalled > 0 && room == w.rooms[0][0] {
							room = all[(i+1)%len(all)]
							if len(all) == 1 {
								b.Skip("one room, stalled")
							}
						}
						ids = append(ids, poster.send("message", map[string]any{"room_id": room, "body": map[string]any{"text": text200}}))
						want++
					}
					for _, id := range ids {
						poster.wait(b, id)
					}
				}
				waitHandled(start + want)
				b.StopTimer()
				b.ReportMetric(float64((cpuTime()-cpu).Nanoseconds())/float64(b.N), "cpu-ns/op")
				w.st.report(b)
				b.ReportMetric(float64(w.st.entries.Load())/float64(b.N), "entries/op")
				b.ReportMetric(float64(x.calls.Load()-calls)/float64(b.N), "partition-calls/op")
				close(x.release)
			})
		}
	}
}

// BenchmarkBridgePartition is FollowBy's partition alone, each link's
// Outbound, for a message of a room no link has, and of a room every
// link sends out.
func BenchmarkBridgePartition(b *testing.B) {
	for _, links := range []int{1, 10, 50} {
		for _, kind := range []string{"unbridged", "bridged-by-all"} {
			b.Run(fmt.Sprintf("L=%d/%s", links, kind), func(b *testing.B) {
				x := &bridgeExt{}
				w := newBridgeWorld(b, x, nil, links, 1)
				shared := w.makeRooms(1, "shared")[0]
				if kind == "bridged-by-all" {
					w.bindAll(func(int) []string { return []string{shared} }, LinkBoth)
				}
				room := shared
				record := []byte(`{"body":{"text":"` + text200 + `"},"from":{"name":"Ada","user_id":"ada"},"log_id":"1795817355191","message_id":"1795817355191","room_id":"` + room + `"}`)
				e := Event{Kind: EventMessage, LogID: 1795817355191, Rooms: []string{room}, Record: record}
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					_ = x.partition(e)
				}
			})
		}
	}
}

// BenchmarkBridgeRoomList lists 200 joined rooms with L links bound:
// "other" links bridge other rooms, "all" every link sends out each
// listed room (each record with L addresses).
func BenchmarkBridgeRoomList(b *testing.B) {
	for _, links := range []int{0, 1, 10, 50} {
		for _, kind := range []string{"other", "all"} {
			if links == 0 && kind == "all" {
				continue
			}
			b.Run(fmt.Sprintf("L=%d/%s", links, kind), func(b *testing.B) {
				x := &bridgeExt{}
				w := newBridgeWorld(b, x, nil, links, 1)
				listed := w.makeRooms(199, "listed")
				if kind == "all" {
					w.bindAll(func(int) []string { return listed }, LinkOut)
				}
				params := map[string]any{"filter": "joined"}
				w.admin.call(b, "room_list", params)
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					w.admin.call(b, "room_list", params)
				}
			})
		}
	}
}

// BenchmarkBridgeMemory measures what links, bridged rooms, remote users,
// and index entries keep (run with -benchtime=1x).
func BenchmarkBridgeMemory(b *testing.B) {
	b.Run("links", func(b *testing.B) {
		x := &bridgeExt{}
		w := newBridgeWorld(b, x, nil, 0, 0)
		const n = 2000
		g0 := runtime.NumGoroutine()
		before := heapInUse()
		w.st.reset()
		for l := range n {
			if _, err := x.host.Remote(linkAddress(l), LinkOptions{}); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(float64(heapInUse()-before)/n, "B/link")
		b.ReportMetric(float64(runtime.NumGoroutine()-g0)/n, "goroutines/link")
		// A link that acted once holds a principal connection.
		g1 := runtime.NumGoroutine()
		before = heapInUse()
		room := w.makeRooms(1, "r")[0]
		const acting = 200
		for l := range acting {
			link, err := x.host.Remote(linkAddress(l), LinkOptions{Rooms: []LinkRoom{{Room: room, Remote: "#r", Direction: LinkBoth}}})
			if err != nil {
				b.Fatal(err)
			}
			u, err := link.User(w.bs.ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
			if err != nil {
				b.Fatal(err)
			}
			if _, err := u.Post(w.bs.ctx, room, "hi"); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(float64(runtime.NumGoroutine()-g1)/acting, "goroutines/acting-link")
		b.ReportMetric(float64(heapInUse()-before)/acting, "B/acting-link(+user,+msg)")
	})
	b.Run("rooms", func(b *testing.B) {
		x := &bridgeExt{}
		w := newBridgeWorld(b, x, nil, 0, 0)
		const n = 2000
		rooms := w.makeRooms(n, "r")
		w.rooms = [][]string{rooms}
		w.st.reset()
		before := heapInUse()
		g0 := runtime.NumGoroutine()
		start := time.Now()
		w.bindAll(func(int) []string { return rooms }, LinkBoth)
		b.ReportMetric(float64(time.Since(start).Nanoseconds()), "bind-ns")
		b.ReportMetric(float64(heapInUse()-before)/n, "B/room")
		b.ReportMetric(float64(runtime.NumGoroutine()-g0), "goroutines")
		b.ReportMetric(float64(w.st.bytes.Load())/n, "storeB/room")
	})
	b.Run("users", func(b *testing.B) {
		x := &bridgeExt{}
		w := newBridgeWorld(b, x, nil, 1, 1)
		const n = 5000
		w.st.reset()
		before := heapInUse()
		for i := range n {
			if _, err := w.links[0].User(w.bs.ctx, RemoteUserKey{ID: "user" + strconv.Itoa(i)}, RemoteUserOptions{Name: "User " + strconv.Itoa(i)}); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(float64(heapInUse()-before)/n, "B/user")
		b.ReportMetric(float64(w.st.bytes.Load())/n, "storeB/user")
		b.ReportMetric(float64(w.st.entries.Load())/n, "entries/user")
		// Each joins the link's room with a post; then the link is bound
		// again, as an extension does at each start and on each change of
		// its rooms (leaveUnlinkedLocked visits every user).
		w.unlimitAll()
		for i := range n {
			u, _ := w.links[0].User(w.bs.ctx, RemoteUserKey{ID: "user" + strconv.Itoa(i)}, RemoteUserOptions{})
			if _, err := u.Post(w.bs.ctx, w.rooms[0][0], "hi"); err != nil {
				b.Fatal(err)
			}
		}
		options := w.links[0].Options()
		start := time.Now()
		const rebinds = 20
		for range rebinds {
			if _, err := x.host.Remote(linkAddress(0), options); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(float64(time.Since(start).Microseconds())/rebinds, "rebind-us")
	})
}

// BenchmarkBridgeRestore opens a server on a store of M messages, posted
// by a link's remote user with WithRemote (each an index entry), or by a
// bot without, and reports the time to open, the heap kept per message,
// and the store's bytes per message (run with -benchtime=1x).
func BenchmarkBridgeRestore(b *testing.B) {
	for _, m := range []int{1000, 10000, 100000} {
		for _, kind := range []string{"bridged", "unbridged"} {
			b.Run(fmt.Sprintf("M=%d/%s", m, kind), func(b *testing.B) {
				if testing.Short() && m > 10000 {
					b.Skip("short")
				}
				memory := store.NewMemory()
				x := &bridgeExt{}
				w := newBridgeWorld(b, x, memory, 1, 1)
				ctx := w.bs.ctx
				room := w.rooms[0][0]
				alice, err := w.links[0].User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
				if err != nil {
					b.Fatal(err)
				}
				if err := x.bot.Join(ctx, room); err != nil {
					b.Fatal(err)
				}
				w.unlimitAll()
				before := heapInUse()
				w.st.reset()
				var wg sync.WaitGroup
				const workers = 8
				for g := range workers {
					wg.Go(func() {
						for i := g; i < m; i += workers {
							var err error
							if kind == "bridged" {
								_, err = alice.Post(ctx, room, text200, WithRemote(apron.Remote{RoomID: "#0", MessageID: "m" + strconv.Itoa(i)}))
							} else {
								_, err = x.bot.Post(ctx, room, text200)
							}
							if err != nil {
								b.Error(err)
								return
							}
						}
					})
				}
				wg.Wait()
				if err := w.bs.sync(); err != nil {
					b.Fatal(err)
				}
				b.ReportMetric(float64(heapInUse()-before)/float64(m), "live-B/msg")
				b.ReportMetric(float64(w.st.bytes.Load())/float64(m), "storeB/msg")
				b.ReportMetric(float64(w.st.entries.Load())/float64(m), "entries/msg")
				if err := w.bs.s.Shutdown(context.Background()); err != nil {
					b.Fatal(err)
				}
				runtime.GC()
				base := heapInUse()
				start := time.Now()
				x2 := &bridgeExt{}
				s, err := Open(Config{Store: memory, Extensions: []Extension{x2}})
				if err != nil {
					b.Fatal(err)
				}
				opened := time.Since(start)
				if _, err := x2.host.Remote(linkAddress(0), LinkOptions{Rooms: []LinkRoom{{Room: room, Remote: "#0", Direction: LinkBoth}}, Capabilities: allCaps}); err != nil {
					b.Fatal(err)
				}
				bound := time.Since(start)
				b.ReportMetric(float64(opened.Microseconds())/1000, "open-ms")
				b.ReportMetric(float64(bound.Microseconds())/1000, "open+bind-ms")
				b.ReportMetric(float64(heapInUse()-base)/float64(m), "restored-B/msg")
				if path := os.Getenv("BRIDGE_HEAP_PROFILE"); path != "" {
					runtime.GC()
					f, err := os.Create(fmt.Sprintf("%s.%s.%d.pprof", path, kind, m))
					if err == nil {
						_ = pprof.WriteHeapProfile(f)
						_ = f.Close()
					}
				}
				s.mu.Lock()
				b.ReportMetric(float64(len(s.remoteIndex)), "index-entries")
				if kind == "bridged" {
					// The in-memory index alone: rebuilt from the messages.
					s.remoteIndex = nil
					indexBase := heapInUse()
					s.restoreIndexLocked()
					b.ReportMetric(float64(heapInUse()-indexBase)/float64(m), "indexmap-B/entry")
					for _, msg := range s.rooms.Messages() {
						if len(msg.Records()) > 0 && m == 1000 {
							b.Logf("record: %s", msg.Records()[0].Raw)
							b.Logf("remotes: %+v", msg.Remotes())
							break
						}
					}
				}
				s.mu.Unlock()
				_ = s.Shutdown(context.Background())
			})
		}
	}
}

// BenchmarkBridgeBacklog holds every partition of a FollowBy bridge up,
// as a remote network that is down, while M messages are posted round
// robin over P bridged rooms, then lets them go: it reports the heap the
// held events keep, and the time, CPU, and partition calls it takes to
// hand every event out once the network is back (run with
// -benchtime=1x). Each partition held up waits in its fn, or, with
// wait=retry, has its event handed again later (RetryEventAfter).
func BenchmarkBridgeBacklog(b *testing.B) {
	for _, m := range backlogSizes {
		for _, p := range []int{1, 10, 100, 1000} {
			for _, wait := range []string{"block", "retry"} {
				name := fmt.Sprintf("M=%d/P=%d", m, p)
				if wait == "retry" {
					name += "/wait=retry"
				}
				b.Run(name, func(b *testing.B) {
					benchmarkBacklog(b, m, p, wait == "retry")
				})
			}
		}
	}
}

func benchmarkBacklog(b *testing.B, m, p int, retry bool) {
	if testing.Short() && m > 20000 {
		b.Skip("short")
	}
	x := &bridgeExt{follow: true, retry: retry}
	w := newBridgeWorld(b, x, nil, 1, p)
	// Every partition is held up only once the follower has handled what
	// making the world logged: a partition held up before, on one of
	// those records, would keep settle waiting for good, as release is
	// closed only after it.
	if err := w.bs.settle(); err != nil {
		b.Fatal(err)
	}
	x.stallAll.Store(true)
	// What the follower handled of making the world: the drain waits for
	// the M messages beyond it.
	handled := x.handled.Load()
	rooms := w.rooms[0]
	base := heapInUse()
	posted := time.Now()
	for i := 0; i < m; {
		var ids []string
		for ; i < m && len(ids) < 64; i++ {
			ids = append(ids, w.admin.send("message", map[string]any{"room_id": rooms[i%p], "body": map[string]any{"text": text200}}))
		}
		for _, id := range ids {
			w.admin.wait(b, id)
		}
	}
	b.ReportMetric(float64(time.Since(posted).Nanoseconds())/float64(m), "post-ns/msg")
	// Let the read goroutine queue what it will.
	time.Sleep(500 * time.Millisecond)
	held := heapInUse()
	b.ReportMetric(float64(held-base)/float64(m), "heldB/msg")
	b.ReportMetric(float64(held-base)/(1<<20), "heldMB")
	g := runtime.NumGoroutine()
	b.ReportMetric(float64(g), "goroutines")
	calls := x.calls.Load()
	cpu := cpuTime()
	start := time.Now()
	x.stallAll.Store(false)
	close(x.release)
	deadline := time.Now().Add(5 * time.Minute)
	for x.handled.Load()-handled < int64(m) {
		if time.Now().After(deadline) {
			b.Fatalf("handled %d of %d", x.handled.Load()-handled, m)
		}
		time.Sleep(time.Millisecond)
	}
	b.ReportMetric(float64(time.Since(start).Nanoseconds())/float64(m), "drain-ns/msg")
	b.ReportMetric(float64((cpuTime()-cpu).Nanoseconds())/float64(m), "drain-cpu-ns/msg")
	b.ReportMetric(float64(x.calls.Load()-calls)/float64(m), "partition-calls/msg")
}

// backlogSizes are BenchmarkBridgeBacklog's M; BRIDGE_BACKLOG_M sets one.
var backlogSizes = func() []int {
	if m, err := strconv.Atoi(os.Getenv("BRIDGE_BACKLOG_M")); err == nil {
		return []int{m}
	}
	return []int{20000, 100000}
}()

// BenchmarkBridgeDelegatedPost posts as a person who granted the link
// in each of its R rooms (Link.Actor), in the room the person granted
// last, against a remote user's post there.
func BenchmarkBridgeDelegatedPost(b *testing.B) {
	for _, r := range []int{1, 100, 1000} {
		for _, kind := range []string{"person", "remote-user"} {
			b.Run(fmt.Sprintf("R=%d/%s", r, kind), func(b *testing.B) {
				x := &bridgeExt{delegation: true}
				w := newBridgeWorld(b, x, nil, 1, r)
				ctx := w.bs.ctx
				l := w.links[0]
				id, _ := w.bs.member(0)
				s := w.bs.s
				s.mu.Lock()
				u := s.users.Get(id)
				u.Delegations = map[string]users.Delegation{l.Address(): {Principal: l.acting.principal.id(), At: 1, Rooms: slices.Sorted(slices.Values(w.rooms[0]))}}
				s.mu.Unlock()
				granted := slices.Max(w.rooms[0])
				var actor *Actor
				var err error
				if kind == "person" {
					actor, err = l.Actor(ctx, id)
				} else {
					actor, err = l.User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
				}
				if err != nil {
					b.Fatal(err)
				}
				if _, err := actor.Post(ctx, granted, "warm"); err != nil {
					b.Fatal(err)
				}
				w.unlimitAll()
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					if _, err := actor.Post(ctx, granted, text200); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
