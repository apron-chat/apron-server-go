package archive

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/apron-chat/apron-server-go/apron"
)

// ID remapping on import, as apron-server-cloudflare's (@apron/archive's
// ids.ts): an import keeps each record's log_id unless the store holds
// another record at it, when the record moves to the next free log_id
// (nudgeLogIDs), and an archive user whose user_id cannot be one here
// gets another (freeUserID). An idMap holds both, and remapRecord applies
// them to every place an ID occurs in a record, from one table of fields
// (recordFields). Message IDs, thread room IDs, and the IDs of rooms made
// on a server follow the log_id map, as both servers mint them from the
// log_id of the record that made them, and apron-server-cloudflare's
// private rooms are private_<log_id>; an ID that is no decimal log_id,
// such as general, stays.

// idMap is the old-to-new map of log_ids and user_ids an import applies:
// an ID it does not hold stays as it is.
type idMap struct {
	logIDs map[apron.LogID]apron.LogID
	users  map[string]string
}

// empty reports whether m changes nothing.
func (m *idMap) empty() bool { return len(m.logIDs) == 0 && len(m.users) == 0 }

// logID is id's new log_id.
func (m *idMap) logID(id apron.LogID) apron.LogID {
	if to, ok := m.logIDs[id]; ok {
		return to
	}
	return id
}

// decimalID is a log_id as the wire spells it: digits, without a sign or
// leading zeros.
var decimalID = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)

// logIDString is the new log_id of a decimal log_id; any other string
// stays as it is.
func (m *idMap) logIDString(id string) string {
	if len(m.logIDs) == 0 || !decimalID.MatchString(id) {
		return id
	}
	value, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return id
	}
	if to, ok := m.logIDs[apron.LogID(value)]; ok {
		return strconv.FormatInt(int64(to), 10)
	}
	return id
}

// privateRoomPrefix starts apron-server-cloudflare's private room IDs,
// private_<log_id>.
const privateRoomPrefix = "private_"

// roomID is a room's new room_id: one that is a log_id, or private_ and
// one, follows the log_id map.
func (m *idMap) roomID(id string) string {
	if rest, ok := strings.CutPrefix(id, privateRoomPrefix); ok {
		if mapped := m.logIDString(rest); mapped != rest {
			return privateRoomPrefix + mapped
		}
		return id
	}
	return m.logIDString(id)
}

// userID is a user's new user_id.
func (m *idMap) userID(id string) string {
	if to, ok := m.users[id]; ok {
		return to
	}
	return id
}

// idKind is how a field's value maps.
type idKind uint8

const (
	idLog idKind = iota
	idRoom
	idUser
)

// idField is a field of a record, as the path of keys to it, "*" standing
// for each element of an array.
type idField struct {
	path []string
	kind idKind
}

// recordFields are the places an ID occurs in a record, of any kind, as
// apron-server-cloudflare's RECORD_FIELDS: a field a record lacks is
// skipped.
var recordFields = []idField{
	{[]string{"log_id"}, idLog},
	{[]string{"message_id"}, idLog},
	{[]string{"prev_log_id"}, idLog},
	{[]string{"reply_to", "message_id"}, idLog},
	{[]string{"latest_log_id"}, idLog},
	{[]string{"history_log_id"}, idLog},
	{[]string{"room_id"}, idRoom},
	{[]string{"parent_room_id"}, idRoom},
	{[]string{"prev_room_id"}, idRoom},
	{[]string{"from", "user_id"}, idUser},
	{[]string{"reactions", "*", "from", "user_id"}, idUser},
	{[]string{"members", "*", "user", "user_id"}, idUser},
	{[]string{"body", "mentions", "*"}, idUser},
	{[]string{"ext", "editors", "edited_by"}, idUser},
}

// remapRecord is raw, a record, with every ID it holds mapped: raw itself
// when nothing changed.
func (m *idMap) remapRecord(raw jsontext.Value) jsontext.Value {
	if m.empty() {
		return raw
	}
	out := raw
	for _, f := range recordFields {
		if mapped, changed := m.mapPath(out, f.path, f.kind); changed {
			out = mapped
		}
	}
	return out
}

// mapPath maps the value at path in v, reporting whether it changed.
func (m *idMap) mapPath(v jsontext.Value, path []string, kind idKind) (jsontext.Value, bool) {
	if len(path) == 0 {
		var s string
		if v.Kind() != '"' || json.Unmarshal(v, &s) != nil {
			return v, false // a log_id as a number, or null, is left as it is
		}
		var mapped string
		switch kind {
		case idLog:
			mapped = m.logIDString(s)
		case idRoom:
			mapped = m.roomID(s)
		default:
			mapped = m.userID(s)
		}
		if mapped == s {
			return v, false
		}
		out, _ := apron.Marshal(mapped)
		return out, true
	}
	if path[0] == "*" {
		var items []jsontext.Value
		if v.Kind() != '[' || json.Unmarshal(v, &items) != nil {
			return v, false
		}
		changed := false
		for i, item := range items {
			if mapped, ok := m.mapPath(item, path[1:], kind); ok {
				items[i], changed = mapped, true
			}
		}
		if !changed {
			return v, false
		}
		out, _ := apron.Marshal(items)
		return out, true
	}
	var object map[string]jsontext.Value
	if v.Kind() != '{' || json.Unmarshal(v, &object) != nil {
		return v, false
	}
	item, ok := object[path[0]]
	if !ok {
		return v, false
	}
	mapped, changed := m.mapPath(item, path[1:], kind)
	if !changed {
		return v, false
	}
	object[path[0]] = mapped
	out, _ := apron.Marshal(object)
	return out, true
}

// remapListing is a room's listing with its IDs mapped, as
// apron-server-cloudflare's LISTING_FIELDS.
func (m *idMap) remapListing(view apron.RoomView) apron.RoomView {
	view.RoomID = m.roomID(view.RoomID)
	view.LogID = m.logID(view.LogID)
	view.PrevLogID = m.logID(view.PrevLogID)
	view.ParentRoomID = m.roomID(view.ParentRoomID)
	view.LatestLogID = m.logID(view.LatestLogID)
	if view.HistoryLogID.ID != 0 {
		view.HistoryLogID.ID = m.logID(view.HistoryLogID.ID)
	}
	members := make([]apron.CurrentUser, len(view.Members))
	for i, member := range view.Members {
		member.UserID = m.userID(member.UserID)
		members[i] = member
	}
	view.Members = members
	return view
}

// nextFree is the first log_id from from on that taken does not report,
// below apron.MaxLogID.
func nextFree(taken func(apron.LogID) bool, from apron.LogID) (apron.LogID, error) {
	for id := from; ; id++ {
		if !taken(id) {
			return id, nil
		}
		if id >= apron.MaxLogID {
			return 0, fmt.Errorf("no free log_id from %d below 2^53", from)
		}
	}
}

// nudgeLogIDs is where colliding imported log_ids move, as
// apron-server-cloudflare's nudgeLogIds: each one taken moves to the next
// free log_id after it, and a later imported one that a move reaches or
// passes moves on past it too, so that the imported records keep their
// order. imported is in ascending order, without repeats; the map holds
// the log_ids that moved.
func nudgeLogIDs(imported []apron.LogID, taken func(apron.LogID) bool) (map[apron.LogID]apron.LogID, error) {
	moved := make(map[apron.LogID]apron.LogID)
	previous := apron.LogID(0)
	for _, id := range imported {
		next, err := nextFree(taken, max(id, previous+1))
		if err != nil {
			return nil, err
		}
		if next != id {
			moved[id] = next
		}
		previous = next
	}
	return moved, nil
}

// placeholderBase is the user_id a user whose own cannot be one here
// starts from, as apron-server-cloudflare's: imported-, and the ID with
// what is not a letter, digit, _ or - made a -, at most 40 characters of
// it.
func placeholderBase(id string) string {
	clean := notIDChars.ReplaceAllString(id, "-")
	clean = strings.TrimLeft(clean, "-_")
	if len(clean) > 40 {
		clean = clean[:40]
	}
	clean = strings.TrimRight(clean, "-_")
	return "imported-" + cmp.Or(clean, "user")
}

var notIDChars = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// freeUserID is base, or base-2, base-3, and on, the first that taken does
// not report.
func freeUserID(base string, taken func(string) bool) string {
	if !taken(base) {
		return base
	}
	for n := 2; ; n++ {
		if id := base + "-" + strconv.Itoa(n); !taken(id) {
			return id
		}
	}
}
