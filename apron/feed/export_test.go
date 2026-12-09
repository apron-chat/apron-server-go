package feed

// SetMaxLive sets how many live records a connection holds for its reader,
// for a test, until the func it returns restores it.
func SetMaxLive(n int) (restore func()) {
	old := maxLive
	maxLive = n
	return func() { maxLive = old }
}
