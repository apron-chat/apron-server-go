package rooms

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/store"
)

// Message is a message as rooms keep it (§3.5, §4.4): the room it is in,
// who sent it, every snapshot it logged, the last of which is current, and
// its reaction sets (§4.7), of which only non-empty ones are kept.
type Message struct {
	id string
	// from is the author identity of every snapshot; owner is the user_id
	// who may edit it.
	from  roomlog.Author
	owner string
	// room is the room_id of the room it is in, and logID its current
	// snapshot's log_id; both are empty before its first snapshot.
	room  string
	logID int64
	// reactions is nil until the first reaction: most messages have none.
	reactions map[string]roomlog.Reaction
	// records are every logged snapshot, for redaction; the last is current.
	records []*roomlog.Record
	// remotes are the IDs the message has on remote networks, in the
	// order they were added (AddRemote); nil for most.
	remotes []Remote
}

// RemoteID is an ID of a message on a remote network, which one of the
// server's links keeps (aprond's message index): the link's address, the
// room there, and the message there, which together are the index's
// key. A message posted from the network, or sent there, has one, or
// several (Remote), such as one sent in parts.
type RemoteID struct {
	Link, Room, Message string
}

// Remote is an entry of the message index: the remote ID, and what of
// the message it is the ID of. Part is the part's place, from 0, in a
// message sent or posted in parts, 0 for one of one part; Kind is ""
// for the message, or a part of it, and otherwise says what else of it
// the ID is of, such as an edit's, on a network that gives an edit an
// ID of its own, or an attachment's.
type Remote struct {
	RemoteID
	Part int
	Kind string
}

// MessageHolder is the type of the values a Table keeps for messages: a
// message's state, which holds its Message. A *Message is one by itself,
// and so is a struct embedding one.
type MessageHolder interface {
	comparable
	// Kept is the message as the table keeps it.
	Kept() *Message
}

// Kept is m itself, which makes a *Message a MessageHolder.
func (m *Message) Kept() *Message { return m }

func newMessage(id string, from roomlog.Author, owner string) *Message {
	return &Message{id: id, from: from, owner: owner}
}

// NewMessage keeps a new message named id, which owner sends as from,
// before its first snapshot, which stores it.
func (t *Table[U, M]) NewMessage(id string, from roomlog.Author, owner string) M {
	m := t.hold(newMessage(id, from, owner))
	t.mu.Lock()
	t.messages[id] = m
	t.mu.Unlock()
	return m
}

// Message returns the message named id, or the zero M: the one the table
// holds, or else the store's, which it loads.
func (t *Table[U, M]) Message(id string) M {
	var none M
	if id == "" {
		return none
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if m, ok := t.messages[id]; ok {
		return m
	}
	if _, gone := t.gone[id]; gone {
		return none
	}
	t.loadLocked([]string{id})
	return t.messages[id]
}

// Preload loads the messages of these message_ids that the table does not
// hold, at once, as Message would one at a time.
func (t *Table[U, M]) Preload(ids []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var missing []string
	for _, id := range ids {
		if _, ok := t.messages[id]; ok || id == "" {
			continue
		}
		if _, gone := t.gone[id]; !gone {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		t.loadLocked(missing)
	}
}

// loadLocked loads these messages from the store, with their snapshots and
// reaction sets, holding t.mu: one none of whose snapshots is kept cannot
// be served, and is left out.
func (t *Table[U, M]) loadLocked(ids []string) {
	st := t.log.Store()
	if st == nil {
		return
	}
	rows, err := st.Messages(context.Background(), ids...)
	if err != nil {
		t.failed(err)
		return
	}
	if len(rows) == 0 {
		return
	}
	found := make([]string, len(rows))
	for i, row := range rows {
		found[i] = row.MessageID
	}
	byMessage := make(map[string][]*roomlog.Record, len(rows))
	for _, record := range t.log.MessageRecords(found...) {
		byMessage[record.About()] = append(byMessage[record.About()], record)
	}
	for _, row := range rows {
		var s storedMessage
		if err := json.Unmarshal(row.Value, &s); err != nil {
			t.failed(fmt.Errorf("stored message %q: %w", row.MessageID, err))
			continue
		}
		m := restoreMessage(row.MessageID, s)
		var reactions []loggedReactions
		for _, record := range byMessage[row.MessageID] {
			switch record.Kind {
			case roomlog.KindMessage:
				m.records = append(m.records, record)
			case roomlog.KindReactions:
				var r roomlog.Reactions
				if json.Unmarshal(record.Raw, &r) == nil {
					reactions = append(reactions, loggedReactions{id: record.ID, sets: r.Reactions})
				}
			}
		}
		if len(m.records) == 0 {
			continue
		}
		m.markRedacted()
		m.applyReactions(reactions)
		t.messages[row.MessageID] = t.hold(m)
	}
}

// failed reports a read of the store that failed (OnError).
func (t *Table[U, M]) failed(err error) {
	if err != nil && t.OnError != nil {
		t.OnError(err)
	}
}

// VisibleMessage returns the message named id if u may see the room it is
// in, or the zero M.
func (t *Table[U, M]) VisibleMessage(id string, u U) M {
	if m := t.Message(id); m != *new(M) && t.rooms[m.Kept().room].VisibleTo(u) {
		return m
	}
	var none M
	return none
}

// HeldMessages lists the messages the table holds in memory, by message_id, in no
// order: those loaded, and those changed that the store may not have yet.
func (t *Table[U, M]) HeldMessages() []M {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Collect(maps.Values(t.messages))
}

// RemoteMessages returns the messages that have a remote ID of the link
// at address (Remotes), in no order.
func (t *Table[U, M]) RemoteMessages(address string) []M {
	var ids []string
	if st := t.log.Store(); st != nil {
		got, err := st.RemoteMessages(context.Background(), address)
		t.failed(err)
		ids = got
	}
	for _, m := range t.HeldMessages() {
		if slices.ContainsFunc(m.Kept().remotes, func(r Remote) bool { return r.Link == address }) {
			ids = append(ids, m.Kept().id)
		}
	}
	ids = slices.Compact(slices.Sorted(slices.Values(ids)))
	t.Preload(ids)
	var messages []M
	for _, id := range ids {
		if m := t.Message(id); m != *new(M) && slices.ContainsFunc(m.Kept().remotes, func(r Remote) bool { return r.Link == address }) {
			messages = append(messages, m)
		}
	}
	return messages
}

// RemoteMessage returns the message that has the remote ID id, or the zero
// M: of two, copies of one remote message in two rooms, the later.
func (t *Table[U, M]) RemoteMessage(id RemoteID) M {
	var ids []string
	if st := t.log.Store(); st != nil {
		got, err := st.Remote(context.Background(), store.Remote{Server: id.Link, RoomID: id.Room, MessageID: id.Message})
		t.failed(err)
		ids = got
	}
	has := func(m *Message) bool {
		return slices.ContainsFunc(m.remotes, func(r Remote) bool { return r.RemoteID == id })
	}
	for _, m := range t.HeldMessages() {
		if has(m.Kept()) {
			ids = append(ids, m.Kept().id)
		}
	}
	var found M
	var foundID int64
	for _, mid := range slices.Compact(slices.Sorted(slices.Values(ids))) {
		m := t.Message(mid)
		if m == *new(M) || !has(m.Kept()) {
			continue
		}
		if n, _ := strconv.ParseInt(mid, 10, 64); found == *new(M) || n > foundID {
			found, foundID = m, n
		}
	}
	return found
}

// ID is the message's message_id.
func (m *Message) ID() string { return m.id }

// From is the author of every snapshot of the message. Its ext is shared
// with the author's other messages, and is not to be changed.
func (m *Message) From() roomlog.Author { return m.from }

// Owner is the user_id of the user who may edit the message.
func (m *Message) Owner() string { return m.owner }

// RoomID is the room_id of the room the message is in.
func (m *Message) RoomID() string { return m.room }

// Records are every snapshot the message logged, the current one last. The
// caller does not modify them.
func (m *Message) Records() []*roomlog.Record { return m.records }

// Current decodes the message's current snapshot, a copy the caller owns.
func (m *Message) Current() *roomlog.Message {
	if snapshot := roomlog.DecodeMessage(m.records[len(m.records)-1].Raw); snapshot != nil {
		return snapshot
	}
	return &roomlog.Message{MessageID: m.id}
}

// Arrival is the log_id at which the message arrived in the room id: its
// first snapshot in the room's log, a move snapshot for a message moved
// there, and 0 if it never was there.
func (m *Message) Arrival(id string) int64 {
	for _, record := range m.records {
		if slices.Contains(record.Rooms, id) {
			return record.ID
		}
	}
	return 0
}

// Remotes are the message's IDs on remote networks (Remote), which the
// caller does not modify.
func (m *Message) Remotes() []Remote { return m.remotes }

// AddRemote gives m the ID id on a remote network, which stays its own
// for as long as m is kept, its deletion included.
func (t *Table[U, M]) AddRemote(m *Message, id Remote) {
	m.remotes = append(m.remotes, id)
	t.dirtyMessages[m.id] = m
}

// Relink gives each entry of m of the link from to the link to, in its
// place, and reports whether m had one.
func (t *Table[U, M]) Relink(m *Message, from, to string) bool {
	changed := false
	for i := range m.remotes {
		if m.remotes[i].Link == from {
			m.remotes[i].Link = to
			changed = true
		}
	}
	if changed {
		t.dirtyMessages[m.id] = m
	}
	return changed
}

// Emojis is the reaction set of the user id, which the caller does not
// modify.
func (m *Message) Emojis(id string) []string { return m.reactions[id].Emojis }

// SameEmojis reports whether the reaction set of the user id holds exactly
// emojis, which hold no entry twice, in any order.
func (m *Message) SameEmojis(id string, emojis []string) bool {
	kept := m.reactions[id].Emojis
	return len(kept) == len(emojis) && !slices.ContainsFunc(emojis, func(e string) bool { return !slices.Contains(kept, e) })
}

// Reactions lists every non-empty reaction set, ordered by user_id.
func (m *Message) Reactions() []roomlog.Reaction {
	reactions := make([]roomlog.Reaction, 0, len(m.reactions))
	for _, id := range slices.Sorted(maps.Keys(m.reactions)) {
		set := m.reactions[id]
		reactions = append(reactions, roomlog.Reaction{From: set.From, Emojis: slices.Clone(set.Emojis)})
	}
	return reactions
}

// React replaces the reaction set of the user from with emojis, removing it
// when emojis is empty, and logs the change as a reactions record in the
// message's room, which it returns with the room.
func (t *Table[U, M]) React(m *Message, from roomlog.Author, emojis []string) (*roomlog.Record, *Room[U]) {
	if len(emojis) == 0 {
		delete(m.reactions, from.UserID)
	} else {
		m.react(roomlog.Reaction{From: from, Emojis: emojis})
	}
	t.touchMessageLater(m)
	return t.LogReactions(m, []roomlog.Reaction{{From: from, Emojis: slices.Clone(emojis)}})
}

// react keeps set as its user's.
func (m *Message) react(set roomlog.Reaction) {
	if m.reactions == nil {
		m.reactions = make(map[string]roomlog.Reaction)
	}
	m.reactions[set.From.UserID] = set
}

// LaterReactions is the count of reaction sets from which a message's
// entry, which holds every set, is rendered at most once every EntryDelay
// for a reaction (EntriesDue), as a large room's is for a message: so that
// each reaction to a message many react to does not cost as much as all
// of them.
const LaterReactions = 64

// touchMessageLater marks m as changed in its reactions, which its entry
// may lag behind for a while when it has many: their records are stored at
// once, and restoreMessage applies those after the entry's.
func (t *Table[U, M]) touchMessageLater(m *Message) {
	if len(m.reactions) < LaterReactions {
		t.dirtyMessages[m.id] = m
		return
	}
	if _, now := t.dirtyMessages[m.id]; !now {
		t.laterMessages[m.id] = m
	}
}

// LogReactions logs a reactions record of the given sets in the message's
// room, which it returns with the room. Reaction sets carry no prev_log_id
// (§4.3.1).
func (t *Table[U, M]) LogReactions(m *Message, reactions []roomlog.Reaction) (*roomlog.Record, *Room[U]) {
	r := t.rooms[m.room]
	record := roomlog.NewReactions(t.log.NextID(), m.id, m.room, reactions)
	t.appendLater(record, r)
	return record, r
}

// Snapshot logs a snapshot of m at logID, in the room it names and, for a
// move, the room m was in too, and returns its record with the rooms whose
// logs hold it, and whether it moved m. It sets the snapshot's prev_log_id
// to m's current one, if any, and its prev_room_id, for a move, to the room
// m was in, since the previous snapshot is in that room's log (§4.3.1);
// but a move out of a room that some who see the destination cannot see,
// such as a private one, does not name it to them. A new message makes
// its sender more recently active in its room (§4.2.1).
func (t *Table[U, M]) Snapshot(m *Message, snapshot *roomlog.Message, logID int64) (record *roomlog.Record, rooms []*Room[U], moved bool) {
	snapshot.PrevLogID, snapshot.PrevRoomID = "", ""
	if m.logID != 0 {
		snapshot.PrevLogID = roomlog.FormatID(m.logID)
	}
	destination := t.rooms[snapshot.RoomID]
	rooms = []*Room[U]{destination}
	moved = m.room != "" && m.room != destination.id
	if moved {
		source := t.rooms[m.room]
		rooms = []*Room[U]{source, destination}
		if !destination.RevealsTo(source) {
			snapshot.PrevRoomID = m.room
		}
	}
	if len(m.records) == 0 {
		t.Posted(destination, m.owner, logID)
	}
	record = roomlog.NewMessage(logID, snapshot)
	record.Prev = m.logID
	m.logID = logID
	m.room = destination.id
	t.dirtyMessages[m.id] = m
	m.records = append(m.records, record)
	t.appendLater(record, rooms...)
	return record, rooms, moved
}

// Redact rewrites every snapshot of a deleted message into a tombstone at
// its original log_id (§4.4), each but the last, the deletion's own,
// Redacted. At an equal log_id a tombstone wins (§2.3), so a client that
// kept one of them as it was replaces it with the redacted one it reads
// later.
func (t *Table[U, M]) Redact(m *Message) {
	for i, record := range m.records {
		t.log.Redact(record, i < len(m.records)-1)
	}
}

// MessageEntryKind is the kind of the store entries that hold messages,
// each named by its message_id. The records of their snapshots are the
// log's (roomlog), which a restore finds from the current one the entry
// names, each naming the one before (Record.Prev).
const MessageEntryKind = "message"

// storedMessage is a message as the store keeps it.
type storedMessage struct {
	From      roomlog.Author            `json:"from"`
	LogID     int64                     `json:"log_id"`
	Owner     string                    `json:"owner"`
	RoomID    string                    `json:"room_id"`
	Reactions map[string]storedReaction `json:"reactions,omitzero"`
	Remotes   []storedRemote            `json:"remotes,omitzero"`
	// Records, which a store before format 4 has and no server stores
	// since, are the log_ids of the message's snapshots: the entry is
	// stored again whole with each edit, so that they made a message's
	// thousandth edit store a thousand log_ids. A restore reads them,
	// as the records of such a store do not name the one before, until
	// the entry is stored again.
	Records []int64 `json:"records,omitzero"`
}

// storedRemote is an entry of the message index (Remote) as the store
// keeps it. A store before format 3 kept [link, room, message] triples,
// which aprond's upgrade turns into these.
type storedRemote struct {
	Link    string `json:"link"`
	Room    string `json:"room"`
	Message string `json:"message"`
	Part    int    `json:"part,omitzero"`
	Kind    string `json:"kind,omitzero"`
}

type storedReaction struct {
	From   roomlog.Author `json:"from"`
	Emojis []string       `json:"emojis"`
}

// MessageRow is the message the store keeps of m: its state, and the
// remote IDs the store finds it by.
func MessageRow(m *Message) store.Message {
	s := storedMessage{From: m.from, LogID: m.logID, Owner: m.owner, RoomID: m.room}
	row := store.Message{MessageID: m.id, RoomID: m.room, LogID: apron.LogID(m.logID)}
	for _, id := range m.remotes {
		s.Remotes = append(s.Remotes, storedRemote{Link: id.Link, Room: id.Room, Message: id.Message, Part: id.Part, Kind: id.Kind})
		remote := store.Remote{Server: id.Link, RoomID: id.Room, MessageID: id.Message}
		if !slices.Contains(row.Remotes, remote) {
			row.Remotes = append(row.Remotes, remote)
		}
	}
	if len(m.reactions) > 0 {
		s.Reactions = make(map[string]storedReaction, len(m.reactions))
		for id, set := range m.reactions {
			s.Reactions[id] = storedReaction{From: set.From, Emojis: set.Emojis}
		}
	}
	row.Value, _ = apron.Marshal(s)
	return row
}

// RestoreMessages rebuilds the messages from the store's message entries,
// with their snapshots among records, the log's records by log_id, once
// the rooms and the log are restored. A message none of whose records is
// kept cannot be served, and is left out. It returns the log_ids of the
// message and reactions records it cannot read, which no message gets;
// the rooms' logs still hold them.
func (t *Table[U, M]) RestoreMessages(entries map[string]jsontext.Value, records map[int64]*roomlog.Record) (unreadable []int64, err error) {
	// A message's current snapshot is the record its entry names, and
	// each snapshot names the one before (Record.Prev), so that a restore
	// finds a message's snapshots without decoding any.
	authors := authors{kept: make(map[string]roomlog.Author)}
	var found []*roomlog.Record
	var empty []string
	for id, raw := range entries {
		var s storedMessage
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, fmt.Errorf("stored %s %q: %w", MessageEntryKind, id, err)
		}
		m := restoreMessage(id, s)
		m.from = authors.intern(m.from)
		found = m.restoreSnapshots(s, records, found[:0])
		if len(found) == 0 {
			empty = append(empty, id)
		}
		t.messages[id] = t.hold(m)
	}
	// The snapshots no message found are decoded for the message_id they
	// carry: those stored before format 4 had Prev, and those before a
	// snapshot that retention discarded, as a moved message's in the room
	// it left can be.
	earlier, reactions := make(map[string][]*roomlog.Record), make(map[string][]loggedReactions)
	for id, record := range records {
		switch {
		case record.Kind == roomlog.KindMessage && record.Message == "":
			var s struct {
				MessageID string `json:"message_id"`
			}
			if json.Unmarshal(record.Raw, &s) != nil {
				unreadable = append(unreadable, id)
				continue
			}
			// One later than the current snapshot its message's entry
			// names, which no server stores, would be taken for current.
			if held, ok := t.messages[s.MessageID]; ok && id < held.Kept().logID {
				earlier[s.MessageID] = append(earlier[s.MessageID], record)
			}
		case record.Kind == roomlog.KindReactions:
			var r roomlog.Reactions
			if json.Unmarshal(record.Raw, &r) != nil {
				unreadable = append(unreadable, id)
				continue
			}
			reactions[r.MessageID] = append(reactions[r.MessageID], loggedReactions{id: id, sets: r.Reactions})
		}
	}
	for id, snapshots := range earlier {
		m := t.messages[id].Kept()
		for _, record := range snapshots {
			record.Message = id
		}
		m.records = append(m.records, snapshots...)
		slices.SortFunc(m.records, func(a, b *roomlog.Record) int { return cmp.Compare(a.ID, b.ID) })
		m.markRedacted()
	}
	for id, logged := range reactions {
		if held, ok := t.messages[id]; ok {
			slices.SortFunc(logged, func(a, b loggedReactions) int { return cmp.Compare(a.id, b.id) })
			held.Kept().applyReactions(logged)
		}
	}
	for _, id := range empty {
		if len(t.messages[id].Kept().records) == 0 {
			delete(t.messages, id)
		}
	}
	slices.Sort(unreadable)
	return unreadable, nil
}

// authors interns the authors of restored messages, so that the messages
// of one author share its strings and ext, as those of a live author do,
// rather than keep a copy each: by the author's fields, its ext's
// included, which key spells, kept from one author to the next so that
// an author already kept costs no allocation.
type authors struct {
	kept map[string]roomlog.Author
	key  []byte
}

func (a *authors) intern(from roomlog.Author) roomlog.Author {
	if from.Unknown != nil {
		return from
	}
	key := append(append(append(a.key[:0], from.UserID...), 0), from.Name...)
	if len(from.Ext) > 0 {
		for _, name := range slices.Sorted(maps.Keys(from.Ext)) {
			key = append(append(append(append(key, 0), name...), 0), from.Ext[name]...)
		}
	}
	a.key = key
	if kept, ok := a.kept[string(key)]; ok {
		return kept
	}
	a.kept[string(key)] = from
	return from
}

// restoreMessage rebuilds the message named id from its store entry,
// without its snapshots (restoreSnapshots).
func restoreMessage(id string, s storedMessage) *Message {
	m := newMessage(id, s.From, s.Owner)
	m.logID, m.room = s.LogID, s.RoomID
	for _, id := range s.Remotes {
		m.remotes = append(m.remotes, Remote{RemoteID: RemoteID{Link: id.Link, Room: id.Room, Message: id.Message}, Part: id.Part, Kind: id.Kind})
	}
	for _, set := range s.Reactions {
		m.react(roomlog.Reaction{From: set.From, Emojis: set.Emojis})
	}
	return m
}

// restoreSnapshots gives m, restored from the entry s, its snapshots
// among records that it finds without decoding them, which it marks as
// m's: the current one, which s names, and back from it each one's
// previous one (Record.Prev), as far as they are kept; or those s lists,
// from a store before format 4. It returns them, in buf.
func (m *Message) restoreSnapshots(s storedMessage, records map[int64]*roomlog.Record, buf []*roomlog.Record) []*roomlog.Record {
	mine := func(r *roomlog.Record) bool {
		return r != nil && r.Kind == roomlog.KindMessage && (r.Message == "" || r.Message == m.id)
	}
	if s.Records != nil {
		for _, logID := range s.Records {
			if r := records[logID]; mine(r) {
				buf = append(buf, r)
			}
		}
	} else {
		for r := records[s.LogID]; mine(r); r = records[r.Prev] {
			buf = append(buf, r)
			if r.Prev >= r.ID {
				break
			}
		}
		slices.Reverse(buf)
	}
	for _, r := range buf {
		r.Message = m.id
	}
	m.records = slices.Clone(buf)
	m.markRedacted()
	return buf
}

// applyReactions applies the message's reactions records over the sets
// of its entry, which may lag behind them (touchMessageLater): in order,
// each set replacing its user's, as a record's sets are what its users'
// became, so each user ends with the set of their latest record, which an
// entry that is up to date holds already.
func (m *Message) applyReactions(reactions []loggedReactions) {
	for _, logged := range reactions {
		for _, set := range logged.sets {
			if len(set.Emojis) == 0 {
				delete(m.reactions, set.From.UserID)
			} else {
				m.react(set)
			}
		}
	}
}

// markRedacted marks the records of a deleted message before its deletion
// as the ones it redacted (Redact), which the store does not mark: a
// message of one record, as most are, or whose last is no tombstone, has
// none.
func (m *Message) markRedacted() {
	if n := len(m.records); n > 1 && bytes.Contains(m.records[n-1].Raw, deletedKey) {
		if last := roomlog.DecodeMessage(m.records[n-1].Raw); last != nil && last.Deleted {
			for _, record := range m.records[:n-1] {
				record.Redacted = true
			}
		}
	}
}

// deletedKey is in the encoded snapshot of a deleted message.
var deletedKey = []byte(`"deleted":true`)

// loggedReactions is a reactions record of a message: its log_id, and the
// sets it logged.
type loggedReactions struct {
	id   int64
	sets []roomlog.Reaction
}

// MigrateHistory reads the message entries and the records of a store
// before format 5, which kept them as entries (RestoreMessages), and
// returns what a store of format 5 keeps of them: every record, each
// snapshot naming its message and the one before it (Record.Prev), and
// each reactions record its message; and every message that kept a
// snapshot. It returns too the log_ids of the records it cannot read. It
// holds none of the messages after.
func (t *Table[U, M]) MigrateHistory(entries map[string]jsontext.Value, records map[int64]*roomlog.Record) ([]store.Record, []store.Message, []int64, error) {
	unreadable, err := t.RestoreMessages(entries, records)
	if err != nil {
		return nil, nil, nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	messages := make([]store.Message, 0, len(t.messages))
	for _, id := range slices.Sorted(maps.Keys(t.messages)) {
		m := t.messages[id].Kept()
		for i, r := range m.records {
			if i > 0 && r.Prev == 0 {
				r.Prev = m.records[i-1].ID
			}
		}
		messages = append(messages, MessageRow(m))
	}
	clear(t.messages)
	rows := make([]store.Record, 0, len(records))
	for _, id := range slices.Sorted(maps.Keys(records)) {
		r := records[id]
		var about struct {
			MessageID string `json:"message_id"`
		}
		switch {
		case r.Kind == roomlog.KindMessage && r.Message == "":
			if json.Unmarshal(r.Raw, &about) == nil {
				r.Message = about.MessageID
			}
		case r.Kind == roomlog.KindReactions:
			if json.Unmarshal(r.Raw, &about) == nil {
				r.ReactedTo = about.MessageID
			}
		}
		rows = append(rows, roomlog.ToStore(r))
	}
	return rows, messages, unreadable, nil
}
