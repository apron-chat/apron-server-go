package roomlog

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/store"
)

func ids(records []*Record, _ ...error) []int64 {
	if records == nil {
		return []int64{}
	}
	var out []int64
	for _, r := range records {
		out = append(out, r.ID)
	}
	return out
}

// twoRooms logs records 1–6 in rooms a and b; 4 is a move snapshot in both.
// With applied, the store has them all, as once the writer applied them;
// otherwise the log holds them, as before.
func twoRooms(applied bool) (*Log, *Timeline, *Timeline) {
	st := store.NewMemory()
	l := NewLog(st)
	a, b := NewTimeline("a", 1, 0), NewTimeline("b", 2, 0)
	for _, step := range []struct {
		id    int64
		rooms []*Timeline
	}{{1, []*Timeline{a}}, {2, []*Timeline{b}}, {3, []*Timeline{a}}, {4, []*Timeline{a, b}}, {5, []*Timeline{b}}, {6, []*Timeline{a}}} {
		l.Append(New(step.id, KindMessage, map[string]any{"log_id": FormatID(step.id)}), step.rooms...)
	}
	if applied {
		apply(l, st)
	}
	return l, a, b
}

// apply writes what the log changed to st as batch 1, and lets go of it.
func apply(l *Log, st *store.Memory) {
	_ = st.Apply(context.Background(), store.Batch{Records: l.Entries(1)})
	l.Applied(1)
}

func TestHistory(t *testing.T) {
	for _, applied := range []bool{false, true} {
		l, a, b := twoRooms(applied)
		if applied && l.Overlaid() != 0 {
			t.Fatalf("the log holds %d records the store has", l.Overlaid())
		}
		for _, tc := range []struct {
			name string
			p    store.HistoryParams
			want []int64
			more bool
		}{
			{"latest", store.HistoryParams{RoomIDs: []string{"a", "b"}, Limit: 3}, []int64{4, 5, 6}, true},
			{"all once", store.HistoryParams{RoomIDs: []string{"a", "b"}, Limit: 10}, []int64{1, 2, 3, 4, 5, 6}, false},
			{"after", store.HistoryParams{RoomIDs: []string{"a", "b"}, After: apron.At(2), Limit: 2}, []int64{2, 3}, true},
			{"before", store.HistoryParams{RoomIDs: []string{"a"}, Before: apron.At(4), Limit: 2}, []int64{3, 4}, true},
			{"one log_id", store.HistoryParams{RoomIDs: []string{"b"}, After: apron.At(4), Before: apron.At(4), Limit: 10}, []int64{4}, false},
			{"floor", store.HistoryParams{RoomIDs: []string{"a"}, Floor: 4, Limit: 10}, []int64{4, 6}, false},
			{"whole log", store.HistoryParams{AllRooms: true, Limit: 2}, []int64{5, 6}, true},
		} {
			page, more, _ := l.History(tc.p)
			if got := ids(page); !slices.Equal(got, tc.want) || more != tc.more {
				t.Errorf("applied %v, %s: page %v more %v, want %v %v", applied, tc.name, got, more, tc.want, tc.more)
			}
		}
		if a.Latest() != 6 || b.Latest() != 5 || a.Created() != 1 {
			t.Fatalf("latest %d %d, created %d", a.Latest(), b.Latest(), a.Created())
		}
		if got := ids(a.Since(l, 3, 10)); !slices.Equal(got, []int64{4, 6}) {
			t.Fatalf("Since(3) = %v", got)
		}
		if got := ids(a.Since(l, 0, 2)); !slices.Equal(got, []int64{4, 6}) {
			t.Fatalf("Since(0, 2) = %v", got)
		}
		if got, _ := a.IDs(l, 6, 0); !slices.Equal(got, []int64{1, 3, 4}) {
			t.Fatalf("IDs(6) = %v", got)
		}
		if nth, ok, _ := a.Newest(l, 2); !ok || nth != 4 {
			t.Fatalf("Newest(2) = %d %v", nth, ok)
		}
		if _, ok, _ := a.Newest(l, 4); ok {
			t.Fatal("Newest(4) of 4 records")
		}
	}
}

// A record rewritten, or forgotten, after the store has it reads as the
// log has it until the store applies it.
func TestOverlay(t *testing.T) {
	st := store.NewMemory()
	l, a, _ := twoRooms(false)
	l.store = st
	apply(l, st)
	r := l.Records(3)[0]
	l.Redact(r, true)
	l.Forget(map[int64]bool{1: true})
	if got := ids(a.Since(l, 0, 10)); !slices.Equal(got, []int64{3, 4, 6}) {
		t.Fatalf("a = %v", got)
	}
	if got := l.Records(1, 3); len(got) != 1 || !bytes.Contains(got[0].Raw, []byte(`"deleted":true`)) {
		t.Fatalf("records 1, 3 = %v", got)
	}
	records := l.Entries(2)
	if len(records) != 2 {
		t.Fatalf("entries %+v", records)
	}
	// Until batch 2 is applied, the store does not have them.
	if stored, _ := st.Records(context.Background(), 1); len(stored) != 1 {
		t.Fatal("the store applied batch 2 early")
	}
	l.Applied(1)
	if got := ids(a.Since(l, 0, 10)); !slices.Equal(got, []int64{3, 4, 6}) || l.Overlaid() != 2 {
		t.Fatalf("a = %v, %d held", got, l.Overlaid())
	}
	_ = st.Apply(context.Background(), store.Batch{Records: records})
	l.Applied(2)
	if got := ids(a.Since(l, 0, 10)); !slices.Equal(got, []int64{3, 4, 6}) || l.Overlaid() != 0 {
		t.Fatalf("a = %v, %d held", got, l.Overlaid())
	}
	if got := l.Records(3); len(got) != 1 || !bytes.Contains(got[0].Raw, []byte(`"deleted":true`)) {
		t.Fatalf("record 3 = %v", got)
	}
}

func TestFeedAndEntries(t *testing.T) {
	l, _, _ := twoRooms(false)
	if l.Last() != 6 {
		t.Fatalf("Last = %d", l.Last())
	}
	records, changed, _ := l.After(context.Background(), 2, 2)
	if got := ids(records); !slices.Equal(got, []int64{3, 4}) {
		t.Fatalf("After(2, 2) = %v", got)
	}
	if got := records[1].Rooms; !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("a move snapshot's rooms are %v", got)
	}
	if entries := l.Entries(1); len(entries) != 6 || len(l.Entries(2)) != 0 {
		t.Fatalf("Entries gave %d, then more", len(entries))
	}
	l.Append(New(7, KindRoom, RoomRecord{RoomID: "a", LogID: "7"}))
	select {
	case <-changed:
	default:
		t.Fatal("an append left followers waiting")
	}
	if entries := l.Entries(3); len(entries) != 1 || string(entries[0].Raw) != `{"log_id":"7","room_id":"a"}` || len(entries[0].RoomIDs) != 0 {
		t.Fatalf("entries %v", entries)
	}
}

func TestRedact(t *testing.T) {
	l := NewLog(store.NewMemory())
	r := New(5, KindMessage, map[string]any{
		"message_id": "5", "log_id": "5", "room_id": "a", "from": Author{UserID: "ada", Name: "Ada"},
		"body": map[string]any{"text": "oops"}, "ext": map[string]any{"x": 1}, "reply_to": map[string]any{"message_id": "3"},
	})
	r.Message, r.Prev = "5", 4
	l.Redact(r, true)
	const want = `{"deleted":true,"from":{"name":"Ada","user_id":"ada"},"log_id":"5","message_id":"5","reply_to":{"message_id":"3"},"room_id":"a"}`
	if string(r.Raw) != want || !r.Redacted {
		t.Fatalf("redacted %s, %v, want %s", r.Raw, r.Redacted, want)
	}
	// It is stored with the message and the previous snapshot it names.
	entries := l.Entries(1)
	if len(entries) != 1 || entries[0].PrevLogID != 4 || entries[0].MessageID != "5" {
		t.Fatalf("a redaction is stored as %+v", entries)
	}
	// A copy's, or a remote user's, remote goes with the rest of ext
	// (§4.13), while from keeps its user's: it is a user object, which
	// carries a remote user's remote in every record.
	r = New(6, KindMessage, map[string]any{
		"message_id": "6", "log_id": "6", "room_id": "a", "from": map[string]any{"user_id": "ada@irc.x", "ext": map[string]any{"remote": map[string]any{"server": "irc://x", "user_id": "ada"}}},
		"body": map[string]any{"text": "oops"}, "ext": map[string]any{"x": 1, "remote": map[string]any{"server": "irc://x", "message_id": "9"}},
	})
	l.Redact(r, false)
	const dropped = `{"deleted":true,"from":{"ext":{"remote":{"server":"irc://x","user_id":"ada"}},"user_id":"ada@irc.x"},"log_id":"6","message_id":"6","room_id":"a"}`
	if string(r.Raw) != dropped || r.Redacted {
		t.Fatalf("redacted %s, %v, want %s", r.Raw, r.Redacted, dropped)
	}
}

func TestShapesKeepUnknownMembers(t *testing.T) {
	const stored = `{"log_id":"1","room_id":"a","title":"A","topic":"old"}`
	var room RoomRecord
	if err := json.Unmarshal([]byte(stored), &room); err != nil {
		t.Fatal(err)
	}
	if room.Title != "A" || string(encode(room)) != stored {
		t.Fatalf("decoded %+v, encodes as %s", room, encode(room))
	}
	var author Author
	if err := json.Unmarshal([]byte(`{"avatar":"x","user_id":"ada"}`), &author); err != nil {
		t.Fatal(err)
	}
	if got := string(encode(author)); got != `{"user_id":"ada","avatar":"x"}` {
		t.Fatalf("author encodes as %s", got)
	}
	if got := string(encode(author.User())); got != `{"user_id":"ada","avatar":"x"}` {
		t.Fatalf("author's apron.User encodes as %s", got)
	}
	if got := string(encode(Author{UserID: "ada", Name: "Ada"}.User())); got != `{"user_id":"ada","name":"Ada"}` {
		t.Fatalf("author's apron.User encodes as %s", got)
	}
	m := NewMembership(9, "a", Author{UserID: "ada"}, false)
	if string(m.Raw) != `{"log_id":"9","members":[{"joined":false,"user":{"user_id":"ada"}}],"room_id":"a"}` {
		t.Fatalf("membership %s", m.Raw)
	}
}

// A room whose entry lags behind its records is restored with the
// latest_log_id of its latest record.
func TestRestoreLatest(t *testing.T) {
	l, _, _ := twoRooms(true)
	restored := NewLog(l.store)
	restored.RestoreLast()
	// a's entry was stored at its record 3, b's at its latest.
	a, b := NewTimeline("a", 1, 3), NewTimeline("b", 2, 5)
	a.RestoreLatest(restored)
	b.RestoreLatest(restored)
	if a.Latest() != 6 || b.Latest() != 5 || restored.Last() != 6 {
		t.Fatalf("restored latest %d %d, last %d, want 6 5 6", a.Latest(), b.Latest(), restored.Last())
	}
}

// bodyByMap is how a Body encoded before it read its members back without
// a map, which it must still encode as.
func bodyByMap(t *testing.T, b Body) []byte {
	t.Helper()
	raw, err := json.Marshal(b.Body)
	if err != nil {
		t.Fatal(err)
	}
	var members map[string]jsontext.Value
	if err := json.Unmarshal(raw, &members); err != nil {
		t.Fatal(err)
	}
	out, err := apron.Marshal(members)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A body encodes its members sorted by name, those it has no field for
// among them, and leaves out those it left out, as a map of them did.
func TestBodyEncoding(t *testing.T) {
	for _, raw := range []string{
		`{"text":"hi"}`,
		`{}`,
		`{"text":"","mentions":[],"embeds":[]}`,
		`{"format":"markdown","mentions":["bob"],"text":"**hi** <&>"}`,
		`{"zeta":1,"text":"x","alpha":{"b":[1,2]},"embeds":[{"type":"upload","url":"https://e.com/f"}],"mid":null}`,
		`{"text":"a é \"q\" \\ \n","é":"x","format":""}`,
	} {
		var b Body
		if err := json.Unmarshal([]byte(raw), &b); err != nil {
			t.Fatal(err)
		}
		got, err := apron.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		if want := bodyByMap(t, b); string(got) != string(want) {
			t.Errorf("%s encodes as\n%s\nwant\n%s", raw, got, want)
		}
	}
	built, err := apron.Marshal(Body{apron.Body{Text: "go", Mentions: []string{"a"}}})
	if err != nil || string(built) != `{"mentions":["a"],"text":"go"}` {
		t.Errorf("a body built in Go encodes as %s, %v", built, err)
	}
}

// BenchmarkMessageRecord encodes a message snapshot's record, as each save
// does.
func BenchmarkMessageRecord(b *testing.B) {
	snapshot := &Message{
		Body:  &Body{apron.Body{Text: "the quick brown fox jumps over the lazy dog", Format: "markdown", Mentions: []string{"bob"}}},
		From:  Author{UserID: "ada", Name: "Ada"},
		LogID: "1795817355191", MessageID: "1795817355191", RoomID: "general",
	}
	b.ReportAllocs()
	for range b.N {
		NewMessage(1795817355191, snapshot)
	}
}

// A move snapshot that one of its rooms discarded is read only from the
// other, which keeps it.
func TestDiscardedMove(t *testing.T) {
	l, a, b := twoRooms(true)
	// a keeps from 5 on; 4, the move, is b's alone now.
	if gone := ids(a.Discard(l, 5)); !slices.Equal(gone, []int64{1, 3, 4}) {
		t.Fatalf("discarded %v", gone)
	}
	l.Forget(map[int64]bool{1: true, 3: true})
	if got := ids(a.Since(l, 0, 10)); !slices.Equal(got, []int64{6}) {
		t.Errorf("a holds %v, want [6]", got)
	}
	if got := ids(b.Since(l, 0, 10)); !slices.Equal(got, []int64{2, 4, 5}) {
		t.Errorf("b holds %v, want [2 4 5]", got)
	}
}

// TrimBytes keeps at least one record, from the end the slice starts at.
func TestTrimBytes(t *testing.T) {
	records := []*Record{{ID: 1, Raw: []byte("aaaa")}, {ID: 2, Raw: []byte("bbbb")}, {ID: 3, Raw: []byte("cccc")}}
	for _, tc := range []struct {
		forward bool
		max     int
		want    []int64
		trimmed bool
	}{
		{true, 9, []int64{1, 2}, true},
		{false, 9, []int64{2, 3}, true},
		{true, 1, []int64{1}, true},
		{false, 1, []int64{3}, true},
		{true, 12, []int64{1, 2, 3}, false},
		{true, 0, []int64{1, 2, 3}, false},
	} {
		got, trimmed := TrimBytes(records, tc.forward, tc.max)
		if g := ids(got); !slices.Equal(g, tc.want) || trimmed != tc.trimmed {
			t.Errorf("TrimBytes(forward %v, %d) = %v %v, want %v %v", tc.forward, tc.max, g, trimmed, tc.want, tc.trimmed)
		}
	}
}
