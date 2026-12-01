package aprond

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/apron-chat/apron-server-go/aprond/internal/users"
	"github.com/apron-chat/apron-server-go/store"
)

func storedFormatOf(t *testing.T, st store.Store) string {
	t.Helper()
	var format string
	_ = st.Load(func(e store.Entry) error {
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
	s, err := Open(Config{Store: st})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := storedFormatOf(t, st); got != `{"version":2}` {
		t.Fatalf("a new store's format is %q", got)
	}

	// The stored shapes of a server before format versions.
	old := store.NewMemory()
	_ = old.Apply(loadStoredLog(t))
	if storedFormatOf(t, old) != "" {
		t.Fatal("the fixture says a format")
	}
	s, err = Open(Config{Store: old})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := storedFormatOf(t, old); got != `{"version":2}` {
		t.Fatalf("an unversioned store's format is %q once opened", got)
	}

	// A store of format 1 opens, and says format 2 once opened.
	one := store.NewMemory()
	_ = one.Apply(append(loadStoredLog(t), store.Entry{Kind: entryMeta, ID: entryFormat, Value: []byte(`{"version":1}`)}))
	s, err = Open(Config{Store: one})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := storedFormatOf(t, one); got != `{"version":2}` {
		t.Fatalf("a format 1 store's format is %q once opened", got)
	}

	newer := store.NewMemory()
	_ = newer.Apply([]store.Entry{{Kind: entryMeta, ID: entryFormat, Value: []byte(`{"version":3}`)}})
	if _, err := Open(Config{Store: newer}); err == nil || !strings.Contains(err.Error(), "format version 3, newer than this aprond's 2") {
		t.Fatalf("a newer store opened: %v", err)
	}
	broken := store.NewMemory()
	_ = broken.Apply([]store.Entry{{Kind: entryMeta, ID: entryFormat, Value: []byte(`"one"`)}})
	if _, err := Open(Config{Store: broken}); err == nil {
		t.Fatal("a store with no format version opened")
	}
}

// storedEntry is the value of the store's entry kind/id, or "".
func storedEntry(t *testing.T, st store.Store, kind, id string) string {
	t.Helper()
	var value string
	_ = st.Load(func(e store.Entry) error {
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
// reads format 2.
func TestStoreUpgradeOwners(t *testing.T) {
	memory := store.NewMemory()
	hosts := map[string]*Host{}
	config := hostsConfig(hosts, "helper")
	config.Extensions = append(config.Extensions, testExtension{"maker", func(r *Registrar) error {
		_, err := r.Bot("helper-bot", BotOptions{Name: "Helper"})
		return err
	}})
	config.Store = memory
	app, err := Open(config)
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
	_ = memory.Apply([]store.Entry{
		{Kind: users.EntryKind, ID: "helper-bot", Value: encodeJSON(fields)},
		{Kind: entryMeta, ID: entryFormat, Value: []byte(`{"version":1}`)},
	})

	for _, when := range []string{"once upgraded", "after a restart"} {
		app, err := Open(config)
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
		if got := storedFormatOf(t, memory); got != `{"version":2}` {
			t.Fatalf("%s: format %s", when, got)
		}
	}
}
