// Package store keeps an apron server's state and history across restarts.
//
// A store keeps two kinds of data. The server's state (users, rooms and
// their members, sessions, and the rest) is entries: opaque values keyed
// by a kind and an ID, whose contents only the server knows, which the
// server loads whole when it starts ([Store.Load]). Its history is the
// log's records ([Record]) and the state of its messages ([Message]),
// which the store indexes by the few fields a query needs and answers
// queries over ([History]), so that the server reads history when it
// needs it rather than holding all of it in memory. The queries take the
// shape and the terms of PROTOCOL.md's history request (§4.3).
//
// Both are written in batches ([Batch]) that the store applies atomically,
// from one goroutine, in order. This package has two backends, [SQLite]
// and [Memory], and [Open] picks one by name, as aprond's --store flag
// does. Give one, or any other implementation of Store, to the server as
// aprond.Config.Store. The conformance tests of package storetest check
// what an implementation answers.
package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/apron-chat/apron-server-go/apron"
)

// Entry is one stored value of the server's state, which Kind and ID name
// together.
type Entry struct {
	// Kind groups entries, such as "user" or "room"; ID names one in its
	// kind.
	Kind string
	ID   string
	// Value is the entry's content, JSON as the server writes it. A nil
	// Value in a batch deletes the entry.
	Value []byte
}

// Kind is the kind of a record (§2.3), which a history query may select
// by. Its values are stored, so each is written out and never changes.
type Kind int

const (
	KindRoom       Kind = 0
	KindMessage    Kind = 1
	KindReactions  Kind = 2
	KindMembership Kind = 3
)

// Record is a logged record (§2.3), the complete protocol object as it was
// at its log_id, with the fields a store indexes beside it.
type Record struct {
	LogID apron.LogID
	Kind  Kind
	// RoomIDs are the rooms whose logs hold the record (§4.3.1): one, or
	// for a message's move both the room it left and the room it moved
	// to. A record's rooms do not change once it is written.
	RoomIDs []string
	// MessageID is the message a record about a message is about: a
	// snapshot's, or a reaction set's; "" for other records.
	MessageID string
	// PrevLogID is the record's prev_log_id (§4.3.1): the snapshot of its
	// message before it, 0 for none.
	PrevLogID apron.LogID
	// Link is the address of the link whose act wrote the record, and
	// LinkRoom the room on the link's remote network that act was for,
	// "" for none: what the server keeps of where a record came from.
	Link, LinkRoom string
	// Raw is the record as it is sent. A record with a nil Raw in a batch
	// deletes the record of its LogID; a history query without Raw
	// (HistoryParams.WithoutRaw) returns records without it.
	Raw []byte
}

// Message is the state the server keeps of a message beside its records:
// what the protocol never sends, such as who may edit it and its reaction
// sets, which only the server reads.
type Message struct {
	MessageID string
	// RoomID is the room the message is in now, and LogID its current
	// snapshot's log_id.
	RoomID string
	LogID  apron.LogID
	// Remotes are the IDs the message has on remote servers and networks
	// (ext.remote), in no particular order, which Remote finds it by.
	Remotes []Remote
	// Value is the message's state, JSON as the server writes it. A nil
	// Value in a batch deletes the message.
	Value []byte
}

// Remote names a message on a remote server or network, as a copy's
// ext.remote names its original (the trusted federation recipe): the
// address of the link to it, the room there, and the message there.
type Remote struct {
	Server, RoomID, MessageID string
}

// Batch is one atomic write: entries of the state, records, and messages,
// each applied in order, a later write of a key replacing an earlier one.
type Batch struct {
	Entries  []Entry
	Records  []Record
	Messages []Message
}

// Empty reports whether the batch writes nothing.
func (b Batch) Empty() bool {
	return len(b.Entries) == 0 && len(b.Records) == 0 && len(b.Messages) == 0
}

// Append adds the writes of other after b's.
func (b *Batch) Append(other Batch) {
	b.Entries = append(b.Entries, other.Entries...)
	b.Records = append(b.Records, other.Records...)
	b.Messages = append(b.Messages, other.Messages...)
}

// HistoryParams is the history request's params (§4.3) as a store takes
// them, followed by what only the server asks for.
type HistoryParams struct {
	// RoomIDs are the rooms whose logs are read, merged as one log, in
	// which a record of two of them, a move, comes once. Empty, the query
	// selects nothing, unless AllRooms.
	RoomIDs []string
	// AllRooms reads the server's whole log (§2), every record of every
	// room, private ones too, in place of RoomIDs: a flag of its own, so
	// that a list of rooms that came out empty never reads it.
	AllRooms bool
	// After and Before are inclusive log_id bounds (§4.3.2), either of
	// which may be left out.
	After, Before apron.Bound
	// Limit is the most records to select, of any kind: with After, the
	// oldest within the bounds and forward; without, the newest and back.
	// 0 or less selects every record within the bounds.
	Limit int

	// Floor, when above 0, is the least log_id selected, whatever the
	// direction: where the rooms' retained history starts (§4.3.3), as
	// their history_log_id says.
	Floor apron.LogID
	// Kinds, when set, selects only records of these kinds, and Limit
	// counts only them.
	Kinds []Kind
	// WithoutRaw returns the records without Raw: their log_ids and the
	// fields indexed, such as for counting them.
	WithoutRaw bool
}

// HistoryResult is the history result (§4.3) before the server splits it
// by kind and adds latest_log_id and history_log_id, which are its own.
type HistoryResult struct {
	// Records are the slice, in ascending log_id order.
	Records []Record
	// FirstLogID and LastLogID are the first and last log_id of the
	// slice, both 0 for an empty one.
	FirstLogID, LastLogID apron.LogID
	// More is set when more records match in the slice's direction.
	More bool
}

// Log reads the log of records a store holds (§2.3): what any store of
// history answers, one that keeps only records too, such as a read-only
// tier of older history below a server's store. Its methods may be called
// from any goroutine, concurrently with Apply, and answer with what Apply
// committed before they were called, or since. What they return is the
// caller's, which it may keep and modify.
type Log interface {
	// History selects a slice of the log as §4.3.2 does, from one state
	// of the store: what Apply committed before some moment, all rooms'
	// slices alike.
	History(ctx context.Context, p HistoryParams) (HistoryResult, error)
	// Records returns the records of these log_ids that are held, in
	// ascending log_id order: history with after equal to before (§4.3.1),
	// for several log_ids at once.
	Records(ctx context.Context, logIDs ...apron.LogID) ([]Record, error)
	// MessageRecords returns the records about these messages (§4.3.1),
	// their snapshots and reaction sets, in ascending log_id order: the
	// walk back through prev_log_id and prev_room_id in one call.
	MessageRecords(ctx context.Context, messageIDs ...string) ([]Record, error)
}

// MessageState reads what a store holds of messages beside their records:
// each one's current state, which changes as the message does, and the
// index of its remote IDs, which only the store a server writes keeps. Its
// methods are called as Log's are.
type MessageState interface {
	// Messages returns the state of these messages that are held, in
	// ascending message_id order.
	Messages(ctx context.Context, messageIDs ...string) ([]Message, error)
	// ScanMessages returns the messages whose message_id sorts after
	// after, at most limit of them, in that order: every message, a page
	// at a time, such as for copying a store.
	ScanMessages(ctx context.Context, after string, limit int) ([]Message, error)
	// Remote returns the messages that have the remote ID r (Message.Remotes),
	// in ascending message_id order.
	Remote(ctx context.Context, r Remote) ([]string, error)
	// RemoteMessages returns the messages that have a remote ID of the
	// server, in ascending message_id order.
	RemoteMessages(ctx context.Context, server string) ([]string, error)
}

// History is what a store answers about the history it holds: its log, and
// its messages' state.
type History interface {
	Log
	MessageState
}

// Reader is a store as one that only reads it sees it: its state and its
// history, until Close. A Snapshot is one.
type Reader interface {
	// Load calls visit for every stored entry of the state, in no
	// particular order.
	Load(ctx context.Context, visit func(Entry) error) error
	History
	// Close releases the store; it must not be used afterwards.
	Close() error
}

// Store keeps a server's state and history across restarts. A server calls
// Load once as it starts, then Apply from one goroutine, in order, and
// Close as it shuts down; History's methods from any goroutine.
type Store interface {
	Reader
	// Apply writes a batch atomically: all of it, or, when it fails,
	// none. Each write puts or deletes by key, an entry by its kind and
	// ID, a record by its log_id, a message by its message_id, so a batch
	// applied again writes the same: a writer that cannot tell whether a
	// batch that failed was written, such as when a network store timed
	// out, may apply it again.
	Apply(ctx context.Context, b Batch) error
}

// ErrLocked is the error of opening a store to write while another
// process has it open to write, such as a running aprond.
var ErrLocked = errors.New("store: another process has the store open to write, such as a running aprond")

// Open opens a store to write, named by a URL-like string:
//
//	memory             entries kept only in this process
//	sqlite:<path>      a SQLite database file, created if missing
//
// A store that another process could open is locked while it is open, so
// that only one process writes it, failing with ErrLocked while another
// has it: a server keeps its state in memory and writes it through, so
// another writer would go unseen, and be written over.
func Open(name string) (Store, error) {
	scheme, path, err := parseName(name)
	if err != nil {
		return nil, err
	}
	if scheme == "memory" {
		return NewMemory(), nil
	}
	return OpenSQLite(path)
}

// OpenReader opens a store named as Open's are, to read only, as it is at
// one moment, while another process may write it: reading many pages, as
// an export or a copy does, reads one state. It takes no lock and creates
// nothing. A reader holds back what the store would reclaim of what is
// written meanwhile, such as SQLite's checkpoints of its write-ahead log,
// so it is closed once read. A memory store's reader is empty, as no other
// process's memory is.
func OpenReader(ctx context.Context, name string) (Reader, error) {
	scheme, path, err := parseName(name)
	if err != nil {
		return nil, err
	}
	if scheme == "memory" {
		return NewMemory(), nil
	}
	return OpenSQLiteReader(ctx, path)
}

// parseName splits a store's name into its scheme and path.
func parseName(name string) (scheme, path string, err error) {
	scheme, path, _ = strings.Cut(name, ":")
	switch scheme {
	case "memory":
		return scheme, "", nil
	case "sqlite":
		if path == "" {
			return "", "", errors.New("sqlite store needs a path, such as sqlite:aprond.db")
		}
		return scheme, strings.TrimPrefix(path, "//"), nil
	}
	return "", "", fmt.Errorf("unknown store %q; use memory or sqlite:<path>", name)
}
