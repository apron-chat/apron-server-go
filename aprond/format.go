package aprond

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"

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
const storeFormat = 2

// entryFormat is the meta entry that says a store's format.
const entryFormat = "format"

type storedFormat struct {
	Version int `json:"version"`
}

// storeUpgrades[i] brings the entries of a store of format version i+1
// to version i+2, as they are loaded, before anything reads them, and
// returns the entries it changed, which are stored with the new format,
// so that the store is never of one format with entries of another.
var storeUpgrades = []func(entries map[string]map[string]jsontext.Value) ([]store.Entry, error){
	upgradeOwners,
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
