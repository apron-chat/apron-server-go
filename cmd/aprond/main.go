// Command aprond is the Apron reference server: package aprond, run with
// the flags, config file, and listeners of package aproncmd, with its
// default extensions (package aprond/ext): ext:editors, ext:settings, and
// trusted federation (package aprond/federation), which is off until
// --remote.self names the server's address. ext:account and ext:emoji are
// the server's own. Run aprond --help for its flags.
//
// To run it with extensions of your own, write a main package that calls
// aproncmd.Main with them, as the examples directory of the module does,
// and aproncmd.New to leave out one of its own, or put another in its
// place.
package main

import "github.com/apron-chat/apron-server-go/aproncmd"

func main() { aproncmd.Main() }
