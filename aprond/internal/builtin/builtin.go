// Package builtin marks the default extensions whose implementation is
// the server's own, ext:account and ext:emoji (aprond/ext/account and
// aprond/ext/emoji). Open turns the server's implementation of each on
// for an extension in Config.Extensions that is a Feature naming it, and
// leaves it off otherwise. Open decides before it builds anything, as
// the server's commands, methods, and routes take their places then.
package builtin

// Feature is an extension that turns on the server's own implementation
// of the extension that Builtin names, such as "emoji". Only a package
// that can import this one can name Token, so only aprond's own
// extensions are Features.
type Feature interface {
	Builtin(Token) string
}

// Token is the argument of Feature.Builtin.
type Token struct{}
