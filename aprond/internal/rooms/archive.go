package rooms

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/store"
)

// Kept is what a room's store entry keeps, as an export reads it from the
// store (aprond's ExportArchive), without a running server.
type Kept struct {
	// Record is the room's latest room record, logged at RecordLogID.
	Record      roomlog.RoomRecord
	RecordLogID int64
	// HistoryID is where the room's history starts (§4.3.3), and LatestID
	// its latest record as the entry has it, which may lag behind the
	// store's for a large room (EntriesDue).
	HistoryID, LatestID int64
	// Members are the room's members as the entry lists them, which may
	// lag behind its membership records likewise (RestoreMembers).
	Members []string
	Parent  string
	Private bool
}

// KeptRoom decodes a room's store entry.
func KeptRoom(raw jsontext.Value) (Kept, error) {
	var s stored
	if err := json.Unmarshal(raw, &s); err != nil {
		return Kept{}, fmt.Errorf("stored %s: %w", EntryKind, err)
	}
	return Kept{
		Record: s.Record, RecordLogID: s.RecordLogID,
		HistoryID: max(s.CreatedID, s.Retained), LatestID: s.LatestID,
		Members: s.Members, Parent: s.Parent, Private: s.Private,
	}, nil
}

// ImportedRoom is the store entry of a room that an archive brings
// (aprond's ImportArchive): its latest room record, logged at recordLogID,
// its history starting at historyID, and its members as the archive lists
// them, over which a restore applies the room's membership records from
// historyID on (RestoreMembers), as it does those an entry lags behind.
func ImportedRoom(record roomlog.RoomRecord, recordLogID, historyID int64, members []string) store.Entry {
	s := stored{
		Parent: record.ParentRoomID, Private: record.Private, Active: map[string]int64{},
		Record: record, RecordLogID: recordLogID,
		CreatedID: historyID, LatestID: historyID,
		Members: slices.Sorted(slices.Values(members)),
	}
	value, _ := apron.Marshal(s)
	return store.Entry{Kind: EntryKind, ID: record.RoomID, Value: value}
}

// ImportedMessage is the store's row of a message that an archive brings:
// its author, and its current snapshot, logged at logID in room. The
// reactions are its records', which a load applies (loadLocked), and the
// message has no remote IDs.
func ImportedMessage(id string, from roomlog.Author, room string, logID int64) store.Message {
	value, _ := apron.Marshal(storedMessage{From: from, LogID: logID, Owner: from.UserID, RoomID: room})
	return store.Message{MessageID: id, RoomID: room, LogID: apron.LogID(logID), Value: value}
}
