// Benchmarks of extensions: event followers and methods (see
// bench_test.go).

package aprond

import (
	"bytes"
	"context"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
)

// indexer is an extension that follows every event, as examples/search
// does: it decodes each message and indexes its words.
type indexer struct {
	mu       sync.Mutex
	postings map[string]map[apron.LogID]bool
	events   atomic.Int64
}

func (*indexer) Name() string { return "indexer" }

func (x *indexer) Init(r *Registrar) error {
	x.postings = make(map[string]map[apron.LogID]bool)
	r.OnEvent(func(_ context.Context, e Event) {
		x.events.Add(1)
		m, ok := DecodeMessage(e)
		if !ok {
			return
		}
		x.mu.Lock()
		defer x.mu.Unlock()
		for word := range bytes.FieldsSeq([]byte(m.Body.Text)) {
			key := string(word)
			if x.postings[key] == nil {
				x.postings[key] = make(map[apron.LogID]bool)
			}
			x.postings[key][m.MessageID] = true
		}
	})
	return nil
}

// BenchmarkEventFollowers posts with extensions that follow every event, and
// waits for them to handle each.
func BenchmarkEventFollowers(b *testing.B) {
	for _, followers := range []int{0, 1, 4} {
		b.Run(fmt.Sprintf("followers=%d", followers), func(b *testing.B) {
			var extensions []Extension
			for i := range followers {
				extensions = append(extensions, &namedIndexer{name: fmt.Sprintf("indexer%d", i)})
			}
			bs := newBenchServer(b, Config{Extensions: defaults().Add(extensions...), OutgoingQueue: 1024})
			poster := bs.guest()
			params := map[string]any{"body": map[string]any{"text": "the quick brown fox jumps over the lazy dog"}}
			runtime.GC()
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				poster.call(b, "message", params)
			}
			if err := bs.settle(); err != nil {
				b.Fatal(err)
			}
			b.StopTimer()
		})
	}
}

type namedIndexer struct {
	indexer
	name string
}

func (x *namedIndexer) Name() string { return x.name }

// BenchmarkEventDecodeMessage decodes a message record as each follower of the
// log that reads messages does (DecodeMessage).
func BenchmarkEventDecodeMessage(b *testing.B) {
	record := Event{Kind: EventMessage, LogID: 1, Record: []byte(`{"body":{"format":"markdown","mentions":["bob"],"text":"the quick brown fox jumps over the lazy dog"},"ext":{"x":1},"from":{"name":"Ada","user_id":"ada"},"log_id":"1795817355191","message_id":"1795817355191","room_id":"general"}`)}
	b.ReportAllocs()
	for range b.N {
		if _, ok := DecodeMessage(record); !ok {
			b.Fatal("not a message")
		}
	}
}

// BenchmarkExtensionMethod calls an extension's method, which decodes
// its params (MethodCall.Decode), one request in flight: what an
// extension's request costs besides its own work.
func BenchmarkExtensionMethod(b *testing.B) {
	bs := newBenchServer(b, extensionConfig(testExtension{"calc", func(r *Registrar) error {
		r.Method("calc.add", func(_ context.Context, call *MethodCall) (any, error) {
			var params struct{ A, B int }
			if err := call.Decode(&params); err != nil {
				return nil, err
			}
			return map[string]int{"sum": params.A + params.B}, nil
		})
		return nil
	}}))
	c := bs.guest()
	params := map[string]any{"a": 2, "b": 3, "note": "a request of an extension's own, with a few params"}
	b.ReportAllocs()
	for b.Loop() {
		c.call(b, "calc.add", params)
	}
}
