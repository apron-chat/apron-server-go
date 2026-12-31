// Package archive exports a store's history to an archive, and imports
// archives into a store (apron-web's ARCHIVE.md, version 1): the files the
// apron/archive package reads and writes, which aprond and
// apron-server-cloudflare both export and import.
package archive

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	archivefmt "github.com/apron-chat/apron-server-go/apron/archive"
	"github.com/apron-chat/apron-server-go/aprond/internal/accounts"
	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/aprond/internal/rooms"
	"github.com/apron-chat/apron-server-go/aprond/internal/storekeys"
	"github.com/apron-chat/apron-server-go/aprond/internal/users"
	"github.com/apron-chat/apron-server-go/store"
)

// Archives. Export writes a store's history as one archive
// (apron-web's ARCHIVE.md, version 1, package archive), and Import
// adds an archive's rooms to a store, so that a server's history moves to
// another server, or another backend, as apron-server-cloudflare's backups
// and restores move it: each reads the other's files. Both work on a store
// that no server has open, as aprond export and aprond import do.
//
// An export is laid out as apron-server-cloudflare's: a header, one
// listing part with every room as not_joined, each with its members,
// truncated past exportMaxMembers, and the users they are, then each
// room's records in log order, a page at a time, each page preceded by the
// users it names that no earlier part did. A move, which both its rooms'
// logs hold, is written once.
//
// An import plans before it writes, as apron-server-cloudflare's does: it
// reads the archive once to index it, decides, and reads it again to write
// what it decided. A room the store has is skipped, with its records,
// except a default room with nothing logged past its creation, which a new
// server seeds and which the archive's replaces. A record the store holds
// at the same log_id with the same content is a duplicate, written once;
// one held with other content collides, and an import with any collision
// is refused before it writes anything (apron-server-cloudflare moves such
// a record to a free log_id instead; this one does not yet). Each user an
// imported record or listing names who has no account here gets a
// placeholder (users.ImportOwner) of the same user_id. The records are
// written before the rooms, users, and messages, in the last batch, so that
// an import that fails part of the way may run again: what it wrote is
// duplicates then.

// exportPageRecords is how many records an export reads from the store at
// a time, and exportLineBytes how many bytes of records it writes to one
// line at most, below the 1 MiB that apron-server-cloudflare's reader takes
// (MAX_READ_LINE_BYTES).
const (
	exportPageRecords = 500
	exportLineBytes   = 900 << 10
)

// exportMaxMembers and exportMaxMemberBytes bound the members a room's
// listing carries, as apron-server-cloudflare's (MAX_LISTING_MEMBERS,
// MAX_LISTING_MEMBER_BYTES): a listing is one line. Past either, a room's
// members are truncated, in user_id order, and member_count keeps their
// number.
const (
	exportMaxMembers     = 10_000
	exportMaxMemberBytes = 800 << 10
)

// ExportOptions are an export's options.
type ExportOptions struct {
	// Server is the header's server, the server's WebSocket URL, such as
	// wss://chat.example/ws; "" leaves it out.
	Server string
	// Now is the header's exported_at; the zero Time is now.
	Now time.Time
}

// ExportReport says what an export wrote.
type ExportReport struct {
	Rooms, Users, Records int
	// Truncated are the rooms whose listings carry fewer members than
	// they have (exportMaxMembers).
	Truncated []string
}

// Export writes the history st holds to w as one archive: every
// room, the users their members and records name, and every record of
// each room's history. st is a store of the format this aprond writes. To
// export a store that a server has open and writes meanwhile, st is opened
// with store.OpenReader, which reads one state of it.
func Export(ctx context.Context, st store.Reader, w io.Writer, o ExportOptions) (ExportReport, error) {
	var report ExportReport
	entries, err := loadEntries(ctx, st)
	if err != nil {
		return report, err
	}
	if _, unfinished := entries[storekeys.Meta][storekeys.Import]; unfinished {
		return report, ErrImportUnfinished
	}
	if _, err := archiveFormat(entries); err != nil {
		return report, err
	}
	now := o.Now
	if now.IsZero() {
		now = time.Now()
	}
	aw, err := archivefmt.NewWriter(w, archivefmt.Header{Server: o.Server, ExportedAt: archivefmt.FormatTime(now)})
	if err != nil {
		return report, err
	}
	var h store.History = st
	type room struct {
		id   string
		kept rooms.Kept
	}
	var all []room
	for id, raw := range entries[rooms.EntryKind] {
		kept, err := rooms.KeptRoom(raw)
		if err != nil {
			return report, fmt.Errorf("room %q: %w", id, err)
		}
		all = append(all, room{id, kept})
	}
	// Oldest first, so that a thread comes after its room.
	slices.SortFunc(all, func(a, b room) int {
		return cmp.Or(cmp.Compare(a.kept.HistoryID, b.kept.HistoryID), strings.Compare(a.id, b.id))
	})

	profiles := entries[users.EntryKind]
	listed := make(map[string]bool)
	usersOf := func(ids []string) []apron.User {
		var list []apron.User
		for _, id := range slices.Sorted(slices.Values(ids)) {
			if listed[id] {
				continue
			}
			listed[id] = true
			if u, ok := exportedUser(id, profiles[id]); ok {
				list = append(list, u)
			}
		}
		return list
	}

	views := make([]apron.RoomView, 0, len(all))
	var members []string
	for _, r := range all {
		view, err := exportedRoom(ctx, h, r.id, r.kept)
		if err != nil {
			return report, err
		}
		if len(view.Members) < view.MemberCount {
			report.Truncated = append(report.Truncated, r.id)
		}
		for _, m := range view.Members {
			members = append(members, m.UserID)
		}
		views = append(views, view)
	}
	if err := aw.Write(archivefmt.Part{NotJoined: views, Users: usersOf(slices.Compact(slices.Sorted(slices.Values(members))))}); err != nil {
		return report, err
	}
	report.Rooms = len(views)

	written := make(map[apron.LogID]bool) // moves, which two rooms' logs hold
	for _, r := range all {
		after := apron.LogID(r.kept.HistoryID)
		for {
			if err := ctx.Err(); err != nil {
				return report, err
			}
			page, err := h.History(ctx, store.HistoryParams{RoomIDs: []string{r.id}, After: apron.At(after), Floor: apron.LogID(r.kept.HistoryID), Limit: exportPageRecords})
			if err != nil {
				return report, fmt.Errorf("reading room %q's history: %w", r.id, err)
			}
			records := page.Records[:0:0]
			for _, record := range page.Records {
				if len(record.RoomIDs) > 1 {
					if written[record.LogID] {
						continue
					}
					written[record.LogID] = true
				}
				records = append(records, record)
			}
			for len(records) > 0 {
				n, line := recordsLine(records)
				if named := usersOf(namedUsers(records[:n])); len(named) > 0 {
					if err := aw.Write(archivefmt.Part{Users: named}); err != nil {
						return report, err
					}
				}
				if err := aw.WriteLine(line); err != nil {
					return report, err
				}
				report.Records += n
				records = records[n:]
			}
			if !page.More || len(page.Records) == 0 {
				break
			}
			after = page.Records[len(page.Records)-1].LogID + 1
		}
	}
	report.Users = len(listed)
	return report, nil
}

// exportedRoom is the listing of the room id that st keeps as kept: its
// latest room record, its history's bounds, and its members, as many as
// fit.
func exportedRoom(ctx context.Context, h store.History, id string, kept rooms.Kept) (apron.RoomView, error) {
	var view apron.RoomView
	raw, _ := apron.Marshal(kept.Record)
	if held, err := h.Records(ctx, apron.LogID(kept.RecordLogID)); err != nil {
		return view, err
	} else if len(held) == 1 && held[0].Kind == store.KindRoom {
		raw = held[0].Raw
	}
	if err := json.Unmarshal(raw, &view.Room); err != nil {
		return view, fmt.Errorf("room %q's record: %w", id, err)
	}
	view.RoomID = id
	view.HistoryLogID = apron.At(apron.LogID(kept.HistoryID))
	latest, err := h.History(ctx, store.HistoryParams{RoomIDs: []string{id}, Limit: 1, WithoutRaw: true})
	if err != nil {
		return view, err
	}
	view.LatestLogID = apron.LogID(max(kept.LatestID, kept.RecordLogID))
	if len(latest.Records) > 0 {
		view.LatestLogID = max(view.LatestLogID, latest.Records[0].LogID)
	}
	// The members the entry lists, and the membership records it may lag
	// behind (rooms.Table.RestoreMembers).
	ids := make(map[string]bool, len(kept.Members))
	for _, m := range kept.Members {
		ids[m] = true
	}
	after := apron.LogID(max(kept.HistoryID, kept.LatestID))
	for {
		page, err := h.History(ctx, store.HistoryParams{RoomIDs: []string{id}, After: apron.At(after), Kinds: []store.Kind{store.KindMembership}, Limit: exportPageRecords})
		if err != nil {
			return view, err
		}
		for _, record := range page.Records {
			var m roomlog.Membership
			if json.Unmarshal(record.Raw, &m) != nil {
				continue
			}
			for _, change := range m.Members {
				if change.Joined {
					ids[change.User.UserID] = true
				} else {
					delete(ids, change.User.UserID)
				}
			}
		}
		if !page.More || len(page.Records) == 0 {
			break
		}
		after = page.Records[len(page.Records)-1].LogID + 1
	}
	view.MemberCount = len(ids)
	view.Members = []apron.CurrentUser{}
	size := 0
	for _, userID := range slices.Sorted(maps.Keys(ids)) {
		size += len(`{"user_id":""},`) + len(userID)
		if len(view.Members) >= exportMaxMembers || size > exportMaxMemberBytes {
			break
		}
		view.Members = append(view.Members, apron.CurrentUser{User: apron.User{UserID: userID}})
	}
	return view, nil
}

// exportedUser is the user object of the user id whose entry is raw, as
// far as it is known.
func exportedUser(id string, raw jsontext.Value) (apron.User, bool) {
	var s users.Stored
	if raw == nil || json.Unmarshal(raw, &s) != nil {
		return apron.User{}, false
	}
	u := apron.User{UserID: id, Name: s.Name, Avatar: s.Avatar, Ext: s.Ext}
	if s.Bot {
		u.Roles = []string{"bot"}
	}
	return u, true
}

// recordsLine is a line of the first records, as many as fit in
// exportLineBytes, but one at least, and how many it holds.
func recordsLine(records []store.Record) (int, jsontext.Value) {
	arrays := map[store.Kind][]jsontext.Value{}
	n, size := 0, 0
	for _, r := range records {
		if n > 0 && size+len(r.Raw) > exportLineBytes {
			break
		}
		arrays[r.Kind] = append(arrays[r.Kind], r.Raw)
		size += len(r.Raw) + 1
		n++
	}
	var b bytes.Buffer
	b.WriteByte('{')
	first := true
	for _, kind := range []store.Kind{store.KindRoom, store.KindMessage, store.KindReactions, store.KindMembership} {
		list := arrays[kind]
		if len(list) == 0 {
			continue
		}
		if !first {
			b.WriteByte(',')
		}
		first = false
		b.WriteString(strconv.Quote(archiveKey(kind)))
		b.WriteString(":[")
		for i, raw := range list {
			if i > 0 {
				b.WriteByte(',')
			}
			b.Write(raw)
		}
		b.WriteByte(']')
	}
	b.WriteByte('}')
	return n, b.Bytes()
}

// archiveKey is the key of a part's array of records of kind (§3).
func archiveKey(kind store.Kind) string {
	switch kind {
	case store.KindRoom:
		return "rooms"
	case store.KindMessage:
		return "messages"
	case store.KindReactions:
		return "reactions"
	default:
		return "memberships"
	}
}

// namedUsers are the user_ids that records name: their authors, the users
// of their reaction sets, and their members, as apron-server-cloudflare's
// namedUsers.
func namedUsers(records []store.Record) []string {
	var ids []string
	for _, r := range records {
		ids = append(ids, recordUsers(r.Raw)...)
	}
	return ids
}

// recordUsers are the user_ids a record names (namedUsers).
func recordUsers(raw jsontext.Value) []string {
	var named struct {
		From      *roomlog.Author    `json:"from"`
		Reactions []roomlog.Reaction `json:"reactions"`
		Members   []roomlog.Member   `json:"members"`
	}
	if json.Unmarshal(raw, &named) != nil {
		return nil
	}
	var ids []string
	if named.From != nil && named.From.UserID != "" {
		ids = append(ids, named.From.UserID)
	}
	for _, r := range named.Reactions {
		ids = append(ids, r.From.UserID)
	}
	for _, m := range named.Members {
		ids = append(ids, m.User.UserID)
	}
	return ids
}

// loadEntries loads a store's entries, by kind and ID.
func loadEntries(ctx context.Context, st store.Reader) (map[string]map[string]jsontext.Value, error) {
	entries := make(map[string]map[string]jsontext.Value)
	err := st.Load(ctx, func(e store.Entry) error {
		if entries[e.Kind] == nil {
			entries[e.Kind] = make(map[string]jsontext.Value)
		}
		entries[e.Kind][e.ID] = e.Value
		return nil
	})
	return entries, err
}

// archiveFormat checks that a store's entries are of the format this
// aprond writes, and reports whether the store is new, holding nothing:
// one of an older format is upgraded by starting aprond on it first.
func archiveFormat(entries map[string]map[string]jsontext.Value) (fresh bool, err error) {
	raw, ok := entries[storekeys.Meta][storekeys.Format]
	if !ok {
		if len(entries) == 0 {
			return true, nil
		}
		return false, errors.New("the store is of an older format: start aprond on it once, which upgrades it")
	}
	var f storekeys.FormatEntry
	if err := json.Unmarshal(raw, &f); err != nil {
		return false, fmt.Errorf("stored %s %q is no format version: %s", storekeys.Meta, storekeys.Format, raw)
	}
	switch {
	case f.Version > storekeys.FormatVersion:
		return false, fmt.Errorf("the store is format version %d, newer than this aprond's %d: run an aprond that knows it", f.Version, storekeys.FormatVersion)
	case f.Version < storekeys.FormatVersion:
		return false, fmt.Errorf("the store is format version %d: start aprond on it once, which upgrades it to %d", f.Version, storekeys.FormatVersion)
	}
	return false, nil
}

// ImportOptions are an import's options.
type ImportOptions struct {
	// Now is when the placeholders an import makes are made; the zero Time
	// is now.
	Now time.Time
	// BatchRecords is how many records it writes in one batch; 0 is 2000.
	BatchRecords int
}

// ImportReport says what an import did, or would have done.
type ImportReport struct {
	// Rooms are the rooms it added; Skipped those the store has already,
	// and those whose listings hold no history, which it left out.
	Rooms, Skipped []string
	// Records is how many records it wrote, and Duplicates how many the
	// store held already.
	Records, Duplicates int
	// Messages is how many messages it added.
	Messages int
	// Matched is how many of the archive's users have accounts here, and
	// Placeholders how many it made accounts for (users.ImportOwner), of
	// their own user_ids or others (Renamed).
	Matched, Placeholders int
	// Invalid is how many lines and records of the archive it skipped as
	// not valid (archivefmt.Reader.Skipped).
	Invalid int
	// Moved are the log_ids of the archive's records that it wrote at
	// others, by their log_ids in the archive: those whose log_ids the
	// store holds other records at, and the ones after them that their
	// moves reached. Renamed are the archive's users it gave other
	// user_ids, whose own cannot be accounts here.
	Moved   map[apron.LogID]apron.LogID
	Renamed map[string]string
	// Resumed is set when the import went on with one of the same archive
	// that did not finish (importPlan).
	Resumed bool
}

// ErrImportUnfinished is the error of a server, or an export, on a store
// that an import did not finish writing.
var ErrImportUnfinished = storekeys.ErrImportUnfinished

// importPlan is what an import decided before it wrote, which it stores
// first (storekeys.Import), so that one of the same archive after it failed
// part of the way writes the same: the rooms it adds, which the store then
// partly holds, and the log_ids the records that collided moved to, which
// are taken then. What else it decided it decides the same again, as the
// store's entries change only in its last batch.
type importPlan struct {
	// Archive is the hash of the archive's lines, SHA-256 in hex.
	Archive     string           `json:"archive"`
	Rooms       []string         `json:"rooms"`
	Replaced    []apron.LogID    `json:"replaced,omitempty"`
	KeptMembers []string         `json:"kept_members,omitempty"`
	Moved       [][2]apron.LogID `json:"moved,omitempty"`
}

// importSkew is how far past now the log_ids of an archive's records may
// be: a server whose clock ran ahead, or that logged faster than one
// record a millisecond, wrote ahead of the time.
const importSkew = 24 * time.Hour

// importBatchRecords is how many records an import writes in one batch,
// unless ImportOptions say.
const importBatchRecords = 2000

// indexed is what an import's first pass keeps of a record: what planning
// needs, without its content.
type indexed struct {
	id   apron.LogID
	kind store.Kind
	// room is its room, and prevRoom a moved snapshot's prev_room_id;
	// message is a snapshot's message, or that of a reactions record.
	room, prevRoom, message string
	// users are the users it names (recordUsers).
	users []string
	// sum is a hash of its canonical JSON, which tells a duplicate from a
	// collision.
	sum uint64
	// Planning sets what the import writes: the record's rooms, none for
	// a record it leaves out, and a snapshot's previous one.
	rooms     []string
	prev      apron.LogID
	duplicate bool
}

// Import adds the rooms of the archive that open opens, each time
// it is called, to st, with their records, their messages, and accounts
// for their users: placeholders for those who have none. open is called
// twice, as the archive is read twice. st is a store that no server has
// open: a server keeps its state in memory, and would not see what the
// import writes, and would write over it. store.Open locks a store that
// another process could open, so that one opened while a server has it
// fails with store.ErrLocked.
func Import(ctx context.Context, st store.Store, open func() (io.ReadCloser, error), o ImportOptions) (ImportReport, error) {
	var report ImportReport
	entries, err := loadEntries(ctx, st)
	if err != nil {
		return report, err
	}
	fresh, err := archiveFormat(entries)
	if err != nil {
		return report, err
	}
	var plan *importPlan
	if raw, ok := entries[storekeys.Meta][storekeys.Import]; ok {
		plan = new(importPlan)
		if err := json.Unmarshal(raw, plan); err != nil {
			return report, fmt.Errorf("stored %s %q: %w", storekeys.Meta, storekeys.Import, err)
		}
		report.Resumed = true
	}
	now := o.Now
	if now.IsZero() {
		now = time.Now()
	}
	// A record past now and importSkew is not valid: its log_id would
	// hold this server's sequence there, or past what a log_id may be.
	newest := min(apron.MaxLogID, apron.LogIDAt(now.Add(importSkew)))
	var h store.History = st

	// The first pass: the listings, the users, and an index of the
	// records.
	listings := make(map[string]apron.RoomView)
	profiles := make(map[string]apron.User)
	authors := make(map[string]string) // the latest name records give each user
	var index []indexed
	intern := make(map[string]string)
	in := func(s string) string {
		if v, ok := intern[s]; ok {
			return v
		}
		intern[s] = s
		return s
	}
	hash := sha256.New()
	err = readArchive(open, func(p archivefmt.Part, line jsontext.Value) error {
		hash.Write(line)
		hash.Write([]byte("\n"))
		for _, view := range slices.Concat(p.Joined, p.NotJoined) {
			listings[view.RoomID] = view
		}
		for _, u := range p.Users {
			profiles[u.UserID] = u
		}
		return eachRecord(line, newest, func(r archivedRecord) {
			named := make([]string, len(r.users))
			for i, id := range r.users {
				named[i] = in(id)
			}
			index = append(index, indexed{id: r.id, kind: r.kind, room: in(r.room), prevRoom: in(r.prevRoom), message: r.message, users: slices.Compact(named), sum: r.sum})
			if r.author.UserID != "" && r.author.Name != "" {
				authors[r.author.UserID] = r.author.Name
			}
		}, &report.Invalid)
	}, &report.Invalid)
	if err != nil {
		return report, err
	}
	archiveSum := hex.EncodeToString(hash.Sum(nil))
	if plan != nil && plan.Archive != archiveSum {
		return report, fmt.Errorf("%w; this is another archive", ErrImportUnfinished)
	}
	slices.SortStableFunc(index, func(a, b indexed) int { return cmp.Compare(a.id, b.id) })
	// A record an archive holds twice, as a move both its rooms' logs
	// hold, is one; two records of one log_id are not valid.
	index = slices.CompactFunc(index, func(a, b indexed) bool {
		if a.id == b.id && a.sum != b.sum {
			report.Invalid++
		}
		return a.id == b.id
	})

	// The rooms.
	held := entries[rooms.EntryKind]
	var replaced []apron.LogID // the default room's creation, which the archive's replaces
	var keptMembers []string
	starts := make(map[string]apron.LogID)
	for _, id := range slices.Sorted(maps.Keys(listings)) {
		view := listings[id]
		start := apron.LogID(0)
		switch {
		case view.HistoryLogID.Set && view.HistoryLogID.ID == 0:
			// Null: the archive holds the room's listing alone.
		case view.HistoryLogID.Set:
			start = view.HistoryLogID.ID
		default:
			// Not set: the stretch starts at the room's oldest record.
			for _, r := range index {
				if r.room == id {
					start = r.id
					break
				}
			}
		}
		if start == 0 || plan != nil && !slices.Contains(plan.Rooms, id) {
			report.Skipped = append(report.Skipped, id)
			continue
		}
		if held[id] != nil && plan == nil {
			creation, ok := emptyDefaultRoom(ctx, h, id)
			if !ok {
				report.Skipped = append(report.Skipped, id)
				continue
			}
			replaced = append(replaced, creation)
			if kept, err := rooms.KeptRoom(held[id]); err == nil {
				keptMembers = kept.Members
			}
		}
		starts[id] = start
		report.Rooms = append(report.Rooms, id)
	}
	if plan != nil {
		replaced, keptMembers = plan.Replaced, plan.KeptMembers
	}
	imported := func(room string, id apron.LogID) bool {
		start, ok := starts[room]
		return ok && id >= start
	}

	// The records: which it writes, in which rooms, and each snapshot's
	// previous one.
	type message struct {
		first, last apron.LogID
		room        string
		from        roomlog.Author
	}
	messages := make(map[string]*message)
	current := make(map[string]string) // each message's room so far
	previous := make(map[string]apron.LogID)
	for i := range index {
		r := &index[i]
		var candidates []string
		switch r.kind {
		case store.KindMessage:
			candidates = []string{r.room}
			if was := current[r.message]; was != "" && was != r.room {
				candidates = append(candidates, was)
			}
			if r.prevRoom != "" {
				candidates = append(candidates, r.prevRoom)
			}
			current[r.message] = r.room
		default:
			candidates = []string{r.room}
		}
		for _, room := range candidates {
			if imported(room, r.id) && !slices.Contains(r.rooms, room) {
				r.rooms = append(r.rooms, room)
			}
		}
		if len(r.rooms) == 0 || r.kind != store.KindMessage {
			continue
		}
		slices.Sort(r.rooms)
		r.prev = previous[r.message]
		previous[r.message] = r.id
		m := messages[r.message]
		if m == nil {
			m = &message{first: r.id}
			messages[r.message] = m
		}
		m.last, m.room = r.id, r.room
	}

	// Duplicates and collisions, against what the store holds: a record
	// it holds at the same log_id with the same content is written once,
	// and one of other content moves to the next free log_id.
	var ids []apron.LogID
	at := make(map[apron.LogID]*indexed)
	for i := range index {
		if r := &index[i]; len(r.rooms) > 0 {
			ids = append(ids, r.id)
			at[r.id] = r
		}
	}
	occupied := make(map[apron.LogID]bool)
	hold := func(logIDs []apron.LogID) (bool, error) {
		found := false
		for chunk := range slices.Chunk(logIDs, 500) {
			heldRecords, err := h.Records(ctx, chunk...)
			if err != nil {
				return false, err
			}
			for _, stored := range heldRecords {
				if slices.Contains(replaced, stored.LogID) || occupied[stored.LogID] {
					continue
				}
				occupied[stored.LogID], found = true, true
				if r := at[stored.LogID]; r != nil && !r.duplicate && stored.Kind == r.kind && canonicalSum(stored.Raw) == r.sum {
					r.duplicate = true
					report.Duplicates++
				}
			}
		}
		return found, nil
	}
	if _, err := hold(ids); err != nil {
		return report, err
	}
	var remaining []apron.LogID // what it writes, in log order
	for _, id := range ids {
		if !at[id].duplicate {
			remaining = append(remaining, id)
		}
	}
	m := &idMap{users: make(map[string]string)}
	if plan != nil {
		m.logIDs = make(map[apron.LogID]apron.LogID, len(plan.Moved))
		for _, move := range plan.Moved {
			m.logIDs[move[0]] = move[1]
		}
	}
	for round := 0; plan == nil; round++ {
		if round == 32 {
			return report, errors.New("cannot find free log_ids for the archive's records that collide")
		}
		moved, err := nudgeLogIDs(remaining, func(id apron.LogID) bool { return occupied[id] })
		if err != nil {
			return report, err
		}
		var targets []apron.LogID
		for _, to := range moved {
			targets = append(targets, to)
		}
		slices.Sort(targets)
		taken, err := hold(targets)
		if err != nil {
			return report, err
		}
		if !taken {
			m.logIDs = moved
			break
		}
	}
	if len(m.logIDs) > 0 {
		report.Moved = maps.Clone(m.logIDs)
	}
	written := make(map[apron.LogID]bool, len(remaining))
	for _, id := range remaining {
		written[m.logID(id)] = true
	}

	// The users: those the new rooms list and the records it writes name,
	// each an account here of the same user_id, a placeholder of it, or,
	// for one whose user_id cannot be an account here, a placeholder of
	// another (placeholderBase). A user_id that a user here holds or once
	// held, which is never assigned again (accounts.IDs), is taken.
	named := make(map[string]bool)
	for id := range starts {
		for _, member := range listings[id].Members {
			named[member.UserID] = true
		}
	}
	for _, id := range ids {
		for _, userID := range at[id].users {
			named[userID] = true
		}
	}
	heldUsers := entries[users.EntryKind]
	taken := func(id string) bool {
		return heldUsers[id] != nil || entries[accounts.UsedKind][strings.ToLower(id)] != nil
	}
	assigned := make(map[string]bool)
	type placeholder struct{ from, id string }
	var placeholders []placeholder
	exists := make(map[string]bool)
	for _, id := range slices.Sorted(maps.Keys(named)) {
		switch {
		case heldUsers[id] != nil:
			report.Matched++
			exists[id] = true
		case apron.ValidID(id) && !strings.HasPrefix(id, "~") && !taken(id) && !assigned[strings.ToLower(id)]:
			placeholders = append(placeholders, placeholder{id, id})
		default:
			to := freeUserID(placeholderBase(id), func(id string) bool { return taken(id) || assigned[strings.ToLower(id)] })
			m.users[id] = to
			placeholders = append(placeholders, placeholder{id, to})
		}
		if n := len(placeholders); n > 0 && placeholders[n-1].from == id {
			assigned[strings.ToLower(placeholders[n-1].id)] = true
			exists[placeholders[n-1].id] = true
		}
	}
	if len(m.users) > 0 {
		report.Renamed = maps.Clone(m.users)
	}

	// The messages the store has are left as they are.
	byID := make(map[string]*message, len(messages))
	for id, msg := range messages {
		byID[m.logIDString(id)] = msg
	}
	for chunk := range slices.Chunk(slices.Sorted(maps.Keys(byID)), 500) {
		rows, err := h.Messages(ctx, chunk...)
		if err != nil {
			return report, err
		}
		for _, row := range rows {
			delete(byID, row.MessageID)
		}
	}

	// The plan goes first, with the format of a store that held nothing:
	// an import that fails from here on is finished by another of the
	// same archive, and a server does not start on the store before.
	if plan == nil {
		plan = &importPlan{Archive: archiveSum, Rooms: report.Rooms, Replaced: replaced, KeptMembers: keptMembers}
		for _, from := range slices.Sorted(maps.Keys(m.logIDs)) {
			plan.Moved = append(plan.Moved, [2]apron.LogID{from, m.logIDs[from]})
		}
		first := store.Batch{Entries: []store.Entry{{Kind: storekeys.Meta, ID: storekeys.Import, Value: encodeJSON(plan)}}}
		if fresh {
			first.Entries = append(first.Entries, store.Entry{Kind: storekeys.Meta, ID: storekeys.Format, Value: encodeJSON(storekeys.FormatEntry{Version: storekeys.FormatVersion})})
		}
		if err := st.Apply(ctx, first); err != nil {
			return report, err
		}
	}

	// The second pass writes the records, and finds the messages'
	// authors and the users the records name.
	var batch store.Batch
	flush := func() error {
		if batch.Empty() {
			return nil
		}
		err := st.Apply(ctx, batch)
		batch = store.Batch{}
		return err
	}
	roomRecords := make(map[string]jsontext.Value) // the rooms' latest records, as logged
	invalid := 0
	err = readArchive(open, func(_ archivefmt.Part, line jsontext.Value) error {
		var failed error
		err := eachRecord(line, newest, func(a archivedRecord) {
			if failed != nil {
				return
			}
			i, found := slices.BinarySearchFunc(index, a.id, func(r indexed, id apron.LogID) int { return cmp.Compare(r.id, id) })
			if !found || index[i].sum != a.sum || len(index[i].rooms) == 0 {
				return
			}
			r := &index[i]
			if msg := messages[r.message]; msg != nil && r.kind == store.KindMessage && msg.first == r.id {
				msg.from = a.author
			}
			if r.kind == store.KindRoom && listings[r.room].LogID == r.id {
				roomRecords[r.room] = a.raw
			}
			if r.duplicate {
				return
			}
			r.duplicate = true // written: a later copy in the archive is not
			roomIDs := make([]string, len(r.rooms))
			for i, room := range r.rooms {
				roomIDs[i] = m.roomID(room)
			}
			slices.Sort(roomIDs)
			batch.Records = append(batch.Records, store.Record{
				LogID: m.logID(r.id), Kind: r.kind, RoomIDs: roomIDs, MessageID: m.logIDString(r.message),
				PrevLogID: m.logID(r.prev), Raw: m.remapRecord(a.raw),
			})
			report.Records++
			if len(batch.Records) >= cmp.Or(o.BatchRecords, importBatchRecords) {
				failed = flush()
			}
		}, &invalid)
		return cmp.Or(failed, err, ctx.Err())
	}, &invalid)
	if err != nil {
		return report, err
	}
	report.Invalid = max(report.Invalid, invalid)

	// The last batch: the default room's creation that the archive's
	// replaces, the messages, the users, the rooms, and the format.
	for _, id := range replaced {
		if !written[id] { // not one of the archive's, which replaced it
			batch.Records = append(batch.Records, store.Record{LogID: id})
		}
	}
	for _, id := range slices.Sorted(maps.Keys(byID)) {
		msg := byID[id]
		if msg.from.UserID == "" {
			continue // its first snapshot was not valid
		}
		from := msg.from
		from.UserID = m.userID(from.UserID)
		batch.Messages = append(batch.Messages, rooms.ImportedMessage(id, from, m.roomID(msg.room), int64(m.logID(msg.last))))
		report.Messages++
	}
	for _, p := range placeholders {
		u := profiles[p.from]
		name := cmp.Or(u.Name, authors[p.from])
		bot := slices.Contains(u.Roles, "bot")
		batch.Entries = append(batch.Entries, users.Imported(p.id, name, u.Avatar, u.Ext, bot, now))
		report.Placeholders++
	}
	for i, archived := range report.Rooms {
		view := m.remapListing(listings[archived])
		id := view.RoomID
		report.Rooms[i] = id
		var members []string
		for _, member := range view.Members {
			if exists[member.UserID] {
				members = append(members, member.UserID)
			}
		}
		if len(replaced) > 0 && id == storekeys.DefaultRoomID {
			members = slices.Compact(slices.Sorted(slices.Values(append(members, keptMembers...))))
		}
		// The room's latest record, as logged; or as listed, when the
		// archive does not hold it, as below the room's stretch.
		var record roomlog.RoomRecord
		if raw := roomRecords[archived]; raw == nil || json.Unmarshal(m.remapRecord(raw), &record) != nil || record.RoomID != id {
			record = roomlog.RoomRecord{
				RoomID: id, LogID: roomlog.FormatID(int64(view.LogID)), PrevLogID: logIDString(view.PrevLogID),
				ParentRoomID: view.ParentRoomID, Private: view.Private, Title: view.Title, Description: view.Description, Ext: view.Ext,
			}
		}
		batch.Entries = append(batch.Entries, rooms.ImportedRoom(record, int64(view.LogID), int64(m.logID(starts[archived])), members))
	}
	batch.Entries = append(batch.Entries, store.Entry{Kind: storekeys.Meta, ID: storekeys.Import})
	return report, flush()
}

// logIDString is a log_id as a record spells it, "" for none.
func logIDString(id apron.LogID) string {
	if id == 0 {
		return ""
	}
	return roomlog.FormatID(int64(id))
}

// emptyDefaultRoom reports whether the room id the store has is the
// default room with nothing logged past its creation, as a new server
// seeds it, and returns its creation's log_id.
func emptyDefaultRoom(ctx context.Context, h store.History, id string) (apron.LogID, bool) {
	if id != storekeys.DefaultRoomID {
		return 0, false
	}
	logged, err := h.History(ctx, store.HistoryParams{RoomIDs: []string{id}, Limit: 2, WithoutRaw: true})
	if err != nil || len(logged.Records) != 1 || logged.Records[0].Kind != store.KindRoom {
		return 0, false
	}
	return logged.Records[0].LogID, true
}

// readArchive reads the archive that open opens, calling part with each
// part and its line, and counting what it skips as not valid.
func readArchive(open func() (io.ReadCloser, error), part func(archivefmt.Part, jsontext.Value) error, invalid *int) error {
	f, err := open()
	if err != nil {
		return err
	}
	defer f.Close()
	r, err := archivefmt.NewReader(f)
	if err != nil {
		return err
	}
	for {
		p, err := r.Next()
		if err == io.EOF {
			*invalid += r.Skipped()
			return nil
		}
		if err != nil {
			return err
		}
		if err := part(p, r.Line()); err != nil {
			return err
		}
	}
}

// archivedRecord is a record of an archive's, as an import reads it.
type archivedRecord struct {
	id                      apron.LogID
	kind                    store.Kind
	room, prevRoom, message string
	author                  roomlog.Author
	users                   []string
	raw                     jsontext.Value
	sum                     uint64
}

// eachRecord calls f with each valid record of a part's line, counting
// those that are not, and those whose log_ids are past newest.
func eachRecord(line jsontext.Value, newest apron.LogID, f func(archivedRecord), invalid *int) error {
	var arrays map[string]jsontext.Value
	if json.Unmarshal(line, &arrays) != nil {
		return nil // archivefmt.Reader skipped it
	}
	for _, kind := range []store.Kind{store.KindRoom, store.KindMessage, store.KindReactions, store.KindMembership} {
		var list []jsontext.Value
		if json.Unmarshal(arrays[archiveKey(kind)], &list) != nil {
			continue
		}
		for _, raw := range list {
			r, ok := readRecord(kind, raw)
			if !ok || r.id > newest {
				*invalid++
				continue
			}
			f(r)
		}
	}
	return nil
}

// readRecord reads a record of kind, reporting false for one that is not
// valid: one that does not decode as a record of its kind does, or lacks
// the IDs that key it (ARCHIVE.md §1).
func readRecord(kind store.Kind, raw jsontext.Value) (archivedRecord, bool) {
	var fields struct {
		LogID      string          `json:"log_id"`
		RoomID     string          `json:"room_id"`
		PrevRoomID string          `json:"prev_room_id"`
		MessageID  string          `json:"message_id"`
		From       *roomlog.Author `json:"from"`
	}
	if raw.Kind() != '{' || json.Unmarshal(raw, &fields) != nil {
		return archivedRecord{}, false
	}
	id, err := strconv.ParseInt(fields.LogID, 10, 64)
	if err != nil || id <= 0 || !apron.ValidID(fields.RoomID) {
		return archivedRecord{}, false
	}
	r := archivedRecord{id: apron.LogID(id), kind: kind, room: fields.RoomID}
	switch kind {
	case store.KindMessage:
		if !apron.ValidID(fields.MessageID) || fields.From == nil || !apron.ValidID(fields.From.UserID) {
			return archivedRecord{}, false
		}
		r.message, r.author = fields.MessageID, *fields.From
		if fields.PrevRoomID != "" && apron.ValidID(fields.PrevRoomID) {
			r.prevRoom = fields.PrevRoomID
		}
	case store.KindReactions:
		if !apron.ValidID(fields.MessageID) {
			return archivedRecord{}, false
		}
		r.message = fields.MessageID
	}
	compact := slices.Clone(raw)
	if compact.Compact() != nil {
		return archivedRecord{}, false
	}
	r.raw = compact
	r.sum = canonicalSum(compact)
	r.users = recordUsers(compact)
	return r, true
}

// canonicalSum is a hash of raw's canonical JSON (RFC 8785), which the
// same record has however it is spelled.
func canonicalSum(raw jsontext.Value) uint64 {
	canonical := slices.Clone(raw)
	if canonical.Canonicalize() != nil {
		canonical = raw
	}
	sum := sha256.Sum256(canonical)
	return binary.BigEndian.Uint64(sum[:8])
}

// encodeJSON encodes value as frames are encoded (apron.Marshal), nil when
// it cannot.
func encodeJSON(value any) []byte {
	payload, err := apron.Marshal(value)
	if err != nil {
		return nil
	}
	return payload
}
