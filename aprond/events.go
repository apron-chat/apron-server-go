package aprond

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
)

// EventKind is the kind of record an Event carries (PROTOCOL.md §2.3).
type EventKind string

const (
	// EventRoom is a room's record: its creation or a room_set (§4.2.4).
	EventRoom EventKind = "room"
	// EventMessage is a message snapshot (§3.5): new, edited, moved, or a
	// deletion's tombstone (§4.4). DecodeMessage reads it.
	EventMessage EventKind = "message"
	// EventReactions is a message's reactions (§4.7).
	EventReactions EventKind = "reactions"
	// EventMembership is a join or a leave (§4.2.2).
	EventMembership EventKind = "membership"
)

var eventKinds = map[roomlog.Kind]EventKind{
	roomlog.KindRoom:       EventRoom,
	roomlog.KindMessage:    EventMessage,
	roomlog.KindReactions:  EventReactions,
	roomlog.KindMembership: EventMembership,
}

// Event is one logged record: the server's log is the stream of what
// changes in its rooms, which extensions follow with OnEvent, OnEventFrom,
// and Follow.
type Event struct {
	// Kind says what the record is.
	Kind EventKind
	// LogID orders the events (§2.1): each is greater than the last.
	LogID apron.LogID
	// Rooms are the rooms whose logs hold the record: one, or both rooms
	// of a move (§4.3.1).
	Rooms []string
	// Record is the record as clients receive it, in history and as it is
	// broadcast, which PROTOCOL.md defines. A deletion redacts the
	// message's earlier records (§4.4): an event read after it carries the
	// redacted record.
	//
	// Rooms and Record are the follower's own copies, which it may keep
	// and change: they are copied for each follower, off the requests'
	// path, as the log's own are every room's history and every frame
	// sent of the record (PROFILING.md, "Sharing or copying").
	Record jsontext.Value
	// Link is the address of the link whose act wrote the record, as one
	// of its remote users or a person who granted it (Host.Remote), and ""
	// for any other: a person's own, a bot's, or the server's. A bridge
	// sends its network nothing its own link wrote, which came from
	// there, whatever the record says, such as a link's edit of what a
	// person wrote here, which carries no ext.remote.
	Link string
}

// eventOf is a follower's event of a record: its own copy of the record's
// rooms and bytes.
func eventOf(r *roomlog.Record) Event {
	return Event{Kind: eventKinds[r.Kind], LogID: apron.LogID(r.ID), Rooms: slices.Clone(r.Rooms), Record: slices.Clone(r.Raw), Link: r.Link}
}

// LastLogID is the log_id of the latest record, 0 for none.
func (h *Host) LastLogID() apron.LogID {
	h.s.mu.RLock()
	defer h.s.mu.RUnlock()
	return apron.LogID(h.s.log.Last())
}

// OnEvent calls fn with each record logged from now on, in order, on one
// goroutine of its own, never two calls at once. fn delays the events after it, not the server; a
// slow fn falls behind and catches up. Events logged before a restart are
// not sent again: an extension that must see every event uses Follow.
//
// Events carry every room's records, private rooms' included: an extension
// that shows them to people checks Host.Visible or Host.Public first.
//
// A test waits for the followers of every kind with aprontest's
// Server.Settle, which returns once they have handled every event logged.
func (r *Registrar) OnEvent(fn func(ctx context.Context, e Event)) {
	r.follow("OnEvent", int64(r.LastLogID()), func(ctx context.Context, e Event) error {
		fn(ctx, e)
		return nil
	}, nil)
}

// OnEventFrom calls fn with each record logged after the log_id after, in
// order, then each one logged later, on one goroutine of its own: 0 sends
// the whole log first, as an index kept in memory needs at each start. When
// fn returns an error, it is logged, and fn is called with the same event
// again until it succeeds, returns an error from SkipEvent, or the server
// shuts down: the first retry comes a second later, and each delay after
// it doubles, up to a minute. The events after it wait meanwhile.
func (r *Registrar) OnEventFrom(after apron.LogID, fn func(ctx context.Context, e Event) error) {
	r.follow("OnEventFrom", int64(after), fn, nil)
}

// Follow calls fn with each record logged, in order, on one goroutine of
// its own, and keeps the log_id of the last one it handled in the store, so
// that it sees every event at least once across restarts, as a bridge
// needs: every event history retention has not discarded before it was
// handled (Config.HistoryRecords, HistoryMaxAge), which is logged. It starts from the latest record the first time the extension
// follows the log. Errors are retried as with OnEventFrom. An extension
// follows the log at most once.
func (r *Registrar) Follow(fn func(ctx context.Context, e Event) error) {
	if r.following {
		r.errs = append(r.errs, errors.New("an extension follows the log once"))
		return
	}
	r.following = true
	kv := r.Store()
	var cursor int64
	if found, err := kv.Get(followCursorKey, &cursor); err != nil || !found {
		cursor = int64(r.LastLogID())
		if err := kv.put(followCursorKey, cursor); err != nil {
			r.errs = append(r.errs, err)
			return
		}
	}
	r.follow("Follow", cursor, fn, func(e Event) error { return kv.put(followCursorKey, int64(e.LogID)) })
}

// followCursorKey keeps Follow's cursor in the extension's KV.
const followCursorKey = reservedKeyPrefix + "follow"

// SkipEvent wraps an error that handling an event can never get past, such
// as a record the extension cannot use: OnEventFrom and Follow log it and
// go on to the next event instead of retrying.
func SkipEvent(err error) error { return skipEvent{err} }

type skipEvent struct{ error }

func (e skipEvent) Unwrap() error { return e.error }

// eventBatch bounds the events a follower takes from the log at once.
const eventBatch = 256

// follow delivers the log after a log_id on a goroutine, retrying failures;
// handled, if set, records each event handled.
func (r *Registrar) follow(what string, after int64, deliver func(ctx context.Context, e Event) error, handled func(Event) error) {
	if deliver == nil {
		r.errs = append(r.errs, fmt.Errorf("%s needs a function", what))
		return
	}
	if r.done.Load() {
		panic(fmt.Sprintf("apron: extension %s called %s after Init", r.name, what))
	}
	h, s := r.Host, r.s
	position := s.followers.add(fmt.Sprintf("extension %s's %s", r.name, what), after)
	fault := FaultCode("follower:" + r.name + "." + what)
	h.Go(func(ctx context.Context) {
		cursor := after
		warned := false
		for {
			s.mu.RLock()
			records, changed := s.log.After(cursor, eventBatch)
			// A follower that keeps its place across restarts is told once
			// when history retention discarded records it had not handled
			// (Config.HistoryRecords, HistoryMaxAge).
			if discarded := s.log.Discarded(); handled != nil && !warned && cursor > 0 && cursor < discarded {
				warned = true
				h.logger.Warn("history retention discarded events before this follower handled them", "after", cursor, "through", discarded)
			}
			batch := make([]Event, 0, len(records))
			for _, r := range records {
				batch = append(batch, eventOf(r))
			}
			s.mu.RUnlock()
			if len(batch) == 0 {
				select {
				case <-changed:
					continue
				case <-ctx.Done():
					return
				}
			}
			for _, e := range batch {
				for delay := time.Second; ; delay = min(2*delay, time.Minute) {
					err := deliver(ctx, e)
					if err == nil {
						if delay > time.Second {
							s.faults.clear(fault)
						}
						break
					}
					if _, skip := errors.AsType[skipEvent](err); skip {
						h.logger.Warn("skipping an event", "log_id", int64(e.LogID), "error", err)
						break
					}
					h.logger.Error("handling an event failed; retrying", "log_id", int64(e.LogID), "error", err, "retry_in", delay)
					s.faults.set(fault, fmt.Sprintf("%s retries the event at log_id %d: %v", what, e.LogID, err), followerGrace)
					select {
					case <-time.After(delay):
					case <-ctx.Done():
						return
					}
				}
				cursor = int64(e.LogID)
				if handled != nil {
					if err := handled(e); err != nil {
						return // the store is closed
					}
				}
				s.followers.advance(position, cursor)
			}
		}
	})
}

// followers tracks how far each follower of the log (follow) has handled
// it, for settle. It has its own lock, which no other is taken under.
type followers struct {
	mu   sync.Mutex
	list []*follower
	// changed is closed, and replaced, when a follower moves on.
	changed chan struct{}
}

// follower is a follower's place: the log_id of the last event it handled
// or skipped, or that it started after. Guarded by followers.mu.
type follower struct {
	name string
	at   int64
}

func (f *followers) add(name string, after int64) *follower {
	f.mu.Lock()
	defer f.mu.Unlock()
	position := &follower{name: name, at: after}
	f.list = append(f.list, position)
	return position
}

func (f *followers) advance(position *follower, logID int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	position.at = logID
	if f.changed != nil {
		close(f.changed)
		f.changed = nil
	}
}

// behind returns a follower that has not handled logID yet, if any, and a
// channel that is closed when a follower moves on.
func (f *followers) behind(logID int64) (*follower, <-chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, position := range f.list {
		if position.at < logID {
			if f.changed == nil {
				f.changed = make(chan struct{})
			}
			return position, f.changed
		}
	}
	return nil, nil
}

// settle waits until every follower of the log has handled every event
// logged before it returns: those logged when it is called, and those
// logged meanwhile, such as by a follower's bot as it handled one, until
// the log is quiet; and until every OnHistory registration was called
// with the floors that moved. A follower that is retrying an event holds it up; what
// a follower does on goroutines of its own, it does not wait for.
func (s *Server) settle(ctx context.Context) error {
	last := func() int64 {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return s.log.Last()
	}
	for target := last(); ; {
		// The calls of OnHistory due, which may log records too.
		if _, err := s.settleFloors(ctx); err != nil {
			return err
		}
		for {
			position, changed := s.followers.behind(target)
			if position == nil {
				break
			}
			select {
			case <-changed:
			case <-ctx.Done():
				s.followers.mu.Lock()
				at := position.at
				s.followers.mu.Unlock()
				return fmt.Errorf("apron: %s has handled the log up to log_id %d of %d: %w", position.name, at, target, context.Cause(ctx))
			}
		}
		now := last()
		if waited, err := s.settleFloors(ctx); err != nil {
			return err
		} else if now == target && !waited {
			return nil
		}
		target = now
	}
}

// DecodeMessage decodes the record of an EventMessage, a message snapshot
// (PROTOCOL.md §3.5), as package apron has it: new when its PrevLogID is
// 0, a deletion's tombstone when Deleted, with no body, and from a user or
// a system identity such as ~room. It is the follower's own, which it may
// keep and change, as the Event's Record is.
func DecodeMessage(e Event) (apron.Message, bool) {
	if e.Kind != EventMessage {
		return apron.Message{}, false
	}
	return decodeMessageRecord(e.Record)
}

// decodeMessageRecord decodes a message record, as history and broadcasts
// carry it.
func decodeMessageRecord(record []byte) (apron.Message, bool) {
	var m apron.Message
	if json.Unmarshal(record, &m) != nil || m.MessageID == 0 {
		return apron.Message{}, false
	}
	return m, true
}
