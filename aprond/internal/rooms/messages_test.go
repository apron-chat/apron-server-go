package rooms

import (
	"bytes"
	"encoding/json/jsontext"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/store"
)

func snapshot(t *Table[*user, *Message], m *Message, room, text string) (*roomlog.Record, []*Room[*user], bool) {
	logID := t.log.NextID()
	return t.Snapshot(m, &roomlog.Message{
		MessageID: m.ID(), LogID: roomlog.FormatID(logID), RoomID: room, From: m.From(),
		Body: &roomlog.Body{Text: text},
	}, logID)
}

// A snapshot names the previous one, and a move is logged in both rooms;
// it names the room it left only to those who may see that room.
func TestSnapshots(t *testing.T) {
	table := newTable()
	ada, bob := &user{id: "ada"}, &user{id: "bob"}
	general := table.Create("general", nil, false, "", roomlog.RoomRecord{})
	ops := table.Create("", nil, false, "", roomlog.RoomRecord{})
	secret := table.Create("", nil, true, "", roomlog.RoomRecord{})
	join(t, table, general, ada, bob)
	join(t, table, secret, ada)
	m := table.NewMessage("1", ada.from(), "ada")
	first, rooms, moved := snapshot(table, m, general.ID(), "hi")
	if moved || len(rooms) != 1 || strings.Contains(string(first.Raw), "prev_") || first.Message != "1" {
		t.Fatalf("first snapshot %s in %d rooms, moved %v", first.Raw, len(rooms), moved)
	}
	if general.Active("ada") != first.ID {
		t.Error("posting did not make the sender active")
	}
	second, rooms, moved := snapshot(table, m, ops.ID(), "moved")
	if !moved || len(rooms) != 2 || m.RoomID() != ops.ID() || m.Arrival(ops.ID()) != second.ID || m.Arrival(general.ID()) != first.ID {
		t.Fatalf("move %s in %d rooms, moved %v", second.Raw, len(rooms), moved)
	}
	current := m.Current()
	if current.PrevLogID != roomlog.FormatID(first.ID) || current.PrevRoomID != general.ID() || current.Body.Text != "moved" {
		t.Errorf("move snapshot %s", second.Raw)
	}
	// Out of a private room into one more people see, the snapshot does not
	// name the private room.
	hidden := table.NewMessage("2", ada.from(), "ada")
	snapshot(table, hidden, secret.ID(), "secret")
	if table.Message("2") != hidden || table.VisibleMessage("2", ada) != hidden || table.VisibleMessage("2", bob) != nil || table.VisibleMessage("3", ada) != nil {
		t.Error("a message in a private room is visible to a non-member, or not kept")
	}
	if record, _, _ := snapshot(table, hidden, general.ID(), "out"); hidden.Current().PrevRoomID != "" {
		t.Errorf("a move out of a private room names it: %s", record.Raw)
	}
	table.Redact(hidden)
	for _, record := range hidden.Records() {
		if !strings.Contains(string(record.Raw), `"deleted":true`) || strings.Contains(string(record.Raw), "body") {
			t.Errorf("redacted snapshot %s", record.Raw)
		}
	}
}

// A deletion's Redact marks the message's records before it Redacted, and
// not its own; a restore, which the store does not tell, marks them again,
// and none of a message that is not deleted.
func TestRedactedRestored(t *testing.T) {
	table := newTable()
	ada := &user{id: "ada"}
	general := table.Create("general", nil, false, "", roomlog.RoomRecord{})
	deleted, edited := table.NewMessage("1", ada.from(), "ada"), table.NewMessage("2", ada.from(), "ada")
	snapshot(table, deleted, general.ID(), "hi")
	snapshot(table, deleted, general.ID(), "hi, edited")
	logID := table.log.NextID()
	table.Snapshot(deleted, &roomlog.Message{MessageID: "1", LogID: roomlog.FormatID(logID), RoomID: general.ID(), From: deleted.From(), Deleted: true}, logID)
	table.Redact(deleted)
	snapshot(table, edited, general.ID(), "there")
	snapshot(table, edited, general.ID(), `"deleted":true, it says`)
	redacted := func(m *Message) []bool {
		var marks []bool
		for _, record := range m.Records() {
			marks = append(marks, record.Redacted)
		}
		return marks
	}
	if got := redacted(deleted); !slices.Equal(got, []bool{true, true, false}) {
		t.Fatalf("Redacted of the deleted message's records: %v", got)
	}

	entries := map[string]jsontext.Value{}
	records := map[int64]*roomlog.Record{}
	for _, m := range []*Message{deleted, edited} {
		entries[m.ID()] = MessageEntry(m).Value
		for _, record := range m.Records() {
			// As the store keeps it: without Redacted.
			records[record.ID] = &roomlog.Record{ID: record.ID, Kind: record.Kind, Raw: record.Raw, Rooms: record.Rooms}
		}
	}
	again := newTable()
	if _, err := again.RestoreMessages(entries, records); err != nil {
		t.Fatal(err)
	}
	if got := redacted(again.Message("1")); !slices.Equal(got, []bool{true, true, false}) {
		t.Errorf("Redacted of the deleted message's records restored: %v", got)
	}
	if got := redacted(again.Message("2")); !slices.Equal(got, []bool{false, false}) {
		t.Errorf("Redacted of the edited message's records restored: %v", got)
	}
}

// Reaction sets replace each other, are logged in the message's room, and
// are stored with the message.
func TestReactions(t *testing.T) {
	table := newTable()
	ada, bob := &user{id: "ada"}, &user{id: "bob"}
	general := table.Create("general", nil, false, "", roomlog.RoomRecord{})
	m := table.NewMessage("1", ada.from(), "ada")
	snapshot(table, m, general.ID(), "hi")
	table.Entries()
	record, r := table.React(m, bob.from(), []string{"👍", "❤️"})
	if r != general || record.Kind != roomlog.KindReactions || general.Log().Latest() != record.ID {
		t.Fatalf("reactions %s in %v", record.Raw, r)
	}
	if !m.SameEmojis("bob", []string{"❤️", "👍"}) || m.SameEmojis("bob", []string{"👍"}) {
		t.Error("SameEmojis is not set equality")
	}
	table.React(m, ada.from(), []string{"👍"})
	table.React(m, ada.from(), nil)
	if got := m.Reactions(); len(got) != 1 || got[0].From.UserID != "bob" || !slices.Equal(m.Emojis("bob"), []string{"👍", "❤️"}) {
		t.Errorf("reactions %+v", got)
	}
	entry := MessageEntry(m)
	// The room's entry changes too, with its latest record.
	entries := slices.DeleteFunc(table.Entries(), func(e store.Entry) bool { return e.Kind != MessageEntryKind })
	if len(entries) != 1 || !bytes.Equal(entries[0].Value, entry.Value) || table.Entries() != nil {
		t.Errorf("reacting stored %d messages, want the message once", len(entries))
	}
	records := map[int64]*roomlog.Record{}
	for _, record := range m.Records() {
		records[record.ID] = record
	}
	again := newTable()
	if _, err := again.RestoreMessages(map[string]jsontext.Value{m.ID(): entry.Value}, records); err != nil {
		t.Fatal(err)
	}
	restored := again.Message(m.ID())
	if restored == nil {
		t.Fatal("the message was not restored")
	}
	if stored := MessageEntry(restored); !bytes.Equal(stored.Value, entry.Value) {
		t.Errorf("message is stored again as\n%s\nwant\n%s", stored.Value, entry.Value)
	}
	gone := newTable()
	if _, err := gone.RestoreMessages(map[string]jsontext.Value{m.ID(): entry.Value}, nil); err != nil || gone.Message(m.ID()) != nil {
		t.Error("a message without its records was restored")
	}
}

// Reactions lists the sets in the order their users began them, which a
// change to a set keeps and clearing it ends, not by user_id; and so does
// a message restored from its entry, or from an entry that lags behind its
// records.
func TestReactionsOrder(t *testing.T) {
	table := newTable()
	ada, bob, cay := &user{id: "ada"}, &user{id: "bob"}, &user{id: "cay"}
	general := table.Create("general", nil, false, "", roomlog.RoomRecord{})
	m := table.NewMessage("1", ada.from(), "ada")
	snapshot(table, m, general.ID(), "hi")
	order := func(m *Message) []string {
		var ids []string
		for _, set := range m.Reactions() {
			ids = append(ids, set.From.UserID)
		}
		return ids
	}
	table.React(m, bob.from(), []string{"🎉"})
	table.React(m, ada.from(), []string{"👍"})
	stale := MessageEntry(m)
	table.React(m, bob.from(), []string{"🎉", "👍"})
	table.React(m, cay.from(), []string{"❤️"})
	if got := order(m); !slices.Equal(got, []string{"bob", "ada", "cay"}) {
		t.Fatalf("order %v, want bob, ada, cay", got)
	}
	table.React(m, bob.from(), nil)
	table.React(m, bob.from(), []string{"🎉"})
	want := []string{"ada", "cay", "bob"}
	if got := order(m); !slices.Equal(got, want) {
		t.Fatalf("after bob cleared his set and began another: %v, want %v", got, want)
	}
	records := map[int64]*roomlog.Record{}
	for _, r := range general.Log().Since(0, 1<<30) {
		records[r.ID] = r
	}
	for name, entry := range map[string]jsontext.Value{"lagging": stale.Value, "current": MessageEntry(m).Value} {
		restored := newTable()
		if _, err := restored.RestoreMessages(map[string]jsontext.Value{"1": entry}, records); err != nil {
			t.Fatal(err)
		}
		if got := order(restored.Message("1")); !slices.Equal(got, want) {
			t.Errorf("restored from the %s entry: %v, want %v", name, got, want)
		}
	}
	// An entry of a store before sets kept their beginning restores its
	// sets as older than any other, by user_id.
	old := newTable()
	old.Create("general", nil, false, "", roomlog.RoomRecord{})
	entry := jsontext.Value(`{"from":{"user_id":"ada"},"log_id":` + roomlog.FormatID(m.Records()[0].ID) + `,"owner":"ada","room_id":"general",` +
		`"reactions":{"cay":{"from":{"user_id":"cay"},"emojis":["❤️"]},"bob":{"from":{"user_id":"bob"},"emojis":["🎉"]}}}`)
	if _, err := old.RestoreMessages(map[string]jsontext.Value{"1": entry}, map[int64]*roomlog.Record{m.Records()[0].ID: m.Records()[0]}); err != nil {
		t.Fatal(err)
	}
	restored := old.Message("1")
	old.React(restored, ada.from(), []string{"👍"})
	if got := order(restored); !slices.Equal(got, []string{"bob", "cay", "ada"}) {
		t.Errorf("from an older store: %v, want bob, cay, ada", got)
	}
}

// A message's IDs on remote networks are stored with it, in order, and
// restored.
func TestRemoteIDs(t *testing.T) {
	table := newTable()
	general := table.Create("general", nil, false, "", roomlog.RoomRecord{})
	ada := &user{id: "ada"}
	m := table.NewMessage("1", ada.from(), "ada")
	snapshot(table, m, general.ID(), "hi")
	table.Entries()
	ids := []Remote{
		{RemoteID: RemoteID{"irc://x", "#a", ""}},
		{RemoteID: RemoteID{"https://y", "C1", "17.2"}},
		{RemoteID: RemoteID{"https://y", "C1", "17.3"}, Part: 1},
		{RemoteID: RemoteID{"https://y", "C1", "F1"}, Kind: "file"},
	}
	for _, id := range ids {
		table.AddRemote(m, id)
	}
	entries := slices.DeleteFunc(table.Entries(), func(e store.Entry) bool { return e.Kind != MessageEntryKind })
	if len(entries) != 1 || !strings.Contains(string(entries[0].Value), `"remotes":[{"link":"irc://x","room":"#a","message":""},`+
		`{"link":"https://y","room":"C1","message":"17.2"},{"link":"https://y","room":"C1","message":"17.3","part":1},`+
		`{"link":"https://y","room":"C1","message":"F1","kind":"file"}]`) {
		t.Fatalf("stored %v", entries)
	}
	records := map[int64]*roomlog.Record{}
	for _, record := range m.Records() {
		records[record.ID] = record
	}
	again := newTable()
	if _, err := again.RestoreMessages(map[string]jsontext.Value{m.ID(): entries[0].Value}, records); err != nil {
		t.Fatal(err)
	}
	if got := again.Message(m.ID()).Remotes(); !slices.Equal(got, ids) {
		t.Fatalf("restored %v", got)
	}
}

// A message with many reaction sets stores its entry for reactions at most
// once every EntryDelay; restored from an entry that lags behind, it has
// the reactions its records logged since.
func TestManyReactionsLag(t *testing.T) {
	table := newTable()
	general := table.Create("general", nil, false, "", roomlog.RoomRecord{})
	ada := &user{id: "ada"}
	m := table.NewMessage("1", ada.from(), "ada")
	snapshot(table, m, general.ID(), "hot")
	var reactors []*user
	for i := range LaterReactions + 2 {
		reactors = append(reactors, &user{id: "u" + strings.Repeat("x", i)})
	}
	for _, u := range reactors[:LaterReactions] {
		table.React(m, u.from(), []string{"👍"})
	}
	messages := func(entries []store.Entry) []store.Entry {
		return slices.DeleteFunc(entries, func(e store.Entry) bool { return e.Kind != MessageEntryKind })
	}
	start := time.Now()
	// Up to LaterReactions sets, each reaction stores the entry at once.
	if got := messages(table.EntriesDue(start)); len(got) != 1 {
		t.Fatalf("stored %d message entries, want 1", len(got))
	}
	stale := MessageEntry(m)
	table.React(m, reactors[LaterReactions].from(), []string{"🎉"})
	table.React(m, reactors[0].from(), nil)
	table.React(m, reactors[1].from(), []string{"❤️"})
	if got := messages(table.EntriesDue(start)); len(got) != 0 {
		t.Fatalf("stored %d message entries at once, want none", len(got))
	}
	if got := messages(table.EntriesDue(start.Add(EntryDelay))); len(got) != 1 {
		t.Fatalf("stored %d message entries after the delay, want 1", len(got))
	}
	want := m.Reactions()
	records := map[int64]*roomlog.Record{}
	for _, r := range general.Log().Since(0, 1<<30) {
		records[r.ID] = r
	}
	for name, entry := range map[string]jsontext.Value{"lagging": stale.Value, "current": MessageEntry(m).Value} {
		restored := newTable()
		if _, err := restored.RestoreMessages(map[string]jsontext.Value{"1": entry}, records); err != nil {
			t.Fatal(err)
		}
		if got := restored.Message("1").Reactions(); !reflect.DeepEqual(got, want) {
			t.Errorf("restored from the %s entry: %d sets, want %d", name, len(got), len(want))
		}
	}
}

// The restored messages of one author share its ext, as a live author's
// do, rather than keep a copy each; another author's is its own.
func TestRestoredAuthorsShared(t *testing.T) {
	table := newTable()
	general := table.Create("general", nil, false, "", roomlog.RoomRecord{})
	remote := func(id, server string) roomlog.Author {
		return roomlog.Author{UserID: id, Name: id, Ext: map[string]jsontext.Value{"remote": jsontext.Value(`{"server":"` + server + `"}`)}}
	}
	authors := []roomlog.Author{remote("ada@irc", "irc://x"), remote("ada@irc", "irc://x"), remote("bob@irc", "irc://x")}
	entries := map[string]jsontext.Value{}
	records := map[int64]*roomlog.Record{}
	for i, from := range authors {
		m := table.NewMessage(strconv.Itoa(i+1), from, from.UserID)
		snapshot(table, m, general.ID(), "hi")
		for _, record := range m.Records() {
			records[record.ID] = record
		}
		entries[m.ID()] = MessageEntry(m).Value
	}
	again := newTable()
	if _, err := again.RestoreMessages(entries, records); err != nil {
		t.Fatal(err)
	}
	ext := func(id string) uintptr { return reflect.ValueOf(again.Message(id).From().Ext).Pointer() }
	if ext("1") != ext("2") || ext("1") == ext("3") {
		t.Fatalf("ext maps %x %x %x: want the first two shared", ext("1"), ext("2"), ext("3"))
	}
	if from := again.Message("3").From(); !reflect.DeepEqual(from, authors[2]) {
		t.Fatalf("restored %+v", from)
	}
}

// A restore finds a message's snapshots from the current one its entry
// names, each naming the one before; past one that is gone, as retention
// can leave a moved message's, and in records stored before they named it,
// by the message_id they carry, or as an entry of such a store lists them.
// It leaves out, and returns, a record that is no message snapshot, and
// leaves out one later than the current snapshot.
func TestRestoreSnapshots(t *testing.T) {
	table := newTable()
	general := table.Create("general", nil, false, "", roomlog.RoomRecord{})
	m := table.NewMessage("1", roomlog.Author{UserID: "ada"}, "ada")
	for _, text := range []string{"one", "two", "three", "four"} {
		snapshot(table, m, general.ID(), text)
	}
	kept := m.Records()
	for i, record := range kept {
		want := int64(0)
		if i > 0 {
			want = kept[i-1].ID
		}
		if record.Prev != want {
			t.Fatalf("snapshot %d names %d as the previous one, want %d", i, record.Prev, want)
		}
	}
	entry := MessageEntry(m).Value
	odd := func(id int64, raw string) *roomlog.Record {
		return &roomlog.Record{ID: id, Kind: roomlog.KindMessage, Raw: jsontext.Value(raw), Rooms: []string{general.ID()}}
	}
	last := kept[3].ID
	later := `{"body":{"text":"later"},"from":{"user_id":"ada"},"log_id":"` + roomlog.FormatID(last+10) + `","message_id":"1","room_id":"general"}`
	for _, c := range []struct {
		name       string
		entry      jsontext.Value
		keep       []int
		noPrev     bool
		odd        []*roomlog.Record
		want       []int
		unreadable []int64
	}{
		{name: "chained", keep: []int{0, 1, 2, 3}, want: []int{0, 1, 2, 3}},
		{name: "stored before prev", keep: []int{0, 1, 2, 3}, noPrev: true, want: []int{0, 1, 2, 3}},
		{name: "listed", entry: jsontext.Value(string(entry[:len(entry)-1]) + `,"records":[` + roomlog.FormatID(kept[0].ID) + `,` + roomlog.FormatID(kept[1].ID) + `,` + roomlog.FormatID(kept[2].ID) + `,` + roomlog.FormatID(last) + `]}`),
			keep: []int{0, 1, 2, 3}, noPrev: true, want: []int{0, 1, 2, 3}},
		{name: "past a gap", keep: []int{0, 2, 3}, want: []int{0, 2, 3}},
		{name: "current gone", keep: []int{0, 1, 2}, want: []int{0, 1, 2}},
		{name: "unreadable", keep: []int{0, 1, 2, 3}, odd: []*roomlog.Record{odd(last+1, `"x"`), odd(last+2, `{"message_id":1}`)},
			want: []int{0, 1, 2, 3}, unreadable: []int64{last + 1, last + 2}},
		{name: "later", keep: []int{0, 1, 2, 3}, odd: []*roomlog.Record{odd(last+10, later)}, want: []int{0, 1, 2, 3}},
		{name: "none kept", want: nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			records := map[int64]*roomlog.Record{}
			for _, i := range c.keep {
				// As the store keeps it: without Message or Redacted.
				r := kept[i]
				records[r.ID] = &roomlog.Record{ID: r.ID, Kind: r.Kind, Raw: r.Raw, Rooms: r.Rooms, Prev: r.Prev}
				if c.noPrev {
					records[r.ID].Prev = 0
				}
			}
			for _, r := range c.odd {
				records[r.ID] = r
			}
			if c.entry == nil {
				c.entry = entry
			}
			again := newTable()
			unreadable, err := again.RestoreMessages(map[string]jsontext.Value{"1": c.entry}, records)
			if err != nil || !slices.Equal(unreadable, c.unreadable) {
				t.Fatalf("unreadable %v, %v; want %v", unreadable, err, c.unreadable)
			}
			restored := again.Message("1")
			if c.want == nil {
				if restored != nil {
					t.Fatal("a message none of whose records is kept was restored")
				}
				return
			}
			var got, want []int64
			for _, r := range restored.Records() {
				got = append(got, r.ID)
			}
			for _, i := range c.want {
				want = append(want, kept[i].ID)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("records %v, want %v", got, want)
			}
			if text := restored.Current().Body.Text; text != []string{"one", "two", "three", "four"}[c.want[len(c.want)-1]] {
				t.Fatalf("current %q", text)
			}
		})
	}
}
