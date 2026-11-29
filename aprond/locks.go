package aprond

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
