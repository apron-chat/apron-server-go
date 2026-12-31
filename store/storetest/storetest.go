// Package storetest checks that an implementation of store.Store keeps
// what it is given and answers history as the package store documents:
// the conformance tests every backend passes, run by Run.
package storetest

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/store"
)

// Run runs the conformance tests on stores that open returns: each test
// opens a new, empty one. reopen, if set, closes a store and opens it
// again, for the tests of what a store keeps across a restart; nil skips
// them, as for a store kept in memory alone.
func Run(t *testing.T, open func(t *testing.T) store.Store, reopen func(t *testing.T, s store.Store) store.Store) {
	t.Run("Entries", func(t *testing.T) { testEntries(t, open(t), reopen) })
	t.Run("History", func(t *testing.T) { testHistory(t, open(t)) })
	t.Run("Rewrites", func(t *testing.T) { testRewrites(t, open(t)) })
	t.Run("Messages", func(t *testing.T) { testMessages(t, open(t), reopen) })
}

func apply(t *testing.T, s store.Store, b store.Batch) {
	t.Helper()
	if err := s.Apply(context.Background(), b); err != nil {
		t.Fatal(err)
	}
}

func load(t *testing.T, s store.Store) map[string]string {
	t.Helper()
	got := make(map[string]string)
	if err := s.Load(context.Background(), func(e store.Entry) error {
		got[e.Kind+"/"+e.ID] = string(e.Value)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return got
}

// testEntries checks that a store keeps, replaces, and deletes entries.
func testEntries(t *testing.T, s store.Store, reopen func(*testing.T, store.Store) store.Store) {
	apply(t, s, store.Batch{Entries: []store.Entry{
		{Kind: "room", ID: "general", Value: []byte(`{"title":"General"}`)},
		{Kind: "user", ID: "1", Value: []byte(`{}`)},
		{Kind: "user", ID: "2", Value: []byte(`{}`)},
	}})
	apply(t, s, store.Batch{Entries: []store.Entry{
		{Kind: "room", ID: "general", Value: []byte(`{"title":"Ops"}`)},
		{Kind: "user", ID: "1"},
	}})
	want := map[string]string{"room/general": `{"title":"Ops"}`, "user/2": `{}`}
	if got := load(t, s); !reflect.DeepEqual(got, want) {
		t.Fatalf("entries = %v, want %v", got, want)
	}
	if reopen != nil {
		s = reopen(t, s)
		if got := load(t, s); !reflect.DeepEqual(got, want) {
			t.Fatalf("reopened entries = %v, want %v", got, want)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

// record is a record of the test history: a message snapshot of room,
// or of two rooms for a move.
func record(id int64, kind store.Kind, message string, rooms ...string) store.Record {
	return store.Record{
		LogID: apron.LogID(id), Kind: kind, RoomIDs: rooms, MessageID: message,
		Raw: fmt.Appendf(nil, `{"log_id":"%d"}`, id),
	}
}

// ids are the log_ids of records.
func ids(records []store.Record) []int64 {
	got := make([]int64, len(records))
	for i, r := range records {
		got[i] = int64(r.LogID)
	}
	return got
}

// history is a test history: in room a, records 10 to 19, each a message
// but 15, a membership; 20, a move of message 12 from a to b; in room b,
// records 21 to 25.
func history() []store.Record {
	var records []store.Record
	for id := int64(10); id < 20; id++ {
		if id == 15 {
			records = append(records, record(id, store.KindMembership, "", "a"))
			continue
		}
		records = append(records, record(id, store.KindMessage, fmt.Sprint(id), "a"))
	}
	move := record(20, store.KindMessage, "12", "a", "b")
	move.PrevLogID = 12
	records = append(records, move)
	for id := int64(21); id <= 25; id++ {
		records = append(records, record(id, store.KindMessage, fmt.Sprint(id), "b"))
	}
	return records
}

// testHistory checks history slices: bounds, direction, limit, rooms
// merged with a move once, kinds, and MaxBytes.
func testHistory(t *testing.T, s store.Store) {
	defer s.Close()
	ctx := context.Background()
	records := history()
	// Out of order, in two batches, as a store may be given them.
	apply(t, s, store.Batch{Records: records[8:]})
	apply(t, s, store.Batch{Records: records[:8]})
	at := apron.At
	cases := []struct {
		name string
		p    store.HistoryParams
		want []int64
		more bool
	}{
		{"whole log newest", store.HistoryParams{AllRooms: true, Limit: 3}, []int64{23, 24, 25}, true},
		{"whole log oldest", store.HistoryParams{AllRooms: true, After: at(0), Limit: 3}, []int64{10, 11, 12}, true},
		{"whole log all", store.HistoryParams{AllRooms: true}, ids(records), false},
		{"no rooms", store.HistoryParams{Limit: 3}, nil, false},
		{"room a newest", store.HistoryParams{RoomIDs: []string{"a"}, Limit: 2}, []int64{19, 20}, true},
		{"room b from after", store.HistoryParams{RoomIDs: []string{"b"}, After: at(0), Limit: 2}, []int64{20, 21}, true},
		{"bounds inclusive", store.HistoryParams{RoomIDs: []string{"a"}, After: at(12), Before: at(14)}, []int64{12, 13, 14}, false},
		{"bounds backward", store.HistoryParams{RoomIDs: []string{"a"}, Before: at(14), Limit: 2}, []int64{13, 14}, true},
		{"one log_id", store.HistoryParams{RoomIDs: []string{"b"}, After: at(20), Before: at(20)}, []int64{20}, false},
		{"rooms merged, move once", store.HistoryParams{RoomIDs: []string{"a", "b"}, After: at(18), Limit: 4}, []int64{18, 19, 20, 21}, true},
		{"rooms merged backward", store.HistoryParams{RoomIDs: []string{"b", "a"}, Before: at(21), Limit: 3}, []int64{19, 20, 21}, true},
		{"rooms merged exactly", store.HistoryParams{RoomIDs: []string{"a", "b"}, Limit: 16}, ids(records), false},
		{"unknown room", store.HistoryParams{RoomIDs: []string{"c"}, Limit: 5}, []int64{}, false},
		{"kinds", store.HistoryParams{RoomIDs: []string{"a"}, Kinds: []store.Kind{store.KindMembership}}, []int64{15}, false},
		{"kinds whole log", store.HistoryParams{AllRooms: true, Kinds: []store.Kind{store.KindMembership}, Limit: 1}, []int64{15}, false},
		{"empty bounds", store.HistoryParams{RoomIDs: []string{"a"}, After: at(30)}, []int64{}, false},
		{"floor backward", store.HistoryParams{RoomIDs: []string{"a"}, Floor: 18, Limit: 5}, []int64{18, 19, 20}, false},
		{"floor forward", store.HistoryParams{AllRooms: true, After: at(0), Floor: 24, Limit: 5}, []int64{24, 25}, false},
	}
	for _, c := range cases {
		got, err := s.History(ctx, c.p)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if g := ids(got.Records); !slices.Equal(g, c.want) || got.More != c.more {
			t.Errorf("%s: log_ids %v more %v, want %v more %v", c.name, g, got.More, c.want, c.more)
		}
		if len(got.Records) > 0 && (int64(got.FirstLogID) != c.want[0] || int64(got.LastLogID) != c.want[len(c.want)-1]) {
			t.Errorf("%s: first %d last %d", c.name, got.FirstLogID, got.LastLogID)
		}
	}
	// A record keeps what it was given.
	got, err := s.History(ctx, store.HistoryParams{RoomIDs: []string{"b"}, After: at(20), Before: at(20)})
	if err != nil {
		t.Fatal(err)
	}
	if want := records[10]; len(got.Records) != 1 || !reflect.DeepEqual(got.Records[0], want) {
		t.Fatalf("record 20 = %+v, want %+v", got.Records, want)
	}
	// Without Raw, the rest.
	got, err = s.History(ctx, store.HistoryParams{RoomIDs: []string{"a"}, Limit: 1, WithoutRaw: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Records) != 1 || got.Records[0].Raw != nil || got.Records[0].MessageID != "12" || len(got.Records[0].RoomIDs) != 2 {
		t.Fatalf("without raw = %+v", got.Records)
	}
	// MaxBytes keeps at least one record, from the end the slice starts at.
	size := len(records[0].Raw)
	got, err = s.History(ctx, store.HistoryParams{RoomIDs: []string{"a"}, After: at(0), Limit: 5, MaxBytes: 2*size + 1})
	if err != nil {
		t.Fatal(err)
	}
	if g := ids(got.Records); !slices.Equal(g, []int64{10, 11}) || !got.More {
		t.Errorf("max bytes forward: %v more %v", g, got.More)
	}
	got, err = s.History(ctx, store.HistoryParams{RoomIDs: []string{"b"}, Limit: 5, MaxBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	if g := ids(got.Records); !slices.Equal(g, []int64{25}) || !got.More {
		t.Errorf("max bytes backward: %v more %v", g, got.More)
	}
	// Records by log_id, those held, in order, each once.
	byID, err := s.Records(ctx, 21, 99, 12, 21)
	if err != nil {
		t.Fatal(err)
	}
	if g := ids(byID); !slices.Equal(g, []int64{12, 21}) {
		t.Errorf("records = %v", g)
	}
	// A message's records, wherever they are.
	of, err := s.MessageRecords(ctx, "12")
	if err != nil {
		t.Fatal(err)
	}
	if g := ids(of); !slices.Equal(g, []int64{12, 20}) {
		t.Errorf("message records = %v", g)
	}
	if of, err = s.MessageRecords(ctx, "13", "12", "99"); err != nil {
		t.Fatal(err)
	}
	if g := ids(of); !slices.Equal(g, []int64{12, 13, 20}) {
		t.Errorf("records of messages 12, 13 = %v", g)
	}
}

// testRewrites checks that a record written again replaces it, and that
// a deleted one is gone from every room's log and its message's.
func testRewrites(t *testing.T, s store.Store) {
	defer s.Close()
	ctx := context.Background()
	records := history()
	apply(t, s, store.Batch{Records: records})
	redacted := records[2]
	redacted.Raw = []byte(`{"deleted":true}`)
	apply(t, s, store.Batch{Records: []store.Record{
		redacted,
		{LogID: 20},
		{LogID: 99}, // never held
	}})
	got, err := s.Records(ctx, 12, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || string(got[0].Raw) != `{"deleted":true}` {
		t.Fatalf("after the rewrite: %+v", got)
	}
	for _, room := range []string{"a", "b"} {
		h, err := s.History(ctx, store.HistoryParams{RoomIDs: []string{room}})
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(ids(h.Records), 20) {
			t.Errorf("room %s still holds the deleted record", room)
		}
	}
	of, err := s.MessageRecords(ctx, "12")
	if err != nil {
		t.Fatal(err)
	}
	if g := ids(of); !slices.Equal(g, []int64{12}) {
		t.Errorf("message records = %v", g)
	}
	whole, err := s.History(ctx, store.HistoryParams{AllRooms: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(whole.Records) != len(records)-1 {
		t.Errorf("the whole log holds %d records, want %d", len(whole.Records), len(records)-1)
	}
}

// testMessages checks that a store keeps messages, finds them by their
// remote IDs, and lets them go.
func testMessages(t *testing.T, s store.Store, reopen func(*testing.T, store.Store) store.Store) {
	ctx := context.Background()
	slack := store.Remote{Server: "slack", RoomID: "C1", MessageID: "1.1"}
	irc := store.Remote{Server: "irc", RoomID: "#a", MessageID: "x"}
	apply(t, s, store.Batch{Messages: []store.Message{
		{MessageID: "10", RoomID: "a", LogID: 10, Value: []byte(`{"n":1}`), Remotes: []store.Remote{slack}},
		{MessageID: "11", RoomID: "a", LogID: 11, Value: []byte(`{"n":2}`), Remotes: []store.Remote{slack, irc}},
		{MessageID: "12", RoomID: "b", LogID: 20, Value: []byte(`{"n":3}`)},
	}})
	if reopen != nil {
		s = reopen(t, s)
	}
	defer s.Close()
	got, err := s.Messages(ctx, "12", "99", "11", "12")
	if err != nil || len(got) != 2 {
		t.Fatalf("messages 11, 12, 99: %+v %v", got, err)
	}
	if m := got[0]; m.MessageID != "11" || m.RoomID != "a" || m.LogID != 11 || string(m.Value) != `{"n":2}` || len(m.Remotes) != 2 || !slices.Contains(m.Remotes, irc) || !slices.Contains(m.Remotes, slack) {
		t.Fatalf("message 11 = %+v", m)
	}
	if m := got[1]; m.MessageID != "12" || len(m.Remotes) != 0 {
		t.Fatalf("message 12 = %+v", m)
	}
	if got, err := s.Remote(ctx, slack); err != nil || !slices.Equal(got, []string{"10", "11"}) {
		t.Fatalf("remote %v = %v %v", slack, got, err)
	}
	if got, err := s.RemoteMessages(ctx, "irc"); err != nil || !slices.Equal(got, []string{"11"}) {
		t.Fatalf("remote messages of irc = %v %v", got, err)
	}
	// A message saved again with other remote IDs is found by those
	// alone; a deleted one by none.
	apply(t, s, store.Batch{Messages: []store.Message{
		{MessageID: "11", RoomID: "b", LogID: 30, Value: []byte(`{"n":4}`), Remotes: []store.Remote{irc}},
		{MessageID: "10"},
	}})
	if got, err := s.Remote(ctx, slack); err != nil || len(got) != 0 {
		t.Fatalf("remote %v after = %v %v", slack, got, err)
	}
	if got, err := s.Remote(ctx, irc); err != nil || !slices.Equal(got, []string{"11"}) {
		t.Fatalf("remote %v after = %v %v", irc, got, err)
	}
	page, err := s.ScanMessages(ctx, "", 1)
	if err != nil || len(page) != 1 || page[0].MessageID != "11" || page[0].LogID != 30 {
		t.Fatalf("first page = %+v %v", page, err)
	}
	page, err = s.ScanMessages(ctx, "11", 10)
	if err != nil || len(page) != 1 || page[0].MessageID != "12" {
		t.Fatalf("second page = %+v %v", page, err)
	}
}
