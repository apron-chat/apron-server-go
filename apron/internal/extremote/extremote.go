// Package extremote is what of the draft extension ext:remote (the trusted
// federation recipe, recipes/trusted_federation.md) package apron and
// package apron/remote share, as apron cannot import apron/remote, which
// imports it: the extension's key, the host of an address as remote users'
// user_ids end with it, and the reading of a remote user's text, which
// apron.Message.Mentioned does. Package apron/remote exports them, but
// Mentioned.
package extremote

import (
	"slices"
	"strings"
	"unicode"
)

// Key is the extension's ext key (§4.13), remote.Key, which a test of
// package apron keeps the same.
const Key = "remote"

// IDHost is remote.IDHost: the host of a server's address as the
// user_ids of its users end with it, "" for what is no such address.
func IDHost(address string) string {
	scheme, rest, ok := strings.Cut(address, "://")
	if !ok || !validScheme(scheme) {
		return ""
	}
	end := strings.IndexFunc(rest, func(r rune) bool { return r == '/' || r == '?' || r == '#' || r == '@' || isJSSpace(r) })
	authority := rest
	if end >= 0 {
		if c := rest[end]; c != '/' && c != '?' && c != '#' {
			return ""
		}
		authority = rest[:end]
	}
	if authority == "" {
		return ""
	}
	return LowerHost(authority)
}

// LowerHost lowercases a host, and keeps its port as written, as IDHost
// reads the host of an address and remote.NormalizeAddress normalizes one.
func LowerHost(hostport string) string {
	i := strings.LastIndexByte(hostport, ':')
	if i < 0 || strings.HasSuffix(hostport, "]") {
		return strings.ToLower(hostport)
	}
	return strings.ToLower(hostport[:i]) + hostport[i:]
}

// validScheme reports whether scheme is a URL's scheme: a letter, then
// letters, digits, +, ., and -.
func validScheme(scheme string) bool {
	for i, r := range scheme {
		letter := 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z'
		if !letter && (i == 0 || !('0' <= r && r <= '9' || r == '+' || r == '.' || r == '-')) {
			return false
		}
	}
	return scheme != ""
}

// isJSSpace reports whether r is whitespace as a JavaScript regular
// expression's \s matches it, so that IDHost reads an address as
// apron-web's idHost does.
func isJSSpace(r rune) bool {
	return unicode.IsSpace(r) && r != 0x85 || r == 0xfeff
}

// Mentioned is apron.Message.Mentioned: who the @id in a message's text
// mentions here, the user_id in mentions (§3.5.5) that it refers to, or ""
// and false for no one. server is the address of the server the text was
// written on, its author's origin (ext.remote.server), or "" for an
// author of this server, whose @id mentions id.
func Mentioned(id, server string, mentions []string) (string, bool) {
	if server != "" {
		return originMention(id, IDHost(server), mentions)
	}
	if slices.Contains(mentions, id) {
		return id, true
	}
	return "", false
}

// originMention is who the @id in a remote user's text mentions here (ext:remote,
// "Reading text"): servers never rewrite a message's text, so a remote
// user's reads as their own server, its origin, wrote it, with that
// server's IDs, while mentions holds the users it mentions by their IDs
// here. origin is the origin's host as user_ids use it (IDHost), "" for
// none. It returns "" and false when the token refers to no one mentions
// lists, so that it stays text.
//
//   - @x, without @: the origin's user x, here x@<origin>.
//   - @y@h: this server's user y where h is this server's own host, else
//     y@h, as a third server's users have the same ID on every server.
//     mentions tells which: y@h where it lists that, else y where it lists
//     that. A server maps an ID that ends with its own host to its own
//     user's, so it never lists y@h for one of its own, and a client need
//     not know its server's host.
func originMention(id, origin string, mentions []string) (string, bool) {
	at := strings.LastIndexByte(id, '@')
	if at < 0 {
		if origin == "" {
			return "", false
		}
		if there := id + "@" + origin; slices.Contains(mentions, there) {
			return there, true
		}
		return "", false
	}
	if slices.Contains(mentions, id) {
		return id, true
	}
	if local := id[:at]; slices.Contains(mentions, local) {
		return local, true
	}
	return "", false
}
