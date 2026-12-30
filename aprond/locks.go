package aprond

import (
	"sync"

	"github.com/apron-chat/apron-server-go/apron"
)

// mustHoldLock panics unless the server's lock is held for writing. The
// *Locked functions that change the server's state call it first, to catch
// a caller that forgot the lock. While the lock is held it costs one atomic
// load (TryRLock fails at once), so it runs in every build. It can miss a
// caller that holds no lock while another goroutine holds the lock or waits
// for it, but never fails one that holds it.
func (s *Server) mustHoldLock() {
	if s.mu.TryRLock() {
		s.mu.RUnlock()
		panic("aprond: a *Locked function called without the server's lock")
	}
}

// messageLocks makes the saves of each existing message one at a time
// (saveMessage): a save holds its message's lock from reading the message
// for its hooks until it has committed the snapshot, so that the hooks
// run once per save, on the snapshot that the save replaces. It is taken
// before s.mu, never while holding it. Each message has a lock of its
// own, so a slow hook holds up the saves of its message alone, and a hook
// may save another message.
type messageLocks struct {
	mu   sync.Mutex
	held map[apron.LogID]*messageLock
}

// messageLock is a message's lock, while saves hold or wait for it: refs
// counts them, under messageLocks.mu.
type messageLock struct {
	sync.Mutex
	id   apron.LogID
	refs int
}

// lock waits for the lock of message id, which the caller unlocks.
func (l *messageLocks) lock(id apron.LogID) *messageLock {
	l.mu.Lock()
	m := l.held[id]
	if m == nil {
		if l.held == nil {
			l.held = make(map[apron.LogID]*messageLock)
		}
		m = &messageLock{id: id}
		l.held[id] = m
	}
	m.refs++
	l.mu.Unlock()
	m.Lock()
	return m
}

func (l *messageLocks) unlock(m *messageLock) {
	m.Unlock()
	l.mu.Lock()
	if m.refs--; m.refs == 0 {
		delete(l.held, m.id)
	}
	l.mu.Unlock()
}
