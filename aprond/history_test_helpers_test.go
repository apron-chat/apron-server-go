package aprond

import (
	"context"
	"encoding/json/jsontext"
	"slices"

	"github.com/apron-chat/apron-server-go/apron"

	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/store"
)

// logRecords returns every record of the server's log, in log_id order,
// as history reads them: the store's, with those it may not have yet.
func logRecords(s *Server) []*roomlog.Record {
	records, _, _ := s.log.History(store.HistoryParams{AllRooms: true})
	return records
}

// roomRecords returns every record of r's log from its history_log_id on,
// in log_id order.
func roomRecords(s *Server, r *roomState) []*roomlog.Record {
	records, _, _ := s.log.History(store.HistoryParams{RoomIDs: []string{r.ID()}, Floor: apron.LogID(r.Log().HistoryID())})
	return records
}

// latestRecord returns r's latest record, or nil.
func latestRecord(s *Server, r *roomState) *roomlog.Record {
	records, _ := r.Log().Since(s.log, 0, 1)
	if len(records) == 0 {
		return nil
	}
	return records[0]
}

// allMessages returns every message the server has, by message_id: those
// the store holds, and those the server holds that it may not have yet.
func allMessages(s *Server) map[string]*messageState {
	var ids []string
	for last := ""; ; {
		page, err := s.config.Store.ScanMessages(context.Background(), last, 1000)
		if err != nil || len(page) == 0 {
			break
		}
		for _, m := range page {
			ids = append(ids, m.MessageID)
		}
		last = page[len(page)-1].MessageID
	}
	for _, m := range s.rooms.HeldMessages() {
		ids = append(ids, m.ID())
	}
	messages := make(map[string]*messageState)
	for _, id := range slices.Compact(slices.Sorted(slices.Values(ids))) {
		if m := s.rooms.Message(id); m != nil {
			messages[id] = m
		}
	}
	return messages
}

// recordIDs are the log_ids of records.
func recordIDs(records []*roomlog.Record) []int64 {
	ids := make([]int64, len(records))
	for i, r := range records {
		ids[i] = r.ID
	}
	return ids
}

// snapshotStore copies what st holds into a new memory store, as a restart
// would find it.
func snapshotStore(tb interface{ Fatal(...any) }, st store.Store) *store.Memory {
	snapshot := store.NewMemory()
	if err := store.Copy(context.Background(), snapshot, st); err != nil {
		tb.Fatal(err)
	}
	return snapshot
}

// legacyEntries renders what st holds as the entries a store before format
// 5 kept: its entries, each record as an entry of kind record, and each
// message as one of kind message, for comparing with stores of then.
func legacyEntries(st *store.Memory) []store.Entry {
	dump := st.Dump()
	entries := dump.Entries
	for _, r := range dump.Records {
		entries = append(entries, store.Entry{Kind: roomlog.EntryKind, ID: formatID(int64(r.LogID)), Value: legacyRecord(r)})
	}
	for _, m := range dump.Messages {
		entries = append(entries, store.Entry{Kind: entryMessage, ID: m.MessageID, Value: m.Value})
	}
	return entries
}

// legacyRecord is a record as a store of format 4 kept it.
func legacyRecord(r store.Record) []byte {
	return encodeJSON(struct {
		Kind     store.Kind     `json:"kind"`
		Raw      jsontext.Value `json:"raw"`
		Rooms    []string       `json:"rooms"`
		Link     string         `json:"link,omitzero"`
		LinkRoom string         `json:"link_room,omitzero"`
		Prev     int64          `json:"prev,omitzero"`
	}{r.Kind, r.Raw, r.RoomIDs, r.Link, r.LinkRoom, int64(r.PrevLogID)})
}

// legacyStore is a store that holds what st does as a store before format
// 5 kept it (legacyEntries), saying format 4.
func legacyStore(st *store.Memory) *store.Memory {
	legacy := store.NewMemory()
	entries := legacyEntries(st)
	entries = append(entries, store.Entry{Kind: entryMeta, ID: entryFormat, Value: []byte(`{"version":4}`)})
	_ = legacy.Apply(context.Background(), store.Batch{Entries: entries})
	return legacy
}
