// Package feed reads the log of every room a user joined, from where its
// reader left off, without gaps or repeats, across reconnects and runs:
// such as an agent that picks up what it missed since its last run, or
// that waits until someone mentions it.
//
// A [Feed] reads history with no room_id, which is the log of every room
// the user joined, as one log (§4.3), forward from after its [Cursor]'s
// place, then the records the server delivers live, holding those back
// while it reads, as §4.3.5 recovers a room. When its connection ends, it
// opens another, and catches up again from the last record it yielded.
// Its reader acknowledges what it has handled (Feed.Ack), which the Cursor
// saves, so that a crash delivers a record again rather than loses it:
//
//	f, err := feed.Open(ctx, dial, feed.Options{Cursor: feed.File(path)})
//	if err != nil {
//		return err
//	}
//	defer f.Close()
//	for ev, err := range f.Events(ctx) {
//		if err != nil {
//			return err
//		}
//		if m := ev.Message; m != nil && m.IsNew() {
//			handle(m)
//		}
//		f.Ack(ctx, ev.LogID)
//	}
//
// A Feed sees the rooms the user joined, and only those: a message in a
// room the user has not joined, such as one that mentions them in a public
// room, reaches them by a webhook's mentions trigger (§4.9.2), not here.
// It relies on the server delivering live records in log_id order, as
// aprond does.
//
// A Feed works on any connection an [apron.Dialer] opens: a network one, with
// package [github.com/apron-chat/apron-server-go/apron/client], or one in
// the same program as its server, such as a server.Local. It imports only
// package apron.
package feed

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"iter"
	"slices"
	"sync"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
)

// Start says where a Feed starts when its Cursor holds no place yet.
type Start int

const (
	// Now starts after the latest record, with what comes next.
	Now Start = iota
	// Beginning starts with the oldest record the server retains.
	Beginning
)

// Options configure a Feed.
type Options struct {
	// Cursor is where the Feed starts, and what Ack saves. Nil is a new
	// Memory.
	Cursor Cursor
	// From is where the Feed starts when the Cursor holds no place yet.
	From Start
	// Frames, if set, has the Feed yield the frames the server sends that
	// carry no record too, as Events with a Frame: the server frame,
	// notices, activity, status, user changes, errors about the
	// connection, and every room_update, which carries more than records
	// (left, users), before the records it carries. They come in the
	// order they arrived among the live records, after those the Feed
	// catches up on, and those of a connection that ended before the next
	// connection's, but for any its connection hands over after the next
	// one opened, which come as they arrive. Unlike records, a frame the Feed lost is lost: those
	// that arrived before a reader fell so far behind that the Feed
	// ended its connection.
	Frames bool
	// OnError, if set, gets each error the Feed recovers from, on the
	// goroutine of Next, before it tries again: a connection that failed
	// to open, or a page of history that failed. Next returns only the
	// errors it does not recover from.
	OnError func(error)
	// PageSize is how many records each history request asks for; 0 is
	// the server's default.
	PageSize int
}

// Event is one logged record (§2.3), a gap that the Feed cannot fill, or,
// with Options.Frames, a frame that carries no record.
type Event struct {
	// Record is the record: its LogID, and exactly one of Room, Message,
	// Membership, and Reactions. A Gap has only its LogID, the last
	// log_id of the gap; a Frame has none, its LogID 0.
	apron.Record
	// Live is true for a record that arrived as it happened, and false for
	// one that the Feed read from history as it caught up, as it opened or
	// after its connection ended.
	Live bool
	// Gap, when set, says that the records from Gap.From to Gap.To are
	// gone: the server discarded them (history retention, §4.3.3) before
	// the Feed could read them.
	Gap *Gap
	// Frame, when set, is a frame that carries no record, as it arrived,
	// live (Options.Frames). It is shared, and read only.
	Frame apron.Frame
}

// Gap is a stretch of the log that the server no longer holds.
type Gap struct {
	From, To apron.LogID
}

// Reopening waits at least this long, and at most that, before a Feed
// opens its connection again after a failure, doubling the wait after
// each one.
const (
	minReopen = time.Second
	maxReopen = time.Minute
)

// maxLive bounds the live records a connection holds for its reader: past
// it, the Feed ends the connection, and catches up from history on the
// next.
var maxLive = 4096

// Feed reads the log of every room its user joined. Its methods are safe
// for concurrent use, though Next and Events read one at a time.
type Feed struct {
	dial    apron.Dialer
	options Options
	cursor  Cursor
	ctx     context.Context
	cancel  context.CancelFunc

	// reading is held by Next, and guards pos.
	reading sync.Mutex
	// pos is the log_id of the last record yielded, or where the Feed
	// starts.
	pos apron.LogID

	// saving is held by Ack, and guards acked.
	saving sync.Mutex
	acked  apron.LogID

	// dialing is held while a connection opens, so that one opens at a
	// time; mu guards session and err, and is never held while one opens.
	dialing sync.Mutex
	mu      sync.Mutex
	session *session
	// err is why the Feed cannot go on, once it cannot.
	err error
	// carried are the live events of a connection that ended before Next
	// yielded them, which it yields before the next connection's.
	carried []Event
}

// session is one connection's: its live records, and the catch-up from
// history that comes before them.
type session struct {
	conn  apron.Conn
	ready chan struct{}

	mu       sync.Mutex
	live     []Event
	overflow bool
	// reading is set once the reader has caught up, and reads live
	// records: those left when the connection ends follow on from the
	// Feed's place.
	reading bool
	// carried is set once the Feed carried the live events of the ended
	// connection: frames that arrive after are carried as they arrive.
	carried bool

	// h is the latest_log_id of the user's rooms as the connection
	// opened: the records up to it come from history, and those above it
	// live (§4.3.5).
	h apron.LogID

	// The catch-up, used under Feed.reading.
	started  bool
	caughtUp bool
	params   apron.HistoryParams
	pending  []Event
}

// Open opens a Feed on the connections that dial opens: it loads the
// Cursor's place, and opens the first, which a Feed opens again when it
// ends. Its error is the Cursor's, or the Dialer's.
func Open(ctx context.Context, dial apron.Dialer, o Options) (*Feed, error) {
	f := &Feed{dial: dial, options: o, cursor: o.Cursor}
	if f.cursor == nil {
		f.cursor = &Memory{}
	}
	pos, err := f.cursor.Load(ctx)
	if err != nil {
		return nil, err
	}
	f.pos, f.acked = pos, pos
	f.ctx, f.cancel = context.WithCancel(context.Background())
	s, err := f.current(ctx, true)
	if err != nil {
		f.cancel()
		return nil, err
	}
	if pos == 0 && o.From == Now {
		f.pos = s.h
	}
	return f, nil
}

// latestLogID is the latest log_id of the rooms the user joined, and false
// on a server without history.
func latestLogID(ctx context.Context, conn apron.Conn) (apron.LogID, bool, error) {
	page, err := history(ctx, conn, apron.HistoryParams{Limit: 1})
	if apron.CodeOf(err) == apron.CodeUnsupported {
		return 0, false, nil
	}
	return page.LatestLogID, err == nil, err
}

func history(ctx context.Context, conn apron.Conn, p apron.HistoryParams) (apron.HistoryResult, error) {
	var page apron.HistoryResult
	raw, err := conn.Call(ctx, "history", p)
	if err == nil {
		err = json.Unmarshal(raw, &page)
	}
	return page, err
}

// Events yields each record once, in log_id order, as Next returns them,
// until ctx is done or the Feed cannot go on, which it yields as the
// error last.
func (f *Feed) Events(ctx context.Context) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		for {
			ev, err := f.Next(ctx)
			if !yield(ev, err) || err != nil {
				return
			}
		}
	}
}

// Next returns the next record: those it catches up on from history
// first, then those that arrive live, waiting for one as long as ctx
// lasts. When its connection ends, it opens another after a second,
// waiting longer after each failure, and catches up from the last record
// it returned. Its
// error is ctx's, apron.ErrClosed once the Feed is closed, or why the
// Feed cannot go on: a Dialer's that wraps apron.ErrClosed, or an error
// reply to signing in, such as error/denied for a revoked token.
func (f *Feed) Next(ctx context.Context) (Event, error) {
	f.reading.Lock()
	defer f.reading.Unlock()
	wait, reopen := minReopen, false
	retry := func(err error) error {
		if f.options.OnError != nil {
			f.options.OnError(err)
		}
		delay := wait
		if d, _, ok := apron.RetryDelay(err); ok {
			delay = max(delay, d)
		}
		wait = min(2*wait, maxReopen)
		select {
		case <-time.After(delay):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-f.ctx.Done():
			return apron.ErrClosed
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return Event{}, err
		}
		if f.ctx.Err() != nil {
			return Event{}, apron.ErrClosed
		}
		if ev, ok := f.takeCarried(); ok {
			return ev, nil
		}
		if s := f.ended(); s != nil {
			// Its live events come first.
			f.carry(s)
			if ev, ok := f.takeCarried(); ok {
				return ev, nil
			}
			// The server ended the connection: wait before opening
			// another, as a server that ends each at once would have it
			// opened again and again.
			select {
			case <-time.After(minReopen):
			case <-ctx.Done():
			case <-f.ctx.Done():
			}
			reopen = true
		}
		s, err := f.current(ctx, reopen)
		reopen = false
		if errors.Is(err, errEnded) {
			// It ended since ended looked: wait first.
			continue
		}
		if err != nil {
			if f.failed() != nil || errors.Is(err, apron.ErrClosed) || ctx.Err() != nil {
				return Event{}, err
			}
			if err := retry(err); err != nil {
				return Event{}, err
			}
			continue
		}
		ev, ok, err := f.step(ctx, s)
		if err != nil {
			// A page of history failed on a connection still open, such
			// as with retry_after: read it again.
			if ctx.Err() != nil {
				return Event{}, ctx.Err()
			}
			if err := retry(err); err != nil {
				return Event{}, err
			}
			continue
		}
		if ok {
			wait = minReopen
			return ev, nil
		}
	}
}

// takeCarried returns the next event carried from a connection that
// ended, if there is one that comes after the Feed's place.
func (f *Feed) takeCarried() (Event, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for len(f.carried) > 0 {
		ev := f.carried[0]
		f.carried = f.carried[1:]
		if ev.Frame != nil {
			return ev, true
		}
		if ev.LogID > f.pos {
			f.pos = ev.LogID
			return ev, true
		}
	}
	return Event{}, false
}

// ended returns the Feed's session if its connection ended, other than
// because its reader fell behind.
func (f *Feed) ended() *session {
	f.mu.Lock()
	s := f.session
	f.mu.Unlock()
	if s == nil || !done(s.conn) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.overflow {
		return nil
	}
	return s
}

// step returns the next record of s, if it has one now: one it caught up
// on, or else a live one. Without one, it waits for one, or for s to end,
// and reports false.
func (f *Feed) step(ctx context.Context, s *session) (Event, bool, error) {
	if len(s.pending) > 0 {
		ev := s.pending[0]
		s.pending = s.pending[1:]
		if ev.Gap == nil && ev.LogID <= f.pos {
			return Event{}, false, nil
		}
		f.pos = ev.LogID
		return ev, true, nil
	}
	if !s.caughtUp {
		return Event{}, false, f.catchUp(ctx, s)
	}
	s.mu.Lock()
	s.reading = true
	if len(s.live) > 0 {
		ev := s.live[0]
		s.live = s.live[1:]
		s.mu.Unlock()
		if ev.Frame != nil {
			return ev, true, nil
		}
		if ev.LogID <= max(s.h, f.pos) {
			return Event{}, false, nil
		}
		f.pos = ev.LogID
		return ev, true, nil
	}
	s.mu.Unlock()
	select {
	case <-s.ready:
	case <-s.conn.Done():
	case <-ctx.Done():
	case <-f.ctx.Done():
	}
	return Event{}, false, nil
}

// catchUp reads the next page of history after the Feed's place into s's
// pending records, forward up to the latest_log_id as s's connection
// opened, as §4.3.5 recovers a room. A page that fails on a connection
// that ended is no error: the next connection catches up again.
func (f *Feed) catchUp(ctx context.Context, s *session) error {
	// The first page is read again until it succeeds.
	first := !s.started
	if first {
		if f.pos >= s.h {
			s.started, s.caughtUp = true, true
			return nil
		}
		s.params = apron.HistoryParams{After: apron.At(f.pos + 1), Before: apron.At(s.h), Limit: f.options.PageSize}
	}
	page, err := history(ctx, s.conn, s.params)
	if err != nil {
		if done(s.conn) || ctx.Err() != nil {
			return nil
		}
		return err
	}
	s.started = true
	// The gap ends at H at most: a bound past it, such as the
	// latest_log_id of a server that keeps no history, covers records
	// that arrive live.
	if bound := min(page.LowerBound(), s.h+1); first && f.pos > 0 && bound > f.pos+1 {
		gap := &Gap{From: f.pos + 1, To: bound - 1}
		s.pending = append(s.pending, Event{Record: apron.Record{LogID: gap.To}, Gap: gap})
	}
	s.pending = append(s.pending, records(page, false)...)
	next, ok := s.params.Next(page)
	s.params, s.caughtUp = next, !ok
	return nil
}

// records returns a history page's records as Events, in log_id order.
func records(page apron.HistoryResult, live bool) []Event {
	events := make([]Event, 0, len(page.Rooms)+len(page.Messages)+len(page.Reactions)+len(page.Memberships))
	for i := range page.Rooms {
		events = append(events, Event{Record: apron.Record{LogID: page.Rooms[i].LogID, Room: &page.Rooms[i]}, Live: live})
	}
	for i := range page.Messages {
		events = append(events, Event{Record: apron.Record{LogID: page.Messages[i].LogID, Message: &page.Messages[i]}, Live: live})
	}
	for i := range page.Reactions {
		events = append(events, Event{Record: apron.Record{LogID: page.Reactions[i].LogID, Reactions: &page.Reactions[i]}, Live: live})
	}
	for i := range page.Memberships {
		events = append(events, Event{Record: apron.Record{LogID: page.Memberships[i].LogID, Membership: &page.Memberships[i]}, Live: live})
	}
	slices.SortStableFunc(events, func(a, b Event) int { return cmp.Compare(a.LogID, b.LogID) })
	return events
}

// receive takes a frame of s's connection: its records, and with
// Options.Frames the frame itself when it carries no record, or is a
// room_update, wait for the reader.
func (f *Feed) receive(s *session, frame apron.Frame) {
	var events []Event
	head, err := frame.Head()
	switch {
	case err != nil:
	case head.Method == "message":
		var m apron.Message
		if json.Unmarshal(head.Params, &m) == nil && m.LogID != 0 {
			events = append(events, Event{Record: apron.Record{LogID: m.LogID, Message: &m}, Live: true})
		}
	case head.Method == "reactions":
		var r apron.Reactions
		if json.Unmarshal(head.Params, &r) == nil && r.LogID != 0 {
			events = append(events, Event{Record: apron.Record{LogID: r.LogID, Reactions: &r}, Live: true})
		}
	case head.Method == "room_update":
		var u apron.RoomUpdate
		if json.Unmarshal(head.Params, &u) == nil {
			var page apron.HistoryResult
			for _, v := range slices.Concat(u.Joined, u.Updated) {
				if v.LogID != 0 {
					page.Rooms = append(page.Rooms, v.Room)
				}
			}
			page.Memberships = u.Memberships
			events = records(page, true)
		}
		if f.options.Frames {
			events = slices.Insert(events, 0, Event{Live: true, Frame: frame})
		}
	}
	if len(events) == 0 {
		if !f.options.Frames {
			return
		}
		events = []Event{{Live: true, Frame: frame}}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.overflow {
		return
	}
	if s.carried {
		// The connection ended, and the Feed went on without it: its
		// records come from the next one's catch-up, and its frames
		// after the rest.
		if events = slices.DeleteFunc(events, func(ev Event) bool { return ev.Frame == nil }); len(events) > 0 {
			f.mu.Lock()
			f.carried = append(f.carried, events...)
			f.mu.Unlock()
		}
		return
	}
	if len(s.live)+len(events) > maxLive {
		// The reader fell behind: end the connection, and catch up on
		// the next.
		s.overflow, s.live = true, nil
		if s.conn != nil {
			go s.conn.Close()
		}
	} else {
		s.live = append(s.live, events...)
	}
	select {
	case s.ready <- struct{}{}:
	default:
	}
}

// errEnded is current's error, to Next, for a connection the server
// ended, which Next waits before it opens again.
var errEnded = errors.New("feed: the connection ended")

// current returns the Feed's open connection, or opens one. A connection
// the server ended it opens again only if reopen is set, and otherwise
// reports errEnded.
func (f *Feed) current(ctx context.Context, reopen bool) (*session, error) {
	f.dialing.Lock()
	defer f.dialing.Unlock()
	f.mu.Lock()
	s, err := f.session, f.err
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if f.ctx.Err() != nil {
		return nil, apron.ErrClosed
	}
	if s != nil {
		s.mu.Lock()
		overflow := s.overflow
		s.mu.Unlock()
		if !overflow && !done(s.conn) {
			return s, nil
		}
		if !overflow && !reopen {
			return nil, errEnded
		}
		s.conn.Close()
		f.carry(s)
		// Gone, even if the next fails to open: Next then waits as a
		// failure has it wait, not again as for an end.
		f.mu.Lock()
		f.session = nil
		f.mu.Unlock()
	}
	s = &session{ready: make(chan struct{}, 1)}
	dialCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(f.ctx, cancel)
	defer stop()
	conn, err := f.dial(dialCtx, func(frame apron.Frame) { f.receive(s, frame) })
	if err != nil {
		if fatal(err) {
			f.mu.Lock()
			f.err = err
			f.mu.Unlock()
		}
		if f.ctx.Err() != nil {
			return nil, apron.ErrClosed
		}
		return nil, err
	}
	s.mu.Lock()
	s.conn = conn
	overflow := s.overflow
	s.mu.Unlock()
	if overflow {
		conn.Close()
	}
	h, ok, err := latestLogID(dialCtx, conn)
	if err != nil {
		conn.Close()
		if f.ctx.Err() != nil {
			return nil, apron.ErrClosed
		}
		return nil, err
	}
	// Without history, every record comes live.
	s.h, s.caughtUp = h, !ok
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ctx.Err() != nil {
		conn.Close()
		return nil, apron.ErrClosed
	}
	f.session = s
	return s, nil
}

// carry keeps the live events of s, whose connection ended, that Next
// has yet to yield: the frames, and, once s caught up, the records too,
// which follow on from the Feed's place. Records that arrived as s caught
// up are left to the next connection's catch-up instead.
func (f *Feed) carry(s *session) {
	s.mu.Lock()
	live, reading := s.live, s.reading
	s.live, s.carried = nil, true
	s.mu.Unlock()
	if !reading {
		live = slices.DeleteFunc(live, func(ev Event) bool { return ev.Frame == nil })
	}
	if len(live) == 0 {
		return
	}
	f.mu.Lock()
	f.carried = append(f.carried, live...)
	f.mu.Unlock()
}

// fatal reports whether a Dialer's error ends a Feed: one that says the
// connection never opens again, or an error reply to signing in but
// error/retry_after, such as error/denied for a revoked token, after which
// a client does not sign in again on its own (§1.1).
func fatal(err error) bool {
	if errors.Is(err, apron.ErrClosed) {
		return true
	}
	var e *apron.Error
	return errors.As(err, &e) && e.Code != apron.CodeRetryAfter
}

func (f *Feed) failed() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

func done(conn apron.Conn) bool {
	select {
	case <-conn.Done():
		return true
	default:
		return false
	}
}

// Ack saves id with the Cursor as the place to start from next time: the
// reader has handled every record up to it. An id at or below the place
// saved already changes nothing. A Feed never acknowledges on its own.
func (f *Feed) Ack(ctx context.Context, id apron.LogID) error {
	f.saving.Lock()
	defer f.saving.Unlock()
	if id <= f.acked {
		return nil
	}
	if err := f.cursor.Save(ctx, id); err != nil {
		return err
	}
	f.acked = id
	return nil
}

// Conn returns the Feed's connection, for requests such as a reply,
// opened again if it has ended: the records of a new one come from Next
// as ever. Once the Feed is closed, its error is apron.ErrClosed.
func (f *Feed) Conn() (apron.Conn, error) {
	s, err := f.current(f.ctx, true)
	if err != nil {
		return nil, err
	}
	return s.conn, nil
}

// Close closes the Feed and its connection. Next and Events then return
// apron.ErrClosed.
func (f *Feed) Close() error {
	f.cancel()
	f.dialing.Lock()
	defer f.dialing.Unlock()
	f.mu.Lock()
	s := f.session
	f.session = nil
	f.mu.Unlock()
	if s != nil {
		return s.conn.Close()
	}
	return nil
}
