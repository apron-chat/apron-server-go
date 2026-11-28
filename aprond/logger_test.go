package aprond

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/apron-chat/apron-server-go/store"
)

// lockedBuffer is a bytes.Buffer safe for a logger's concurrent writes.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// The server logs with Config.Logger: a store that fails, the uploads
// that cannot be stored, a sign-in that fails, and the rest, not with
// slog's default.
func TestConfigLogger(t *testing.T) {
	var logged lockedBuffer
	backing := &failingStore{Memory: store.NewMemory()}
	failed := make(chan error, 1)
	bs := newBenchServer(t, Config{
		Store: backing, Logger: slog.New(slog.NewTextHandler(&logged, nil)),
		OnStoreError: func(err error) { failed <- err },
	})
	backing.failing.Store(true)
	bs.guest().call(t, "message", map[string]any{"body": map[string]any{"text": "lost"}})
	<-failed
	if !strings.Contains(logged.String(), "cannot write to the store") {
		t.Fatalf("Config.Logger got %q", logged.String())
	}
}
