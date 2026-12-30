package remote

import (
	"slices"
	"strings"

	"github.com/apron-chat/apron-server-go/apron"
)

// Mentioned is who the @id in m's text mentions here: the user_id in its
// body.mentions, which alone mentions anyone (§3.5.5), that the token
// refers to, or "" and false for no one, so that the token stays text.
//
// For an author without an origin in ext.remote, such as one of this
// server, or any on a server without ext:remote, it gives the same answer
// as plain body.mentions: @id mentions id, where body.mentions lists it.
// So any client can use it, whether its server offers ext:remote or not.
//
// The text of a remote author, whose user object has an origin, a server,
// in ext.remote, reads as that server wrote it, with its IDs ("Reading
// text"), as apron-web's client reads it: @x is that server's user x, and
// @y@h this server's user y, where h is its own host and body.mentions
// lists y, else y@h.
func Mentioned(m apron.Message, id string) (string, bool) {
	// The author's origin server, as apron-web reads it: "" without one.
	var origin struct {
		Server string `json:"server"`
	}
	m.From.Ext.Get(Key, &origin)
	if origin.Server != "" {
		return originMention(id, IDHost(origin.Server), m.Body.Mentions)
	}
	if m.Mentions(id) {
		return id, true
	}
	return "", false
}

// originMention is who the @id in a remote user's text mentions here
// ("Reading text"): servers never rewrite a message's text, so a remote
// user's reads as their own server, its origin, wrote it, with that
// server's IDs, while mentions holds the users it mentions by their IDs
// here. origin is the origin's host as user_ids use it (IDHost), "" for
// none. It returns "" and false when the token refers to no one mentions
// lists, so that it stays text.
//
//   - @x, without @: the origin's user x, here x@<origin>.
//   - @y@h: this server's user y where h is this server's own host, else
//     y@h, as a third server's users have the same ID on every server.
//     mentions tells which: y@h where it lists that, else y where it lists
//     that. A server maps an ID that ends with its own host to its own
//     user's, so it never lists y@h for one of its own, and a client need
//     not know its server's host.
func originMention(id, origin string, mentions []string) (string, bool) {
	at := strings.LastIndexByte(id, '@')
	if at < 0 {
		if origin == "" {
			return "", false
		}
		if there := id + "@" + origin; slices.Contains(mentions, there) {
			return there, true
		}
		return "", false
	}
	if slices.Contains(mentions, id) {
		return id, true
	}
	if local := id[:at]; slices.Contains(mentions, local) {
		return local, true
	}
	return "", false
}
