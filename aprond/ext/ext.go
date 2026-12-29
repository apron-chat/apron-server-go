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
package ext

import (
	"slices"

	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/ext/account"
	"github.com/apron-chat/apron-server-go/aprond/ext/editors"
	"github.com/apron-chat/apron-server-go/aprond/ext/emoji"
	"github.com/apron-chat/apron-server-go/aprond/ext/settings"
	"github.com/apron-chat/apron-server-go/aprond/federation"
)

// Defaults are aprond's default extensions, new values each call:
// ext:account (package aprond/ext/account), ext:editors
// (aprond/ext/editors), ext:emoji (aprond/ext/emoji), ext:settings
// (aprond/ext/settings), and trusted federation, named remote
// (aprond/federation), which is off until its settings name the server's
// address.
func Defaults() []aprond.Extension {
	return []aprond.Extension{&account.Extension{}, &editors.Extension{}, &emoji.Extension{}, &settings.Extension{}, federation.New()}
}

// DefaultsWithout is Defaults without the extensions named names.
func DefaultsWithout(names ...string) []aprond.Extension {
	return slices.DeleteFunc(Defaults(), func(e aprond.Extension) bool { return slices.Contains(names, e.Name()) })
}
