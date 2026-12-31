// Package roomlog is a server's single append-only log (PROTOCOL.md §2):
// its records, the log_id sequence they share, each room's log, history
// pages over one or more rooms' logs (§4.3), the feed that extensions
// follow, and how records are kept in a store.
//
// It knows nothing of users, connections, or delivery: the server builds a
// record, appends it to the rooms whose logs hold it, and sends Raw as it
// is. Every record has a typed shape here (Membership, Reactions,
// RoomRecord, Message, and the Author and Body they carry) that encodes
// exactly as the maps the server built before them did, keys sorted, so
// stored and sent bytes are unchanged. A message's Body is a apron.Body,
// which keeps what its sender sent and left out.
//
// A Log is not safe for concurrent use: every method is called holding the
// server's lock, which a reader may release while it holds a Record's Raw,
// since Raw is replaced, never modified.
package roomlog

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"math"
	"slices"
	"strconv"
	"sync/atomic"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/store"
)

// Kind partitions the log (§2.3). Its values are stored.
type Kind int

const (
	KindRoom Kind = iota
	KindMessage
	KindReactions
	KindMembership
)

// Record is one committed change: Raw is the complete protocol object
// (including log_id) as it was at commit time, kept as JSON, which history
// and broadcasts send as is and which costs far less memory than decoded
// values. Only redaction (§4.4) rewrites a record. A record is referenced
// from the log of every room it belongs to, so a move snapshot appears in
// both the source and destination room logs (§4.3.1).
type Record struct {
	ID   int64
	Kind Kind
	Raw  jsontext.Value
	// Rooms are the rooms whose logs hold the record, which Append sets.
	Rooms []string
	// Message is the message_id of a message snapshot, and ReactedTo that
	// of a reactions record's message.
	Message, ReactedTo string
	// Prev is the log_id of the previous snapshot of a message snapshot's
	// message, its prev_log_id (§4.3.1), 0 for its first; the store keeps
	// it beside Raw (store.Record.PrevLogID). It is 0 too for a snapshot
	// stored before store format 4 had it.
	Prev int64
	// Link is the address of the link whose act wrote the record, "" for
	// any other (Log.Writer); LinkRoom is the room on the link's remote
	// network the act was for, "" for none or not known (Log.LinkRoom).
	Link, LinkRoom string
	// Redacted is set on a message snapshot that a later snapshot of its
	// message, its deletion, redacted (Redact): an earlier record of the
	// message, not the deletion's own. It is not stored: a restore
	// derives it again (rooms' restoreMessage), from the message's
	// records.
	Redacted bool
}

// New encodes value as a record. Values hold only JSON-decoded data and
// server-built strings, maps, slices, and the shapes of this package, so
// encoding cannot fail.
func New(id int64, kind Kind, value any) *Record {
	return &Record{ID: id, Kind: kind, Raw: encode(value)}
}

// encode encodes as frames are encoded (apron.Marshal): object keys
// sorted, nil slices and maps as null, and <, >, and & unescaped.
func encode(value any) jsontext.Value {
	payload, err := apron.Marshal(value)
	if err != nil {
		return nil
	}
	return payload
}

// FormatID is a log_id as records spell it.
func FormatID(id int64) string { return strconv.FormatInt(id, 10) }

// Log is the server's log: its records, kept in a store (store.History)
// rather than in memory, but for those written since the store last
// applied them (the overlay), which every read lays over what the store
// answers; and the sequence that issues log_ids.
type Log struct {
	// clock issues the single log_id sequence shared by every record kind
	// and room.
	clock server.Clock
	// store holds the records the store writer applied (Applied).
	store store.History
	// last is the log_id of the latest record, 0 for none.
	last int64
	// changed holds a channel closed and replaced when a record is added,
	// which reads take without the server's lock.
	changed atomic.Pointer[chan struct{}]
	// overlay are the records written, rewritten, or forgotten (a nil
	// record) since the store last applied them, by log_id, each with
	// the batch that writes it (0 until Entries takes it). The server's
	// lock guards it; reads use view.
	overlay map[int64]overlaid
	// view is the overlay as reads see it without the server's lock
	// (Read).
	view atomic.Pointer[overlayView]
	// dirty are the records changed since Entries last took them, and
	// forgotten those discarded since (Forget).
	dirty     map[*Record]struct{}
	forgotten []int64
	// discarded is the greatest log_id of a record discarded (Forget), 0
	// for none.
	discarded int64
	// OnAppend, if set, is called with each record Append adds, once it is
	// in the log of each of its rooms.
	OnAppend func(*Record)
	// OnError, if set, is called with a read of the store that failed,
	// which the read answers without.
	OnError func(error)
	// Writer is the address of the link whose act writes the records
	// appended meanwhile, which Append sets as their Link: the server sets
	// it while it serves such an act, and clears it after.
	Writer string
	// LinkRoom, if set, is the room on the remote network of the link at
	// address that the act writing a record of the rooms rooms was for,
	// or "": Append sets it as the record's LinkRoom, once it has the
	// record's rooms.
	LinkRoom func(address string, rooms []string) string
}

// overlaid is a record of the overlay, nil for one forgotten, and the
// batch that writes it.
type overlaid struct {
	record *Record
	batch  int64
}

// overlayView is the overlay as reads see it, without the server's lock,
// copy-on-write: its entries in the order they were made, each a copy of a
// record as it was then, never changed after, or a log_id forgotten (a nil
// record), a later entry for a log_id in place of an earlier one. A change
// appends an entry past the entries of every view published before, which
// none of them reads, and publishes the longer view; Applied publishes a
// new one of the entries left.
type overlayView struct {
	entries []viewEntry
}

type viewEntry struct {
	id     int64
	record *Record
}

// NewLog returns an empty log whose records are kept in st.
func NewLog(st store.History) *Log {
	l := &Log{store: st, overlay: make(map[int64]overlaid), dirty: make(map[*Record]struct{})}
	changed := make(chan struct{})
	l.changed.Store(&changed)
	l.view.Store(&overlayView{})
	return l
}

// publish adds a change of the overlay to its view: a copy of record, as it
// is now, at id, or nil for id forgotten.
func (l *Log) publish(id int64, record *Record) {
	if record != nil {
		c := *record
		record = &c
	}
	v := l.view.Load()
	l.view.Store(&overlayView{entries: append(v.entries, viewEntry{id: id, record: record})})
}

// NextID returns the next log_id in the server-wide sequence: the commit
// time in milliseconds, or the previous log_id + 1.
func (l *Log) NextID() int64 { return int64(l.clock.Next()) }

// LastIssued is the last log_id NextID issued, whether or not a record
// holds it, which the server stores so that none is issued again.
func (l *Log) LastIssued() int64 { return int64(l.clock.Last()) }

// RestoreSequence continues the sequence after last, as stored.
func (l *Log) RestoreSequence(last int64) { l.clock.Restore(apron.LogID(last)) }

// Append adds a committed record to the log, and to the log of each room
// it belongs to, whose latest_log_id it becomes.
func (l *Log) Append(record *Record, rooms ...*Timeline) {
	if record.Link == "" {
		record.Link = l.Writer
	}
	l.last = max(l.last, record.ID)
	for _, t := range rooms {
		t.latest = max(t.latest, record.ID)
		if record.Rooms == nil {
			// Most records are one room's: they share its list of one,
			// which a second room's append copies, as its capacity is one.
			record.Rooms = t.only
		} else {
			record.Rooms = append(record.Rooms, t.room)
		}
	}
	if record.Link != "" && record.LinkRoom == "" && l.LinkRoom != nil {
		record.LinkRoom = l.LinkRoom(record.Link, record.Rooms)
	}
	l.touch(record)
	// Once reads see the record (touch), followers waiting are woken.
	changed := make(chan struct{})
	close(*l.changed.Swap(&changed))
	if l.OnAppend != nil {
		l.OnAppend(record)
	}
}

// touch marks record as changed, in the overlay until the store has it.
func (l *Log) touch(record *Record) {
	l.dirty[record] = struct{}{}
	l.overlay[record.ID] = overlaid{record: record}
	l.publish(record.ID, record)
}

// Redact rewrites a message snapshot into a tombstone at its log_id
// (§4.4): without body, and deleted, and with no ext (§4.13), remote
// (ext:remote) included: where the message came from, or the copies it
// has on remote networks, is the server's to keep, in its message index,
// not the tombstone's to tell. It sets Redacted on a snapshot before the
// deletion, earlier, and not on the deletion's own.
func (l *Log) Redact(record *Record, earlier bool) {
	if earlier {
		record.Redacted = true
	}
	var fields map[string]jsontext.Value
	if json.Unmarshal(record.Raw, &fields) != nil {
		return
	}
	delete(fields, "body")
	delete(fields, "ext")
	fields["deleted"] = jsontext.Value("true")
	record.Raw = encode(fields)
	l.touch(record)
}

// Last is the log_id of the latest record, 0 for none.
func (l *Log) Last() int64 { return l.last }

// Changed is a channel closed once a record is added. It may be called
// without the server's lock.
func (l *Log) Changed() <-chan struct{} { return *l.changed.Load() }

// After returns at most n records after the log_id cursor, in order, and a
// channel closed once a record is added after them; or the store's error.
// It may be called without the server's lock.
func (l *Log) After(ctx context.Context, cursor int64, n int) ([]*Record, <-chan struct{}, error) {
	changed := l.Changed()
	records, _, err := l.Read(ctx, store.HistoryParams{AllRooms: true, After: apron.At(apron.LogID(cursor + 1)), Limit: n})
	return records, changed, err
}

// Forget takes records that no room's log holds any more (Timeline.Discard)
// out of the log, by log_id, and marks them to be deleted from the store.
func (l *Log) Forget(ids map[int64]bool) {
	for id := range ids {
		if o, ok := l.overlay[id]; ok && o.record != nil {
			delete(l.dirty, o.record)
		}
		l.overlay[id] = overlaid{}
		l.publish(id, nil)
		l.forgotten = append(l.forgotten, id)
		l.discarded = max(l.discarded, id)
	}
}

// RestoreDiscarded restores Discarded as of before a restart.
func (l *Log) RestoreDiscarded(id int64) { l.discarded = max(l.discarded, id) }

// Discarded is the greatest log_id of a record the log forgot, 0 for none:
// a follower of the log behind it missed records.
func (l *Log) Discarded() int64 { return l.discarded }

// Applied lets go of the overlay's records that the batch applied, and
// those before it, wrote to the store (durable.Writer.Applied).
func (l *Log) Applied(batch int64) {
	gone := false
	for id, o := range l.overlay {
		if o.batch != 0 && o.batch <= batch {
			delete(l.overlay, id)
			gone = true
		}
	}
	if !gone {
		return
	}
	// The view of what is left: what the overlay holds, each record as it
	// is now, which its last change published already.
	entries := make([]viewEntry, 0, len(l.overlay))
	for id, o := range l.overlay {
		record := o.record
		if record != nil {
			c := *record
			record = &c
		}
		entries = append(entries, viewEntry{id: id, record: record})
	}
	l.view.Store(&overlayView{entries: entries})
}

// Overlaid counts the records of the overlay.
func (l *Log) Overlaid() int { return len(l.overlay) }

// failed reports a read of the store that failed.
func (l *Log) failed(err error) {
	if err != nil && l.OnError != nil {
		l.OnError(err)
	}
}

// fromStore is a record the store answered with.
func fromStore(r store.Record) *Record {
	record := &Record{ID: int64(r.LogID), Kind: Kind(r.Kind), Raw: r.Raw, Rooms: r.RoomIDs, Link: r.Link, LinkRoom: r.LinkRoom, Prev: int64(r.PrevLogID)}
	switch record.Kind {
	case KindMessage:
		record.Message = r.MessageID
	case KindReactions:
		record.ReactedTo = r.MessageID
	}
	return record
}

// toStore is a record as the store keeps it.
func toStore(r *Record) store.Record {
	return store.Record{
		LogID: apron.LogID(r.ID), Kind: store.Kind(r.Kind), RoomIDs: r.Rooms, MessageID: r.About(),
		PrevLogID: apron.LogID(r.Prev), Link: r.Link, LinkRoom: r.LinkRoom, Raw: r.Raw,
	}
}

// About is the message_id of the message a record is about: a snapshot's,
// or a reaction set's; "" for another.
func (r *Record) About() string {
	if r.Kind == KindReactions {
		return r.ReactedTo
	}
	return r.Message
}

// matches reports whether an overlay's record is one the query selects,
// but for its bounds.
func matches(r *Record, p store.HistoryParams) bool {
	if len(p.Kinds) > 0 && !slices.Contains(p.Kinds, store.Kind(r.Kind)) {
		return false
	}
	if p.AllRooms {
		return true
	}
	for _, id := range r.Rooms {
		if slices.Contains(p.RoomIDs, id) {
			return true
		}
	}
	return false
}

// History is Read without a context.
func (l *Log) History(p store.HistoryParams) ([]*Record, bool, error) {
	return l.Read(context.Background(), p)
}

// Read returns the slice of the log a query selects (store.History), in
// log_id order, and whether more records match beyond it: what the store
// answers, with the overlay laid over it. It may be called without the
// server's lock, and answers with every record appended before it was
// called, and maybe later ones. When the store fails, it answers with its
// error and no records, never a part of the slice that would pass for all
// of it. The records are copies, which the caller may keep, and does not
// modify.
//
// It takes the overlay's view first, then asks the store: a record that
// left the overlay in between was in the store before it did (Applied).
func (l *Log) Read(ctx context.Context, p store.HistoryParams) ([]*Record, bool, error) {
	lower := max(p.After.Or(0), p.Floor)
	upper := p.Before.Or(apron.LogID(math.MaxInt64))
	var over map[int64]*Record // the view's latest entry of each log_id within the bounds
	for _, e := range l.view.Load().entries {
		if apron.LogID(e.id) < lower || apron.LogID(e.id) > upper {
			continue
		}
		if over == nil {
			over = make(map[int64]*Record)
		}
		over[e.id] = e.record
	}
	var mine []*Record
	for _, r := range over {
		if r != nil && matches(r, p) {
			c := *r
			mine = append(mine, &c)
		}
	}
	q := p
	if q.Limit > 0 {
		// The store's answer may hold records the overlay replaces.
		q.Limit += len(over)
	}
	var res store.HistoryResult
	if l.store != nil {
		var err error
		if res, err = l.store.History(ctx, q); err != nil {
			l.failed(err)
			return nil, false, err
		}
	}
	var stored []*Record
	for _, r := range res.Records {
		if _, replaced := over[int64(r.LogID)]; !replaced {
			stored = append(stored, fromStore(r))
		}
	}
	l.markRedacted(ctx, stored)
	records := stored // in order already
	if len(mine) > 0 {
		records = append(mine, stored...)
		slices.SortFunc(records, func(a, b *Record) int { return cmp.Compare(a.ID, b.ID) })
	}
	more := res.More
	if p.Limit > 0 && len(records) > p.Limit {
		more = true
		if p.After.Set {
			records = records[:p.Limit]
		} else {
			records = records[len(records)-p.Limit:]
		}
	}
	return records, more, nil
}

// TrimBytes ends a slice of records once their Raw reach maxBytes, from
// the end it starts at, forward or back, keeping at least one, so that one
// request cannot render an unbounded reply, and reports whether it did.
func TrimBytes(records []*Record, forward bool, maxBytes int) ([]*Record, bool) {
	if maxBytes <= 0 {
		return records, false
	}
	size := 0
	for i := range records {
		k := i
		if !forward {
			k = len(records) - 1 - i
		}
		if size += len(records[k].Raw); size > maxBytes && i > 0 {
			if forward {
				return records[:k], true
			}
			return records[k+1:], true
		}
	}
	return records, false
}

// Records returns the records of these log_ids that the log holds, in
// log_id order.
func (l *Log) Records(ids ...int64) []*Record {
	var records []*Record
	var rest []apron.LogID
	for _, id := range ids {
		if o, ok := l.overlay[id]; ok {
			if o.record != nil {
				records = append(records, o.record)
			}
			continue
		}
		rest = append(rest, apron.LogID(id))
	}
	if len(rest) > 0 && l.store != nil {
		got, err := l.store.Records(context.Background(), rest...)
		l.failed(err)
		stored := make([]*Record, len(got))
		for i, r := range got {
			stored[i] = fromStore(r)
		}
		l.markRedacted(context.Background(), stored)
		records = append(records, stored...)
	}
	slices.SortFunc(records, func(a, b *Record) int { return cmp.Compare(a.ID, b.ID) })
	return slices.CompactFunc(records, func(a, b *Record) bool { return a.ID == b.ID })
}

// MessageRecords returns the records about these messages, their
// snapshots and reaction sets, in log_id order: the overlay's own, those
// it has, and the store's for the rest.
func (l *Log) MessageRecords(ids ...string) []*Record {
	var records []*Record
	if l.store != nil && len(ids) > 0 {
		got, err := l.store.MessageRecords(context.Background(), ids...)
		l.failed(err)
		for _, r := range got {
			if _, over := l.overlay[int64(r.LogID)]; !over {
				records = append(records, fromStore(r))
			}
		}
	}
	for _, o := range l.overlay {
		if o.record != nil && o.record.About() != "" && slices.Contains(ids, o.record.About()) {
			records = append(records, o.record)
		}
	}
	slices.SortFunc(records, func(a, b *Record) int { return cmp.Compare(a.ID, b.ID) })
	return records
}

// tombstone is in the encoded snapshot of a deleted message.
var tombstone = []byte(`"deleted":true`)

// markRedacted sets Redacted on the message snapshots among records, read
// from the store, that a later snapshot of their message redacted (Redact),
// which the store does not keep: tombstones that are not their message's
// current snapshot, as the store has it.
func (l *Log) markRedacted(ctx context.Context, records []*Record) {
	var ids []string
	for _, r := range records {
		if r.Kind == KindMessage && r.Message != "" && bytes.Contains(r.Raw, tombstone) {
			ids = append(ids, r.Message)
		}
	}
	if len(ids) == 0 {
		return
	}
	messages, err := l.store.Messages(ctx, ids...)
	l.failed(err)
	current := make(map[string]int64, len(messages))
	for _, m := range messages {
		current[m.MessageID] = int64(m.LogID)
	}
	for _, r := range records {
		if logID, ok := current[r.Message]; ok && r.Kind == KindMessage && r.ID != logID && bytes.Contains(r.Raw, tombstone) {
			r.Redacted = true
		}
	}
}

// Store is the store the log's records are kept in.
func (l *Log) Store() store.History { return l.store }

// RestoreLast restores the log_id of the latest record from the store, and
// resumes the sequence after it: records an import wrote may be later than
// the sequence the store kept (RestoreSequence).
func (l *Log) RestoreLast() error {
	latest, _, err := l.History(store.HistoryParams{AllRooms: true, Limit: 1, WithoutRaw: true})
	if len(latest) > 0 {
		if apron.LogID(latest[0].ID) > apron.MaxLogID {
			return fmt.Errorf("the store holds a record past 2^53, at %d", latest[0].ID)
		}
		l.last = max(l.last, latest[0].ID)
		l.clock.Restore(apron.LogID(latest[0].ID))
	}
	return err
}

// Timeline is one room's log: where it starts, and its latest record. Its
// records are the log's, which the store indexes by room.
type Timeline struct {
	room string
	// only is the Rooms of a record of this room alone.
	only    []string
	created int64
	latest  int64
	// retained is the log_id from which the room's history is retained,
	// past its creation once a part of it was discarded (Discard), and 0
	// before.
	retained int64
}

// NewTimeline returns the log of a room created at the log_id created,
// whose latest record is latest.
func NewTimeline(room string, created, latest int64) *Timeline {
	return &Timeline{room: room, only: []string{room}, created: created, latest: latest}
}

// Room is the room's room_id.
func (t *Timeline) Room() string { return t.room }

// Created is the log_id of the room's creation record.
func (t *Timeline) Created() int64 { return t.created }

// HistoryID is the room's history_log_id (§4.3.3): where its retained
// history starts, its creation until a part of it is discarded.
func (t *Timeline) HistoryID() int64 { return max(t.created, t.retained) }

// Retained is the log_id from which the room's history is retained once a
// part of it was discarded, 0 before, as the room's entry keeps it.
func (t *Timeline) Retained() int64 { return t.retained }

// Discard moves the start of the room's retained history to the log_id
// before (§4.3.3), and returns the records before it that the room's log
// held, without their Raw, which Forget takes out of the log once no room
// holds them; with none before it, it does nothing. before never moves
// back. When the store fails, nothing moves.
func (t *Timeline) Discard(l *Log, before int64) ([]*Record, error) {
	if before <= t.HistoryID() {
		return nil, nil
	}
	records, _, err := l.History(store.HistoryParams{
		RoomIDs: t.only, After: apron.At(apron.LogID(t.HistoryID())), Before: apron.At(apron.LogID(before - 1)), WithoutRaw: true,
	})
	if err != nil {
		return nil, err
	}
	t.retained = before
	return records, nil
}

// RestoreRetained sets where the room's retained history starts, as its
// entry kept it.
func (t *Timeline) RestoreRetained(retained int64) { t.retained = retained }

// RestoreLatest sets the room's latest_log_id from the store, whose latest
// record of the room may be past what its entry kept.
func (t *Timeline) RestoreLatest(l *Log) error {
	latest, _, err := l.History(store.HistoryParams{RoomIDs: t.only, Limit: 1, WithoutRaw: true})
	if len(latest) > 0 {
		t.latest = max(t.latest, latest[0].ID)
	}
	return err
}

// Latest is the room's latest_log_id: its latest record's.
func (t *Timeline) Latest() int64 { return t.latest }

// Since returns the room's records after the log_id since, from its
// retained history on, at most the last limit of them, every one for 0.
func (t *Timeline) Since(l *Log, since int64, limit int) ([]*Record, error) {
	records, _, err := l.History(store.HistoryParams{RoomIDs: t.only, Floor: apron.LogID(max(since+1, t.HistoryID())), Limit: limit})
	return records, err
}

// IDs returns the log_ids of the room's records from its retained history
// on and before the log_id before, in order, at most limit of them from
// the oldest, for counting them.
func (t *Timeline) IDs(l *Log, before int64, limit int) ([]int64, error) {
	if before <= t.HistoryID() {
		return nil, nil
	}
	records, _, err := l.History(store.HistoryParams{
		RoomIDs: t.only, After: apron.At(apron.LogID(t.HistoryID())), Before: apron.At(apron.LogID(before - 1)), Limit: limit, WithoutRaw: true,
	})
	ids := make([]int64, len(records))
	for i, r := range records {
		ids[i] = r.ID
	}
	return ids, err
}

// Newest returns the log_id of the room's nth newest record, and false
// when it holds n or fewer records from its retained history on; or the
// store's error.
func (t *Timeline) Newest(l *Log, n int) (int64, bool, error) {
	records, more, err := l.History(store.HistoryParams{RoomIDs: t.only, Floor: apron.LogID(t.HistoryID()), Limit: n, WithoutRaw: true})
	if err != nil || !more || len(records) == 0 {
		return 0, false, err
	}
	return records[0].ID, true, nil
}

// EntryKind is the kind of the store entries that held records, each
// named by its log_id, before store format 5 kept them as the store's
// own (store.Record).
const EntryKind = "record"

// stored is a record as a store before format 5 kept it.
type stored struct {
	Kind  Kind           `json:"kind"`
	Raw   jsontext.Value `json:"raw"`
	Rooms []string       `json:"rooms"`
	Link  string         `json:"link,omitzero"`
	// LinkRoom is the record's LinkRoom, which a store an older server
	// wrote has not: such a record of a link's act reads as one of no
	// remote room.
	LinkRoom string `json:"link_room,omitzero"`
	// Prev is the record's Prev, which a store before format 4 has not.
	Prev int64 `json:"prev,omitzero"`
}

// ToStore is a record as the store keeps it.
func ToStore(r *Record) store.Record { return toStore(r) }

// Entries returns the records added or rewritten since it was last called,
// and those forgotten, which are deleted (a nil Raw): the batch writes
// them, which the overlay keeps them for until Applied.
func (l *Log) Entries(batch int64) []store.Record {
	if len(l.dirty) == 0 && len(l.forgotten) == 0 {
		return nil
	}
	records := make([]store.Record, 0, len(l.dirty)+len(l.forgotten))
	for r := range l.dirty {
		records = append(records, toStore(r))
		l.overlay[r.ID] = overlaid{record: r, batch: batch}
	}
	for _, id := range l.forgotten {
		records = append(records, store.Record{LogID: apron.LogID(id)})
		if o := l.overlay[id]; o.record == nil {
			l.overlay[id] = overlaid{batch: batch}
		}
	}
	clear(l.dirty)
	l.forgotten = l.forgotten[:0]
	return records
}

// LegacyRecords decodes the record entries of a store before format 5, by
// log_id.
func LegacyRecords(entries map[string]jsontext.Value) (map[int64]*Record, error) {
	records := make(map[int64]*Record, len(entries))
	for id, raw := range entries {
		var s stored
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, fmt.Errorf("stored %s %q: %w", EntryKind, id, err)
		}
		logID, _ := strconv.ParseInt(id, 10, 64)
		records[logID] = &Record{ID: logID, Kind: s.Kind, Raw: s.Raw, Rooms: s.Rooms, Link: s.Link, LinkRoom: s.LinkRoom, Prev: s.Prev}
	}
	return records, nil
}
