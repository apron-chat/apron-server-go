package apron

import (
	"encoding/json/v2"
	"slices"
	"strings"
	"unicode"

	"github.com/apron-chat/apron-server-go/apron/internal/core"
)

// RemoteExt is the ext key (§4.13) of the draft extension ext:remote,
// which the trusted federation recipe defines (recipes/trusted_federation.md,
// "Draft extension: ext:remote"): the origin, on another server, of a
// remote user, of a copy of a message, or of a mirror room. Only a server
// writes it: one with ext:remote ignores it in requests, except from a
// link, and one without drops it.
const RemoteExt = "remote"

// Remote is the object under RemoteExt in a user's, a message's, or a
// room's ext (the recipe's Remote class). Server is where the user, or
// the original, is from, however many servers it passed through; Via, the
// link that wrote it here, when that is not Server. The other fields say
// what the object is:
//
//   - a remote user's user objects and messages carry Server and UserID,
//     the user's exact ID on Server, and Via for a user relayed from
//     Server by another server's link;
//   - a copy of a message on the remote server carries Server, RoomID,
//     and MessageID, and no UserID: the origin of its author is in its
//     from;
//   - a link's user object carries Server alone, and a mirror room Server
//     and RoomID;
//   - a room that links share carries Links, the address of each, alone,
//     or with Server and RoomID for a mirror room that is shared on.
//
// RoomID and MessageID are those where it was copied from: on Via when
// it is set, else on Server. The IDs are the remote servers', and refer
// to nothing on this one. Clients read a user's or a message's origin
// from it, never from the form of a user_id.
//
// Remote is not comparable, as Links is a slice: Equal compares two.
type Remote struct {
	// Server is the remote server's address (§1), normalized
	// (remote.NormalizeAddress): where the user, or the original, is
	// from. Only a room's Remote may have none, with Links alone.
	Server string `json:"server,omitempty"`
	// Via is the address of the link that wrote it here, normalized, when
	// it is not Server: such as a mirror's link to the server that bridges
	// Server's network.
	Via string `json:"via,omitempty"`
	// UserID is the user's exact ID on Server; absent on a link and on a
	// copy.
	UserID string `json:"user_id,omitempty"`
	// Name is, only in a link's request that acts as a remote user (with
	// UserID), the user's display name on the link's server now, which
	// the server applies before the request when it differs, as me would,
	// and gives a user it makes; absent leaves the name as it is. A mirror
	// sends it with each such request, and keeps no record of it. No
	// user object, record, or other Remote carries it.
	Name string `json:"name,omitzero"`
	// RoomID is, on a copy or a mirror room, its room on the server it
	// was copied from: Via when set, else Server.
	RoomID string `json:"room_id,omitempty"`
	// MessageID is, on a copy, its ID on the server it was copied from,
	// Via when set, else Server. It is a
	// string, as the remote server's IDs need not be Apron's, and opaque:
	// a client never reads a time, or an order, from it, as a network's
	// IDs need not be times, such as an IRCv3 msgid. At is the time.
	MessageID string `json:"message_id,omitempty"`
	// At is, on a copy, when the remote server says its original was
	// posted, if it says, a time in log_id form (§2.1): Unix milliseconds
	// as a decimal string. A copy written late, such as after an outage,
	// has a log_id of when it was written here, and a client shows At as
	// the message's time instead.
	At LogID `json:"at,omitzero"`
	// Links are, on a room, the addresses of the links that share it, of
	// a remote Apron server that joined it, or of a bridge that bridges
	// it to its network, either way, which clients show as "Shared with"
	// their hosts. Only the server writes them, from its links: they are
	// in no other Remote, and none a request carries is kept.
	Links []string `json:"links,omitempty"`
}

// Equal reports whether r and o are the same: each field equal, and the
// same links in the same order.
func (r Remote) Equal(o Remote) bool {
	return r.Server == o.Server && r.Via == o.Via && r.UserID == o.UserID && r.Name == o.Name && r.RoomID == o.RoomID &&
		r.MessageID == o.MessageID && r.At == o.At && slices.Equal(r.Links, o.Links)
}

// decodeRemote decodes the object under RemoteExt, and reports whether
// there is one that is a Remote.
func (e Ext) decodeRemote() (Remote, bool) {
	raw, ok := e[RemoteExt]
	if !ok {
		return Remote{}, false
	}
	var r Remote
	if err := json.Unmarshal(raw, &r); err != nil {
		return Remote{}, false
	}
	return r, true
}

// Remote reads the object under RemoteExt, and reports whether there is
// one: an origin, with Server, or a room's with links alone, whose Links
// it holds either way. A user's or a message's origin is its Server, which
// only a room's may lack. It is false for none, and for one that is no
// Remote: not an object of its fields, or one with neither a server nor
// links, such as one a server without ext:remote kept from a client.
func (e Ext) Remote() (Remote, bool) {
	r, ok := e.decodeRemote()
	if !ok || r.Server == "" && len(r.Links) == 0 {
		return Remote{}, false
	}
	return r, true
}

// RemoteLinks reads the links of the object under RemoteExt of a room's
// ext: Remote's Links, none for a room no link shares.
func (e Ext) RemoteLinks() []string {
	r, _ := e.Remote()
	return r.Links
}

// Text written on another server (ext:remote, "Reading text"): servers
// never rewrite a message's text, so a remote user's reads as their own
// server, its origin, wrote it, with that server's IDs, while body.mentions
// holds the users it mentions by their IDs here. IDHost, OriginMention,
// and Message.Mentioned read it as apron-web's client does.

// IDHost is the host of a server's address as the user_ids of its users
// end with it (ext:remote, "Addresses"): the host, lowercased, and the
// port as written, even the scheme's own, such as b.example:8443 for
// wss://b.example:8443/ws. It is not the host a client shows
// (remote.DisplayHost), which leaves a default port out. It is "" for what
// is no such address: without scheme:// and a host, or with user
// information.
func IDHost(address string) string {
	scheme, rest, ok := strings.Cut(address, "://")
	if !ok || !validScheme(scheme) {
		return ""
	}
	end := strings.IndexFunc(rest, func(r rune) bool { return r == '/' || r == '?' || r == '#' || r == '@' || isJSSpace(r) })
	authority := rest
	if end >= 0 {
		if c := rest[end]; c != '/' && c != '?' && c != '#' {
			return ""
		}
		authority = rest[:end]
	}
	if authority == "" {
		return ""
	}
	return core.LowerHost(authority)
}

// validScheme reports whether scheme is a URL's scheme: a letter, then
// letters, digits, +, ., and -.
func validScheme(scheme string) bool {
	for i, r := range scheme {
		letter := 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z'
		if !letter && (i == 0 || !('0' <= r && r <= '9' || r == '+' || r == '.' || r == '-')) {
			return false
		}
	}
	return scheme != ""
}

// isJSSpace reports whether r is whitespace as a JavaScript regular
// expression's \s matches it, so that IDHost reads an address as
// apron-web's idHost does.
func isJSSpace(r rune) bool {
	return unicode.IsSpace(r) && r != 0x85 || r == 0xfeff
}

// OriginMention is who the @id in a remote user's text mentions here: the
// user_id in mentions (§3.5.5) that it refers to, read relative to its
// origin, the server of its author, whose host as user_ids use it is
// origin (IDHost), "" for none. It returns "" and false when the token
// refers to no one mentions lists, so that it stays text.
//
//   - @x, without @: the origin's user x, here x@<origin>.
//   - @y@h: this server's user y where h is this server's own host, else
//     y@h, as a third server's users have the same ID on every server.
//     mentions tells which: y@h where it lists that, else y where it lists
//     that. A server maps an ID that ends with its own host to its own
//     user's, so it never lists y@h for one of its own, and a client need
//     not know its server's host.
func OriginMention(id, origin string, mentions []string) (string, bool) {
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

// Mentioned is who the @id in the message's text mentions here, the
// user_id in its body.mentions, which alone mentions anyone (§3.5.5),
// or "" and false for no one, so that the token stays text. The text of
// an author whose user object has an origin in ext.remote, a remote user,
// is read relative to that server (OriginMention); a local author's, as
// without ext:remote: @id mentions id.
func (m Message) Mentioned(id string) (string, bool) {
	if r, ok := m.From.Ext.Remote(); ok && r.Server != "" {
		if userID, ok := OriginMention(id, IDHost(r.Server), m.Body.Mentions); ok {
			return userID, true
		}
		return "", false
	}
	if slices.Contains(m.Body.Mentions, id) {
		return id, true
	}
	return "", false
}
