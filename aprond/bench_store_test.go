// Benchmarks of a server on a large SQLite store: what opening it costs,
// what the server keeps in memory once open, and what history, posts, and
// edits of old messages cost with it (see bench_test.go). They use only the
// protocol and the store's file, so that they compare a server that loads
// its whole history at start with one that reads it from the store.

package aprond

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/apron-chat/apron-server-go/store"
)

// storeSizes are the histories the store benchmarks sweep, in messages.
var storeSizes = []int{10_000, 100_000}

// builtStores are the SQLite files of each size, built once per run of the
// test binary, which each benchmark copies.
var builtStores struct {
	sync.Mutex
	dir   string
	paths map[int]string
	// tokens are the session tokens of the account who posted, by size.
	tokens map[int]string
}

// historyStore returns the path of a SQLite store holding n messages of
// 200 bytes in general, posted by one account, and that account's session
// token. It builds it the first time.
func historyStore(b *testing.B, n int) (string, string) {
	b.Helper()
	builtStores.Lock()
	defer builtStores.Unlock()
	if path, ok := builtStores.paths[n]; ok {
		return path, builtStores.tokens[n]
	}
	if builtStores.dir == "" {
		dir, err := os.MkdirTemp("", "aprond-bench-store-")
		if err != nil {
			b.Fatal(err)
		}
		builtStores.dir = dir
		builtStores.paths = make(map[int]string)
		builtStores.tokens = make(map[int]string)
	}
	path := filepath.Join(builtStores.dir, fmt.Sprintf("history-%d.db", n))
	st, err := store.OpenSQLite(path)
	if err != nil {
		b.Fatal(err)
	}
	config := Config{Store: st, OutgoingQueue: 4096, Logger: discardLogger()}
	s, err := openTest(config)
	if err != nil {
		b.Fatal(err)
	}
	bs := &benchServer{tb: b, s: s, ctx: b.Context()}
	_, token := bs.member(0)
	poster := bs.resume(token, true)
	params := map[string]any{"body": map[string]any{"text": text200}}
	for done := 0; done < n; {
		batch := min(200, n-done)
		ids := make([]string, batch)
		for i := range ids {
			ids[i] = poster.send("message", params)
		}
		for _, id := range ids {
			poster.wait(b, id)
		}
		done += batch
	}
	if err := shutdownBench(s); err != nil {
		b.Fatal(err)
	}
	builtStores.paths[n] = path
	builtStores.tokens[n] = token
	return path, token
}

// shutdownBench shuts a server down within benchWait.
func shutdownBench(s *Server) error {
	ctx, cancel := context.WithTimeout(context.Background(), benchWait)
	defer cancel()
	return s.Shutdown(ctx)
}

// copyStore copies the SQLite file at from into dir, and returns the copy's
// path.
func copyStore(b *testing.B, from, dir string) string {
	b.Helper()
	to := filepath.Join(dir, "copy.db")
	src, err := os.Open(from)
	if err != nil {
		b.Fatal(err)
	}
	defer src.Close()
	dst, err := os.Create(to)
	if err != nil {
		b.Fatal(err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		b.Fatal(err)
	}
	if err := dst.Close(); err != nil {
		b.Fatal(err)
	}
	return to
}

// openCopy opens a server on a copy of the store of n messages, shut down
// when the benchmark ends, and returns it and the poster's session token.
func openCopy(b *testing.B, n int) (*benchServer, string) {
	b.Helper()
	path, token := historyStore(b, n)
	st, err := store.OpenSQLite(copyStore(b, path, b.TempDir()))
	if err != nil {
		b.Fatal(err)
	}
	return newBenchServer(b, Config{Store: st, OutgoingQueue: 4096}), token
}

// BenchmarkStoreOpen opens a server on a SQLite store of n messages, and
// reports how long that took (sec/op) and what the server keeps in memory
// once open (retainedMiB): the heap after a collection while it is open,
// less the heap once it is shut down.
func BenchmarkStoreOpen(b *testing.B) {
	for _, n := range sweep(storeSizes...) {
		b.Run(fmt.Sprintf("messages=%d", n), func(b *testing.B) {
			path, _ := historyStore(b, n)
			var retained, ops float64
			var open, closed runtime.MemStats
			for b.Loop() {
				b.StopTimer()
				st, err := store.OpenSQLite(copyStore(b, path, b.TempDir()))
				if err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				s, err := openTest(Config{Store: st, Logger: discardLogger()})
				if err != nil {
					b.Fatal(err)
				}
				b.StopTimer()
				// What the open server holds is the heap while it is open,
				// less the heap once it is shut down and let go of.
				runtime.GC()
				runtime.ReadMemStats(&open)
				if err := shutdownBench(s); err != nil {
					b.Fatal(err)
				}
				s = nil
				runtime.GC()
				runtime.ReadMemStats(&closed)
				retained += float64(int64(open.HeapAlloc) - int64(closed.HeapAlloc))
				ops++
				b.StartTimer()
			}
			b.ReportMetric(retained/ops/(1<<20), "retainedMiB")
		})
	}
}

// BenchmarkStoreHistory pages general's history on a server opened on a
// store of n messages: its newest page, and its oldest, of 100 records.
func BenchmarkStoreHistory(b *testing.B) {
	for _, n := range sweep(storeSizes...) {
		for _, page := range []string{"newest", "oldest"} {
			b.Run(fmt.Sprintf("messages=%d/page=%s", n, page), func(b *testing.B) {
				bs, token := openCopy(b, n)
				reader := bs.resume(token, true)
				params := map[string]any{"room_id": defaultRoomID, "limit": 100}
				if page == "oldest" {
					params["after"] = "0"
				}
				b.ReportAllocs()
				for b.Loop() {
					reader.call(b, "history", params)
				}
			})
		}
	}
}

// BenchmarkStorePost posts to general on a server opened on a store of n
// messages, one post at a time, each waiting for its reply.
func BenchmarkStorePost(b *testing.B) {
	for _, n := range sweep(storeSizes...) {
		b.Run(fmt.Sprintf("messages=%d", n), func(b *testing.B) {
			bs, token := openCopy(b, n)
			poster := bs.resume(token, true)
			bs.unlimit(poster)
			params := map[string]any{"body": map[string]any{"text": text200}}
			b.ReportAllocs()
			for b.Loop() {
				poster.call(b, "message", params)
			}
		})
	}
}

// BenchmarkStoreEditOld edits the oldest message of a store of n
// messages, over and over, on a server opened on it: a message no recent
// page holds.
func BenchmarkStoreEditOld(b *testing.B) {
	for _, n := range sweep(storeSizes...) {
		b.Run(fmt.Sprintf("messages=%d", n), func(b *testing.B) {
			bs, token := openCopy(b, n)
			editor := bs.resume(token, true)
			bs.unlimit(editor)
			oldest := editor.call(b, "history", map[string]any{"room_id": defaultRoomID, "after": "0", "limit": 10})
			id := stringField(oldest[max(0, bytes.Index(oldest, []byte(`"messages"`))):], "message_id")
			if id == "" {
				b.Fatalf("no message in %s", oldest)
			}
			params := map[string]any{"message_id": id, "room_id": defaultRoomID, "body": map[string]any{"text": "edited " + text200[:100]}}
			b.ReportAllocs()
			for b.Loop() {
				editor.call(b, "message", params)
			}
		})
	}
}

// discardLogger is a logger that writes nothing.
func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }
