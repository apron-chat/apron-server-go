// Package tz is ext:tz, a small custom extension: a user's time zone, an
// IANA name such as "Europe/Oslo", under ext.tz of their user objects, as
// in §4.13's example. A client sets it with me, reads anyone's with Of,
// and shows their local time with Location.
//
// It follows apron/ext's convention, as an extension of your own would:
// Key, Ext, and Of, and it imports apron alone, so that clients use it too.
//
// Of loads the zone to check its name, from the system's zoneinfo; a
// program that may run without it, such as in a minimal container,
// imports time/tzdata, as this package does not, so that a client that
// has zoneinfo does not carry a copy.
package tz

import (
	"fmt"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
)

// Key is the ext key, and the capability is "ext:" + Key, which a server
// that offers the extension lists in its server frame (ServerInfo.Has).
const Key = "tz"

// Ext is the value under Key in a user's ext: an IANA time zone name. A
// client sets it with me, as apron.Ext{}.With(Key, Ext("Europe/Oslo")),
// and clears it with "", the empty value, which removes the key (§4.13).
type Ext string

// Of reads the time zone in a user's ext e, and reports whether there is
// one: false for none, and for a value that is not an IANA zone name,
// which a client shows as none.
func Of(e apron.Ext) (Ext, bool) {
	var z Ext
	if !e.Get(Key, &z) {
		return "", false
	}
	if _, err := z.Location(); err != nil {
		return "", false
	}
	return z, true
}

// Location loads the zone z names, such as for time.Now().In(loc), the
// user's local time; it is an error for a name that is not an IANA zone.
func (z Ext) Location() (*time.Location, error) {
	// time.LoadLocation reads "" as UTC, and "Local" as this machine's
	// zone: neither is a name of the IANA database.
	if z == "" || z == "Local" {
		return nil, fmt.Errorf("tz: %q is not an IANA time zone", string(z))
	}
	return time.LoadLocation(string(z))
}
