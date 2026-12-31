package aprond

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/aprond/internal/users"
	"github.com/apron-chat/apron-server-go/store"
)

func storedFormatOf(t *testing.T, st store.Store) string {
	t.Helper()
	var format string
	_ = st.Load(context.Background(), func(e store.Entry) error {
		if e.Kind == entryMeta && e.ID == entryFormat {
			format = string(e.Value)
		}
		return nil
	})
	return format
}

// A new store says its format; one without, as every server before
// format versions wrote, is format 1, which is upgraded, and says the
// current one once opened, as does one of format 1; one of a newer format
// than the server knows is refused.
func TestStoreFormat(t *testing.T) {
	st := store.NewMemory()
	s, err := openTest(Config{Store: st})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := storedFormatOf(t, st); got != `{"version":5}` {
		t.Fatalf("a new store's format is %q", got)
	}

	// The stored shapes of a server before format versions.
	old := store.NewMemory()
	_ = old.Apply(context.Background(), store.Batch{Entries: loadStoredLog(t)})
	if storedFormatOf(t, old) != "" {
		t.Fatal("the fixture says a format")
	}
	s, err = openTest(Config{Store: old})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := storedFormatOf(t, old); got != `{"version":5}` {
		t.Fatalf("an unversioned store's format is %q once opened", got)
	}

	// A store of format 1 opens, and says format 5 once opened.
	one := store.NewMemory()
	_ = one.Apply(context.Background(), store.Batch{Entries: append(loadStoredLog(t), store.Entry{Kind: entryMeta, ID: entryFormat, Value: []byte(`{"version":1}`)})})
	s, err = openTest(Config{Store: one})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := storedFormatOf(t, one); got != `{"version":5}` {
		t.Fatalf("a format 1 store's format is %q once opened", got)
	}

	newer := store.NewMemory()
	_ = newer.Apply(context.Background(), store.Batch{Entries: []store.Entry{{Kind: entryMeta, ID: entryFormat, Value: []byte(`{"version":6}`)}}})
	if _, err := openTest(Config{Store: newer}); err == nil || !strings.Contains(err.Error(), "format version 6, newer than this aprond's 5") {
		t.Fatalf("a newer store opened: %v", err)
	}
	broken := store.NewMemory()
	_ = broken.Apply(context.Background(), store.Batch{Entries: []store.Entry{{Kind: entryMeta, ID: entryFormat, Value: []byte(`"one"`)}}})
	if _, err := openTest(Config{Store: broken}); err == nil {
		t.Fatal("a store with no format version opened")
	}
}

// storedEntry is the value of the store's entry kind/id, or "".
func storedEntry(t *testing.T, st store.Store, kind, id string) string {
	t.Helper()
	ctx := context.Background()
	// The history is the store's own (format 5): a message is its state,
	// and a record reads as a store before format 5 kept it.
	switch kind {
	case entryMessage:
		if got, _ := st.Messages(ctx, id); len(got) == 1 {
			return string(got[0].Value)
		}
		return ""
	case roomlog.EntryKind:
		n, _ := strconv.ParseInt(id, 10, 64)
		got, _ := st.Records(ctx, apron.LogID(n))
		if len(got) != 1 {
			return ""
		}
		return string(legacyRecord(got[0]))
	}
	var value string
	_ = st.Load(context.Background(), func(e store.Entry) error {
		if e.Kind == kind && e.ID == id {
			value = string(e.Value)
		}
		return nil
	})
	return value
}

// A store of format 1 names a bot's extension in bot, which the upgrade
// to format 2 moves to owner, and stores with the new format: the bot is
// its extension's owned bot once upgraded, and after a restart, which
// reads the current format.
func TestStoreUpgradeOwners(t *testing.T) {
	memory := store.NewMemory()
	hosts := map[string]*Host{}
	config := hostsConfig(hosts, "helper")
	config.Extensions = config.Extensions.Add(testExtension{"maker", func(r *Registrar) error {
		_, err := r.Bot("helper-bot", BotOptions{Name: "Helper"})
		return err
	}})
	config.Store = memory
	app, err := openTest(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The bot as format 1 kept it, as the maker's bot.
	var fields map[string]any
	if err := json.Unmarshal([]byte(storedEntry(t, memory, users.EntryKind, "helper-bot")), &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "owner")
	fields["bot"] = "maker"
	_ = memory.Apply(context.Background(), store.Batch{Entries: []store.Entry{
		{Kind: users.EntryKind, ID: "helper-bot", Value: encodeJSON(fields)},
		{Kind: entryMeta, ID: entryFormat, Value: []byte(`{"version":1}`)},
	}})

	for _, when := range []string{"once upgraded", "after a restart"} {
		app, err := openTest(config)
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		user, ok := hosts["helper"].User("helper-bot")
		if !ok || user.Owner != "~ext:maker" || !user.Bot || !user.HasRole(RoleBot) {
			t.Fatalf("%s: %+v", when, user)
		}
		if err := app.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := storedEntry(t, memory, users.EntryKind, "helper-bot"); !strings.Contains(got, `"owner":"~ext:maker"`) || !strings.Contains(got, `"bot":true`) {
			t.Fatalf("%s: stored %s", when, got)
		}
		if got := storedFormatOf(t, memory); got != `{"version":5}` {
			t.Fatalf("%s: format %s", when, got)
		}
	}
}

// A store of format 2 keeps the message index's entries as [link, room,
// message] triples, which the upgrade to format 3 makes objects, the
// later triples of a remote room parts: Find and Remotes find them once
// upgraded, and after a restart.
func TestStoreUpgradeRemotes(t *testing.T) {
	ctx := context.Background()
	memory := store.NewMemory()
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.Store = memory
	app, err := openTest(config)
	if err != nil {
		t.Fatal(err)
	}
	alice, err := links[ircAddress].User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	id, err := alice.Post(ctx, "general", "in parts")
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	// The message as format 2 kept it, sent in two parts, and posted from
	// another remote room.
	var fields map[string]any
	if err := json.Unmarshal([]byte(storedEntry(t, memory, entryMessage, id.String())), &fields); err != nil {
		t.Fatal(err)
	}
	fields["remotes"] = [][3]string{{ircAddress, "#general", "p0"}, {ircAddress, "#other", "x"}, {ircAddress, "#general", "p1"}}
	memory = legacyStore(memory)
	config.Store = memory
	_ = memory.Apply(context.Background(), store.Batch{Entries: []store.Entry{
		{Kind: entryMessage, ID: id.String(), Value: encodeJSON(fields)},
		{Kind: entryMeta, ID: entryFormat, Value: []byte(`{"version":2}`)},
	}})
	want := []RemoteMessage{{Room: "#general", Message: "p0"}, {Room: "#other", Message: "x"}, {Room: "#general", Message: "p1", Part: 1}}
	for _, when := range []string{"once upgraded", "after a restart"} {
		app, err := openTest(config)
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		irc := links[ircAddress]
		if got := irc.Remotes(id); !slices.Equal(got, want) {
			t.Fatalf("%s: Remotes %+v", when, got)
		}
		if linked, ok := irc.Find("#general", "p1"); !ok || linked.MessageID != id || linked.Part != 1 {
			t.Fatalf("%s: Find %+v, %v", when, linked, ok)
		}
		if err := app.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		if got := storedEntry(t, memory, entryMessage, id.String()); !strings.Contains(got, `{"link":"`+ircAddress+`","room":"#general","message":"p1","part":1}`) {
			t.Fatalf("%s: stored %s", when, got)
		}
		if got := storedFormatOf(t, memory); got != `{"version":5}` {
			t.Fatalf("%s: format %s", when, got)
		}
	}
}

// A store of format 3 lists the log_ids of a message's snapshots in its
// entry, and its records do not name the previous snapshot: a message has
// every snapshot once upgraded, and after a restart, a deleted one its
// earlier ones redacted, and its entry, stored again with its next edit,
// lists none, and it still has every snapshot after that, the older ones
// found by their message_id.
func TestStoreUpgradeRecords(t *testing.T) {
	ctx := context.Background()
	memory := store.NewMemory()
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.Store = memory
	app, err := openTest(config)
	if err != nil {
		t.Fatal(err)
	}
	alice, err := links[ircAddress].User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	edited, err := alice.Post(ctx, "general", "one")
	if err != nil {
		t.Fatal(err)
	}
	deleted, err := alice.Post(ctx, "general", "gone")
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []func() error{
		func() error { return alice.Edit(ctx, edited, "two") },
		func() error { return alice.Edit(ctx, edited, "three") },
		func() error { return alice.Edit(ctx, deleted, "going") },
		func() error { return alice.Delete(ctx, deleted) },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	records := func(app *Server, id apron.LogID) (ids []int64, redacted []bool) {
		app.mu.RLock()
		defer app.mu.RUnlock()
		for _, record := range app.rooms.Message(id.String()).Records() {
			ids = append(ids, record.ID)
			redacted = append(redacted, record.Redacted)
		}
		return ids, redacted
	}
	want := map[apron.LogID][]int64{}
	for _, id := range []apron.LogID{edited, deleted} {
		want[id], _ = records(app, id)
	}
	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	// The messages as format 3 kept them, listing their records.
	var upgrade []store.Entry
	for id, ids := range want {
		var fields map[string]any
		if err := json.Unmarshal([]byte(storedEntry(t, memory, entryMessage, id.String())), &fields); err != nil {
			t.Fatal(err)
		}
		if _, ok := fields["records"]; ok {
			t.Fatalf("format 4 stored the records of %s", id)
		}
		fields["records"] = ids
		upgrade = append(upgrade, store.Entry{Kind: entryMessage, ID: id.String(), Value: encodeJSON(fields)})
	}
	memory = legacyStore(memory)
	config.Store = memory
	prev := regexp.MustCompile(`,"prev":[0-9]+`)
	_ = memory.Load(context.Background(), func(e store.Entry) error {
		if e.Kind == roomlog.EntryKind && prev.Match(e.Value) {
			upgrade = append(upgrade, store.Entry{Kind: e.Kind, ID: e.ID, Value: prev.ReplaceAll(e.Value, nil)})
		}
		return nil
	})
	if len(upgrade) != len(want)+4 {
		t.Fatalf("%d records name the previous snapshot, want 4", len(upgrade)-len(want))
	}
	_ = memory.Apply(context.Background(), store.Batch{Entries: append(upgrade, store.Entry{Kind: entryMeta, ID: entryFormat, Value: []byte(`{"version":3}`)})})
	for _, when := range []string{"once upgraded", "after a restart", "after its next edit"} {
		app, err := openTest(config)
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		for id, ids := range want {
			got, redacted := records(app, id)
			if !slices.Equal(got, ids) {
				t.Fatalf("%s: %s has the records %v, want %v", when, id, got, ids)
			}
			if wantRedacted := []bool{true, true, false}; id == deleted && !slices.Equal(redacted, wantRedacted) {
				t.Fatalf("%s: the deleted message's records are redacted %v, want %v", when, redacted, wantRedacted)
			}
		}
		if when == "after a restart" {
			alice, err := links[ircAddress].User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if err := alice.Edit(ctx, edited, "four"); err != nil {
				t.Fatal(err)
			}
			want[edited], _ = records(app, edited)
		}
		if err := app.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		if got := storedFormatOf(t, memory); got != `{"version":5}` {
			t.Fatalf("%s: format %s", when, got)
		}
	}
	if got := storedEntry(t, memory, entryMessage, edited.String()); strings.Contains(got, `"records"`) {
		t.Fatalf("the edited message is stored again as %s", got)
	}
}

// A message record that is no message snapshot, such as one a fault of
// the store left, is no message's, and the store opens.
func TestUnreadableMessageRecord(t *testing.T) {
	ctx := context.Background()
	memory := store.NewMemory()
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.Store = memory
	app, err := openTest(config)
	if err != nil {
		t.Fatal(err)
	}
	alice, err := links[ircAddress].User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	id, err := alice.Post(ctx, "general", "one")
	if err != nil {
		t.Fatal(err)
	}
	if err := alice.Edit(ctx, id, "two"); err != nil {
		t.Fatal(err)
	}
	app.mu.RLock()
	bad := app.log.LastIssued() + 1
	app.mu.RUnlock()
	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	_ = memory.Apply(context.Background(), store.Batch{Records: []store.Record{roomlog.ToStore(&roomlog.Record{ID: bad, Kind: roomlog.KindMessage, Raw: []byte(`"x"`), Rooms: []string{"general"}})}})
	app, err = openTest(config)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Shutdown(ctx)
	app.mu.RLock()
	records := len(app.rooms.Message(id.String()).Records())
	app.mu.RUnlock()
	if records != 2 {
		t.Fatalf("the message has %d records, want 2", records)
	}
}
