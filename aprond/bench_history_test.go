// Benchmarks of history: paging under writes, and the log kept and
// retained (see bench_test.go).

package aprond

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/store"
)

// BenchmarkHistoryPageUnderWrites pages a room's history of 20,000 messages while
// writers post to it.
func BenchmarkHistoryPageUnderWrites(b *testing.B) {
	benchStores(b, func(b *testing.B, st store.Store) {
		bs := newBenchServer(b, Config{Store: st, OutgoingQueue: 1024})
		writer := bs.guest()
		for range 20000 / 100 {
			// Pipelined, a hundred at a time.
			ids := make([]string, 100)
			for i := range ids {
				ids[i] = writer.send("message", map[string]any{"body": map[string]any{"text": "a message in the history of this room"}})
			}
			for _, id := range ids {
				writer.wait(b, id)
			}
		}
		readers := make([]*benchClient, 4)
		for i := range readers {
			readers[i] = bs.guest()
		}
		writers := make([]*benchClient, 2)
		for i := range writers {
			writers[i] = bs.guest()
		}
		var next atomic.Int64
		underWrites(b, writers, func() {
			var readersDone sync.WaitGroup
			for _, r := range readers {
				readersDone.Go(func() {
					for i := next.Add(1); i <= int64(b.N); i = next.Add(1) {
						limit := 100
						if i%2 == 0 {
							limit = 1000
						}
						r.call(b, "history", map[string]any{"room_id": defaultRoomID, "limit": limit})
					}
				})
			}
			readersDone.Wait()
		})
	})
}

// underWrites runs the measured part of a benchmark while writers post to
// general, one request in flight each, and reports how long a post took
// meanwhile (writer-ns/post): what the benchmark's requests cost others
// by the time they hold the server's lock.
func underWrites(b *testing.B, writers []*benchClient, run func()) {
	stop := make(chan struct{})
	var measuring atomic.Bool
	var posts, took atomic.Int64
	var wg sync.WaitGroup
	for _, w := range writers {
		wg.Go(func() {
			params := map[string]any{"body": map[string]any{"text": "written while others read"}}
			for {
				select {
				case <-stop:
					return
				default:
				}
				start := time.Now()
				w.call(b, "message", params)
				if measuring.Load() {
					posts.Add(1)
					took.Add(int64(time.Since(start)))
				}
			}
		})
	}
	runtime.GC()
	b.ReportAllocs()
	b.ResetTimer()
	measuring.Store(true)
	run()
	measuring.Store(false)
	b.StopTimer()
	close(stop)
	wg.Wait()
	b.ReportMetric(float64(took.Load())/float64(max(1, posts.Load())), "writer-ns/post")
}

// BenchmarkLogRetained posts messages, pipelined, and reports what the
// server keeps of each once they are posted (retainedB/op): the log, and
// what it keeps of each message, which it never lets go of. Run it with a
// fixed count, such as -benchtime=20000x.
func BenchmarkLogRetained(b *testing.B) {
	// A store that keeps nothing, so that what is measured is the server's.
	bs := newBenchServer(b, Config{Store: discardStore{}, OutgoingQueue: 4096})
	poster := bs.guest()
	params := map[string]any{"body": map[string]any{"text": text200}}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	b.ReportAllocs()
	b.ResetTimer()
	for done := 0; done < b.N; {
		batch := min(100, b.N-done)
		ids := make([]string, batch)
		for i := range ids {
			ids[i] = poster.send("message", params)
		}
		for _, id := range ids {
			poster.wait(b, id)
		}
		done += batch
	}
	b.StopTimer()
	if err := bs.s.Sync(bs.ctx); err != nil {
		b.Fatal(err)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	b.ReportMetric(float64(int64(after.HeapAlloc)-int64(before.HeapAlloc))/float64(b.N), "retainedB/op")
}

// BenchmarkLogRetention posts messages, pipelined, to a server on SQLite
// that retains each room's newest records, or every record, sweeping
// after every thousand, and reports the heap the server keeps
// (heapKB) and the size of its store (storeKB) after them. Run it with a
// fixed count, such as -benchtime=20000x.
func BenchmarkLogRetention(b *testing.B) {
	for _, records := range []int{0, 1000} {
		b.Run(fmt.Sprintf("records=%d", records), func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "bench.db")
			st, err := store.OpenSQLite(path)
			if err != nil {
				b.Fatal(err)
			}
			bs := newBenchServer(b, Config{Store: st, OutgoingQueue: 4096, HistoryRecords: records})
			poster := bs.guest()
			params := map[string]any{"body": map[string]any{"text": text200}}
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			b.ReportAllocs()
			b.ResetTimer()
			for done := 0; done < b.N; {
				batch := min(100, b.N-done)
				ids := make([]string, batch)
				for i := range ids {
					ids[i] = poster.send("message", params)
				}
				for _, id := range ids {
					poster.wait(b, id)
				}
				done += batch
				if done%1000 == 0 {
					bs.s.mu.Lock()
					bs.s.retainLocked(time.Now())
					bs.s.unlock()
				}
			}
			b.StopTimer()
			if err := bs.s.Sync(bs.ctx); err != nil {
				b.Fatal(err)
			}
			runtime.GC()
			runtime.ReadMemStats(&after)
			b.ReportMetric(float64(int64(after.HeapAlloc)-int64(before.HeapAlloc))/1024, "heapKB")
			size := int64(0)
			for _, suffix := range []string{"", "-wal"} {
				if info, err := os.Stat(path + suffix); err == nil {
					size += info.Size()
				}
			}
			b.ReportMetric(float64(size)/1024, "storeKB")
		})
	}
}

// BenchmarkRetentionCatchUp opens a SQLite store of a long history,
// 200,000 messages in general, with retention to 1,000 records, and
// catches up in passes of at most budget records while writers post:
// what one pass holds the lock for (pass-max-ms, pass-p99-ms), the
// largest batch the store applies (batch-max), how long catching up takes
// (catchup-ms), and how long a post took meanwhile (writer-ns/post). Run
// it once, -benchtime=1x; budget=all is a single pass, as before passes
// were bounded.
func BenchmarkRetentionCatchUp(b *testing.B) {
	const messages = 200_000
	history := longHistory(b, messages)
	for _, budget := range []int{1000, 5000, 10000, math.MaxInt} {
		name := strconv.Itoa(budget)
		if budget == math.MaxInt {
			name = "all"
		}
		b.Run("budget="+name, func(b *testing.B) {
			saved, interval, pause := passBudget, retentionInterval, backlogPause
			// The benchmark runs the passes; the server's sweep waits.
			passBudget, retentionInterval, backlogPause = budget, time.Hour, time.Hour
			b.Cleanup(func() { passBudget, retentionInterval, backlogPause = saved, interval, pause })
			path := filepath.Join(b.TempDir(), "history.db")
			sqlite, err := store.OpenSQLite(path)
			if err != nil {
				b.Fatal(err)
			}
			for start := 0; start < len(history); start += 10_000 {
				if err := sqlite.Apply(history[start:min(start+10_000, len(history))]); err != nil {
					b.Fatal(err)
				}
			}
			st := &batchStore{countingStore: countingStore{Store: sqlite}}
			began := time.Now()
			bs := newBenchServer(b, Config{Store: st, OutgoingQueue: 4096, HistoryRecords: 1000})
			// The pass Open ran, then those the benchmark runs, each from
			// taking the lock to letting go of it, its batch rendered.
			passes := []time.Duration{bs.s.RetentionStatus().Took}
			pass := func() int {
				bs.s.mu.Lock()
				start := time.Now()
				backlog := bs.s.retainLocked(time.Now())
				bs.s.unlock()
				passes = append(passes, time.Since(start))
				return backlog
			}
			writers := []*benchClient{bs.guest(), bs.guest()}
			underWrites(b, writers, func() {
				for pass() > 0 {
					// What the server's sweep waits between passes.
					time.Sleep(pause)
				}
				if err := bs.s.Sync(bs.ctx); err != nil {
					b.Fatal(err)
				}
			})
			catchUp := time.Since(began)
			slices.Sort(passes)
			b.ReportMetric(float64(passes[len(passes)-1])/1e6, "pass-max-ms")
			b.ReportMetric(float64(passes[len(passes)*99/100])/1e6, "pass-p99-ms")
			b.ReportMetric(float64(len(passes)), "passes")
			b.ReportMetric(float64(catchUp)/1e6, "catchup-ms")
			b.ReportMetric(float64(st.max.Load()), "batch-max")
		})
	}
}
