package store

import (
	"bytes"
	"cmp"
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/apron-chat/apron-server-go/apron"
)

// Memory keeps entries and history in this process only. A server started
// again with the same Memory resumes its state, which tests use; a new
// Memory is empty.
type Memory struct {
	mu      sync.RWMutex
	entries map[string]map[string][]byte
	// records are the records by log_id; log is their log_ids in order,
	// rooms each room's, and messages each message's.
	records  map[apron.LogID]Record
	log      []apron.LogID
	rooms    map[string][]apron.LogID
	byMsg    map[string][]apron.LogID
	messages map[string]Message
	// remotes are the messages that have each remote ID.
	remotes map[Remote]map[string]bool
}

// NewMemory returns an empty Memory.
func NewMemory() *Memory {
	return &Memory{
		entries:  make(map[string]map[string][]byte),
		records:  make(map[apron.LogID]Record),
		rooms:    make(map[string][]apron.LogID),
		byMsg:    make(map[string][]apron.LogID),
		messages: make(map[string]Message),
		remotes:  make(map[Remote]map[string]bool),
	}
}

// Load implements Store.
func (m *Memory) Load(_ context.Context, visit func(Entry) error) error {
	m.mu.RLock()
	var all []Entry
	for kind, entries := range m.entries {
		for id, value := range entries {
			all = append(all, Entry{Kind: kind, ID: id, Value: bytes.Clone(value)})
		}
	}
	m.mu.RUnlock()
	for _, entry := range all {
		if err := visit(entry); err != nil {
			return err
		}
	}
	return nil
}

// Apply implements Store.
func (m *Memory) Apply(_ context.Context, batch Batch) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, entry := range batch.Entries {
		if entry.Value == nil {
			delete(m.entries[entry.Kind], entry.ID)
			continue
		}
		if m.entries[entry.Kind] == nil {
			m.entries[entry.Kind] = make(map[string][]byte)
		}
		m.entries[entry.Kind][entry.ID] = bytes.Clone(entry.Value)
	}
	for _, r := range batch.Records {
		m.deleteRecord(r.LogID)
		if r.Raw == nil {
			continue
		}
		r.RoomIDs = slices.Clone(r.RoomIDs)
		r.Raw = bytes.Clone(r.Raw)
		m.records[r.LogID] = r
		m.log = insertID(m.log, r.LogID)
		for _, id := range r.RoomIDs {
			m.rooms[id] = insertID(m.rooms[id], r.LogID)
		}
		if r.MessageID != "" {
			m.byMsg[r.MessageID] = insertID(m.byMsg[r.MessageID], r.LogID)
		}
	}
	for _, msg := range batch.Messages {
		m.deleteMessage(msg.MessageID)
		if msg.Value == nil {
			continue
		}
		msg.Remotes = slices.Clone(msg.Remotes)
		msg.Value = bytes.Clone(msg.Value)
		m.messages[msg.MessageID] = msg
		for _, r := range msg.Remotes {
			if m.remotes[r] == nil {
				m.remotes[r] = make(map[string]bool)
			}
			m.remotes[r][msg.MessageID] = true
		}
	}
	return nil
}

// deleteRecord takes the record of id out, if it is held.
func (m *Memory) deleteRecord(id apron.LogID) {
	r, ok := m.records[id]
	if !ok {
		return
	}
	delete(m.records, id)
	m.log = removeID(m.log, id)
	for _, room := range r.RoomIDs {
		if m.rooms[room] = removeID(m.rooms[room], id); len(m.rooms[room]) == 0 {
			delete(m.rooms, room)
		}
	}
	if r.MessageID != "" {
		if m.byMsg[r.MessageID] = removeID(m.byMsg[r.MessageID], id); len(m.byMsg[r.MessageID]) == 0 {
			delete(m.byMsg, r.MessageID)
		}
	}
}

// deleteMessage takes the message of id out, if it is held.
func (m *Memory) deleteMessage(id string) {
	msg, ok := m.messages[id]
	if !ok {
		return
	}
	delete(m.messages, id)
	for _, r := range msg.Remotes {
		if delete(m.remotes[r], id); len(m.remotes[r]) == 0 {
			delete(m.remotes, r)
		}
	}
}

// insertID inserts id in an ascending list, where log_ids mostly come last.
func insertID(ids []apron.LogID, id apron.LogID) []apron.LogID {
	if n := len(ids); n == 0 || ids[n-1] < id {
		return append(ids, id)
	}
	i, found := slices.BinarySearch(ids, id)
	if found {
		return ids
	}
	return slices.Insert(ids, i, id)
}

// removeID removes id from an ascending list.
func removeID(ids []apron.LogID, id apron.LogID) []apron.LogID {
	if i, found := slices.BinarySearch(ids, id); found {
		return slices.Delete(ids, i, i+1)
	}
	return ids
}

// within is the part of an ascending list within inclusive bounds.
func within(ids []apron.LogID, lower, upper apron.LogID) []apron.LogID {
	start, _ := slices.BinarySearch(ids, lower)
	end, found := slices.BinarySearch(ids, upper)
	if found {
		end++
	}
	if end < start {
		return nil
	}
	return ids[start:end]
}

// copyRecord is a record as a query returns it: sharing the store's
// slices, which Apply replaces and never changes, clipped so that an
// append to one copies it.
func copyRecord(r Record, withRaw bool) Record {
	r.RoomIDs = slices.Clip(r.RoomIDs)
	if withRaw {
		r.Raw = slices.Clip(r.Raw)
	} else {
		r.Raw = nil
	}
	return r
}

// History implements History.
func (m *Memory) History(_ context.Context, p HistoryParams) (HistoryResult, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	lower, upper := bounds(p)
	var lists [][]apron.LogID
	if p.AllRooms {
		lists = [][]apron.LogID{within(m.log, lower, upper)}
	} else {
		for _, id := range p.RoomIDs {
			if ids := within(m.rooms[id], lower, upper); len(ids) > 0 {
				lists = append(lists, ids)
			}
		}
	}
	var keep func(apron.LogID) bool
	if len(p.Kinds) > 0 {
		keep = func(id apron.LogID) bool { return slices.Contains(p.Kinds, m.records[id].Kind) }
	}
	ids, more := mergeIDs(lists, forward(p), p.Limit, keep)
	records := make([]Record, len(ids))
	for i, id := range ids {
		records[i] = copyRecord(m.records[id], !p.WithoutRaw)
	}
	records, trimmed := trimBytes(records, forward(p), p.MaxBytes)
	return result(records, more || trimmed), nil
}

// Records implements History.
func (m *Memory) Records(_ context.Context, logIDs ...apron.LogID) ([]Record, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var records []Record
	for _, id := range logIDs {
		if r, ok := m.records[id]; ok {
			records = append(records, copyRecord(r, true))
		}
	}
	slices.SortFunc(records, func(a, b Record) int { return cmp.Compare(a.LogID, b.LogID) })
	return slices.CompactFunc(records, func(a, b Record) bool { return a.LogID == b.LogID }), nil
}

// MessageRecords implements History.
func (m *Memory) MessageRecords(_ context.Context, messageIDs ...string) ([]Record, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var records []Record
	for _, messageID := range slices.Compact(slices.Sorted(slices.Values(messageIDs))) {
		for _, id := range m.byMsg[messageID] {
			records = append(records, copyRecord(m.records[id], true))
		}
	}
	slices.SortFunc(records, func(a, b Record) int { return cmp.Compare(a.LogID, b.LogID) })
	return records, nil
}

// copyMessage is a message as a query returns it.
func copyMessage(msg Message) Message {
	msg.Remotes = slices.Clone(msg.Remotes)
	msg.Value = bytes.Clone(msg.Value)
	return msg
}

// Messages implements History.
func (m *Memory) Messages(_ context.Context, messageIDs ...string) ([]Message, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var messages []Message
	for _, id := range slices.Compact(slices.Sorted(slices.Values(messageIDs))) {
		if msg, ok := m.messages[id]; ok {
			messages = append(messages, copyMessage(msg))
		}
	}
	return messages, nil
}

// ScanMessages implements History.
func (m *Memory) ScanMessages(_ context.Context, after string, limit int) ([]Message, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var ids []string
	for id := range m.messages {
		if id > after {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	if limit > 0 && len(ids) > limit {
		ids = ids[:limit]
	}
	messages := make([]Message, len(ids))
	for i, id := range ids {
		messages[i] = copyMessage(m.messages[id])
	}
	return messages, nil
}

// Remote implements History.
func (m *Memory) Remote(_ context.Context, r Remote) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return slices.Sorted(maps.Keys(m.remotes[r])), nil
}

// RemoteMessages implements History.
func (m *Memory) RemoteMessages(_ context.Context, server string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make(map[string]bool)
	for r, messages := range m.remotes {
		if r.Server == server {
			maps.Copy(ids, messages)
		}
	}
	return slices.Sorted(maps.Keys(ids)), nil
}

// Close implements Store; what it holds stays, for a server started
// again.
func (m *Memory) Close() error { return nil }

// Dump returns everything m holds as one batch, which applied to an empty
// store makes a copy: its entries ordered by kind and ID, its records by
// log_id, and its messages by message_id.
func (m *Memory) Dump() Batch {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var b Batch
	for _, kind := range slices.Sorted(maps.Keys(m.entries)) {
		for _, id := range slices.Sorted(maps.Keys(m.entries[kind])) {
			b.Entries = append(b.Entries, Entry{Kind: kind, ID: id, Value: bytes.Clone(m.entries[kind][id])})
		}
	}
	for _, id := range m.log {
		b.Records = append(b.Records, copyRecord(m.records[id], true))
	}
	for _, id := range slices.Sorted(maps.Keys(m.messages)) {
		b.Messages = append(b.Messages, copyMessage(m.messages[id]))
	}
	return b
}
