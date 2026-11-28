package aprond

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
)

// OnHistory calls fn with the rooms whose history_log_id (Host.HistoryLogID)
// has moved, each with its latest: first, once, with every room whose
// history retention has discarded the start of (Config.HistoryRecords,
// HistoryMaxAge), then as its passes discard more. fn is called on one
// goroutine of its own, never while it runs already, and owns floors. A
// floor that a later one replaces before fn is called may be skipped, but
// fn is called with each room's latest: floors are read from the rooms as
// fn is called, so a room that moved twice while fn ran comes once more,
// with where it is now. A server that does not retain history never calls
// fn.
//
// Calls are not ordered with OnEvent, OnEventFrom, or Follow: an event of a
// room before its floor may still come after fn was called with it, and is
// to be ignored, as an extension that keeps messages of its own does by
// comparing an event's LogID with the latest floor of its room. When fn
// returns an error, it is logged, the floors are kept, merged with later
// ones, and fn is called with them again, as OnEventFrom retries: the first
// retry a second later, each delay after it doubling up to a minute.
//
// A test waits for the calls due with aprondtest's Server.Settle, as it
// waits for followers of the log.
func (r *Registrar) OnHistory(fn func(ctx context.Context, floors map[string]apron.LogID) error) {
	if fn == nil {
		r.errs = append(r.errs, fmt.Errorf("OnHistory needs a function"))
		return
	}
	if r.done.Load() {
		panic(fmt.Sprintf("apron: extension %s called OnHistory after Init", r.name))
	}
	s, h := r.s, r.Host
	w := &floorWatcher{name: fmt.Sprintf("extension %s's OnHistory", r.name), wake: make(chan struct{}, 1), dirty: make(map[string]bool)}
	s.mu.Lock()
	// Registered and seeded in one hold, so that no pass falls between.
	for _, room := range s.rooms.All() {
		if room.Log().Retained() > 0 {
			w.dirty[room.ID()] = true
		}
	}
	s.floorWatchers = append(s.floorWatchers, w)
	s.mu.Unlock()
	w.signal()
	fault := FaultCode("follower:" + r.name + ".OnHistory")
	h.Go(func(ctx context.Context) {
		delay := time.Second
		for {
			select {
			case <-ctx.Done():
				return
			case <-w.wake:
			}
			rooms := w.take()
			if len(rooms) == 0 {
				w.done(nil)
				continue
			}
			// The floors are where the rooms' logs start now.
			floors := make(map[string]apron.LogID, len(rooms))
			s.mu.RLock()
			for _, id := range rooms {
				if room := s.rooms.Get(id); room != nil {
					floors[id] = apron.LogID(room.Log().HistoryID())
				}
			}
			s.mu.RUnlock()
			if err := fn(ctx, floors); err != nil {
				h.logger.Error("handling history floors failed; retrying", "rooms", len(floors), "error", err, "retry_in", delay)
				s.faults.set(fault, fmt.Sprintf("OnHistory retries the floors of %d rooms: %v", len(floors), err), followerGrace)
				w.done(rooms)
				select {
				case <-time.After(delay):
				case <-ctx.Done():
					return
				}
				delay = min(2*delay, time.Minute)
				w.signal()
				continue
			}
			if delay > time.Second {
				s.faults.clear(fault)
			}
			delay = time.Second
			w.done(nil)
		}
	})
}

// floorWatcher is an OnHistory registration: the rooms whose floors moved
// since its fn was last called, and whether it is calling fn. It has its
// own lock, which no other is taken under; the server's is taken before it.
type floorWatcher struct {
	name string
	// wake has a call due: one more, however many floors moved.
	wake chan struct{}

	mu      sync.Mutex
	dirty   map[string]bool
	running bool
	// idle is closed, and replaced, when the watcher has nothing due.
	idle chan struct{}
}

// signal makes a call due, at most one more.
func (w *floorWatcher) signal() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// moved marks rooms whose floors moved, and makes a call due.
func (w *floorWatcher) moved(rooms []string) {
	w.mu.Lock()
	for _, id := range rooms {
		w.dirty[id] = true
	}
	w.mu.Unlock()
	w.signal()
}

// take takes the rooms due, for a call.
func (w *floorWatcher) take() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	rooms := slices.Sorted(maps.Keys(w.dirty))
	clear(w.dirty)
	w.running = true
	return rooms
}

// done ends a call, keeping the rooms of one that failed for the next.
func (w *floorWatcher) done(failed []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, id := range failed {
		w.dirty[id] = true
	}
	w.running = false
	if len(w.dirty) == 0 && w.idle != nil {
		close(w.idle)
		w.idle = nil
	}
}

// busy returns a channel closed once the watcher has nothing due, or nil
// when it has nothing due now.
func (w *floorWatcher) busy() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.running && len(w.dirty) == 0 {
		return nil
	}
	if w.idle == nil {
		w.idle = make(chan struct{})
	}
	return w.idle
}

// floorsMovedLocked tells the OnHistory registrations that the floors of
// rooms moved. Called holding s.mu.
func (s *Server) floorsMovedLocked(rooms []string) {
	s.mustHoldLock()
	if len(rooms) == 0 {
		return
	}
	for _, w := range s.floorWatchers {
		w.moved(rooms)
	}
}

// settleFloors waits until every OnHistory registration has been called
// with the floors that moved, and returns whether it waited.
func (s *Server) settleFloors(ctx context.Context) (bool, error) {
	s.mu.RLock()
	watchers := slices.Clone(s.floorWatchers)
	s.mu.RUnlock()
	waited := false
	for _, w := range watchers {
		for idle := w.busy(); idle != nil; idle = w.busy() {
			waited = true
			select {
			case <-idle:
			case <-ctx.Done():
				return waited, fmt.Errorf("apron: %s has floors due: %w", w.name, context.Cause(ctx))
			}
		}
	}
	return waited, nil
}
