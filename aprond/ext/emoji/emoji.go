// Package emoji is ext:emoji (apron's extensions/ext_emoji.md, package
// apron/ext/emoji) as an aprond extension: custom emoji that people add
// with /emoji add and write as :name: in reactions and text, whose catalog
// the server frame names. The server implements them, with their uploads,
// limits (aprond.Config.MaxEmojiBytes and MaxEmojiStorageBytes), and
// store: the extension turns them on. Without it the server offers no
// ext:emoji, catalog, or /emoji, a reaction may be any :name:, and the
// custom emoji it keeps stay in its store, to come back with it. It is
// one of aprond's defaults (package aprond/ext).
package emoji

import (
	emojiext "github.com/apron-chat/apron-server-go/apron/ext/emoji"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/internal/builtin"
)

// Extension is ext:emoji.
type Extension struct{}

// Name is ext:emoji's key.
func (*Extension) Name() string { return emojiext.Key }

// Init registers nothing: the server's own ext:emoji is on while the
// extension is in Config.Extensions.
func (*Extension) Init(*aprond.Registrar) error { return nil }

// Builtin turns on the server's own ext:emoji.
func (*Extension) Builtin(builtin.Token) string { return emojiext.Key }
