package aprond

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/apron-chat/apron-server-go/apron"
	archivefmt "github.com/apron-chat/apron-server-go/apron/archive"
	"github.com/apron-chat/apron-server-go/aprond/archive"
	"github.com/apron-chat/apron-server-go/aprond/internal/accounts"
	"github.com/apron-chat/apron-server-go/aprond/internal/users"
	"github.com/apron-chat/apron-server-go/store"
)

// archiveSource writes a history with every kind of record into a memory
// store: messages, an edit, reactions, a deletion, a thread, a private
// room, a move into the thread, and a guest who leaves, retired; and
// returns the store, once its server stopped, and the rooms.
func archiveSource(t *testing.T) (store.Store, []string) {
	t.Helper()
	st := store.NewMemory()
	_, httpServer, stop := startWithStore(t, st, filepath.Join(t.TempDir(), "uploads"))
	owner, _ := dialOrigin(t, httpServer, testPasskeyOrigin)
	registerTestPasskey(t, owner, newTestAuthenticator(t))
	guest := dialTestClient(t, httpServer)
	owner.drain(t)

	hello, _ := save(t, owner, "hello", map[string]any{"body": map[string]any{"text": "Hello <world> & all"}})
	guest.drain(t)
	react(t, guest, "react", hello, "👍")
	owner.drain(t)
	save(t, owner, "edit", map[string]any{"message_id": hello, "body": map[string]any{"text": "Hello, edited"}})
	guest.drain(t)
	reply, _ := save(t, guest, "reply", map[string]any{"body": map[string]any{"text": "a reply"}, "reply_to": map[string]any{"message_id": hello}})
	owner.drain(t)
	gone, _ := save(t, owner, "gone", map[string]any{"body": map[string]any{"text": "Secret"}})
	guest.drain(t)
	owner.request(t, "message", "delete", map[string]any{"room_id": "general", "message_id": gone, "deleted": true})
	guest.drain(t)
	thread, _ := saveRoom(t, owner, "thread", map[string]any{"parent_room_id": "general", "description": "Hello thread"})
	guest.drain(t)
	owner.request(t, "message", "move", map[string]any{"message_id": hello, "room_id": thread, "body": map[string]any{"text": "Hello, moved"}})
	guest.drain(t)
	ops, _ := saveRoom(t, owner, "ops", map[string]any{"title": "Ops", "private": true})
	save(t, owner, "secret", map[string]any{"room_id": ops, "body": map[string]any{"text": "ops only"}})
	_ = reply
	owner.drain(t)
	guest.drain(t)
	_ = guest.ws.Close(websocket.StatusNormalClosure, "bye")
	expectMembership(t, owner, "general", guest.userID, false)
	owner.expectQuiet(t)
	stop()
	return st, []string{"general", thread, ops}
}

// exported is the archive archive.Export writes of st, at a fixed time.
func exported(t *testing.T, st store.Store) []byte {
	t.Helper()
	var b bytes.Buffer
	if _, err := archive.Export(context.Background(), st, &b, archive.ExportOptions{Server: "wss://chat.example/ws", Now: time.UnixMilli(1e12)}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// opener opens an archive held in memory.
func opener(b []byte) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
}

// roomHistory is every record of each room the store holds, from its
// history_log_id on, raw.
func roomHistory(t *testing.T, st store.Store, ids []string) map[string][]string {
	t.Helper()
	entries, err := storedEntries(st)
	if err != nil {
		t.Fatal(err)
	}
	history := make(map[string][]string)
	for _, id := range ids {
		raw := entries[entryRoom][id]
		if raw == nil {
			t.Fatalf("no room %s", id)
		}
		page, err := st.History(context.Background(), store.HistoryParams{RoomIDs: []string{id}})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range page.Records {
			history[id] = append(history[id], string(r.Raw))
		}
	}
	return history
}

func TestArchiveRoundTrip(t *testing.T) {
	src, ids := archiveSource(t)
	first := exported(t, src)
	if !bytes.HasPrefix(first, []byte(`{"apron_archive":1,"server":"wss://chat.example/ws","exported_at":"2001-09-09T01:46:40.000Z"}`+"\n")) {
		t.Fatalf("header: %s", first[:bytes.IndexByte(first, '\n')])
	}
	// Every line is an archive's part, which package archive reads back.
	whole, err := archivefmt.Read(bytes.NewReader(first))
	if err != nil {
		t.Fatal(err)
	}
	if len(whole.Rooms) != len(ids) {
		t.Fatalf("archive rooms: %d, want %d", len(whole.Rooms), len(ids))
	}

	for name, dst := range map[string]func(t *testing.T) store.Store{
		// A store nothing wrote.
		"empty": func(*testing.T) store.Store { return store.NewMemory() },
		// A new server's, whose general room the archive's replaces.
		"new server": func(t *testing.T) store.Store {
			st := store.NewMemory()
			_, _, stop := startWithStore(t, st, filepath.Join(t.TempDir(), "uploads"))
			stop()
			return st
		},
	} {
		t.Run(name, func(t *testing.T) {
			st := dst(t)
			report, err := archive.Import(context.Background(), st, opener(first), archive.ImportOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(report.Rooms, []string{"general", ids[2], ids[1]}) && len(report.Rooms) != 3 || len(report.Skipped) != 0 || report.Invalid != 0 || report.Duplicates != 0 {
				t.Fatalf("report: %+v", report)
			}
			if report.Placeholders != 2 {
				t.Errorf("placeholders: %d, want the owner and the guest", report.Placeholders)
			}
			// Placeholders hold their user_ids without reserving them.
			if entries, err := storedEntries(st); err != nil || len(entries[accounts.UsedKind]) != 0 {
				t.Errorf("user_ids reserved: %v, %v", entries[accounts.UsedKind], err)
			}
			if got, want := roomHistory(t, st, ids), roomHistory(t, src, ids); !reflect.DeepEqual(got, want) {
				t.Fatalf("history after import:\n%v\nwant\n%v", got, want)
			}
			// The import's export is the export it imported, but for the
			// guest who left, whom the source keeps nothing of but their
			// records, and who has a placeholder here.
			again := exported(t, st)
			var kept []string
			for line := range strings.Lines(string(again)) {
				if !strings.HasPrefix(line, `{"users":[{"user_id":"guest_2"}]}`) {
					kept = append(kept, line)
				}
			}
			if strings.Join(kept, "") != string(first) {
				t.Fatalf("export after import:\n%s\nwant\n%s", again, first)
			}
			// Exported again from where it is imported, it is the same.
			copied := store.NewMemory()
			if _, err := archive.Import(context.Background(), copied, opener(again), archive.ImportOptions{}); err != nil {
				t.Fatal(err)
			}
			if third := exported(t, copied); !bytes.Equal(third, again) {
				t.Fatalf("export after import:\n%s\nwant\n%s", third, again)
			}

			// Again, it finds the rooms here, and adds nothing.
			report, err = archive.Import(context.Background(), st, opener(first), archive.ImportOptions{})
			if err != nil || len(report.Rooms) != 0 || len(report.Skipped) != 3 || report.Records != 0 {
				t.Fatalf("import again: %+v, %v", report, err)
			}

			// A server serves the history imported, and its messages.
			app, httpServer, _ := startWithStore(t, st, filepath.Join(t.TempDir(), "uploads"))
			c := dialTestClient(t, httpServer)
			page := historyPage(t, c, ids[1], map[string]any{"limit": 100})
			messages := records(t, page, "messages")
			if len(messages) == 0 {
				t.Fatalf("thread history: %v", page)
			}
			moved := messages[len(messages)-1].(map[string]any)
			if moved["prev_room_id"] != "general" {
				t.Fatalf("moved message: %v", moved)
			}
			c.request(t, "reactions", "react", map[string]any{"message_id": moved["message_id"], "emojis": []any{"🎉"}})
			app.mu.RLock()
			m := app.rooms.Message(moved["message_id"].(string))
			app.mu.RUnlock()
			if m == nil || m.RoomID() != ids[1] || len(m.Reactions()) != 2 {
				t.Fatalf("imported message: %+v", m)
			}
		})
	}
}

func TestArchiveImportCollision(t *testing.T) {
	src, ids := archiveSource(t)
	first := exported(t, src)
	st := store.NewMemory()
	if _, err := archive.Import(context.Background(), st, opener(first), archive.ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	before := roomHistory(t, st, ids)
	// Another general, whose records the store holds others at: each
	// moves to a free log_id, and every ID that names one follows it. A
	// user whose ID cannot be an account here gets another.
	other := bytes.ReplaceAll(first, []byte(`"general"`), []byte(`"general-2"`))
	other = bytes.ReplaceAll(other, []byte(`"guest_2"`), []byte(`"~guest"`))
	report, err := archive.Import(context.Background(), st, opener(other), archive.ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(report.Rooms, []string{"general-2"}) || len(report.Skipped) != 2 || report.Duplicates != 0 || len(report.Moved) != report.Records {
		t.Fatalf("report: %+v", report)
	}
	if !reflect.DeepEqual(report.Renamed, map[string]string{"~guest": "imported-guest"}) {
		t.Fatalf("renamed: %v", report.Renamed)
	}
	// What the store held is as it was.
	if after := roomHistory(t, st, ids); !reflect.DeepEqual(after, before) {
		t.Fatalf("history after import:\n%v\nwant\n%v", after, before)
	}
	moved := roomHistory(t, st, []string{"general-2"})["general-2"]
	if len(moved) != len(before["general"]) {
		t.Fatalf("general-2: %d records, want %d", len(moved), len(before["general"]))
	}
	text := strings.Join(moved, "\n")
	for from, to := range report.Moved {
		if strings.Contains(text, `"`+strconv.FormatInt(int64(from), 10)+`"`) {
			t.Errorf("general-2 still names %d, moved to %d:\n%s", from, to, text)
		}
	}
	if !strings.Contains(text, `"user_id":"imported-guest"`) || strings.Contains(text, "~guest") {
		t.Errorf("general-2's records name the renamed user as:\n%s", text)
	}

	// A server serves the records moved, and their messages.
	app, httpServer, _ := startWithStore(t, st, filepath.Join(t.TempDir(), "uploads"))
	c := dialTestClient(t, httpServer)
	page := historyPage(t, c, "general-2", map[string]any{"limit": 100})
	var reply map[string]any
	for _, m := range records(t, page, "messages") {
		if m := m.(map[string]any); m["reply_to"] != nil {
			reply = m
		}
	}
	if reply == nil {
		t.Fatalf("no reply in %v", page)
	}
	// The message it replies to is the copy it imported, at the log_id it
	// moved to; it moved on into the thread the store holds, whose ID is
	// the archive's, as the thread was not imported.
	targetID := reply["reply_to"].(map[string]any)["message_id"].(string)
	movedFrom := false
	for _, to := range report.Moved {
		movedFrom = movedFrom || strconv.FormatInt(int64(to), 10) == targetID
	}
	app.mu.RLock()
	target := app.rooms.Message(targetID)
	author := app.users.Get("imported-guest")
	app.mu.RUnlock()
	if !movedFrom || target == nil || target.RoomID() != ids[1] {
		t.Fatalf("replied-to message %s: moved %v, found %v", targetID, movedFrom, target != nil)
	}
	if author == nil || author.Owner != users.ImportOwner {
		t.Fatalf("renamed author %+v", author)
	}
}

func TestArchiveSkipsInvalid(t *testing.T) {
	src, _ := archiveSource(t)
	first := exported(t, src)
	lines := strings.SplitAfter(string(first), "\n")
	// A line that is not JSON, a record without its log_id, one past what
	// a log_id may be, and one far past now.
	future := apron.LogIDAt(time.Now().Add(48 * time.Hour))
	broken := lines[0] + "not json\n" +
		`{"messages":[{"room_id":"general","message_id":"x","from":{"user_id":"a"}}]}` + "\n" +
		`{"messages":[{"room_id":"general","log_id":"9007199254740993","message_id":"9007199254740993","from":{"user_id":"a"},"body":{"text":"x"}}]}` + "\n" +
		`{"messages":[{"room_id":"general","log_id":"` + future.String() + `","message_id":"` + future.String() + `","from":{"user_id":"a"},"body":{"text":"x"}}]}` + "\n" +
		strings.Join(lines[1:], "")
	st := store.NewMemory()
	report, err := archive.Import(context.Background(), st, opener([]byte(broken)), archive.ImportOptions{})
	if err != nil || report.Invalid < 4 || len(report.Rooms) != 3 {
		t.Fatalf("report: %+v, %v", report, err)
	}
	// A server starts on what it imported.
	app, _, _ := startWithStore(t, st, filepath.Join(t.TempDir(), "uploads"))

	// A placeholder that is gone reserves its user_id: its imported
	// messages are still its own.
	app.mu.Lock()
	defer app.mu.Unlock()
	placeholder := app.users.Get("guest_1")
	if placeholder == nil || placeholder.Owner != users.ImportOwner || !app.idTakenLocked("GUEST_1") {
		t.Fatalf("placeholder %+v", placeholder)
	}
	app.retireLocked(placeholder)
	if !app.idTakenLocked("guest_1") && app.ids.Claim("guest_1", app.idTakenLocked) {
		t.Fatal("the user_id of a placeholder that is gone was assigned again")
	}
}

// updateArchive writes testdata/archive/aprond.jsonl again: the archive
// of archiveSource's history, which apron-server-cloudflare's tests import
// (packages/archive/test/fixtures/aprond.jsonl there).
var updateArchive = flag.Bool("update-archive", false, "write testdata/archive/aprond.jsonl again")

// archiveRecords are the records of an archive's lines, each as its
// canonical JSON, sorted.
func archiveRecords(t *testing.T, b []byte) []string {
	t.Helper()
	var all []string
	for line := range bytes.Lines(b) {
		var arrays map[string]jsontext.Value
		if json.Unmarshal(bytes.TrimSpace(line), &arrays) != nil {
			continue
		}
		for _, key := range []string{"rooms", "messages", "reactions", "memberships"} {
			var list []jsontext.Value
			if json.Unmarshal(arrays[key], &list) != nil {
				continue
			}
			for _, raw := range list {
				canonical := slices.Clone(raw)
				if err := canonical.Canonicalize(); err != nil {
					t.Fatal(err)
				}
				all = append(all, string(canonical))
			}
		}
	}
	slices.Sort(all)
	return slices.Compact(all)
}

// storedEntries are the entries st holds, by kind and ID.
func storedEntries(st store.Reader) (map[string]map[string]jsontext.Value, error) {
	entries := make(map[string]map[string]jsontext.Value)
	err := st.Load(context.Background(), func(e store.Entry) error {
		if entries[e.Kind] == nil {
			entries[e.Kind] = make(map[string]jsontext.Value)
		}
		entries[e.Kind][e.ID] = jsontext.Value(e.Value)
		return nil
	})
	return entries, err
}

func TestArchiveFixture(t *testing.T) {
	path := filepath.Join("testdata", "archive", "aprond.jsonl")
	if *updateArchive {
		src, _ := archiveSource(t)
		if err := os.WriteFile(path, exported(t, src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// An archive an earlier aprond wrote imports, and exports again as it
	// was.
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	st := store.NewMemory()
	report, err := archive.Import(context.Background(), st, opener(b), archive.ImportOptions{})
	if err != nil || len(report.Rooms) != 3 || report.Invalid != 0 {
		t.Fatalf("import: %+v, %v", report, err)
	}
	if got, want := archiveRecords(t, exported(t, st)), archiveRecords(t, b); !reflect.DeepEqual(got, want) {
		t.Fatalf("records exported again:\n%v\nwant\n%v", got, want)
	}
}

// TestArchiveFromCloudflare imports archives that apron-server-cloudflare's
// exportArchive wrote (testdata/archive/cloudflare-export.ts), and serves
// their history.
func TestArchiveFromCloudflare(t *testing.T) {
	paths, _ := filepath.Glob(filepath.Join("testdata", "archive", "cloudflare-*.jsonl"))
	if len(paths) == 0 {
		t.Fatal("no archives of apron-server-cloudflare's")
	}
	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			whole, err := archivefmt.Read(bytes.NewReader(b))
			if err != nil {
				t.Fatal(err)
			}
			want := archiveRecords(t, b)
			st := store.NewMemory()
			report, err := archive.Import(context.Background(), st, opener(b), archive.ImportOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if len(report.Rooms) != len(whole.Rooms) || len(report.Skipped) != 0 || report.Invalid != 0 || report.Records != len(want) || report.Placeholders == 0 {
				t.Fatalf("report: %+v, want %d rooms and %d records", report, len(whole.Rooms), len(want))
			}
			// Exported again, it holds the same records.
			if got := archiveRecords(t, exported(t, st)); !reflect.DeepEqual(got, want) {
				t.Fatalf("records exported again:\n%v\nwant\n%v", got, want)
			}
			// A server serves them: each public room's history is the
			// archive's records of it, and each room lists its members.
			_, httpServer, _ := startWithStore(t, st, filepath.Join(t.TempDir(), "uploads"))
			c := dialTestClient(t, httpServer)
			for id, room := range whole.Rooms {
				if room.Private {
					continue
				}
				page := historyPage(t, c, id, map[string]any{"limit": 1000})
				n := 0
				for _, key := range []string{"rooms", "messages", "reactions", "memberships"} {
					n += len(records(t, page, key))
				}
				if n == 0 {
					t.Errorf("room %s: no history served", id)
				}
			}
		})
	}
}

// brokenStore is a memory store whose Apply fails from its nth call on.
type brokenStore struct {
	*store.Memory
	calls, failFrom int
}

func (b *brokenStore) Apply(ctx context.Context, batch store.Batch) error {
	b.calls++
	if b.failFrom > 0 && b.calls >= b.failFrom {
		return errors.New("the disk is full")
	}
	return b.Memory.Apply(ctx, batch)
}

// An import that fails part of the way leaves a store no server starts
// on, and that no export reads, until an import of the same archive
// finishes it: into a new server's store, whose general room it replaces,
// and into one whose records some of the archive's collide with.
func TestArchiveImportResumes(t *testing.T) {
	batches := archive.ImportOptions{BatchRecords: 3}
	src, ids := archiveSource(t)
	first := exported(t, src)
	other := bytes.ReplaceAll(first, []byte(`"general"`), []byte(`"general-2"`))
	for name, tc := range map[string]struct {
		dst     func(t *testing.T) *store.Memory
		archive []byte
		rooms   []string
	}{
		"new server": {func(t *testing.T) *store.Memory {
			st := store.NewMemory()
			_, _, stop := startWithStore(t, st, filepath.Join(t.TempDir(), "uploads"))
			stop()
			return st
		}, first, ids},
		"collisions": {func(t *testing.T) *store.Memory {
			st := store.NewMemory()
			if _, err := archive.Import(context.Background(), st, opener(first), batches); err != nil {
				t.Fatal(err)
			}
			return st
		}, other, []string{"general-2"}},
	} {
		t.Run(name, func(t *testing.T) {
			// What an import that does not fail writes.
			whole := tc.dst(t)
			want, err := archive.Import(context.Background(), whole, opener(tc.archive), batches)
			if err != nil {
				t.Fatal(err)
			}
			for failFrom := 2; ; failFrom++ {
				st := tc.dst(t)
				broken := &brokenStore{Memory: st, failFrom: failFrom}
				if _, err := archive.Import(context.Background(), broken, opener(tc.archive), batches); err == nil {
					if failFrom < 4 {
						t.Fatalf("an import of several batches succeeded failing from batch %d", failFrom)
					}
					break // it wrote every batch before failFrom
				}
				if _, err := archive.Export(context.Background(), st, io.Discard, archive.ExportOptions{}); !errors.Is(err, ErrImportUnfinished) {
					t.Fatalf("export of an unfinished import: %v", err)
				}
				config := DefaultConfig()
				config.WebAuthn = testWebAuthn(t)
				config.Store, config.UploadDir, config.Extensions = st, filepath.Join(t.TempDir(), "uploads"), defaults()
				if app, err := openTest(config); !errors.Is(err, ErrImportUnfinished) {
					if app != nil {
						_ = app.Shutdown(context.Background())
					}
					t.Fatalf("a server on an unfinished import: %v", err)
				}
				if _, err := archive.Import(context.Background(), st, opener(other[:len(other)/2]), batches); !errors.Is(err, ErrImportUnfinished) {
					t.Fatalf("import of another archive over an unfinished one: %v", err)
				}
				report, err := archive.Import(context.Background(), st, opener(tc.archive), batches)
				if err != nil || !report.Resumed || !slices.Equal(report.Rooms, want.Rooms) || !maps.Equal(report.Moved, want.Moved) {
					t.Fatalf("failing from batch %d, the import again: %+v, %v; want %+v", failFrom, report, err, want)
				}
				if got, want := roomHistory(t, st, tc.rooms), roomHistory(t, whole, tc.rooms); !reflect.DeepEqual(got, want) {
					t.Fatalf("failing from batch %d, history after the import again:\n%v\nwant\n%v", failFrom, got, want)
				}
				if got, want := exported(t, st), exported(t, whole); !bytes.Equal(got, want) {
					t.Fatalf("failing from batch %d, export:\n%s\nwant\n%s", failFrom, got, want)
				}
				startWithStore(t, st, filepath.Join(t.TempDir(), "uploads"))
			}
		})
	}
}
