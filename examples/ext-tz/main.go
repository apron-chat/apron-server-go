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
// the capability, so that clients know they may offer the field.
//
// aprond has no hook that sees a me request before it is applied, as
// FilterMessage sees a message, so the server cannot refuse a name that is
// no time zone; the rule is the reader's: tz.Of reads one as none. A
// server on apron/server, such as examples/minimal, checks it in its Me
// handler instead.
package main

import (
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

// Init lists ext:tz in the server frame, without a value.
func (*TZ) Init(r *aprond.Registrar) error { return r.Advertise(nil) }
