// Package storekeys names the store entries that aprond and its archive
// package both read and write.
package storekeys

import "errors"

const (
	// Meta is the kind of the server's own entries, such as its counters
	// and the store's format.
	Meta = "meta"
	// Format is the meta entry that says a store's format (FormatEntry).
	Format = "format"
	// Import is the meta entry of an import that has not finished, which
	// holds its plan: what an import of the same archive goes on with, and
	// which keeps a server from starting on the store until one does.
	Import = "import"
	// FormatVersion is the format of the stores this aprond writes.
	FormatVersion = 5
	// DefaultRoomID is the seeded room that requests without room_id
	// address (§3.5.1, §4.3) and that new guests join.
	DefaultRoomID = "general"
)

// FormatEntry is the value of the Format entry.
type FormatEntry struct {
	Version int `json:"version"`
}

// ErrImportUnfinished is the error of a server, or an export, on a store
// that an import did not finish writing.
var ErrImportUnfinished = errors.New("aprond: an import into the store did not finish: run aprond import again with the same archive, which finishes it")
