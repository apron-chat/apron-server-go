package aprond

import (
	"bytes"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
)

// History retention (§4.3.3, Config.HistoryRecords and HistoryMaxAge;
// SERVER.md, "History retention"). The server keeps every record unless
// either is set. With them, a sweep every minute (retentionPace), and one as
// the server starts, discards the start of each room's log, in passes of
// at most a pace's Budget records while more are due: the records
// past the newest HistoryRecords, and those older than HistoryMaxAge, by
// their log_id, the time they were logged. It never discards a room's
// latest record, nor a record of a message whose embeds are not finished,
// such as live text still being written, or anything after it in its
// rooms. The room's history_log_id moves past what is discarded, and
// never back; a part that holds memberships goes after a membership
// record of every current member, each joined. A record that no room
// holds any more is taken out of the server's log and deleted from the
// store, and a message none of whose snapshots is held any more goes
// with it, its uploads with it. The records counted and discarded are read
// from the store, without their bodies. The log of the joined rooms, which history
// without room_id pages, starts where the latest of the rooms' retained
// histories that discarded anything starts, so that every room's records
// after it are there.

// retentionPace is how history retention paces its work: Interval is how
// often the sweep discards history; Budget bounds the records one pass
// discards, which it does holding the server's lock, in one batch of the
// store; and Pause is how soon the next pass comes while more is due,
// letting go of the lock between them. A server's are Config's, which
// only tests and benchmarks of this package set; zero ones are
// defaultPace's.
type retentionPace struct {
	Interval time.Duration
	Budget   int
	Pause    time.Duration
}

var defaultPace = retentionPace{Interval: time.Minute, Budget: 5000, Pause: 10 * time.Millisecond}

// withDefaults is p with defaultPace's in place of its zeros.
func (p retentionPace) withDefaults() retentionPace {
	if p.Interval <= 0 {
		p.Interval = defaultPace.Interval
	}
	if p.Budget <= 0 {
		p.Budget = defaultPace.Budget
	}
	if p.Pause <= 0 {
		p.Pause = defaultPace.Pause
	}
	return p
}

// retaining reports whether the server retains history at all.
func (s *Server) retaining() bool {
	return s.config.HistoryRecords > 0 || s.config.HistoryMaxAge > 0
}

// sweepHistory discards history every pace's Interval until Shutdown,
// and while a pass leaves records due, again after its Pause, first after
// wait.
func (s *Server) sweepHistory(wait time.Duration) {
	defer s.sweeping.Done()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case <-s.stopped:
			return
		case now := <-timer.C:
			s.mu.Lock()
			backlog := 0
			if !s.closed {
				backlog = s.retainLocked(now)
			}
			s.unlock()
			timer.Reset(s.nextPass(backlog))
		}
	}
}

// nextPass is how soon the next pass comes after one that left backlog
// records due.
func (s *Server) nextPass(backlog int) time.Duration {
	if backlog > 0 {
		return s.config.pace.Pause
	}
	return s.config.pace.Interval
}

// RetentionStatus is what history retention did (Server.RetentionStatus),
// as aprond's --debug-addr shows it in expvar, aprond.retention.
type RetentionStatus struct {
	// Enabled reports whether the server retains history (Config.HistoryRecords,
	// Config.HistoryMaxAge).
	Enabled bool `json:"enabled"`
	// Floor is where history without room_id starts once a part of a
	// room's was discarded, 0 before. It encodes as a log_id does, as a
	// decimal string, and 0 as null.
	Floor apron.LogID `json:"floor"`
	// LastPass is when the latest pass ran, and Took how long it held
	// the server's lock; Passes count them.
	LastPass time.Time     `json:"last_pass,omitzero"`
	Took     time.Duration `json:"took_ns"`
	Passes   int64         `json:"passes"`
	// Records and Messages count the records and messages discarded
	// since the server started.
	Records  int64 `json:"records"`
	Messages int64 `json:"messages"`
	// Backlog counts the records due that the latest pass left for the
	// next, past what one pass discards.
	Backlog int `json:"backlog"`
}

// RetentionStatus reports what history retention did.
func (s *Server) RetentionStatus() RetentionStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()
	status := s.retention
	status.Enabled, status.Floor = s.retaining(), apron.LogID(s.logFloor)
	return status
}

// retainLocked runs one pass of history retention as of now (§4.3.3): it
// discards at most its pace's Budget records, the oldest rooms' first, and
// returns how many more are due. Each pass leaves the state, and the
// store with its batch, as retention left it: the rooms' history_log_ids,
// the records and messages that went, and every entry that lagged
// behind them.
func (s *Server) retainLocked(now time.Time) int {
	s.mustHoldLock()
	if !s.retaining() {
		return 0
	}
	start := time.Now()
	writing := s.writingFloorsLocked()
	var discarded []*roomlog.Record
	var moved []string
	budget, backlog := s.config.pace.Budget, 0
	// A read of the store that fails ends the pass where it is: what it
	// discarded until then goes, and the next pass goes on (Log.OnError
	// reports the failure).
rooms:
	for _, r := range s.rooms.All() {
		log := r.Log()
		var before int64
		if n := s.config.HistoryRecords; n > 0 && log.Latest() > s.retainedAt[r.ID()] {
			// The nth newest record stays; the room is looked at again
			// once it has a record past those it held then.
			nth, ok, err := log.Newest(s.log, n)
			switch {
			case err != nil:
				break rooms
			case ok:
				before = nth
			default:
				s.retainedAt[r.ID()] = log.Latest()
			}
		}
		if age := s.config.HistoryMaxAge; age > 0 {
			before = max(before, int64(apron.LogIDAt(now.Add(-age))))
		}
		if floor, ok := writing[r.ID()]; ok {
			before = min(before, floor)
		}
		// A room's latest record stays (rooms.Table.Retain).
		before = min(before, log.Latest())
		if before <= log.HistoryID() {
			continue
		}
		if budget == 0 {
			ids, err := log.IDs(s.log, before, 0)
			if err != nil {
				break rooms
			}
			backlog += len(ids)
			continue
		}
		ids, err := log.IDs(s.log, before, budget+1)
		if err != nil {
			break rooms
		}
		due := len(ids)
		if due == 0 {
			continue
		}
		if due > budget {
			// The rest goes in the next pass.
			all, err := log.IDs(s.log, before, 0)
			if err != nil {
				break rooms
			}
			backlog += len(all) - budget
			before = ids[budget]
			due = budget
		}
		budget -= due
		part, err := s.rooms.Retain(r, before)
		if err != nil {
			break rooms
		}
		if len(part) > 0 {
			discarded = append(discarded, part...)
			moved = append(moved, r.ID())
		}
	}
	s.retention.Backlog = backlog
	if len(discarded) == 0 {
		return backlog
	}
	gone := s.rooms.Forget(discarded)
	for _, m := range gone {
		// Its uploads are released, as a deletion's are (§4.4): only one
		// with embeds needs its snapshot decoded.
		records := m.Records()
		if bytes.Contains(records[len(records)-1].Raw, []byte(`"embeds"`)) {
			s.releaseEmbedsLocked(m.Current(), nil)
		}
	}
	s.logFloor = s.logFloorLocked()
	s.floorsMovedLocked(moved)
	// The unread counts kept counted discarded messages: they are counted
	// again from what is retained.
	for id := range s.pushes.UserIDs() {
		if u := s.users.Get(id); u != nil {
			s.unreadChangedLocked(u, "")
		}
	}
	// The entries that lag behind their records, a large room's and a hot
	// message's (rooms.EntryDelay), go with this batch, as the records
	// they would be restored from go.
	s.flushAll = true
	s.retention.Passes++
	s.retention.Records += int64(len(discarded))
	s.retention.Messages += int64(len(gone))
	s.retention.LastPass, s.retention.Took = now, time.Since(start)
	return backlog
}

// writingFloorsLocked returns, by room_id, the log_id of the oldest record
// of a message whose embeds are not finished, such as an upload not yet
// written or live text still being written, in each room that holds one:
// retention discards nothing from it on.
func (s *Server) writingFloorsLocked() map[string]int64 {
	floors := make(map[string]int64)
	for _, e := range s.embeds.All() {
		if e.MessageID == "" || e.Finished || e.removed {
			continue
		}
		m := s.rooms.Message(e.MessageID)
		if m == nil {
			continue
		}
		for _, record := range m.Records() {
			for _, id := range record.Rooms {
				if floor, ok := floors[id]; !ok || record.ID < floor {
					floors[id] = record.ID
				}
			}
		}
	}
	return floors
}

// logFloorLocked is where the log of several rooms, which history without
// room_id pages, starts (§4.3.3): the latest start of the rooms' retained
// histories that discarded anything, so that after it every room's records
// are there; 0 when no room discarded any.
func (s *Server) logFloorLocked() int64 {
	var floor int64
	for _, r := range s.rooms.All() {
		floor = max(floor, r.Log().Retained())
	}
	return floor
}
