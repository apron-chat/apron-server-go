// Package limits is the extension ext:limits (apron's
// extensions/ext_limits.md): the category of limit that a server adds to
// a retry_after error (§1.1), under data.ext.limits, so that a client
// holds back every request the same limit counts, rather than send each
// one to be refused. A client reads it with Of on the error's ext
// ([github.com/apron-chat/apron-server-go/apron.ErrorExt]), and asks
// Counts which of its requests the category counts:
//
//	delay, _ := apron.RetryDelay(err)
//	if category, ok := limits.Of(apron.ErrorExt(err)); ok && category.Counts(method, upload) {
//		// hold back every request that category counts, for delay
//	}
//
// It imports nothing of apron/server, so that a client imports it.
package limits

import "github.com/apron-chat/apron-server-go/apron"

// Key is the ext key of ext:limits, under which a retry_after error's
// data.ext carries its category (ext_limits.md).
const Key = "limits"

// Ext is the value under Key: the category of the limit that refused a
// request, which says which requests the same limit counts, and so which
// a client holds back until the delay ends (ext_limits.md's table).
type Ext string

// The categories of ext_limits.md.
const (
	// Read counts history and room_list; a client holds back the refused
	// method.
	Read Ext = "read"
	// Write counts message, reactions, room_join, room_leave, and
	// room_set, all of which a client holds back. It does not count
	// command, as a command can do anything.
	Write Ext = "write"
	// Upload counts message and command requests with a new upload embed
	// (§4.8.2), all of which a client holds back.
	Upload Ext = "upload"
)

// Of reads the category under Key in e, a retry_after error's ext, and
// reports whether there is one it knows: false for none, and for a value
// that is not one of Read, Write, and Upload, with which a client handles
// the error as PROTOCOL.md does.
func Of(e apron.Ext) (Ext, bool) {
	var c Ext
	if !e.Get(Key, &c) {
		return "", false
	}
	switch c {
	case Read, Write, Upload:
		return c, true
	}
	return "", false
}

// Counts reports whether c counts a request of method, one that carries a
// new upload embed (§4.8.2) when newUpload. A client holds back what a
// refusal's category counts only if it counts the refused request too;
// else, as without one, the refused method.
func (c Ext) Counts(method string, newUpload bool) bool {
	switch c {
	case Read:
		return method == "history" || method == "room_list"
	case Write:
		switch method {
		case "message", "reactions", "room_join", "room_leave", "room_set":
			return true
		}
	case Upload:
		return newUpload && (method == "message" || method == "command")
	}
	return false
}
