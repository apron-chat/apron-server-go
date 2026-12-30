package aprond

import (
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/aprond/internal/push"
)

// Stats counts what the server serves (Server.Stats), as aprond's
// --debug-addr shows it in expvar, aprond.stats: what tells whether it is
// busy, or in trouble.
type Stats struct {
	// Users counts the users signed in now, each once, however many
	// connections it has; SignedIn counts the connections signed in now,
	// and NotSignedIn those open that are not, before auth (§3.2) or
	// after a sign-out. Sessions counts the Sessions of the extensions'
	// Actors open now (Actor.Connect), their bots', remote users', and
	// people's, which SignedIn counts too: each bot holds one, and other
	// Actors only those the extension opens. The extensions' own
	// connections, through which their Actors' requests go, as many for
	// each extension and each of its links as its requests at once have
	// needed, at most 16, are counted by Engine's Local alone.
	Users       int `json:"users"`
	SignedIn    int `json:"signed_in"`
	NotSignedIn int `json:"not_signed_in"`
	Sessions    int `json:"sessions"`
	// RemoteUsers counts the remote users of the extensions' links, who
	// stand for people on the networks they bridge (Link.User), connected
	// or not, but those a link forgot (Link.Forget).
	RemoteUsers int `json:"remote_users"`
	// Rooms counts the rooms (§4.2).
	Rooms int `json:"rooms"`
	// Pushes count the push deliveries (§4.9) answered since the server
	// started, by kind, every kind the server implements listed.
	Pushes map[string]PushStats `json:"pushes"`
	// Engine is what package apron/server counts of the connections and
	// requests it serves (server.Stats).
	Engine server.Stats `json:"engine"`
}

// PushStats counts the push deliveries of a kind (Stats.Pushes).
type PushStats struct {
	// Sent counts the deliveries the endpoint accepted, with a 2xx, and
	// Failed the others: those it refused, those it did not answer, and
	// those dropped before they started, beyond a queue's bound. A
	// webhook's call counts once, as its last attempt is answered, after
	// its retries; its verifications and error calls are not counted.
	Sent   int64 `json:"sent"`
	Failed int64 `json:"failed"`
}

// Stats reports what the server serves now, and since it started. It
// takes the server's lock only to read the counts, for a caller to ask as
// often as it checks.
func (s *Server) Stats() Stats {
	stats := Stats{Pushes: make(map[string]PushStats, len(push.Kinds))}
	s.mu.RLock()
	stats.Users, stats.SignedIn = len(s.online), s.signedIn
	stats.NotSignedIn = len(s.clients) - s.signedIn
	stats.Sessions, stats.RemoteUsers = s.sessionCount, s.remoteUsers
	stats.Rooms = s.rooms.Len()
	for _, kind := range push.Kinds {
		stats.Pushes[kind] = s.pushStats[kind]
	}
	s.mu.RUnlock()
	stats.Engine = s.srv.Stats()
	return stats
}

// countPushLocked counts a delivery of kind as it is answered.
func (s *Server) countPushLocked(kind string, accepted bool) {
	s.mustHoldLock()
	counts := s.pushStats[kind]
	if accepted {
		counts.Sent++
	} else {
		counts.Failed++
	}
	s.pushStats[kind] = counts
}
