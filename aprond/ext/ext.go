// Package ext has aprond's default extensions, those stock aprond runs,
// each an ordinary aprond.Extension in a package of its own beside this
// one, as aprond/ext/editors is ext:editors' server half and
// apron/ext/editors its vocabulary. A server runs a Set of extensions
// (aprond.Set): start from Defaults or Minimal, and change it.
//
//	aproncmd.Main()                                           // stock aprond
//	aproncmd.Main(&weather.Extension{})                       // and weather
//	aproncmd.New(ext.Defaults().Without("remote")).Main()     // no federation
//	aproncmd.New(ext.Defaults().Replace(&MyEditors{})).Main() // editors of your own
//	aproncmd.New(ext.Minimal()).Main(&weather.Extension{})    // weather, and no default
package ext

import (
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/ext/editors"
	"github.com/apron-chat/apron-server-go/aprond/ext/settings"
	"github.com/apron-chat/apron-server-go/aprond/federation"
)

// Defaults returns the Set of extensions stock aprond runs, new values
// each call: ext:editors (package aprond/ext/editors), ext:settings
// (aprond/ext/settings), and trusted federation, named remote
// (aprond/federation), which is off until its settings name the server's
// address.
func Defaults() aprond.Set {
	return aprond.NewSet(&editors.Extension{}, &settings.Extension{}, federation.New())
}

// Minimal returns a Set with no optional extensions, for a server that
// runs only the core protocol. Use it to choose every extension yourself:
//
//	ext.Minimal().Add(&MyEditors{})
//
// Some extensions, account and emoji, are fused with the core
// implementation of this library and cannot be removed, so every server
// has them, Minimal too.
//
// The zero Set is not valid, and Open returns an error for it, so a
// server without the defaults has always asked for that.
func Minimal() aprond.Set { return aprond.NewSet() }
