package roomlog

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"github.com/apron-chat/apron-server-go/apron"
	"slices"
	"strings"
	"testing"
)

func ids(records []*Record) []int64 {
	var out []int64
	for _, r := range records {
		out = append(out, r.ID)
	}
	return out
}

// twoRooms logs records 1–6 in rooms a and b; 4 is a move snapshot in both.
func twoRooms() (*Log, *Timeline, *Timeline) {
	l := NewLog()
	a, b := NewTimeline("a", 1, 0), NewTimeline("b", 2, 0)
	for _, step := range []struct {
		id    int64
		rooms []*Timeline
	}{{1, []*Timeline{a}}, {2, []*Timeline{b}}, {3, []*Timeline{a}}, {4, []*Timeline{a, b}}, {5, []*Timeline{b}}, {6, []*Timeline{a}}} {
		l.Append(New(step.id, KindMessage, map[string]any{"log_id": FormatID(step.id)}), step.rooms...)
	}
	return l, a, b
}

func TestPage(t *testing.T) {
	_, a, b := twoRooms()
	for _, tc := range []struct {
		name  string
		rooms []*Timeline
		q     Query
		want  []int64
		more  bool
	}{
		{"latest", []*Timeline{a, b}, Query{Limit: 3, MaxBytes: 1 << 20}, []int64{4, 5, 6}, true},
		{"all once", []*Timeline{a, b}, Query{Limit: 10, MaxBytes: 1 << 20}, []int64{1, 2, 3, 4, 5, 6}, false},
		{"after", []*Timeline{a, b}, Query{After: 2, HasAfter: true, Limit: 2, MaxBytes: 1 << 20}, []int64{2, 3}, true},
		{"before", []*Timeline{a}, Query{Before: 4, HasBefore: true, Limit: 2, MaxBytes: 1 << 20}, []int64{3, 4}, true},
		{"one log_id", []*Timeline{b}, Query{After: 4, HasAfter: true, Before: 4, HasBefore: true, Limit: 10, MaxBytes: 1 << 20}, []int64{4}, false},
		{"bytes keep one", []*Timeline{a, b}, Query{Limit: 10, MaxBytes: 1}, []int64{6}, true},
		{"bytes from after", []*Timeline{a, b}, Query{After: 0, HasAfter: true, Limit: 10, MaxBytes: 1}, []int64{1}, true},
	} {
		page, more := Page(tc.rooms, tc.q)
		if got := ids(page); !slices.Equal(got, tc.want) || more != tc.more {
			t.Errorf("%s: page %v more %v, want %v %v", tc.name, got, more, tc.want, tc.more)
		}
	}
	if a.Latest() != 6 || b.Latest() != 5 || a.Created() != 1 {
		t.Fatalf("latest %d %d, created %d", a.Latest(), b.Latest(), a.Created())
	}
	if got := ids(a.Since(3, 10)); !slices.Equal(got, []int64{4, 6}) {
		t.Fatalf("Since(3) = %v", got)
	}
	if got := ids(a.Since(0, 2)); !slices.Equal(got, []int64{4, 6}) {
		t.Fatalf("Since(0, 2) = %v", got)
	}
}

func TestFeedAndEntries(t *testing.T) {
	l, _, _ := twoRooms()
	if l.Last() != 6 {
		t.Fatalf("Last = %d", l.Last())
	}
	records, changed := l.After(2, 2)
	if got := ids(records); !slices.Equal(got, []int64{3, 4}) {
		t.Fatalf("After(2, 2) = %v", got)
	}
	if got := l.records[3].Rooms; !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("a move snapshot's rooms are %v", got)
	}
	if entries := l.Entries(); len(entries) != 6 || len(l.Entries()) != 0 {
		t.Fatalf("Entries gave %d, then more", len(entries))
	}
	l.Append(New(7, KindRoom, RoomRecord{RoomID: "a", LogID: "7"}))
	select {
	case <-changed:
	default:
		t.Fatal("an append left followers waiting")
	}
	if entries := l.Entries(); len(entries) != 1 || string(entries[0].Value) != `{"kind":0,"raw":{"log_id":"7","room_id":"a"},"rooms":[]}` {
		t.Fatalf("entries %v", entries)
	}
}

func TestRedact(t *testing.T) {
	l := NewLog()
	r := New(5, KindMessage, map[string]any{
		"message_id": "5", "log_id": "5", "room_id": "a", "from": Author{UserID: "ada", Name: "Ada"},
		"body": map[string]any{"text": "oops"}, "ext": map[string]any{"x": 1}, "reply_to": map[string]any{"message_id": "3"},
	})
	r.Prev = 4
	l.Redact(r, true)
	const want = `{"deleted":true,"from":{"name":"Ada","user_id":"ada"},"log_id":"5","message_id":"5","reply_to":{"message_id":"3"},"room_id":"a"}`
	if string(r.Raw) != want || !r.Redacted {
		t.Fatalf("redacted %s, %v, want %s", r.Raw, r.Redacted, want)
	}
	// It is stored with the previous snapshot it names, which a restore
	// reads back.
	entries := l.Entries()
	if len(entries) != 1 || !strings.HasSuffix(string(entries[0].Value), `,"prev":4}`) {
		t.Fatalf("a redaction is stored as %v", entries)
	}
	restored, err := NewLog().Restore(map[string]jsontext.Value{entries[0].ID: entries[0].Value}, func(string) *Timeline { return nil })
	if err != nil || restored[5] == nil || restored[5].Prev != 4 {
		t.Fatalf("restored %v, %v", restored[5], err)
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
	l, _, _ := twoRooms()
	entries := make(map[string][]byte)
	for _, e := range l.Entries() {
		entries[e.ID] = e.Value
	}
	restored := NewLog()
	// a's entry was stored at its record 3, b's at its latest.
	a, b := NewTimeline("a", 1, 3), NewTimeline("b", 2, 5)
	values := make(map[string]jsontext.Value, len(entries))
	for id, v := range entries {
		values[id] = v
	}
	if _, err := restored.Restore(values, func(id string) *Timeline {
		return map[string]*Timeline{"a": a, "b": b}[id]
	}); err != nil {
		t.Fatal(err)
	}
	if a.Latest() != 6 || b.Latest() != 5 {
		t.Fatalf("restored latest %d %d, want 6 5", a.Latest(), b.Latest())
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

// A move snapshot that one of its rooms discarded is restored only into
// the other, which keeps it.
func TestRestoreDiscardedMove(t *testing.T) {
	l, a, b := twoRooms()
	// a keeps from 5 on; 4, the move, is b's alone now.
	a.Discard(5)
	entries := make(map[string]jsontext.Value)
	for _, e := range l.Entries() {
		entries[e.ID] = e.Value
	}
	restored := NewLog()
	ra, rb := NewTimeline("a", 1, 6), NewTimeline("b", 2, 5)
	ra.RestoreRetained(a.Retained())
	if _, err := restored.Restore(entries, func(id string) *Timeline {
		return map[string]*Timeline{"a": ra, "b": rb}[id]
	}); err != nil {
		t.Fatal(err)
	}
	if got := ids(ra.Since(0, 10)); !slices.Equal(got, []int64{6}) {
		t.Errorf("a restored %v, want [6]", got)
	}
	if got := ids(rb.Since(0, 10)); !slices.Equal(got, []int64{2, 4, 5}) {
		t.Errorf("b restored %v, want [2 4 5]", got)
	}
	_ = b
}
