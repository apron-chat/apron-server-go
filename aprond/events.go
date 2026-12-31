package aprond

import (
	"bytes"
	"container/heap"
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
// More kinds may come, such as records of users' profiles: a follower
// ignores a kind it does not know. A link is never handed a new kind
// (Link.Outbound) unless it declares a Capabilities bit that a new kind
// comes with.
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
	// redacted record (Redacted).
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
	// LinkRoom is, for a record a link's act wrote (Link), the remote
	// room the act was for: the Remote of the link's room the record is
	// of (LinkOptions.Rooms), as it was when the record was written; ""
	// for a record of no room of the link's, or one a server before
	// LinkRoom wrote. A bridge sends a record back to no remote room it
	// came from (Link.Outbound), but may send it to another.
	LinkRoom string
	// Redacted is set on an event of a message snapshot that a later
	// deletion of the message rewrote, in place, as its tombstone (§4.4):
	// an earlier record of the message, read after the deletion, which is
	// an event of its own that follows, at its own log_id. Its Record is
	// the tombstone, deleted and without body, but it deletes nothing
	// itself: the deletion's event does. A follower reads such a record when it reads
	// the log again, as Follow and FollowBy do after a restart, and
	// FollowBy's partitions behind as they catch up, which hand an event
	// at least once, and OnEventFrom from an earlier log_id. A bridge
	// sends nothing of it (Link.Outbound). An event read before the
	// deletion, of the record as it was, is not Redacted.
	Redacted bool
}

// eventOf is a follower's event of a record: its own copy of the record's
// rooms and bytes, and whether a later deletion redacted it, which the
// record keeps (roomlog.Record.Redacted).
func eventOf(r *roomlog.Record) Event {
	return Event{Kind: eventKinds[r.Kind], LogID: apron.LogID(r.ID), Rooms: slices.Clone(r.Rooms), Record: slices.Clone(r.Raw), Link: r.Link, LinkRoom: r.LinkRoom, Redacted: r.Redacted}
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
// it doubles, up to a minute, but one an error from RetryEventAfter
// names. The events after it wait meanwhile.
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
// partitions' cursors (followPartitionKey).
const (
	followCursorKey       = reservedKeyPrefix + "follow"
	followPartitionPrefix = followCursorKey + "/"
)

// followPartitionKey keeps the cursor of FollowBy's partition name.
func followPartitionKey(name string) string { return followPartitionPrefix + name }

// FollowBy is Follow with a place for each partition of the log, which
// partition names for each event, such as the remote rooms it goes out
// to (Link.Outbound): fn is called with the events of each partition in
// order, with the partition's name, and the partitions' calls run at
// once, so that a partition whose fn fails, or waits, such as one for a
// remote channel that is down or that limits what is sent to it, holds
// up only its partition's later events, while the others go on. An
// event goes to each partition partition names for it, once each, in no
// order between them, so that one sent to two remote rooms goes to each
// in turn with that room's other events; one it names none for is
// skipped, as is the name "". An error fn returns is retried as with
// OnEventFrom, and RetryEventAfter hands the event again after its delay,
// each for its partition alone. partition must be quick and safe for
// concurrent use: it may read the server (Host, Link), but not wait. It
// is called in log order as the log is read, and again as the log is
// read again (below), so it names the same partitions for an event each
// time, but as the extension's own changes say, such as a link's rooms.
// Partitions are the extension's, one namespace for all of its links: an
// extension that follows several links names each link's apart, such as
// by its address.
//
// Each event is handled at least once, across restarts too, as with
// Follow: each partition's place is kept in the store, and so is a floor
// below which every event is handled, from which the log is read again
// after a restart, each partition skipping what it handled. The events
// read that partitions have yet to handle are kept in memory up to a
// bound for all of them together, whatever their number: past it, a
// partition lets go of them, and its events are read from the log again
// once it is ready for them, one reading for all the partitions behind,
// so that a channel down for a day holds no day of the log in memory,
// and loses none of it. A partition with nothing to handle, or that
// waits to retry an event, holds no goroutine. It starts from the latest
// record the first time the extension follows the log, and from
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
	f := &partitioned{
		h: r.Host, kv: kv, partition: partition, fn: fn, floor: floor, reported: floor, read: floor, places: make(map[string]*place),
		fault: FaultCode("follower:" + r.name + ".FollowBy"), kick: make(chan struct{}, 1),
	}
	f.pending.key, f.pending.slot = (*place).low, 0
	f.idle.key, f.idle.slot = func(p *place) int64 { return p.at }, 1
	s := r.s
	s.mu.RLock()
	for _, key := range s.extData.Keys(kv.kind(), followPartitionPrefix) {
		var at int64
		if raw, ok := s.extData.Get(kv.kind(), key); ok && json.Unmarshal(raw, &at) == nil {
			p := &place{name: strings.TrimPrefix(key, followPartitionPrefix), at: at, scanned: at}
			f.places[p.name] = p
			heap.Push(&f.idle, p)
		}
	}
	s.mu.RUnlock()
	f.position = s.followers.add(fmt.Sprintf("extension %s's FollowBy", r.name), floor)
	r.partitioned = f
	r.Go(f.run)
}

// followBudget bounds the events that FollowBy's partitions keep in
// memory together that they have yet to handle, followBacklog what one
// partition keeps, and followRefill the least that a reading of the log
// for the partitions behind (catchUp) hands each, past the budget, so
// that partitions that hold their events for long, such as those of a
// channel that is down, hold up no other. followGather is how long that
// reading waits for the partitions behind to be ready for it, so that
// one reading serves them all.
var (
	followBudget  = 4096
	followBacklog = 1024
	followRefill  = 16
	followGather  = 50 * time.Millisecond
)

// partitioned is a follower of the log with a place for each partition
// (FollowBy). Its read goroutine (run) reads the log in order, and hands
// each event to its partitions' queues while they keep up, within the
// budget; a goroutine runs each partition that has events to handle
// (handle), and one reads the log again for the partitions behind
// (catchUp). mu guards everything below it.
type partitioned struct {
	h         *Host
	kv        KV
	partition func(Event) []string
	fn        func(ctx context.Context, partition string, e Event) error
	position  *follower
	fault     FaultCode
	// kick wakes catchUp when a partition is ready for its events.
	kick chan struct{}

	mu     sync.Mutex
	places map[string]*place
	// read is the log_id of the last event the read goroutine read, and
	// queued the events the places' queues hold, all of them.
	read   int64
	queued int
	// pending holds the places with events yet to handle, by the log_id
	// below the first (place.low), so that the floor is its least; idle
	// the others, by the log_id of the last they handled, which a floor
	// at or above it forgets.
	pending, idle placeHeap
	// behind counts the places behind, wanting those of them that are
	// ready for their events, which catchUp reads, since wantedAt, and
	// catching is set while catchUp runs.
	behind   int
	wanting  []*place
	wantedAt time.Time
	catching bool
	// floor is the floor last stored: every event up to it is handled;
	// reported the floor last reported (followers), unstored the times it
	// moved since floor was stored.
	floor, reported int64
	unstored        int
	// advancing serializes advance, which the read goroutine and each
	// partition's call, so that the floors it stores and reports go only
	// up, in order.
	advancing sync.Mutex
}

// place is a partition's: at is the log_id of the last event it handled,
// and queue the events read for it that it has yet to handle, the first
// of which its goroutine is handling while running. scanned is the
// log_id up to which each of its events is handled or queued: the read
// goroutine queues the partition's events while it is not behind, and
// once the budget or its bound is reached, it lets go of them (behind),
// and catchUp reads them from the log again, after scanned, once its
// queue is empty (wanting), and is reading set while it does. waiting
// is set while it waits to retry its first event, after backoff, which
// is 0 until a call fails.
type place struct {
	name             string
	at, scanned      int64
	queue            []Event
	running, waiting bool
	behind, wanting  bool
	reading          bool
	backoff          time.Duration
	// heap is the place's index in partitioned's pending and idle heaps,
	// plus one; 0 for none.
	heap [2]int
}

// low is the log_id below the first event the place has yet to handle,
// for a place that has one: every event of its up to it is handled.
func (p *place) low() int64 {
	if len(p.queue) > 0 {
		return int64(p.queue[0].LogID) - 1
	}
	return p.scanned
}

// placeHeap is a min-heap of places by key, which keeps each place's
// index in its slot of place.heap (container/heap).
type placeHeap struct {
	places []*place
	key    func(*place) int64
	slot   int
}

func (h *placeHeap) Len() int           { return len(h.places) }
func (h *placeHeap) Less(i, j int) bool { return h.key(h.places[i]) < h.key(h.places[j]) }
func (h *placeHeap) Swap(i, j int) {
	h.places[i], h.places[j] = h.places[j], h.places[i]
	h.places[i].heap[h.slot], h.places[j].heap[h.slot] = i+1, j+1
}
func (h *placeHeap) Push(x any) {
	p := x.(*place)
	h.places = append(h.places, p)
	p.heap[h.slot] = len(h.places)
}
func (h *placeHeap) Pop() any {
	p := h.places[len(h.places)-1]
	h.places[len(h.places)-1] = nil
	h.places = h.places[:len(h.places)-1]
	p.heap[h.slot] = 0
	return p
}

// set puts p in the heap, or moves it to where its key says now, when in
// is set, and takes it out otherwise.
func (h *placeHeap) set(p *place, in bool) {
	i := p.heap[h.slot] - 1
	switch {
	case in && i < 0:
		heap.Push(h, p)
	case in:
		heap.Fix(h, i)
	case i >= 0:
		heap.Remove(h, i)
	}
}

// update files p in the heaps as its state says, after a change of its
// queue, place, or state.
func (f *partitioned) update(p *place) {
	pending := len(p.queue) > 0 || p.behind
	f.pending.set(p, pending)
	f.idle.set(p, !pending && !p.running)
}

// ready starts p's goroutine, if it has events to handle and none runs,
// or else, behind with none, has catchUp read its events. It reports
// whether to start its goroutine, which start does once mu is released.
func (f *partitioned) ready(p *place) bool {
	switch {
	case p.running || p.waiting:
		return false
	case len(p.queue) > 0:
		p.running = true
		return true
	case p.behind && !p.wanting && !p.reading:
		p.wanting = true
		if len(f.wanting) == 0 {
			f.wantedAt = time.Now()
		}
		f.wanting = append(f.wanting, p)
		if !f.catching {
			f.catching = true
			f.h.Go(f.catchUp)
		} else {
			select {
			case f.kick <- struct{}{}:
			default:
			}
		}
	}
	return false
}

// start starts the goroutines of the places ready reported, once mu is
// released.
func (f *partitioned) start(places []*place) {
	for _, p := range places {
		f.h.Go(func(ctx context.Context) { f.handle(ctx, p) })
	}
}

// run reads the log from the floor, and hands each event to its
// partitions, until ctx is done.
func (f *partitioned) run(ctx context.Context) {
	s := f.h.s
	cursor := f.floor
	var starting []*place
	for {
		s.mu.RLock()
		read, changed := s.log.PrepareAfter(cursor, eventBatch)
		s.mu.RUnlock()
		records, _, err := read.Read()
		if err != nil {
			if !waitReadRetry(ctx) {
				return
			}
			continue
		}
		batch := make([]Event, 0, len(records))
		for _, r := range records {
			batch = append(batch, eventOf(r))
		}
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
				if p := f.hand(name, e); p != nil {
					starting = append(starting, p)
				}
			}
			f.mu.Unlock()
			f.start(starting)
			starting = starting[:0]
			cursor = int64(e.LogID)
		}
		if f.advance(true) != nil {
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

// hand queues the event e, which the read goroutine read, for the
// partition name, unless it handled it before a restart or is behind,
// and returns its place when its goroutine is to start. Once its
// bound, or the budget, is reached, the partition is behind.
func (f *partitioned) hand(name string, e Event) *place {
	logID := int64(e.LogID)
	p := f.places[name]
	switch {
	case p == nil:
		// A partition without a place has no event before e that it has
		// yet to handle: it would have a place.
		p = &place{name: name, scanned: logID - 1}
		f.places[name] = p
	case p.at >= logID || p.behind:
		return nil
	}
	if len(p.queue) >= followBacklog || f.queued >= followBudget {
		p.behind = true
		f.behind++
		f.update(p)
		f.ready(p)
		return nil
	}
	p.queue = append(p.queue, e)
	p.scanned = logID
	f.queued++
	if len(p.queue) > 1 {
		return nil
	}
	f.update(p)
	if f.ready(p) {
		return p
	}
	return nil
}

// handle calls fn with each event of the partition's queue, in order,
// and keeps its place in the store, until its queue is empty, or an
// event is to be handed again later, when it waits without a goroutine.
func (f *partitioned) handle(ctx context.Context, p *place) {
	for {
		f.mu.Lock()
		if len(p.queue) == 0 {
			p.running = false
			f.update(p)
			f.ready(p)
			f.mu.Unlock()
			_ = f.advance(true)
			return
		}
		e := p.queue[0]
		backoff := p.backoff
		f.mu.Unlock()
		retry, done := f.h.attempt(ctx, "FollowBy", f.fault, func(ctx context.Context, e Event) error { return f.fn(ctx, p.name, e) }, e, &backoff)
		if !done {
			if ctx.Err() != nil {
				return
			}
			f.mu.Lock()
			p.backoff = backoff
			p.running, p.waiting = false, true
			f.mu.Unlock()
			time.AfterFunc(retry, func() {
				f.mu.Lock()
				p.waiting = false
				again := f.ready(p)
				f.mu.Unlock()
				if again {
					f.start([]*place{p})
				}
			})
			return
		}
		if f.kv.put(followPartitionKey(p.name), int64(e.LogID)) != nil {
			return // the store is closed
		}
		f.mu.Lock()
		p.backoff = 0
		p.queue[0] = Event{}
		p.queue = p.queue[1:]
		f.queued--
		p.at = int64(e.LogID)
		f.update(p)
		f.mu.Unlock()
		if f.advance(false) != nil {
			return
		}
	}
}

// catchUp reads the log again for the partitions behind that are ready
// for their events (wanting), once for all of them: from the place of
// the earliest, it hands each event to each of them that it is of, up to
// a share of the budget each, at least followRefill. One that gets its
// share is behind still, and is read for again once it handled it; the
// others, once the reading reaches the read goroutine, are behind no
// more, and the read goroutine queues their next events. It waits for
// every partition behind to be ready, up to followGather, so that one
// reading serves them, and returns once none is.
func (f *partitioned) catchUp(ctx context.Context) {
	s := f.h.s
	var starting []*place
	for {
		f.mu.Lock()
		if len(f.wanting) == 0 {
			f.catching = false
			f.mu.Unlock()
			return
		}
		if wait := followGather - time.Since(f.wantedAt); len(f.wanting) < f.behind && wait > 0 {
			f.mu.Unlock()
			select {
			case <-f.kick:
			case <-time.After(wait):
			case <-ctx.Done():
				return
			}
			continue
		}
		group := make(map[string]*place, len(f.wanting))
		cursor := f.read
		for _, p := range f.wanting {
			p.wanting, p.reading = false, true
			group[p.name] = p
			cursor = min(cursor, p.scanned)
		}
		f.wanting = f.wanting[:0]
		share := min(followBacklog, max(followRefill, (followBudget-f.queued)/len(group)))
		f.mu.Unlock()

		got := make(map[*place]int, len(group))
		for {
			f.mu.Lock()
			upto := f.read
			if cursor >= upto || len(group) == 0 {
				// The rest are up to the read goroutine, which queues their
				// next events from now on.
				for _, p := range group {
					p.scanned = max(p.scanned, cursor)
					p.behind, p.reading = false, false
					f.behind--
					f.update(p)
				}
				f.mu.Unlock()
				break
			}
			f.mu.Unlock()
			if ctx.Err() != nil {
				return
			}
			s.mu.RLock()
			read, _ := s.log.PrepareAfter(cursor, eventBatch)
			s.mu.RUnlock()
			records, _, err := read.Read()
			if err != nil {
				// Not a part retention discarded: read it again.
				if !waitReadRetry(ctx) {
					return
				}
				continue
			}
			batch := make([]Event, 0, len(records))
			for _, r := range records {
				if r.ID > upto {
					break
				}
				batch = append(batch, eventOf(r))
			}
			if len(batch) == 0 {
				// History retention discarded the rest.
				cursor = upto
				continue
			}
			type handout struct {
				p *place
				e Event
			}
			var out []handout
			var full []*place
			for _, e := range batch {
				if len(group) == 0 {
					break // each has its share
				}
				logID := int64(e.LogID)
				for _, name := range partitionsOf(f.partition, e) {
					if p := group[name]; p != nil && p.scanned < logID {
						out = append(out, handout{p, e})
						if got[p]++; got[p] == share {
							delete(group, name)
							full = append(full, p)
						}
					}
				}
				cursor = logID
			}
			f.mu.Lock()
			for _, p := range full {
				p.reading = false
			}
			for _, h := range out {
				p := h.p
				p.queue = append(p.queue, h.e)
				p.scanned = int64(h.e.LogID)
				f.queued++
				if len(p.queue) == 1 {
					f.update(p)
					if f.ready(p) {
						starting = append(starting, p)
					}
				}
			}
			f.mu.Unlock()
			f.start(starting)
			starting = starting[:0]
		}
		if f.advance(true) != nil {
			return
		}
	}
}

// advance reports the floor, once it moved: the event before the first
// one a partition has yet to handle, or else the last one read. It stores
// it with store, or once it moved eventBatch times since it was last
// stored, and forgets the places at or below the floor it stores, which a
// read from the floor does not need.
func (f *partitioned) advance(store bool) error {
	f.advancing.Lock()
	defer f.advancing.Unlock()
	f.mu.Lock()
	floor := f.read
	if len(f.pending.places) > 0 {
		floor = min(floor, f.pending.places[0].low())
	}
	moved := floor > f.reported
	if moved {
		f.reported = floor
		f.unstored++
	}
	if floor <= f.floor || !store && f.unstored < eventBatch {
		f.mu.Unlock()
		if moved {
			f.h.s.followers.advance(f.position, floor)
		}
		return nil
	}
	f.unstored = 0
	f.floor = floor
	var stale []string
	for len(f.idle.places) > 0 && f.idle.places[0].at <= floor {
		p := heap.Pop(&f.idle).(*place)
		stale = append(stale, p.name)
		delete(f.places, p.name)
	}
	f.mu.Unlock()
	if err := f.kv.put(followCursorKey, floor); err != nil {
		return err
	}
	for _, name := range stale {
		if err := f.kv.deleteKey(followPartitionKey(name)); err != nil {
			return err
		}
	}
	f.h.s.followers.advance(f.position, floor)
	return nil
}

// SkipEvent wraps an error that handling an event can never get past, such
// as a record the extension cannot use: OnEventFrom, Follow, and FollowBy
// log it and go on to the next event instead of retrying.
func SkipEvent(err error) error { return skipEvent{err} }

type skipEvent struct{ error }

func (e skipEvent) Unwrap() error { return e.error }

// RetryEventAfter wraps an error of an event that cannot be handled yet,
// and is to be handed again after d, at least, such as one a remote
// network asks to send again later: OnEventFrom, Follow, and FollowBy log
// it, and call fn with the event again once d has passed, instead of after
// their delay for a failure, which it leaves as it is. FollowBy's
// partition holds no goroutine meanwhile, where waiting in fn would hold
// one. A d below zero is zero.
func RetryEventAfter(d time.Duration, err error) error { return retryEvent{d: max(d, 0), error: err} }

type retryEvent struct {
	d time.Duration
	error
}

func (e retryEvent) Unwrap() error { return e.error }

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
			read, changed := s.log.PrepareAfter(cursor, eventBatch)
			// A follower that keeps its place across restarts is told once
			// when history retention discarded records it had not handled
			// (Config.HistoryRecords, HistoryMaxAge).
			if discarded := s.log.Discarded(); handled != nil && !warned && cursor > 0 && cursor < discarded {
				warned = true
				h.logger.Warn("history retention discarded events before this follower handled them", "after", cursor, "through", discarded)
			}
			s.mu.RUnlock()
			records, _, err := read.Read()
			if err != nil {
				if !waitReadRetry(ctx) {
					return
				}
				continue
			}
			batch := make([]Event, 0, len(records))
			for _, r := range records {
				batch = append(batch, eventOf(r))
			}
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
// SkipEvent, or ctx is done, which it reports false for, waiting between
// calls as attempt says.
func (h *Host) deliver(ctx context.Context, what string, fault FaultCode, fn func(ctx context.Context, e Event) error, e Event) bool {
	var backoff time.Duration
	for {
		wait, done := h.attempt(ctx, what, fault, fn, e, &backoff)
		if done {
			return true
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return false
		}
	}
}

// attempt calls fn with e once, and reports whether it is done with it:
// handled, or skipped (SkipEvent); and otherwise how long to wait before
// calling it again: RetryEventAfter's delay, or else backoff, the delay
// after the event's last failure, which it doubles, from a second up to a
// minute. A failure is logged, and its fault reported until a call
// succeeds (health.go).
func (h *Host) attempt(ctx context.Context, what string, fault FaultCode, fn func(ctx context.Context, e Event) error, e Event, backoff *time.Duration) (time.Duration, bool) {
	err := fn(ctx, e)
	if err == nil {
		if *backoff > 0 {
			h.s.faults.clear(fault)
			*backoff = 0
		}
		return 0, true
	}
	if _, skip := errors.AsType[skipEvent](err); skip {
		h.logger.Warn("skipping an event", "log_id", int64(e.LogID), "error", err)
		return 0, true
	}
	if later, ok := errors.AsType[retryEvent](err); ok {
		h.logger.Info("handling an event later", "log_id", int64(e.LogID), "error", later.error, "retry_in", later.d)
		return later.d, false
	}
	if *backoff == 0 {
		*backoff = time.Second
	} else {
		*backoff = min(2**backoff, time.Minute)
	}
	h.logger.Error("handling an event failed; retrying", "log_id", int64(e.LogID), "error", err, "retry_in", *backoff)
	h.s.faults.set(fault, fmt.Sprintf("%s retries the event at log_id %d: %v", what, e.LogID, err), followerGrace)
	return *backoff, false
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

// recordDecoders keep the decoders of recordExt, which every save of a
// message may call.
var recordDecoders = sync.Pool{New: func() any { return new(recordDecoder) }}

type recordDecoder struct {
	r   bytes.Reader
	dec jsontext.Decoder
}

// recordExt is a copy of the value under name in the ext of a record's
// object, nil for none, read without decoding the rest. The server encodes
// records, so a member's name is never escaped.
func recordExt(record jsontext.Value, name string) jsontext.Value {
	if len(record) == 0 {
		return nil
	}
	d := recordDecoders.Get().(*recordDecoder)
	defer func() {
		d.r.Reset(nil)
		d.dec.Reset(&d.r)
		recordDecoders.Put(d)
	}()
	d.r.Reset(record)
	d.dec.Reset(&d.r)
	if found := member(&d.dec, "ext"); !found {
		return nil
	}
	if found := member(&d.dec, name); !found {
		return nil
	}
	value, err := d.dec.ReadValue()
	if err != nil {
		return nil
	}
	return bytes.Clone(value)
}

// member reads the start of the object at dec, then its members up to the
// one of name, before whose value it leaves dec, and reports whether there
// is one.
func member(dec *jsontext.Decoder, name string) bool {
	if dec.PeekKind() != '{' {
		return false
	}
	if _, err := dec.ReadToken(); err != nil {
		return false
	}
	for dec.PeekKind() == '"' {
		quoted, err := dec.ReadValue()
		if err != nil {
			return false
		}
		if len(quoted) == len(name)+2 && string(quoted[1:len(quoted)-1]) == name {
			return true
		}
		if err := dec.SkipValue(); err != nil {
			return false
		}
	}
	return false
}

// readRetry is how long a follower waits to read the log again after a
// read of the store failed (Log.OnError reports it).
var readRetry = time.Second

// waitReadRetry waits readRetry, reporting false once ctx is done first.
func waitReadRetry(ctx context.Context) bool {
	select {
	case <-time.After(readRetry):
		return true
	case <-ctx.Done():
		return false
	}
}
