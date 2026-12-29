// Command ext-pronouns is an Apron server with a custom extension of its
// own, ext:pronouns (package pronouns): people set the pronouns they show
// beside their name in their profile's ext, and everyone sees them on
// their user objects.
//
//	go run ./examples/ext-pronouns
//
// The extension is two halves. Package pronouns is its vocabulary, which
// servers and clients share: the key, the object, and its reader. This
// command is the server half, an aprond extension, and it is short, as
// aprond already keeps the ext a client sets with me on its user, merged
// (§4.13), up to a bound, and sends it to everyone in the user's objects.
// What it adds is the capability, so that clients know they may offer the
// field.
//
// aprond has no hook that sees a me request before it is applied, as
// FilterMessage sees a message, so the server cannot refuse pronouns that
// break the rule; the rule is the reader's: pronouns.Of reads text over
// pronouns.MaxText characters as none. A server on apron/server, such as
// examples/minimal, checks it in its Me handler instead.
package main

import (
	"github.com/apron-chat/apron-server-go/aproncmd"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/examples/ext-pronouns/pronouns"
)

func main() { aproncmd.Main(&Pronouns{}) }

// Pronouns is the server half of ext:pronouns.
type Pronouns struct{}

// Name is the extension's name, which names its capability: ext:pronouns.
func (*Pronouns) Name() string { return pronouns.Key }

// Init lists ext:pronouns in the server frame, without a value.
func (*Pronouns) Init(r *aprond.Registrar) error { return r.Advertise(nil) }
