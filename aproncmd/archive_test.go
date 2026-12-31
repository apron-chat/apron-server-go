package aproncmd

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apron-chat/apron-server-go/store"
)

func TestCommands(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	fixture := filepath.Join("..", "aprond", "testdata", "archive", "aprond.jsonl")
	run := func(store string, args ...string) (string, error) {
		var out bytes.Buffer
		ran, err := runCommand(ctx, args, Options{Store: store, PublicURL: "https://chat.example"}, &out)
		if !ran {
			t.Fatalf("%v: not a command", args)
		}
		return out.String(), err
	}
	first := "sqlite:" + filepath.Join(dir, "first.db")
	if out, err := run(first, "import", fixture); err != nil || !strings.Contains(out, "added 3 rooms") {
		t.Fatalf("import: %q, %v", out, err)
	}
	if out, err := run(first, "import", fixture); err != nil || !strings.Contains(out, "added 0 rooms") {
		t.Fatalf("import again: %q, %v", out, err)
	}
	exported := filepath.Join(dir, "export.jsonl.gz")
	if out, err := run(first, "export", exported); err != nil || !strings.Contains(out, "exported 3 rooms") {
		t.Fatalf("export: %q, %v", out, err)
	}
	if _, err := run(first, "export", exported); err == nil {
		t.Fatal("export over a file that exists")
	}
	second := "sqlite:" + filepath.Join(dir, "second.db")
	if out, err := run(second, "import", exported); err != nil || !strings.Contains(out, "added 3 rooms") {
		t.Fatalf("import of the export: %q, %v", out, err)
	}
	var header bytes.Buffer
	if _, err := runCommand(ctx, []string{"export", "-"}, Options{Store: second, PublicURL: "https://chat.example/"}, &header); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(header.String(), `{"apron_archive":1,"server":"wss://chat.example/ws",`) {
		t.Fatalf("export to stdout: %.100s", header.String())
	}
	third := "sqlite:" + filepath.Join(dir, "third.db")
	if out, err := run(second, "store", "copy", third); err != nil || !strings.Contains(out, "copied") {
		t.Fatalf("store copy: %q, %v", out, err)
	}
	if _, err := run(second, "store", "copy", third); err == nil {
		t.Fatal("store copy into a store that holds one")
	}
	st, err := store.Open(third)
	if err != nil {
		t.Fatal(err)
	}
	page, err := st.History(ctx, store.HistoryParams{AllRooms: true})
	_ = st.Close()
	if err != nil || len(page.Records) == 0 {
		t.Fatalf("copied history: %d records, %v", len(page.Records), err)
	}

	// While a server holds a store's lock, an import refuses, and an export
	// and a copy read a snapshot.
	held, err := store.OpenSQLite(filepath.Join(dir, "second.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := held.Lock(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := run(second, "import", fixture); !errors.Is(err, store.ErrLocked) {
		t.Fatalf("import into a store a server holds: %v", err)
	}
	if out, err := run(second, "export", filepath.Join(dir, "live.jsonl")); err != nil || !strings.Contains(out, "exported 3 rooms") {
		t.Fatalf("export of a store a server holds: %q, %v", out, err)
	}
	if out, err := run(second, "store", "copy", "sqlite:"+filepath.Join(dir, "fourth.db")); err != nil || !strings.Contains(out, "copied") {
		t.Fatalf("copy of a store a server holds: %q, %v", out, err)
	}

	for _, args := range [][]string{{"export"}, {"store", "move", third}, {"frobnicate"}} {
		if _, err := run(second, args...); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
	if ran, _ := runCommand(ctx, nil, Options{}, nil); ran {
		t.Error("no arguments ran a command")
	}
}
