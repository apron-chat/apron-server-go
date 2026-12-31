package store

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
)

// BenchmarkSQLiteApply applies batches the size of new messages' (each
// message's record and state, and an entry, such as its room's), as the
// server's store writer does, one transaction each.
func BenchmarkSQLiteApply(b *testing.B) {
	raw := []byte(`{"body":{"text":"hello, everyone in the room"},"from":{"user_id":"guest_1"},"log_id":"1795817355191","message_id":"1795817355191","room_id":"general"}`)
	value := []byte(`{"from":{"user_id":"guest_1"},"log_id":1795817355191,"owner":"guest_1","room_id":"general"}`)
	for _, size := range []int{1, 16} {
		b.Run(fmt.Sprintf("messages=%d", size), func(b *testing.B) {
			st, err := OpenSQLite(filepath.Join(b.TempDir(), "bench.db"))
			if err != nil {
				b.Fatal(err)
			}
			defer st.Close()
			b.ReportAllocs()
			next := apron.LogID(0)
			for b.Loop() {
				batch := Batch{Entries: []Entry{{Kind: "room", ID: "general", Value: value}}}
				for range size {
					next++
					id := fmt.Sprint(next)
					batch.Records = append(batch.Records, Record{LogID: next, Kind: KindMessage, RoomIDs: []string{"general"}, MessageID: id, Raw: raw})
					batch.Messages = append(batch.Messages, Message{MessageID: id, RoomID: "general", LogID: next, Value: value})
				}
				if err := st.Apply(context.Background(), batch); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkSQLiteHistory reads pages of 100 records of a room of 100,000,
// its newest and its oldest, and of the whole log.
func BenchmarkSQLiteHistory(b *testing.B) {
	st, err := OpenSQLite(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()
	raw := make([]byte, 300)
	for i := range raw {
		raw[i] = 'x'
	}
	const n = 100_000
	for start := 0; start < n; start += 1000 {
		var batch Batch
		for i := start; i < start+1000; i++ {
			batch.Records = append(batch.Records, Record{LogID: apron.LogID(i + 1), Kind: KindMessage, RoomIDs: []string{"general"}, MessageID: fmt.Sprint(i + 1), Raw: raw})
		}
		if err := st.Apply(context.Background(), batch); err != nil {
			b.Fatal(err)
		}
	}
	ctx := context.Background()
	for name, p := range map[string]HistoryParams{
		"room/newest": {RoomIDs: []string{"general"}, Limit: 100},
		"room/oldest": {RoomIDs: []string{"general"}, After: apron.At(0), Limit: 100},
		"log/newest":  {AllRooms: true, Limit: 100},
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := st.History(ctx, p); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
