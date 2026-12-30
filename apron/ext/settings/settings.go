// Package settings is the extension ext:settings (apron's
// extensions/ext_settings.md): server-wide settings in the server frame's
// ext.settings ([Key]), so that a client offers only the controls that
// work. A client reads them with [Of]. What each user may do is
// ext:permissions'.
//
// It imports nothing of apron/server, so that a client imports it.
package settings

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"

	"github.com/apron-chat/apron-server-go/apron"
)

// Key is the ext key of ext:settings, under which the server frame's ext
// carries its settings.
const Key = "settings"

// Ext is the object under Key in the server frame's ext (the spec's
// Settings). The zero Ext is every default: read cursors kept, server
// policy deciding where they go, and no limit of private rooms.
type Ext struct {
	// ReadCursors is read_cursors: whether the server keeps
	// read_message_id (§4.6), absent for true. With ReadCursorsOff, a
	// client sends none.
	ReadCursors ReadCursors `json:"read_cursors,omitzero"`
	// ReadReceipts is read_receipts: where members see each other's
	// read_message_id. Without ReadReceiptsPrivate, server policy decides
	// (§4.6).
	ReadReceipts ReadReceipts `json:"read_receipts,omitzero"`
	// PrivateRooms is private_rooms: the most private rooms (§4.2.4)
	// without a parent_room_id a user may be a member of; 0, absent, is
	// no limit. A client does not offer to create or join one past it.
	PrivateRooms int `json:"private_rooms,omitzero"`
}

// KeepsReadCursors reports whether the server keeps read_message_id: true
// but for ReadCursorsOff.
func (x Ext) KeepsReadCursors() bool { return x.ReadCursors != ReadCursorsOff }

// Of reads the object under Key in e, a server frame's ext, and reports
// whether there is one: false for none, and for one that is not an object
// of its fields.
func Of(e apron.Ext) (Ext, bool) {
	var x Ext
	if !e.Get(Key, &x) {
		return Ext{}, false
	}
	return x, true
}

// ReadCursors is read_cursors, a boolean whose default is true. The zero
// ReadCursorsDefault leaves it out.
type ReadCursors int8

// The values of read_cursors.
const (
	ReadCursorsDefault ReadCursors = iota
	// ReadCursorsOn is read_cursors: true, the server keeps
	// read_message_id, as it does by default.
	ReadCursorsOn
	// ReadCursorsOff is read_cursors: false, the server ignores
	// read_message_id.
	ReadCursorsOff
)

// IsZero reports whether r is left out.
func (r *ReadCursors) IsZero() bool { return r == nil || *r == ReadCursorsDefault }

// MarshalJSONTo writes r as true or false.
func (r *ReadCursors) MarshalJSONTo(enc *jsontext.Encoder) error {
	return enc.WriteToken(jsontext.Bool(*r != ReadCursorsOff))
}

// UnmarshalJSONFrom reads true or false.
func (r *ReadCursors) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	var on bool
	if err := json.UnmarshalDecode(dec, &on); err != nil {
		return err
	}
	*r = ReadCursorsOff
	if on {
		*r = ReadCursorsOn
	}
	return nil
}

// ReadReceipts is read_receipts: "private", or false. The zero
// ReadReceiptsDefault leaves it out.
type ReadReceipts int8

// The values of read_receipts.
const (
	ReadReceiptsDefault ReadReceipts = iota
	// ReadReceiptsPrivate is read_receipts: "private", members of a
	// private room see each other's read_message_id: the server sends a
	// member's to the room's other members, and the other members' kept
	// ones after a connection lists the room (§4.2.1), up to a number of
	// members it may choose, and in any other room only to the
	// connections of the user who sent it. A server that sends it keeps
	// read_message_id.
	ReadReceiptsPrivate
	// ReadReceiptsOff is read_receipts: false, server policy decides, as
	// without the setting.
	ReadReceiptsOff
)

// IsZero reports whether r is left out.
func (r *ReadReceipts) IsZero() bool { return r == nil || *r == ReadReceiptsDefault }

// MarshalJSONTo writes r as "private" or false.
func (r *ReadReceipts) MarshalJSONTo(enc *jsontext.Encoder) error {
	if *r == ReadReceiptsPrivate {
		return enc.WriteToken(jsontext.String("private"))
	}
	return enc.WriteToken(jsontext.False)
}

// UnmarshalJSONFrom reads "private" or false; any other string, one a
// client does not know, is ReadReceiptsDefault, which leaves where
// read_message_id goes to server policy, as without "private".
func (r *ReadReceipts) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	token, err := dec.ReadToken()
	if err != nil {
		return err
	}
	switch {
	case token.Kind() == 'f':
		*r = ReadReceiptsOff
	case token.Kind() == '"' && token.String() == "private":
		*r = ReadReceiptsPrivate
	case token.Kind() == '"':
		*r = ReadReceiptsDefault
	default:
		return errors.New(`settings: read_receipts is "private" or false`)
	}
	return nil
}
