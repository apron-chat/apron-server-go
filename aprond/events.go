package aprond

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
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
	// LinkRoom is, for a record a link's act wrote (Link), the room on
	// the link's remote network that the act was for: the Remote of the
	// link's room the record is of (LinkOptions.Rooms), as it was when
	// the record was written; "" for a record of no room of the link's,
	// or one a server before LinkRoom wrote. A bridge sends a record back
	// to no remote room it came from (Link.Outbound), but may send it to
	// another.
	LinkRoom string
}

// eventOf is a follower's event of a record: its own copy of the record's
// rooms and bytes.
func eventOf(r *roomlog.Record) Event {
	return Event{Kind: eventKinds[r.Kind], LogID: apron.LogID(r.ID), Rooms: slices.Clone(r.Rooms), Record: slices.Clone(r.Raw), Link: r.Link, LinkRoom: r.LinkRoom}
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

// followCursorKey keeps Follow's cursor in the extension's KV, and
// FollowBy's floor; followPartitionPrefix starts the keys of FollowBy's
// partitions' cursors.
const (
	followCursorKey       = reservedKeyPrefix + "follow"
	followPartitionPrefix = followCursorKey + "/"
)

// FollowBy is Follow with a place for each partition of the log, which
// partition names for each event, such as the remote rooms it goes out
// to (Link.Outbound): fn is called with the events of each partition in
// order, with the partition's name, on a goroutine of the partition's
// own, so that an event fn cannot handle yet, such as one for a remote
// channel that is down, holds up only its partition's later events,
// while the others go on. An event goes to each partition partition
// names for it, once each, in no order between them, so that one sent
// to two remote rooms goes to each in turn with that room's other
// events; one it names none for is skipped, as is the name "".
// partition must be quick and safe for concurrent use: it may read the
// server (Host, Link), but not wait. It is called in log order as the
// log is read, and again for a partition that fell behind, as it reads
// the log again (below), so it names the same partitions for an event
// each time, but as the extension's own changes say, such as a link's
// rooms. Partitions are the extension's, one namespace for all of its
// links: an extension that follows several links names each link's
// apart, such as by its address.
//
// Each partition's place is kept in the store, and so is a floor below
// which every event is handled, so that each event is handled at least
// once across restarts, as with Follow: after a restart, the log is
// read again from the floor, and each partition skips what it handled.
// A partition that is behind keeps the events it has yet to handle in
// memory meanwhile, its own alone, up to a bound (1024 events): past it,
// it lets go of the rest, and reads them from the log again once it has
// handled those it kept, so that one channel down for a day holds no
// day of the log in memory, and loses none of it. It starts from the
// latest record the first time the extension follows the log, and from
// Follow's place for an extension that followed it with Follow before.
// An extension follows the log at most once, with Follow or FollowBy.
func (r *Registrar) FollowBy(partition func(Event) []string, fn func(ctx context.Context, partition string, e Event) error) {
	if r.following {
		r.errs = append(r.errs, errors.New("an extension follows the log once"))
		return
	}
	if partition == nil || fn == nil {
		r.errs = append(r.errs, errors.New("FollowBy needs a partition and a function"))
		return
	}
	if r.done.Load() {
		panic(fmt.Sprintf("apron: extension %s called FollowBy after Init", r.name))
	}
	r.following = true
	kv := r.Store()
	var floor int64
	if found, err := kv.Get(followCursorKey, &floor); err != nil || !found {
		floor = int64(r.LastLogID())
		if err := kv.put(followCursorKey, floor); err != nil {
			r.errs = append(r.errs, err)
			return
		}
	}
	f := &partitioned{h: r.Host, kv: kv, partition: partition, fn: fn, floor: floor, read: floor, places: make(map[string]*place)}
	s := r.s
	s.mu.RLock()
	for _, key := range s.extData.Keys(kv.kind(), followPartitionPrefix) {
		var at int64
		if raw, ok := s.extData.Get(kv.kind(), key); ok && json.Unmarshal(raw, &at) == nil {
			f.places[strings.TrimPrefix(key, followPartitionPrefix)] = &place{at: at, scanned: at}
		}
	}
	s.mu.RUnlock()
	f.position = s.followers.add(fmt.Sprintf("extension %s's FollowBy", r.name), floor)
	r.partitioned = f
	r.Go(f.run)
}

// followBacklog bounds the events a partition keeps in memory that it
// has yet to handle (FollowBy).
var followBacklog = 1024

// partitioned is a follower of the log with a place for each partition
// (FollowBy). Its read goroutine reads the log in order, and hands each
// event to its partition's queue, whose goroutine calls fn; mu guards
// the places and read, the log_id of the last event read.
type partitioned struct {
	h         *Host
	kv        KV
	partition func(Event) []string
	fn        func(ctx context.Context, partition string, e Event) error
	position  *follower

	mu     sync.Mutex
	places map[string]*place
	read   int64
	// floor is the floor last stored: every event up to it is handled.
	floor int64
	// advancing serializes advance, which the read goroutine and each
	// partition's call, so that the floors it stores and reports go only
	// up, in order.
	advancing sync.Mutex
}

// place is a partition's: at is the log_id of the last event it handled,
// queue the events read for it that it has yet to handle, at most
// followBacklog, and running set while its goroutine runs. scanned is
// the log_id up to which each of its events is handled or queued: the
// read goroutine queues the partition's events while it is not behind,
// and once its queue is full, it lets go of them (behind), and the
// partition's goroutine reads them from the log again, after scanned.
type place struct {
	at, scanned int64
	queue       []Event
	running     bool
	behind      bool
}

// run reads the log from the floor, and hands each event to its
// partition, until ctx is done.
func (f *partitioned) run(ctx context.Context) {
	s := f.h.s
	cursor := f.floor
	for {
		s.mu.RLock()
		records, changed := s.log.After(cursor, eventBatch)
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
			names := partitionsOf(f.partition, e)
			f.mu.Lock()
			f.read = int64(e.LogID)
			for _, name := range names {
				p := f.places[name]
				if p != nil && p.at >= int64(e.LogID) {
					continue
				}
				if p == nil {
					p = &place{}
					f.places[name] = p
				}
				if !p.behind && len(p.queue) >= followBacklog {
					p.behind = true
				}
				if !p.behind {
					p.queue = append(p.queue, e)
					p.scanned = int64(e.LogID)
				}
				if !p.running {
					p.running = true
					f.h.Go(func(ctx context.Context) { f.handle(ctx, name, p) })
				}
			}
			f.mu.Unlock()
			cursor = int64(e.LogID)
		}
		if f.advance() != nil {
			return
		}
	}
}

// partitionsOf is the partitions partition names for e, each once, and
// none "", without changing the slice partition returns, which may be
// the extension's.
func partitionsOf(partition func(Event) []string, e Event) []string {
	names := partition(e)
	switch {
	case len(names) == 0:
		return nil
	case len(names) == 1 && names[0] != "":
		return names
	}
	names = slices.Compact(slices.Sorted(slices.Values(names)))
	return slices.DeleteFunc(names, func(name string) bool { return name == "" })
}

// handle calls fn with each event of the partition's queue, in order,
// until it is empty, and keeps its place in the store; when the
// partition is behind, it reads its events from the log again.
func (f *partitioned) handle(ctx context.Context, name string, p *place) {
	fault := FaultCode("follower:" + f.h.name + ".FollowBy")
	for {
		f.mu.Lock()
		if len(p.queue) == 0 && p.behind {
			f.mu.Unlock()
			if !f.catchUp(ctx, name, p) {
				return
			}
			continue
		}
		if len(p.queue) == 0 {
			p.running = false
			f.mu.Unlock()
			return
		}
		e := p.queue[0]
		f.mu.Unlock()
		deliver := func(ctx context.Context, e Event) error { return f.fn(ctx, name, e) }
		if !f.h.deliver(ctx, "FollowBy", fault, deliver, e) {
			return
		}
		if f.kv.put(followPartitionPrefix+name, int64(e.LogID)) != nil {
			return // the store is closed
		}
		f.mu.Lock()
		p.queue[0] = Event{}
		p.queue = p.queue[1:]
		p.at = int64(e.LogID)
		f.mu.Unlock()
		if f.advance() != nil {
			return
		}
	}
}

// catchUp queues the events of the partition p, which is behind, read
// from the log again after its place, up to followBacklog of them, up to
// what the read goroutine has read: once it has them all, the partition
// is no longer behind, and the read goroutine queues its next events. It
// reports false once ctx is done.
func (f *partitioned) catchUp(ctx context.Context, name string, p *place) bool {
	s := f.h.s
	f.mu.Lock()
	cursor, upto := p.scanned, f.read
	f.mu.Unlock()
	var queue []Event
	for cursor < upto && len(queue) < followBacklog {
		if ctx.Err() != nil {
			return false
		}
		s.mu.RLock()
		records, _ := s.log.After(cursor, eventBatch)
		batch := make([]Event, 0, len(records))
		for _, r := range records {
			if r.ID > upto {
				break
			}
			batch = append(batch, eventOf(r))
		}
		s.mu.RUnlock()
		if len(batch) == 0 {
			// History retention discarded the rest.
			cursor = upto
			break
		}
		for _, e := range batch {
			if len(queue) == followBacklog {
				break
			}
			if slices.Contains(partitionsOf(f.partition, e), name) {
				queue = append(queue, e)
			}
			cursor = int64(e.LogID)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	p.queue = append(p.queue, queue...)
	p.scanned = cursor
	if cursor >= f.read {
		p.behind = false
	}
	return true
}

// advance stores the floor, once it moved: the event before the first
// one a partition has yet to handle, or else the last one read. It
// forgets the places at or below it, which a read from the floor does
// not need.
func (f *partitioned) advance() error {
	f.advancing.Lock()
	defer f.advancing.Unlock()
	f.mu.Lock()
	floor := f.read
	for _, p := range f.places {
		switch {
		case len(p.queue) > 0:
			floor = min(floor, int64(p.queue[0].LogID)-1)
		case p.behind:
			floor = min(floor, p.at)
		}
	}
	if floor <= f.floor {
		f.mu.Unlock()
		return nil
	}
	f.floor = floor
	var stale []string
	for name, p := range f.places {
		if p.at <= floor && len(p.queue) == 0 && !p.running {
			stale = append(stale, name)
			delete(f.places, name)
		}
	}
	f.mu.Unlock()
	if err := f.kv.put(followCursorKey, floor); err != nil {
		return err
	}
	for _, name := range stale {
		if err := f.kv.deleteKey(followPartitionPrefix + name); err != nil {
			return err
		}
	}
	f.h.s.followers.advance(f.position, floor)
	return nil
}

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
				if !h.deliver(ctx, what, fault, deliver, e) {
					return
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

// deliver calls fn with e until it succeeds, returns an error from
// SkipEvent, or ctx is done, which it reports false for: a failure is
// logged, and retried a second later, then after each delay doubled, up
// to a minute, with the fault reported meanwhile (health.go).
func (h *Host) deliver(ctx context.Context, what string, fault FaultCode, fn func(ctx context.Context, e Event) error, e Event) bool {
	s := h.s
	for delay := time.Second; ; delay = min(2*delay, time.Minute) {
		err := fn(ctx, e)
		if err == nil {
			if delay > time.Second {
				s.faults.clear(fault)
			}
			return true
		}
		if _, skip := errors.AsType[skipEvent](err); skip {
			h.logger.Warn("skipping an event", "log_id", int64(e.LogID), "error", err)
			return true
		}
		h.logger.Error("handling an event failed; retrying", "log_id", int64(e.LogID), "error", err, "retry_in", delay)
		s.faults.set(fault, fmt.Sprintf("%s retries the event at log_id %d: %v", what, e.LogID, err), followerGrace)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return false
		}
	}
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
	// Never back: a follower's goroutines may report out of order.
	position.at = max(position.at, logID)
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
