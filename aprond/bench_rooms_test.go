// Benchmarks of rooms: fan-out, listings, joins, and slow consumers (see
// bench_test.go).

package aprond

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/apron-chat/apron-server-go/store"
)

// BenchmarkRoomFanout posts to general, one request in flight, with members
// connected: the cost of one message as the room grows, from saving it to
// its frame written to every member.
func BenchmarkRoomFanout(b *testing.B) {
	for _, n := range []int{10, 100, 1000, 5000} {
		b.Run(fmt.Sprintf("members=%d", n), func(b *testing.B) {
			benchStores(b, func(b *testing.B, st store.Store) {
				if n == 5000 && testing.Short() {
					b.Skip("short")
				}
				bs, poster, recipients := quietRoom(b, Config{Store: st, OutgoingQueue: 1024}, n)
				delivered := countFrames(`{"method":"message"`, recipients...)
				params := map[string]any{"room_id": defaultRoomID, "body": map[string]any{"text": "hello, everyone in the room"}}
				// Each batch waits for its frames, so that no member falls
				// a queue behind.
				const window = 64
				runtime.GC()
				b.ReportAllocs()
				b.ResetTimer()
				for i := range b.N {
					poster.call(b, "message", params)
					if i%window == window-1 {
						waitCount(b, delivered, int64(i+1)*int64(n))
					}
				}
				waitCount(b, delivered, int64(b.N)*int64(n))
				b.StopTimer()
				b.ReportMetric(float64(n), "frames/op")
				_ = bs
			})
		})
	}
}

// BenchmarkRoomFanoutPush is RoomFanout with some of the members
// registered for push, with relays that answer every push at once: each
// message is checked against what wakes whom (§4.9.4), and moves the
// unread counts of those who push.
func BenchmarkRoomFanoutPush(b *testing.B) {
	const n = 1000
	for _, pushers := range []int{10, 100} {
		b.Run(fmt.Sprintf("members=%d/pushers=%d", n, pushers), func(b *testing.B) {
			relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusCreated)
			}))
			defer relay.Close()
			bs, poster, recipients := quietRoom(b, Config{OutgoingQueue: 1024, AllowInsecurePush: true}, n)
			for i, r := range recipients[:pushers] {
				r.t.replies = make(chan []byte, 64)
				r.call(b, "push_register", map[string]any{"kind": "relay", "url": fmt.Sprintf("%s/%d", relay.URL, i), "token": "t", "wake": []string{"joined"}})
			}
			delivered := countFrames(`{"method":"message"`, recipients...)
			params := map[string]any{"room_id": defaultRoomID, "body": map[string]any{"text": "hello, everyone in the room"}}
			const window = 64
			runtime.GC()
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				poster.call(b, "message", params)
				if i%window == window-1 {
					waitCount(b, delivered, int64(i+1)*n)
				}
			}
			waitCount(b, delivered, int64(b.N)*n)
			b.StopTimer()
			_ = bs
		})
	}
}

// BenchmarkRoomManySmall posts to many small rooms at once, a poster and
// members in each, one request in flight per poster: what one lock costs
// rooms that share nothing.
func BenchmarkRoomManySmall(b *testing.B) {
	const rooms, membersPerRoom = 32, 8
	benchStores(b, func(b *testing.B, st store.Store) {
		bs := newBenchServer(b, Config{Store: st, OutgoingQueue: 1024})
		admin := bs.guest()
		ids := make([]string, rooms)
		for i := range ids {
			result := admin.call(b, "room_set", map[string]any{"title": fmt.Sprintf("room %d", i)})
			ids[i] = stringField(result, "room_id")
		}
		type roomLoad struct {
			poster *benchClient
			params map[string]any
		}
		loads := make([]roomLoad, rooms)
		var recipients []*benchClient
		n := 0
		for i, id := range ids {
			for range membersPerRoom {
				_, token := bs.member(n, id)
				n++
				recipients = append(recipients, bs.resume(token, false))
			}
			_, token := bs.member(n, id)
			n++
			loads[i] = roomLoad{poster: bs.resume(token, true), params: map[string]any{"room_id": id, "body": map[string]any{"text": "hello, room"}}}
		}
		delivered := countFrames(`{"method":"message"`, recipients...)
		_ = delivered
		var next atomic.Int64
		runtime.GC()
		b.ReportAllocs()
		b.ResetTimer()
		var wg sync.WaitGroup
		for _, load := range loads {
			wg.Go(func() {
				for next.Add(1) <= int64(b.N) {
					load.poster.call(b, "message", load.params)
				}
			})
		}
		wg.Wait()
		b.StopTimer()
	})
}

// BenchmarkRoomListMembers lists the rooms a member joined, with their members,
// as clients do as they sign in: rooms × members.
func BenchmarkRoomListMembers(b *testing.B) {
	for _, shape := range []struct{ rooms, members int }{{32, 30}, {10, 1000}} {
		b.Run(fmt.Sprintf("rooms=%d/members=%d", shape.rooms, shape.members), func(b *testing.B) {
			bs := newBenchServer(b, Config{OutgoingQueue: 1024})
			admin := bs.guest()
			ids := make([]string, shape.rooms)
			for i := range ids {
				ids[i] = stringField(admin.call(b, "room_set", map[string]any{"title": fmt.Sprintf("room %d", i)}), "room_id")
			}
			for i := range shape.members {
				bs.member(i, ids...)
			}
			_, token := bs.member(shape.members, ids...)
			lister := bs.resume(token, true)
			params := map[string]any{"filter": "joined", "members": true}
			runtime.GC()
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				lister.call(b, "room_list", params)
			}
		})
	}
}

// BenchmarkRoomJoinLeave has members join and leave a room of n members, each
// change a logged membership told to every member.
func BenchmarkRoomJoinLeave(b *testing.B) {
	for _, n := range []int{100, 1000} {
		b.Run(fmt.Sprintf("members=%d", n), func(b *testing.B) {
			st := &countingStore{Store: store.NewMemory()}
			bs, poster, _ := bigRoom(b, Config{Store: st, OutgoingQueue: 4096}, n)
			// Churners are separate members, each joining and leaving
			// without the limit on changes, which would refuse some at a
			// large b.N.
			churners := make([]*benchClient, 32)
			for i := range churners {
				_, token := bs.member(n + 1 + i)
				churners[i] = bs.resume(token, true)
				churners[i].call(b, "room_leave", map[string]any{"room_id": defaultRoomID})
			}
			bs.unlimit(churners...)
			_ = poster
			if err := bs.s.Sync(bs.ctx); err != nil {
				b.Fatal(err)
			}
			st.reset()
			runtime.GC()
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				c := churners[i%len(churners)]
				method := "room_join"
				if (i/len(churners))%2 == 1 {
					method = "room_leave"
				}
				c.call(b, method, map[string]any{"room_id": defaultRoomID})
			}
			if err := bs.s.Sync(bs.ctx); err != nil {
				b.Fatal(err)
			}
			b.StopTimer()
			st.report(b)
		})
	}
}

// BenchmarkRoomListUnderWrites lists rooms with their members, the joined
// rooms of a member of rooms of many members, as clients do as they sign
// in, while others post.
func BenchmarkRoomListUnderWrites(b *testing.B) {
	const rooms, members = 4, 500
	bs := newBenchServer(b, Config{OutgoingQueue: 4096})
	admin := bs.guest()
	ids := make([]string, rooms)
	for i := range ids {
		ids[i] = stringField(admin.call(b, "room_set", map[string]any{"title": fmt.Sprintf("room %d", i)}), "room_id")
	}
	for i := range members {
		bs.member(i, ids...)
	}
	listers := make([]*benchClient, 2)
	for i := range listers {
		_, token := bs.member(members+i, ids...)
		listers[i] = bs.resume(token, true)
	}
	writers := make([]*benchClient, 2)
	for i := range writers {
		writers[i] = bs.guest()
	}
	params := map[string]any{"filter": "joined", "members": true}
	var next atomic.Int64
	underWrites(b, writers, func() {
		var done sync.WaitGroup
		for _, l := range listers {
			done.Go(func() {
				for next.Add(1) <= int64(b.N) {
					l.call(b, "room_list", params)
				}
			})
		}
		done.Wait()
	})
}

// BenchmarkRoomSlowConsumers posts to a room of n members, a tenth of whom
// stopped reading: they are disconnected as their queues fill, and nobody
// else waits for them.
func BenchmarkRoomSlowConsumers(b *testing.B) {
	const n = 1000
	_, poster, recipients := bigRoom(b, Config{OutgoingQueue: 256}, n)
	for i, r := range recipients {
		if i%10 == 0 {
			r.t.stall.Store(true)
		}
	}
	params := map[string]any{"body": map[string]any{"text": "keep up"}}
	runtime.GC()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		poster.call(b, "message", params)
	}
	b.StopTimer()
}
