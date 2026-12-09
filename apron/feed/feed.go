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
// A Feed works on any connection a [Dialer] opens: a network one, with
// package [github.com/apron-chat/apron-server-go/apron/client], or one in
// the same program as its server, such as a server.Local. It imports only
// package apron.
package feed

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"iter"
	"slices"
	"sync"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
)

// Conn is a connection a Feed reads, or a bot (package apron/bot) speaks
// on: a network client's (client.Conn), or a server's in the same program
// (server.Local), signed in.
type Conn interface {
	// Call sends a request with params, any value that encodes as a JSON
	// object, and returns its result, or its error reply as an
	// *apron.Error. Once the connection has ended, its error wraps
	// apron.ErrClosed, or tells why it ended.
	Call(ctx context.Context, method string, params any) (jsontext.Value, error)
	// Identity is who the connection is signed in as: the user it asked
	// for, or the one the server made it, such as by a rename since, or
	// the zero User before it signs in, as UserID's "" tells. It is
	// shared, and read only, as server.Conn.Identity's is.
	Identity() apron.User
	// UserID is the connection's user_id, "" before it signs in.
	UserID() string
	// Done is closed once the connection has ended.
	Done() <-chan struct{}
	// Close ends the connection.
	Close() error
}

// A Dialer opens a connection, signed in, and hands each frame the server
// sends it but the replies to Call, which go to Call, to onFrame: in
// order, on a goroutine of the connection's own, from the server frame
// on. onFrame may be called before the Dialer returns: it waits until it
// has, so a reply to Call must never wait behind the frames onFrame has
// yet to take, as it does not on a server.Local. An error that wraps
// apron.ErrClosed says the connection will never open again, such as on a
// server that shut down, or with a token that was revoked.
//
// On a server.Server in the same program, a Dialer opens a Local
// connection:
//
//	func(_ context.Context, onFrame func(apron.Frame)) (feed.Conn, error) {
//		return srv.Local(server.LocalOptions{User: echo, OnFrame: onFrame})
//	}
//
// On any Apron server over the network, it dials one with package
// [github.com/apron-chat/apron-server-go/apron/client]:
//
//	func(ctx context.Context, onFrame func(apron.Frame)) (feed.Conn, error) {
//		return client.Dial(ctx, url, auth, client.OnFrame(onFrame))
//	}
type Dialer func(ctx context.Context, onFrame func(apron.Frame)) (Conn, error)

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
	// OnFrame, if set, gets each frame the server sends that carries no
	// record, such as activity, status, and notices, and every
	// room_update, which carries more than records (left, users): in
	// order, on a goroutine of the connection's own, as soon as it
	// arrives, which may be before the Feed yields the records that
	// arrived before it. It must not block for long.
	OnFrame func(apron.Frame)
	// PageSize is how many records each history request asks for; 0 is
	// the server's default.
	PageSize int
}

// Event is one logged record (§2.3), or a gap that the Feed cannot fill.
type Event struct {
	// Record is the record: its LogID, and exactly one of Room, Message,
	// Membership, and Reactions. A Gap has only its LogID, the last
	// log_id of the gap.
	apron.Record
	// Live is true for a record that arrived as it happened, and false for
	// one that the Feed read from history as it caught up, as it opened or
	// after its connection ended.
	Live bool
	// Gap, when set, says that the records from Gap.From to Gap.To are
	// gone: the server discarded them (history retention, §4.3.3) before
	// the Feed could read them.
	Gap *Gap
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
	dial    Dialer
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
}

// session is one connection's: its live records, and the catch-up from
// history that comes before them.
type session struct {
	conn  Conn
	ready chan struct{}

	mu       sync.Mutex
	live     []Event
	overflow bool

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
func Open(ctx context.Context, dial Dialer, o Options) (*Feed, error) {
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
	s, err := f.current(ctx)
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
func latestLogID(ctx context.Context, conn Conn) (apron.LogID, bool, error) {
	page, err := history(ctx, conn, apron.HistoryParams{Limit: 1})
	if apron.CodeOf(err) == apron.CodeUnsupported {
		return 0, false, nil
	}
	return page.LatestLogID, err == nil, err
}

func history(ctx context.Context, conn Conn, p apron.HistoryParams) (apron.HistoryResult, error) {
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
// lasts. When its connection ends, it opens another, waiting longer after
// each failure, and catches up from the last record it returned. Its
// error is ctx's, apron.ErrClosed once the Feed is closed, or why the
// Feed cannot go on: a Dialer's that wraps apron.ErrClosed, or an error
// reply to signing in, such as error/denied for a revoked token.
func (f *Feed) Next(ctx context.Context) (Event, error) {
	f.reading.Lock()
	defer f.reading.Unlock()
	wait := minReopen
	for {
		if err := ctx.Err(); err != nil {
			return Event{}, err
		}
		s, err := f.current(ctx)
		if err != nil {
			if f.failed() != nil || errors.Is(err, apron.ErrClosed) || ctx.Err() != nil {
				return Event{}, err
			}
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return Event{}, ctx.Err()
			case <-f.ctx.Done():
				return Event{}, apron.ErrClosed
			}
			wait = min(2*wait, maxReopen)
			continue
		}
		wait = minReopen
		ev, ok, err := f.step(ctx, s)
		if err != nil || ok {
			return ev, err
		}
	}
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
	if len(s.live) > 0 {
		ev := s.live[0]
		s.live = s.live[1:]
		s.mu.Unlock()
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
	first := !s.started
	if first {
		s.started = true
		if f.pos >= s.h {
			s.caughtUp = true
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
	if bound := page.LowerBound(); first && f.pos > 0 && bound > f.pos+1 {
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

// receive takes a frame of s's connection: its records wait for the
// reader, and the other frames go to OnFrame.
func (f *Feed) receive(s *session, frame apron.Frame) {
	head, err := frame.Head()
	if err != nil {
		return
	}
	var events []Event
	switch head.Method {
	case "message":
		var m apron.Message
		if json.Unmarshal(head.Params, &m) == nil && m.LogID != 0 {
			events = append(events, Event{Record: apron.Record{LogID: m.LogID, Message: &m}, Live: true})
		}
	case "reactions":
		var r apron.Reactions
		if json.Unmarshal(head.Params, &r) == nil && r.LogID != 0 {
			events = append(events, Event{Record: apron.Record{LogID: r.LogID, Reactions: &r}, Live: true})
		}
	case "room_update":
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
		if f.options.OnFrame != nil {
			f.options.OnFrame(frame)
		}
	}
	if len(events) == 0 {
		if head.Method != "room_update" && f.options.OnFrame != nil {
			f.options.OnFrame(frame)
		}
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.overflow {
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

// current returns the Feed's open connection, or opens one.
func (f *Feed) current(ctx context.Context) (*session, error) {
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
		s.conn.Close()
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

func done(conn Conn) bool {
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
func (f *Feed) Conn() (Conn, error) {
	s, err := f.current(f.ctx)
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
