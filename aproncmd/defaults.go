package aproncmd

import (
	"slices"

	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/federation"
)

// Defaults are the extensions stock aprond runs, today trusted federation
// (federation.New), with overrides applied: an override replaces the
// default of the same name, and the others follow the defaults, in order.
// aprond.Without(name) leaves a default out, and also turns off one the
// server implements itself (aprond.Extension's Name lists them):
//
//	aproncmd.Main(aproncmd.Defaults()...)                         // stock aprond
//	aproncmd.Main(aproncmd.Defaults(&weather.Extension{})...)     // and weather
//	aproncmd.Main(aproncmd.Defaults(aprond.Without("remote"))...) // no federation
//	aproncmd.Main(aproncmd.Defaults(&myemoji.Extension{})...)     // emoji of your own
//
// Main with no Defaults runs only the extensions it is given.
func Defaults(overrides ...aprond.Extension) []aprond.Extension {
	extensions := []aprond.Extension{federation.New()}
	for _, override := range overrides {
		i := slices.IndexFunc(extensions, func(e aprond.Extension) bool { return e.Name() == override.Name() })
		switch {
		case i < 0:
			extensions = append(extensions, override)
		case override == aprond.Without(override.Name()):
			extensions = slices.Delete(extensions, i, i+1)
		default:
			extensions[i] = override
		}
	}
	return extensions
}
