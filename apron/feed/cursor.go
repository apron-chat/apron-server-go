package feed

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/apron-chat/apron-server-go/apron"
)

// Cursor keeps a Feed's place between runs: the log_id of the last record
// its reader acknowledged (Feed.Ack). A Feed loads it once, as it opens,
// and saves it on each Ack that moves it forward, one Save at a time.
type Cursor interface {
	// Load returns the saved log_id, or 0 when none was saved.
	Load(ctx context.Context) (apron.LogID, error)
	// Save saves id, which is greater than the last one saved.
	Save(ctx context.Context, id apron.LogID) error
}

// File is a Cursor kept in the file at path: the log_id in decimal and a
// newline. Load reads 0 from a file that does not exist. Save writes a new
// file, readable by its owner alone, and renames it over path, so that a
// crash leaves the old place or the new one, never part of either; it
// makes path's directory, also readable by its owner alone, if there is
// none.
func File(path string) Cursor { return fileCursor(path) }

type fileCursor string

func (path fileCursor) Load(context.Context) (apron.LogID, error) {
	data, err := os.ReadFile(string(path))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	id, err := apron.ParseLogID(strings.TrimSpace(string(data)))
	if err != nil {
		return 0, fmt.Errorf("feed: %s holds no log_id: %w", string(path), err)
	}
	return id, nil
}

func (path fileCursor) Save(_ context.Context, id apron.LogID) error {
	dir := filepath.Dir(string(path))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(string(path))+".*")
	if err != nil {
		return err
	}
	_, err = tmp.WriteString(id.String() + "\n")
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), string(path))
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

// Memory is a Cursor kept in memory, for a reader whose place need not
// outlive its process, and for tests. The zero Memory holds no place. It is
// safe for concurrent use.
type Memory struct {
	mu sync.Mutex
	id apron.LogID
}

// Load returns the saved log_id, or 0.
func (m *Memory) Load(context.Context) (apron.LogID, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.id, nil
}

// Save saves id.
func (m *Memory) Save(_ context.Context, id apron.LogID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.id = id
	return nil
}
