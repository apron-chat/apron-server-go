package remote

import (
	"slices"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/internal/extremote"
)

// Key is the ext key (§4.13) of the draft extension ext:remote, which the
// trusted federation recipe defines (recipes/trusted_federation.md, "Draft
// extension: ext:remote"): the origin, on another server, of a remote user,
// of a copy of a message, or of a mirror room. Only a server writes it: one
// with ext:remote ignores it in requests, except from a link, and one
// without drops it.
const Key = "remote"

// Ext is the object under Key in a user's, a message's, or a room's ext
// (the recipe's Remote class). Server is where the user, or the original,
// is from, however many servers it passed through; Via, the link that
// wrote it here, when that is not Server. The other fields say what the
// object is:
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
// from it (Of), never from the form of a user_id.
//
// Ext is not comparable, as Links is a slice: Equal compares two.
type Ext struct {
	// Server is the remote server's address (§1), normalized
	// (NormalizeAddress): where the user, or the original, is from. Only
	// a room's Ext may have none, with Links alone.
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
	// user object, record, or other Ext carries it.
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
	At apron.LogID `json:"at,omitzero"`
	// Links are, on a room, the addresses of the links that share it, of
	// a remote Apron server that joined it, or of a bridge that bridges
	// it to its network, either way, which clients show as "Shared with"
	// their hosts. Only the server writes them, from its links: they are
	// in no other Ext, and none a request carries is kept.
	Links []string `json:"links,omitempty"`
}

// Equal reports whether r and o are the same: each field equal, and the
// same links in the same order.
func (r Ext) Equal(o Ext) bool {
	return r.Server == o.Server && r.Via == o.Via && r.UserID == o.UserID && r.Name == o.Name && r.RoomID == o.RoomID &&
		r.MessageID == o.MessageID && r.At == o.At && slices.Equal(r.Links, o.Links)
}

// Of reads the object under Key in e, and reports whether there is one:
// an origin, with Server, or a room's with links alone, whose Links it
// holds either way. A user's or a message's origin is its Server, which
// only a room's may lack. It is false for none, and for one that is no
// Ext: not an object of its fields, or one with neither a server nor
// links, such as one a server without ext:remote kept from a client.
func Of(e apron.Ext) (Ext, bool) {
	var r Ext
	if !e.Get(Key, &r) || r.Server == "" && len(r.Links) == 0 {
		return Ext{}, false
	}
	return r, true
}

// Links reads the links of the object under Key in a room's ext e: Of's
// Links, none for a room no link shares.
func Links(e apron.Ext) []string {
	r, _ := Of(e)
	return r.Links
}

// IDHost is the host of a server's address as the user_ids of its users
// end with it ("Addresses"): the host, lowercased, and the port as
// written, even the scheme's own, such as b.example:8443 for
// wss://b.example:8443/ws. It is not the host a client shows (DisplayHost),
// which leaves a default port out. It is "" for what is no such address:
// without scheme:// and a host, or with user information.
//
// apron.Message.Mentioned reads a remote user's text with it ("Reading
// text"): servers never rewrite a message's text, so a remote user's
// reads as their own server, its origin, wrote it, with that server's IDs,
// while body.mentions holds the users it mentions by their IDs here.
func IDHost(address string) string { return extremote.IDHost(address) }
