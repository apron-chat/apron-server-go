// Command ext-tz is an Apron server with a custom extension of its own,
// ext:tz (package tz): people set their time zone in their profile's ext,
// and everyone sees it on their user objects, so that a client shows
// someone's local time beside their name.
//
//	go run ./examples/ext-tz
//
// The extension is two halves. Package tz is its vocabulary, which servers
// and clients share: the key, the value, and its reader. This command is
// the server half, an aprond extension, and it is short, as aprond already
// keeps the ext a client sets with me on its user, merged (§4.13), up to a
// bound, and sends it to everyone in the user's objects. What it adds is
// the capability, so that clients know they may offer the field, and a
// profile filter (Registrar.FilterProfile), which refuses a me request
// whose time zone is none, as invalid_params: an empty value clears it.
// A client still reads with tz.Of, which reads a name that is no zone as
// none, from a server that does not check.
package main

import (
	"context"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aproncmd"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/ext"
	"github.com/apron-chat/apron-server-go/examples/ext-tz/tz"
)

func main() { aproncmd.Main(append(ext.Defaults(), &TZ{})...) }

// TZ is the server half of ext:tz.
type TZ struct{}

// Name is the extension's name, which names its capability: ext:tz.
func (*TZ) Name() string { return tz.Key }

// Init lists ext:tz in the server frame, without a value, and checks the
// time zones people set.
func (*TZ) Init(r *aprond.Registrar) error {
	r.FilterProfile(checkZone)
	return r.Advertise(nil)
}

// checkZone refuses a me request that sets a time zone that is none: a
// value that is not a string, or a name that is no IANA time zone. ""
// and {}, the empty values, clear it.
func checkZone(_ context.Context, _ aprond.User, p apron.MeParams) error {
	raw, set := p.Ext[tz.Key]
	if !set || string(raw) == "{}" {
		return nil
	}
	var z tz.Ext
	if !p.Ext.Get(tz.Key, &z) {
		return aprond.InvalidParams("ext.tz is an IANA time zone name, such as Europe/Oslo")
	}
	if _, err := z.Location(); z != "" && err != nil {
		return aprond.InvalidParams(string(z) + " is not an IANA time zone, such as Europe/Oslo")
	}
	return nil
}
