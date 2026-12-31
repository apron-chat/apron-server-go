package aprond

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"

	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/aprond/internal/storekeys"
	"github.com/apron-chat/apron-server-go/aprond/internal/users"
	"github.com/apron-chat/apron-server-go/store"
)

// The store's format (SERVER.md, "Storage"). A store says which format its
// entries are in with one entry, meta "format", {"version": n}: written
// when the server first writes to a new store, or opens one that has none,
// which every server before format versions wrote, version 1. A server
// opens a store of its own format or an older one, which it upgrades as
// it loads it, one version at a time (storeUpgrades), and refuses one of a
// newer format, whose entries it might misread.
//
// What needs no new version: a field added to an entry, which an older
// server ignores, and which reads as its initial value, the zero value,
// when it is absent, as from a store an older server wrote, such as a
// room's retained_id. A change that an older server would misread, or
// that makes it lose what a newer one keeps, takes one: storeFormat goes
// up, and storeUpgrades gets the step that brings the previous version's
// entries to it.
//
// Version 2 has owned users: users a principal manages, which carry its
// ID in owner, such as ~ext:irc-bridge for an extension, with bot set for
// an extension's bot, and remote, a remote user's origin (ext:remote),
// for a link's remote user; the links each account lets act as it, in
// delegations, with the rooms each grant covers, the links' asks to that
// wait for the account, in asks, and the rooms a remote user was removed
// from, in removed (users.Stored); the links' message index, in each
// message's remotes (rooms.RemoteID); and the link whose act wrote a
// record, in its link (roomlog). Version 1 named a bot's extension in
// bot, and had no remote user, a user that no credential proves and that
// is no bot, which a server of version 1 would take for a guest and
// retire, logging its leaves, and whose user_id it would keep as used,
// so that its link could not make it again.
//
// Version 3 keeps each entry of the links' message index as an object,
// {link, room, message, part, kind}, part and kind omitted when zero
// (rooms.Remote), where version 2 kept a [link, room, message] triple,
// which a server of version 2 would fail to read; and a remote user that
// a link relays from another server has via, the link's address, beside
// server, its own server's (users.Remote), which a server of version 2
// would take for a user of a link to that server.
//
// Version 4 no longer lists the log_ids of a message's snapshots in its
// entry, in records, which grew with each edit and was stored again whole
// with it: the record of each snapshot after the first names the one
// before, in prev (roomlog.Record.Prev), and a restore finds a message's
// snapshots back from the current one its entry names
// (rooms.Table.RestoreMessages); a server of version 3 would drop a
// message whose entry lists none. The upgrade changes no message entry or
// record: a restore reads the records an older entry lists, until it is
// stored again without them, and finds the snapshots whose records name no
// previous one by the message_id they carry. It deletes push registrations
// of kind relay, which protocol version 11 retired, and which may still
// hold a relay's token, as the server neither loads nor deletes a kind it
// does not implement (knownPushKinds).
//
// Version 5 keeps the history as the store's own records and messages
// (store.Record, store.Message), which the store indexes by room, by
// message, and by remote ID, and which the server reads when it needs
// them rather than holding all of them in memory: version 4 kept them as
// entries, kinds record and message, which a server of version 4 would
// find none of. The upgrade (migrateHistoryLocked) reads them as version
// 4 did, writes them as the store's own, each snapshot naming the one
// before it (prev_log_id), and deletes the entries, in one batch with the
// format.
const storeFormat = storekeys.FormatVersion

// entryFormat is the meta entry that says a store's format.
const entryFormat = storekeys.Format

type storedFormat = storekeys.FormatEntry

// storeUpgrades[i] brings the entries of a store of format version i+1
// to version i+2, as they are loaded, before anything reads them, and
// returns the entries it changed, which are stored with the new format,
// so that the store is never of one format with entries of another.
var storeUpgrades = []func(entries map[string]map[string]jsontext.Value) ([]store.Entry, error){
	upgradeOwners,
	upgradeRemotes,
	upgradeRelays,
	// Format 4 to 5 moves the history out of the entries, which needs the
	// rooms (migrateHistoryLocked).
	func(map[string]map[string]jsontext.Value) ([]store.Entry, error) { return nil, nil },
}

// upgradeOwners brings users from format 1 to 2: a bot's extension moves
// from bot, a string, its name, to owner, its principal ID, and bot
// becomes true.
func upgradeOwners(entries map[string]map[string]jsontext.Value) ([]store.Entry, error) {
	var changed []store.Entry
	for _, id := range slices.Sorted(maps.Keys(entries[users.EntryKind])) {
		raw := entries[users.EntryKind][id]
		var fields map[string]jsontext.Value
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, fmt.Errorf("stored %s %q: %w", users.EntryKind, id, err)
		}
		value, ok := fields["bot"]
		if !ok {
			continue
		}
		var name string
		if err := json.Unmarshal(value, &name); err != nil || name == "" {
			return nil, fmt.Errorf("stored %s %q: bot is no extension's name: %s", users.EntryKind, id, value)
		}
		fields["owner"] = encodeJSON(extensionPrincipal(name).id())
		fields["bot"] = jsontext.Value("true")
		raw = encodeJSON(fields)
		entries[users.EntryKind][id] = raw
		changed = append(changed, store.Entry{Kind: users.EntryKind, ID: id, Value: raw})
	}
	return changed, nil
}

// upgradeRemotes brings messages from format 2 to 3: each entry of the
// message index, a [link, room, message] triple, becomes an object. A
// triple after the first of its link and remote room in a message is
// taken for the next part of a message sent in parts, as the bridges'
// outbox recorded them (bridge.Outbox.Post), which version 2 did not
// say; none has a kind. Some may be no parts, but the IDs of edits: a
// link's Actor that saved the message WithRemote naming a new remote
// message of the same remote room, such as a network that gives each
// edit an ID, indexed it beside the message's, which format 3 kinds
// RemoteEdit; format 2 did not tell them apart, so such an entry is
// taken for a part (Link.Remotes, Linked.Part), as this cannot know
// better.
func upgradeRemotes(entries map[string]map[string]jsontext.Value) ([]store.Entry, error) {
	type remote struct {
		Link    string `json:"link"`
		Room    string `json:"room"`
		Message string `json:"message"`
		Part    int    `json:"part,omitzero"`
	}
	var changed []store.Entry
	for _, id := range slices.Sorted(maps.Keys(entries[entryMessage])) {
		raw := entries[entryMessage][id]
		var fields map[string]jsontext.Value
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, fmt.Errorf("stored %s %q: %w", entryMessage, id, err)
		}
		value, ok := fields["remotes"]
		if !ok {
			continue
		}
		var triples [][3]string
		if err := json.Unmarshal(value, &triples); err != nil {
			return nil, fmt.Errorf("stored %s %q: remotes are no [link, room, message] triples: %w", entryMessage, id, err)
		}
		remotes := make([]remote, 0, len(triples))
		parts := make(map[[2]string]int)
		for _, t := range triples {
			room := [2]string{t[0], t[1]}
			remotes = append(remotes, remote{Link: t[0], Room: t[1], Message: t[2], Part: parts[room]})
			parts[room]++
		}
		fields["remotes"] = encodeJSON(remotes)
		raw = encodeJSON(fields)
		entries[entryMessage][id] = raw
		changed = append(changed, store.Entry{Kind: entryMessage, ID: id, Value: raw})
	}
	return changed, nil
}

// upgradeRelays brings a store from format 3 to 4: it deletes the push
// registrations of kind relay. Message entries and records stay as they
// are.
func upgradeRelays(entries map[string]map[string]jsontext.Value) ([]store.Entry, error) {
	var changed []store.Entry
	for _, id := range slices.Sorted(maps.Keys(entries[entryPush])) {
		var p struct {
			Kind string `json:"kind"`
		}
		if json.Unmarshal(entries[entryPush][id], &p) == nil && p.Kind == "relay" {
			delete(entries[entryPush], id)
			changed = append(changed, store.Entry{Kind: entryPush, ID: id})
		}
	}
	return changed, nil
}

// checkFormatLocked reads the format of the store's entries, refuses a
// newer one than the server knows, and upgrades an older one; it marks
// the format to be stored when the store did not say it, or said an older
// one.
func (s *Server) checkFormatLocked(entries map[string]map[string]jsontext.Value) error {
	version := 1
	raw, stored := entries[entryMeta][entryFormat]
	if stored {
		var f storedFormat
		if err := json.Unmarshal(raw, &f); err != nil || f.Version < 1 {
			return fmt.Errorf("stored %s %q is no format version: %s", entryMeta, entryFormat, raw)
		}
		version = f.Version
	}
	if version > storeFormat {
		return fmt.Errorf("the store is format version %d, newer than this aprond's %d: run an aprond that knows it", version, storeFormat)
	}
	for v := version; v < storeFormat; v++ {
		changed, err := storeUpgrades[v-1](entries)
		if err != nil {
			return fmt.Errorf("upgrading the store from format version %d to %d: %w", v, v+1, err)
		}
		s.upgraded = append(s.upgraded, changed...)
	}
	s.formatDue = !stored || version != storeFormat
	return nil
}

// formatEntryLocked is the entry that says the store's format, when it
// is due, after the entries its upgrade changed: later entries of the
// same batch, which the server's changes since make, replace them.
func (s *Server) formatEntryLocked() []store.Entry {
	if !s.formatDue {
		return nil
	}
	s.formatDue = false
	entries := append(s.upgraded, store.Entry{Kind: entryMeta, ID: entryFormat, Value: encodeJSON(storedFormat{Version: storeFormat})})
	s.upgraded = nil
	return entries
}

// migrateHistoryLocked brings the history of a store before format 5, kept
// as entries of kinds record and message, into the store's own records and
// messages, and deletes those entries, in one batch with the format and
// the entries the other upgrades changed, applied before the server writes
// anything else (storeFormat).
func (s *Server) migrateHistoryLocked(entries map[string]map[string]jsontext.Value) error {
	if len(entries[roomlog.EntryKind]) == 0 && len(entries[entryMessage]) == 0 {
		return nil
	}
	records, err := roomlog.LegacyRecords(entries[roomlog.EntryKind])
	if err != nil {
		return err
	}
	rows, messages, unreadable, err := s.rooms.MigrateHistory(entries[entryMessage], records)
	if err != nil {
		return err
	}
	if len(unreadable) > 0 {
		s.logger.Warn("records left out of their messages, as they cannot be read", "log_ids", unreadable)
	}
	writes := store.Batch{Records: rows, Messages: messages}
	for _, kind := range []string{roomlog.EntryKind, entryMessage} {
		for _, id := range slices.Sorted(maps.Keys(entries[kind])) {
			writes.Entries = append(writes.Entries, store.Entry{Kind: kind, ID: id})
		}
		delete(entries, kind)
	}
	writes.Entries = append(writes.Entries, s.formatEntryLocked()...)
	if err := s.config.Store.Apply(context.Background(), writes); err != nil {
		return fmt.Errorf("upgrading the store's history to format version %d: %w", storeFormat, err)
	}
	s.logger.Info("upgraded the store's history", "records", len(rows), "messages", len(messages), "format", storeFormat)
	return nil
}
