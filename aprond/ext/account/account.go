// Package account is ext:account as an aprond extension: an account lists
// its credentials, such as passkeys, names and removes them, signs out its
// other sessions, and grants, lists, and revokes the links it lets act as
// it, with the account.* methods (SERVER.md). The server implements them:
// the extension turns them on, and without it the server has no account.*
// method and no ext:account. It is one of aprond's defaults (package
// aprond/ext).
package account

import (
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/internal/builtin"
)

// Extension is ext:account.
type Extension struct{}

// Name is ext:account's name.
func (*Extension) Name() string { return "account" }

// Init registers nothing: the server's own ext:account is on while the
// extension is in Config.Extensions.
func (*Extension) Init(*aprond.Registrar) error { return nil }

// Builtin turns on the server's own ext:account.
func (*Extension) Builtin(builtin.Token) string { return "account" }
