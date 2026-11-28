// Benchmarks of activity, status, reactions, and sign-in (see
// bench_test.go).

package aprond

import (
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/store"
)

// BenchmarkActivityReadStorm advances read cursors in a large room with activity
// read_message_id, the notification every client sends as it reads: each is
// a change to the room the store keeps.
func BenchmarkActivityReadStorm(b *testing.B) {
	for _, n := range []int{100, 1000} {
		b.Run(fmt.Sprintf("members=%d", n), func(b *testing.B) {
			st := &countingStore{Store: store.NewMemory()}
			bs, poster, recipients := bigRoom(b, Config{Store: st, OutgoingQueue: 1024}, n)
			// Readers read the poster's latest message, one after another.
			readers := recipients[:min(len(recipients), 50)]
			for _, r := range readers {
				r.t.replies = make(chan []byte, 64)
			}
			var ids []string
			for range b.N/len(readers) + 2 {
				ids = append(ids, stringField(poster.call(b, "message", map[string]any{"body": map[string]any{"text": "read me"}}), "message_id"))
			}
			if err := bs.s.Sync(bs.ctx); err != nil {
				b.Fatal(err)
			}
			st.reset()
			runtime.GC()
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				r := readers[i%len(readers)]
				r.notify("activity", map[string]any{"room_id": defaultRoomID, "read_message_id": ids[i/len(readers)]})
				if i%len(readers) == len(readers)-1 {
					// A request behind the notifications waits for them.
					r.call(b, "history", map[string]any{"room_id": defaultRoomID, "limit": 1})
				}
			}
			if err := bs.s.Sync(bs.ctx); err != nil {
				b.Fatal(err)
			}
			b.StopTimer()
			st.report(b)
		})
	}
}

// BenchmarkActivityTypingStorm sends typing activity from every member of a room,
// each a notification that goes to every other member and is never logged.
func BenchmarkActivityTypingStorm(b *testing.B) {
	const n = 200
	bs, poster, recipients := bigRoom(b, Config{OutgoingQueue: 4096}, n)
	_ = bs
	delivered := countFrames(`{"method":"activity"`, append(recipients, poster)...)
	// Every member types in turn, each within its limit on changes.
	typers := recipients
	params := map[string]any{"room_id": defaultRoomID, "typing": 5}
	runtime.GC()
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		typers[i%len(typers)].notify("activity", params)
		if i%256 == 255 {
			waitCount(b, delivered, int64(i+1)*n)
		}
	}
	waitCount(b, delivered, int64(b.N)*n)
	b.StopTimer()
	b.ReportMetric(n, "frames/op")
}

// BenchmarkStatusFlap flips one member's status between dnd and online with
// me, each change published to everyone who shares a room.
func BenchmarkStatusFlap(b *testing.B) {
	for _, n := range []int{100, 1000} {
		b.Run(fmt.Sprintf("members=%d", n), func(b *testing.B) {
			_, poster, recipients := bigRoom(b, Config{OutgoingQueue: 4096}, n)
			// Every member flaps in turn, each within its limit on status
			// changes.
			flappers := append(recipients, poster)
			for _, f := range flappers {
				f.t.replies = make(chan []byte, 64)
			}
			if b.N > len(flappers)*statusRequestBurst/2 {
				b.Skipf("b.N %d is beyond the members' limits on status changes", b.N)
			}
			statuses := []string{"dnd", "online"}
			runtime.GC()
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				flappers[i%len(flappers)].call(b, "me", map[string]any{"status": statuses[(i/len(flappers))%2]})
			}
			b.StopTimer()
		})
	}
}

// BenchmarkStatusFlapBystanders flips the status of members of a small
// room while many others are connected who share no room with them: what a
// change costs that nobody else is told of.
func BenchmarkStatusFlapBystanders(b *testing.B) {
	for _, n := range []int{0, 1000} {
		b.Run(fmt.Sprintf("bystanders=%d", n), func(b *testing.B) {
			bs, poster, _ := bigRoom(b, Config{OutgoingQueue: 4096}, n)
			room := stringField(poster.call(b, "room_set", map[string]any{"title": "small"}), "room_id")
			flappers := make([]*benchClient, 100)
			for i := range flappers {
				_, token := bs.member(n+1+i, room)
				flappers[i] = bs.resume(token, true)
				flappers[i].call(b, "room_leave", map[string]any{"room_id": defaultRoomID})
			}
			if b.N > len(flappers)*statusRequestBurst/2 {
				b.Skipf("b.N %d is beyond the members' limits on status changes", b.N)
			}
			statuses := []string{"dnd", "online"}
			runtime.GC()
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				flappers[i%len(flappers)].call(b, "me", map[string]any{"status": statuses[(i/len(flappers))%2]})
			}
			b.StopTimer()
		})
	}
}

// BenchmarkReactionStorm has every member of a room react to one hot
// message, one after another, each changing their set: each reaction
// record carries every reaction of the message to every member.
func BenchmarkReactionStorm(b *testing.B) {
	const n = 300
	st := &countingStore{Store: store.NewMemory()}
	bs, poster, recipients := bigRoom(b, Config{Store: st, OutgoingQueue: 4096}, n)
	for _, r := range recipients {
		r.t.replies = make(chan []byte, 64)
	}
	hot := stringField(poster.call(b, "message", map[string]any{"body": map[string]any{"text": "react to me"}}), "message_id")
	// Everyone has reacted already: the message is hot.
	for _, r := range recipients {
		r.call(b, "reactions", map[string]any{"message_id": hot, "emojis": []string{"👍", "🎉"}})
	}
	delivered := countFrames(`{"method":"reactions"`, recipients...)
	emojis := [][]string{{"👍"}, {"👍", "🎉"}}
	if err := bs.s.Sync(bs.ctx); err != nil {
		b.Fatal(err)
	}
	st.reset()
	runtime.GC()
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		// Each member changes their set once per round, so a round of n
		// reactions stays within the members' limits on changes.
		r := recipients[i%n]
		r.call(b, "reactions", map[string]any{"message_id": hot, "emojis": emojis[(i/n)%2]})
	}
	waitCount(b, delivered, int64(b.N)*n)
	if err := bs.s.Sync(bs.ctx); err != nil {
		b.Fatal(err)
	}
	b.StopTimer()
	b.ReportMetric(n, "frames/op")
	st.report(b)
}

// BenchmarkSignInToken signs members in with session tokens and out again, in a
// room of n members who stay connected: each sign-in is told to them, and
// each is sent their statuses.
func BenchmarkSignInToken(b *testing.B) {
	for _, n := range []int{100, 1000} {
		b.Run(fmt.Sprintf("members=%d", n), func(b *testing.B) {
			bs, _, _ := bigRoom(b, Config{OutgoingQueue: 4096}, n)
			tokens := make([]string, 16)
			for i := range tokens {
				_, tokens[i] = bs.member(n + 1 + i)
			}
			runtime.GC()
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				c := bs.resume(tokens[i%len(tokens)], true)
				c.t.Close()
				waitGone(b, bs.s, c)
			}
		})
	}
}

// waitGone waits until the server has forgotten a closed connection.
func waitGone(tb testing.TB, s *Server, c *benchClient) {
	deadline := time.Now().Add(30 * time.Second)
	for {
		s.mu.RLock()
		u := s.users.Get(c.userID)
		connected := u != nil && len(u.clients) > 0
		s.mu.RUnlock()
		if !connected {
			return
		}
		if time.Now().After(deadline) {
			tb.Fatal("the connection was not forgotten")
		}
		time.Sleep(20 * time.Microsecond)
	}
}
