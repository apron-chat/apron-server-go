package store_test

import (
	"os"
	"path/filepath"
	"testing"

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
