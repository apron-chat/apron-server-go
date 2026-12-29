// Command aprond is the Apron reference server: package apron, run with the
// flags, config file, and listeners of package aproncmd, with its default
// extensions (aproncmd.Defaults): trusted federation (package
// aprond/federation), which is off until
// --remote.self names the server's address. Run aprond --help for its
// flags.
//
// To run it with extensions of your own, or without one of its own, write
// a main package that calls aproncmd.Main with aproncmd.Defaults and them,
// as the examples directory of the module does.
package main

import (
	"github.com/apron-chat/apron-server-go/aproncmd"
)

func main() { aproncmd.Main(aproncmd.Defaults()...) }
