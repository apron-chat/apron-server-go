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
//		"example.com/weather"
//	)
//
//	func main() { aproncmd.Main(&weather.Extension{}) }
//
// Main runs yours after the extensions stock aprond runs, ext.Defaults()
// (package aprond/ext), and cmd/aprond is aproncmd.Main() alone. [New]
// takes another Set of extensions (aprond.Set), such as the defaults with
// one left out or one of your own in its place, or ext.Minimal() for none
// of them:
//
//	aproncmd.New(ext.Defaults().Without("remote")).Main(&weather.Extension{})
//	aproncmd.New(ext.Defaults().Replace(&MyEditors{})).Main()
//	aproncmd.New(ext.Minimal()).Main(&weather.Extension{})
//
// A program that has its own flags, listeners, or lifecycle uses package
// aprond directly instead, and serves aprond.Server.Handler however it
// likes.
package aproncmd
