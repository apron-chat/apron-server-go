package aprond

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"
	"regexp"
	"slices"
	"strconv"
	"testing"

	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/aprond/internal/rooms"
	"github.com/apron-chat/apron-server-go/store"
)

// testdata/stored-log.jsonl holds the record, room, and message entries a
// server stored before rooms, records, and messages had typed shapes
// (roomlog), after storedLogScenario. Each is stored again byte for byte,
// but as store format 4 has them (formatFour).

func loadStoredLog(t *testing.T) []store.Entry {
	t.Helper()
	file, err := os.Open("testdata/stored-log.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var entries []store.Entry
	lines := bufio.NewScanner(file)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var line struct{ Kind, ID, Value string }
		if err := json.Unmarshal(lines.Bytes(), &line, json.MatchCaseInsensitiveNames(true)); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, store.Entry{Kind: line.Kind, ID: line.ID, Value: []byte(line.Value)})
	}
	return entries
}

// recordsField is the list of a message's snapshots in its entry, which
// stores before format 4 kept.
var recordsField = regexp.MustCompile(`,"records":\[[0-9,]*\]`)

// prevLogID is the prev_log_id of a snapshot in its record's entry.
var prevLogID = regexp.MustCompile(`^\{"kind":1,.*"prev_log_id":"([0-9]+)"`)

// formatFour is entries as format 4 stores them: message entries without
// records, and the record of each snapshot with a prev_log_id with it as
// prev too.
func formatFour(entries []store.Entry) []store.Entry {
	for i, e := range entries {
		switch e.Kind {
		case entryMessage:
			entries[i].Value = recordsField.ReplaceAll(e.Value, nil)
		case roomlog.EntryKind:
			if prev := prevLogID.FindSubmatch(e.Value); prev != nil {
				value := slices.Clone(e.Value[:len(e.Value)-1])
				entries[i].Value = append(append(append(value, `,"prev":`...), prev[1]...), '}')
			}
		}
	}
	return entries
}

// storedLogScenario makes rooms, a private room and a thread, messages
// with mentions, ext, and a reply, reactions set and cleared, a read
// cursor, a rename, a move, a deletion, a room edit, a leave, and a
// message whose body carries embeds and members the server does not know.
func storedLogScenario(t *testing.T, app *Server, a, b *testClient) {
	n := 0
	do := func(c *testClient, method string, params map[string]any) map[string]any {
		n++
		_, result := c.request(t, method, "r"+strconv.Itoa(n), params)
		return result
	}
	ops := do(a, "room_set", map[string]any{"title": "Ops <&>", "description": "Ops talk", "ext": map[string]any{"x": map[string]any{"n": jsontext.Value("12345678901234567890")}}})["room_id"]
	do(b, "room_join", map[string]any{"room_id": ops})
	priv := do(a, "room_set", map[string]any{"title": "Secret", "private": true})["room_id"]
	thread := do(a, "room_set", map[string]any{"parent_room_id": ops, "description": "A thread\nsecond line"})["room_id"]
	first := do(a, "message", map[string]any{"room_id": ops, "body": map[string]any{"text": "hi @b", "mentions": []any{b.userID}, "format": "markdown"}, "ext": map[string]any{"y": true}})["message_id"]
	do(b, "message", map[string]any{"room_id": ops, "body": map[string]any{"text": "re"}, "reply_to": map[string]any{"message_id": first}})
	do(b, "reactions", map[string]any{"message_id": first, "emojis": []any{"👍", "❤️"}})
	do(a, "reactions", map[string]any{"message_id": first, "emojis": []any{"👍"}})
	do(a, "reactions", map[string]any{"message_id": first, "emojis": []any{}})
	b.write(t, map[string]any{"method": "activity", "params": map[string]any{"room_id": ops, "read_message_id": first}})
	do(b, "me", map[string]any{"name": "Bea"})
	do(b, "message", map[string]any{"room_id": ops, "body": map[string]any{"text": "named"}})
	do(a, "message", map[string]any{"message_id": first, "room_id": thread, "body": map[string]any{"text": "moved"}})
	m3 := do(a, "message", map[string]any{"room_id": priv, "body": map[string]any{"text": "secret"}})["message_id"]
	do(a, "message", map[string]any{"message_id": m3, "room_id": priv, "deleted": true})
	do(a, "room_set", map[string]any{"room_id": ops, "title": "Ops 2", "description": "Ops talk"})
	do(b, "room_leave", map[string]any{"room_id": ops})
	// A message body keeps what the server does not know, and the server
	// adds embed_ids to its embeds.
	media := do(a, "room_set", map[string]any{"title": "Media"})["room_id"]
	do(a, "message", map[string]any{"room_id": media, "body": map[string]any{
		"text": "see", "format": "plain", "mentions": []any{}, "color": "red", "zz": map[string]any{"b": 1, "a": []any{true, nil}},
		"embeds": []any{map[string]any{"kind": "link", "url": "https://example.com/", "title": "Example"}, map[string]any{"kind": "upload", "name": "a.txt"}},
	}, "ext": map[string]any{"b": "x", "a": jsontext.Value(`{"z":1,"y":2}`)}})
	if err := app.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// logIDPattern matches the log_ids in stored entries, which depend on
// when they were made.
var logIDPattern = regexp.MustCompile(`1[0-9]{12}`)

// normalizeLogIDs renames each log_id in entries by its rank, so that
// entries made at other times compare.
func normalizeLogIDs(entries []store.Entry) map[string]string {
	var ids []string
	for _, e := range entries {
		ids = append(ids, logIDPattern.FindAllString(e.ID+" "+string(e.Value), -1)...)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	rename := func(text string) string {
		return logIDPattern.ReplaceAllStringFunc(text, func(id string) string {
			i, _ := slices.BinarySearch(ids, id)
			return "#" + strconv.Itoa(i)
		})
	}
	normalized := make(map[string]string, len(entries))
	for _, e := range entries {
		normalized[e.Kind+"/"+rename(e.ID)] = rename(string(e.Value))
	}
	return normalized
}

func TestStoredLogIsUnchanged(t *testing.T) {
	want := normalizeLogIDs(formatFour(loadStoredLog(t)))
	mem := store.NewMemory()
	config := DefaultConfig()
	config.Store = mem
	app, httpServer := newTestServer(t, config)
	storedLogScenario(t, app, dialTestClient(t, httpServer), dialTestClient(t, httpServer))
	var entries []store.Entry
	for _, e := range legacyEntries(mem) {
		switch e.Kind {
		case roomlog.EntryKind, entryRoom, entryMessage:
			entries = append(entries, e)
		}
	}
	got := normalizeLogIDs(entries)
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s is stored as\n%s\nwant\n%s", key, got[key], value)
		}
	}
	if len(got) != len(want) {
		t.Errorf("%d entries stored, want %d", len(got), len(want))
	}
}

func TestStoredShapesRoundTrip(t *testing.T) {
	entries := loadStoredLog(t)
	records := make(map[string]jsontext.Value)
	stored := make(map[string]jsontext.Value)
	messages := make(map[string]jsontext.Value)
	for _, e := range entries {
		switch e.Kind {
		case roomlog.EntryKind:
			records[e.ID] = e.Value
		case entryRoom:
			stored[e.ID] = e.Value
		case entryMessage:
			messages[e.ID] = e.Value
		}
	}
	stripped := make(map[string][]byte, len(messages))
	for _, e := range formatFour(slices.Clone(entries)) {
		if e.Kind == entryMessage {
			stripped[e.ID] = e.Value
		}
	}
	// Rooms are restored with every member they name, and stored again.
	log := roomlog.NewLog(store.NewMemory())
	table := rooms.NewTable[*userState](log, holdMessage)
	if err := table.Restore(stored); err != nil {
		t.Fatal(err)
	}
	table.RestoreMembers(func(_ *roomState, id string) (*userState, bool) { return newUserState(id, ""), true })
	for id, value := range stored {
		if again := rooms.Entry(table.Get(id)).Value; !bytes.Equal(again, value) {
			t.Errorf("room %s is stored again as\n%s\nwant\n%s", id, again, value)
		}
	}
	legacy, err := roomlog.LegacyRecords(records)
	if err != nil {
		t.Fatal(err)
	}
	// Messages are stored again as the store's own (format 5), without the
	// list of their records, each record naming its message.
	rows, migrated, _, err := table.MigrateHistory(messages, legacy)
	if err != nil {
		t.Fatal(err)
	}
	byMessage := make(map[string][]int64)
	for _, row := range rows {
		if row.Kind == store.KindMessage {
			byMessage[row.MessageID] = append(byMessage[row.MessageID], int64(row.LogID))
		}
	}
	if len(migrated) != len(messages) {
		t.Fatalf("%d messages migrated, want %d", len(migrated), len(messages))
	}
	for _, row := range migrated {
		id := row.MessageID
		if !bytes.Equal(row.Value, stripped[id]) {
			t.Errorf("message %s is stored again as\n%s\nwant\n%s", id, row.Value, stripped[id])
		}
		var listed struct {
			Records []int64 `json:"records"`
		}
		_ = json.Unmarshal(messages[id], &listed)
		if !slices.Equal(byMessage[id], listed.Records) {
			t.Errorf("message %s has the records %v, want %v as its entry listed", id, byMessage[id], listed.Records)
		}
	}
	for _, row := range rows {
		record := legacy[int64(row.LogID)]
		var kept struct {
			Raw      jsontext.Value `json:"raw"`
			Rooms    []string       `json:"rooms"`
			Link     string         `json:"link,omitzero"`
			LinkRoom string         `json:"link_room,omitzero"`
		}
		_ = json.Unmarshal(records[formatID(int64(row.LogID))], &kept)
		if !bytes.Equal(row.Raw, kept.Raw) || !slices.Equal(row.RoomIDs, kept.Rooms) || row.Link != kept.Link || row.LinkRoom != kept.LinkRoom {
			t.Errorf("record %d is stored again as %+v, want %+v", row.LogID, row, kept)
		}
		var shape any
		switch record.Kind {
		case roomlog.KindRoom:
			shape = new(roomlog.RoomRecord)
		case roomlog.KindMembership:
			shape = new(roomlog.Membership)
		case roomlog.KindReactions:
			shape = new(roomlog.Reactions)
		case roomlog.KindMessage:
			shape = new(roomlog.Message)
		}
		if err := json.Unmarshal(record.Raw, shape); err != nil {
			t.Fatal(err)
		}
		if again := encodeJSON(shape); !bytes.Equal(again, record.Raw) {
			t.Errorf("record %d encodes again as\n%s\nwant\n%s", record.ID, again, record.Raw)
		}
	}
}
