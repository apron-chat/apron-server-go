// Package ext lists aprond's default extensions, those stock aprond runs,
// each an ordinary aprond.Extension in a package of its own beside this
// one, as aprond/ext/editors is ext:editors' server half and
// apron/ext/editors its vocabulary. Turning one off or putting one of
// your own in its place is editing the list:
//
//	aproncmd.Main(ext.Defaults()...)                                   // stock aprond
//	aproncmd.Main(append(ext.Defaults(), &weather.Extension{})...)     // and weather
//	aproncmd.Main(ext.DefaultsWithout("remote")...)                    // no federation
//	aproncmd.Main(append(ext.DefaultsWithout("emoji"), &MyEmoji{})...) // emoji of your own
//	aproncmd.Main(&weather.Extension{})                                // weather, and no default
//
// The server itself still implements ext:account and ext:emoji, which an
// extension of the same name replaces (aprond.Extension's Name), and
// DefaultsWithout turns off (aprond.Without).
package ext

import (
	"slices"

	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/ext/editors"
	"github.com/apron-chat/apron-server-go/aprond/ext/settings"
	"github.com/apron-chat/apron-server-go/aprond/federation"
)

// Defaults are aprond's default extensions, new values each call: ext:editors
// (package aprond/ext/editors), ext:settings (aprond/ext/settings), and
// trusted federation, named remote (aprond/federation), which is off until
// its settings name the server's address.
func Defaults() []aprond.Extension {
	return []aprond.Extension{&editors.Extension{}, &settings.Extension{}, federation.New()}
}

// builtins are the extensions the server still implements itself, which
// DefaultsWithout turns off.
var builtins = []string{"account", "emoji"}

// DefaultsWithout is Defaults without the extensions named names; a name of
// one the server implements itself, account or emoji, turns it off.
func DefaultsWithout(names ...string) []aprond.Extension {
	extensions := slices.DeleteFunc(Defaults(), func(e aprond.Extension) bool { return slices.Contains(names, e.Name()) })
	for _, name := range names {
		if slices.Contains(builtins, name) {
			extensions = append(extensions, aprond.Without(name))
		}
	}
	return extensions
}
