package apron

import "github.com/apron-chat/apron-server-go/apron/internal/extremote"

// Mentioned is who the @id in the message's text mentions here: the
// user_id in its body.mentions, which alone mentions anyone (§3.5.5), that
// the token refers to, or "" and false for no one, so that the token stays
// text. @id mentions id, where body.mentions lists it.
//
// The text of a remote user, whose user object has an origin, a server, in
// ext.remote (the draft extension ext:remote, "Reading text"), reads as
// that server wrote it, with its IDs, as apron-web's client reads it: @x is
// that server's user x, and @y@h this server's user y, where h is its own
// host and body.mentions lists y, else y@h.
func (m Message) Mentioned(id string) (string, bool) {
	// Zero, without a server, for an author without ext.remote.
	var origin remoteObject
	m.From.Ext.Get(extremote.Key, &origin)
	return extremote.Mentioned(id, origin.Server, m.Body.Mentions)
}

// remoteObject is the object under ext.remote, field for field as package
// apron/remote's Ext, which this package cannot import, so that Mentioned
// reads an origin from what remote.Of reads one from, and from nothing
// that is no remote.Ext. A test keeps the two alike.
type remoteObject struct {
	Server    string   `json:"server,omitempty"`
	Via       string   `json:"via,omitempty"`
	UserID    string   `json:"user_id,omitempty"`
	Name      string   `json:"name,omitzero"`
	RoomID    string   `json:"room_id,omitempty"`
	MessageID string   `json:"message_id,omitempty"`
	At        LogID    `json:"at,omitzero"`
	Links     []string `json:"links,omitempty"`
}
