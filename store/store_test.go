package store_test

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/store"
	"github.com/apron-chat/apron-server-go/store/storetest"
)

func TestMemory(t *testing.T) {
	storetest.Run(t, func(*testing.T) store.Store { return store.NewMemory() }, nil)
}

func TestSQLite(t *testing.T) {
	open := func(t *testing.T) store.Store {
		path := filepath.Join(t.TempDir(), "sub", "aprond.db")
		s, err := store.Open("sqlite:" + path)
		if err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("database file mode: %v %v", info.Mode(), err)
		}
		return s
	}
	reopen := func(t *testing.T, s store.Store) store.Store {
		path := s.(*store.SQLite).Path()
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s, err := store.OpenSQLite(path)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	storetest.Run(t, open, reopen)
}

func TestOpenUnknown(t *testing.T) {
	if _, err := store.Open("postgres://x"); err == nil {
		t.Fatal("unknown store scheme accepted")
	}
}

func TestSQLiteLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "aprond.db")
	a, err := store.Open("sqlite:" + path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Open("sqlite:" + path); !errors.Is(err, store.ErrLocked) {
		t.Fatalf("open while another has it: %v", err)
	}
	// A reader takes no lock.
	r, err := store.OpenReader(context.Background(), "sqlite:"+path)
	if err != nil {
		t.Fatalf("reader while another has it: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := store.Open("sqlite:" + path)
	if err != nil {
		t.Fatalf("open after the other closed: %v", err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OpenReader(context.Background(), "sqlite:"+filepath.Join(t.TempDir(), "missing.db")); err == nil {
		t.Fatal("a reader of no database")
	}
}

func TestSQLiteReader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "aprond.db")
	s, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	put := func(id string, logID apron.LogID) {
		t.Helper()
		err := s.Apply(context.Background(), store.Batch{
			Entries: []store.Entry{{Kind: "k", ID: id, Value: jsontext.Value(`1`)}},
			Records: []store.Record{{LogID: logID, Kind: store.KindMessage, RoomIDs: []string{"general"}, MessageID: logID.String(), Raw: jsontext.Value(`{}`)}},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	put("a", 1)
	snapshot, err := store.OpenReader(context.Background(), "sqlite:"+path)
	if err != nil {
		t.Fatal(err)
	}
	put("b", 2)
	var ids []string
	if err := snapshot.Load(context.Background(), func(e store.Entry) error { ids = append(ids, e.ID); return nil }); err != nil {
		t.Fatal(err)
	}
	result, err := snapshot.History(context.Background(), store.HistoryParams{RoomIDs: []string{"general"}, Limit: 10})
	if err != nil || len(ids) != 1 || len(result.Records) != 1 {
		t.Fatalf("snapshot reads entries %v and %d records, %v; want what was there before", ids, len(result.Records), err)
	}
	if _, writes := snapshot.(store.Store); writes {
		t.Fatal("a snapshot is a Store, which writes")
	}
	if err := snapshot.Close(); err != nil {
		t.Fatal(err)
	}
	put("c", 3)
}

// The kinds' values are stored: they never change.
func TestKindValues(t *testing.T) {
	for kind, want := range map[store.Kind]int{store.KindRoom: 0, store.KindMessage: 1, store.KindReactions: 2, store.KindMembership: 3} {
		if int(kind) != want {
			t.Errorf("kind %d, stored as %d", want, kind)
		}
	}
}
