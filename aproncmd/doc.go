// Package aproncmd is the aprond command as a library. It wraps package
// aprond in what a program needs to run it: command line flags and a TOML config
// file, listeners with automatic TLS (Let's Encrypt), SMTP delivery of email
// sign-in codes, an optional debug listener, and a graceful shutdown on
// SIGINT and SIGTERM.
//
// It is a library so that a server of your own is a few lines. A main package
// that calls [Main] with its extensions takes every aprond flag, plus the
// extensions' own (see [Configurable]):
//
//	package main
//
//	import (
//		"github.com/apron-chat/apron-server-go/aproncmd"
//		"github.com/apron-chat/apron-server-go/aprond/ext"
//		"example.com/weather"
//	)
//
//	func main() { aproncmd.Main(append(ext.Defaults(), &weather.Extension{})...) }
//
// ext.Defaults (package aprond/ext) are the extensions stock aprond runs,
// and cmd/aprond is that program with them alone. They are a list:
// ext.DefaultsWithout(name) leaves one out, and an extension of your own
// of that name, appended, takes its place. Main runs only the extensions it is given. A program that has its own
// flags, listeners, or lifecycle uses package aprond directly instead, and
// serves aprond.Server.Handler however it likes.
package aproncmd
