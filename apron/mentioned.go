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
	// The author's origin server, as apron-web reads it: "" without one.
	var origin struct {
		Server string `json:"server"`
	}
	m.From.Ext.Get(extremote.Key, &origin)
	return extremote.Mentioned(id, origin.Server, m.Body.Mentions)
}
