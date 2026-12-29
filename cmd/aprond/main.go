// Command aprond is the Apron reference server: package aprond, run with
// the flags, config file, and listeners of package aproncmd, with its
// default extensions (package aprond/ext): ext:account, ext:editors,
// ext:emoji, ext:settings, and trusted federation (package
// aprond/federation), which is off until --remote.self names the server's
// address. Run aprond --help for its
// flags.
//
// To run it with extensions of your own, or without one of its own, write
// a main package that calls aproncmd.Main with ext.Defaults and them, as
// the examples directory of the module does.
package main

import (
	"github.com/apron-chat/apron-server-go/aproncmd"
	"github.com/apron-chat/apron-server-go/aprond/ext"
)

func main() { aproncmd.Main(ext.Defaults()...) }
