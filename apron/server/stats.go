package server

import "sync/atomic"

// Stats counts what a Server serves (Server.Stats): the connections open
// now, and what happened since New made it. Each count is of a
// connection's life or of a request, never of a frame, so that keeping
// them costs a broadcast nothing.
type Stats struct {
	// Network counts the network connections open now, as
	// Config.MaxConnections bounds them: from when one is admitted, before
	// OnConnect, until it ends. Local counts the Local connections open
	// now, from when their server frame is queued.
	Network int `json:"network"`
	Local   int `json:"local"`
	// Opened counts the connections that opened, network and Local: those
	// OnConnect accepted, sent their server frame (§3.1).
	Opened int64 `json:"opened"`
	// Refused counts the network connections refused at capacity
	// (Config.MaxConnections), sent error retry_after (§1.1).
	Refused int64 `json:"refused"`
	// FellBehind counts the connections ended because they did not keep
	// up: a network client that let more than Config.OutgoingQueue batches
	// pile up, or a Local connection that ended with ErrFellBehind.
	FellBehind int64 `json:"fell_behind"`
	// Requests counts the requests a method's handler served, of signed-in
	// connections, auth and ping aside; Duplicates counts those answered
	// with an original's outcome instead, its handler not run again
	// (§1.2).
	Requests   int64 `json:"requests"`
	Duplicates int64 `json:"duplicates"`
}

// counters are what Stats counts as it happens: opened, refused, and
// local are under the Server's mu, which their events hold anyway, and
// the others atomic.
type counters struct {
	opened, refused int64
	local           int
	fellBehind      atomic.Int64
	requests        atomic.Int64
	duplicates      atomic.Int64
}

// Stats reports the connections open now, and what the Server served
// since New made it. It takes the Server's lock only to read the counts,
// for a caller to ask as often as it checks.
func (s *Server) Stats() Stats {
	s.made()
	s.mu.Lock()
	stats := Stats{Network: s.network, Local: s.stats.local, Opened: s.stats.opened, Refused: s.stats.refused}
	s.mu.Unlock()
	stats.FellBehind = s.stats.fellBehind.Load()
	stats.Requests = s.stats.requests.Load()
	stats.Duplicates = s.stats.duplicates.Load()
	return stats
}

// fellBehind counts a network connection that fell behind, once, though
// senders racing to its full queue may each find it so.
func (c *Conn) fellBehind() {
	if c.behind.CompareAndSwap(false, true) {
		c.server.stats.fellBehind.Add(1)
	}
}
