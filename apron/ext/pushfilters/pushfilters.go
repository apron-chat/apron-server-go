// Package pushfilters is the extension ext:push_filters (apron's
// extensions/ext_push_filters.md): filters of a push registration's
// triggers (§4.9.2), in push_register's params.ext.push_filters ([Key]),
// so that a registration selects only the reactions it needs, also from
// public rooms the user has not joined. A client, such as a bot that
// registers a webhook, writes them:
//
//	params["ext"] = apron.Ext{}.With(pushfilters.Key, pushfilters.Ext{
//		Reactions: pushfilters.Reactions{Emojis: []string{"📣"}, AllPublicRooms: true},
//	})
//
// A registration depends on each of its filters: one the server does not
// apply, such as one of a trigger the registration does not list, fails
// it with invalid_params.
//
// It imports nothing of apron/server, so that a client imports it.
package pushfilters

import "github.com/apron-chat/apron-server-go/apron"

// Key is the ext key of ext:push_filters, under which push_register's
// params.ext carries the filters.
const Key = "push_filters"

// Ext is the object under Key in push_register's params.ext (the spec's
// PushFilters): each key a trigger, whose filters apply only while the
// registration has that trigger.
type Ext struct {
	// Reactions are the filters of the trigger reactions; the zero
	// Reactions is none, and leaves the key out.
	Reactions Reactions `json:"reactions,omitzero"`
}

// Reactions are the filters of the trigger reactions. With Emojis,
// EmojisOnMine, or both, the trigger matches only a change that either
// selects: one that adds one of them to a user's reaction set, or
// removes one from it. Each, unless nil, has at least one emoji. Its
// fields are in the order of their JSON names, as apron.Marshal encodes
// an object's keys.
type Reactions struct {
	// AllPublicRooms has the trigger match in the public rooms the user
	// has not joined too: those the user can see without joining, which
	// are not a thread of a private room. Who may use it is server
	// policy.
	AllPublicRooms bool `json:"all_public_rooms,omitzero"`
	// Emojis selects a change, on any message, that adds or removes one of
	// them.
	Emojis []string `json:"emojis,omitzero"`
	// EmojisOnMine selects a change, on the user's own messages, that adds
	// or removes one of them.
	EmojisOnMine []string `json:"emojis_on_mine,omitzero"`
}

// Of reads the object under Key in e, push_register's params.ext, and
// reports whether there is one: false for none, and for one that is not
// an object of its fields. A server, which fails a registration with a
// filter it does not apply, reads the filters more strictly.
func Of(e apron.Ext) (Ext, bool) {
	var x Ext
	if !e.Get(Key, &x) {
		return Ext{}, false
	}
	return x, true
}
