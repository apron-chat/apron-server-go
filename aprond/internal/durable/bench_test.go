package durable

import (
	"context"
	"log/slog"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/store"
)

// BenchmarkWriterBacklog queues small batches, as a server does as it releases
// its lock after each change, as fast as they come, to a SQLite store, and
// waits for the last: what one change costs the writer when changes come
// faster than the store applies them.
func BenchmarkWriterBacklog(b *testing.B) {
	st, err := store.OpenSQLite(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()
	w := Start(st, slog.Default(), nil, errFailed, errClosed)
	defer w.Stop()
	value := []byte(`{"kind":1,"raw":{"body":{"text":"hello"},"log_id":"1","message_id":"1","room_id":"general"},"rooms":["general"]}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		w.Queue(store.Batch{
			Entries: []store.Entry{
				{Kind: "room", ID: "general", Value: value},
				{Kind: "meta", ID: "counters", Value: value},
			},
			Records:  []store.Record{{LogID: apron.LogID(i + 1), Kind: store.KindMessage, RoomIDs: []string{"general"}, MessageID: strconv.Itoa(i), Raw: value}},
			Messages: []store.Message{{MessageID: strconv.Itoa(i), RoomID: "general", LogID: apron.LogID(i + 1), Value: value}},
		})
	}
	f := w.Fence()
	w.Queue(store.Batch{})
	if err := f.Wait(context.Background()); err != nil {
		b.Fatal(err)
	}
}
