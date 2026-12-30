package remote

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

// NormalizeAddress normalizes a remote server's address as ext:remote
// does: it lowercases the scheme and the host, and keeps the port and the
// path as written, so that every server compares addresses, and derives
// remote users' IDs (UserID), alike. It drops no default port, as §1's
// normalization does: an address with one, such as :443 for wss, is
// another address, so operators write addresses without one. An address
// is absolute, with a host, and without user information, a query, a
// fragment, or whitespace.
func NormalizeAddress(address string) (string, error) {
	if address == "" || strings.ContainsFunc(address, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return "", fmt.Errorf("apron: %q is no address: it is empty, or has whitespace or control characters", address)
	}
	u, err := url.Parse(address)
	switch {
	case err != nil:
		return "", fmt.Errorf("apron: %q is no address: %w", address, err)
	case u.Scheme == "" || u.Host == "" || u.Opaque != "":
		return "", fmt.Errorf("apron: %q is no address: it needs a scheme and a host, such as wss://chat.example/ws", address)
	case u.User != nil || strings.Contains(u.Host, "@"):
		return "", fmt.Errorf("apron: %q is no address: it has user information (@)", address)
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(address, "?#"):
		return "", fmt.Errorf("apron: %q is no address: it has a query or a fragment", address)
	}
	scheme, rest, ok := strings.Cut(address, "://")
	host, path, hasPath := strings.Cut(rest, "/")
	if !ok || host != u.Host {
		// url.Parse took what is no scheme://host[/path], such as a
		// scheme without //.
		return "", fmt.Errorf("apron: %q is no address: it needs scheme://host", address)
	}
	if !validPort(u) {
		return "", fmt.Errorf("apron: %q is no address: its port is not 1 to 65535", address)
	}
	normalized := strings.ToLower(scheme) + "://" + lowerHost(host)
	if hasPath {
		normalized += "/" + path
	}
	return normalized, nil
}

// validPort reports whether a URL's host has no port, or one of 1 to
// 65535: url.Parse takes any digits, and a host such as b.example:8443:1,
// whose port it reads as 1.
func validPort(u *url.URL) bool {
	if !strings.HasPrefix(u.Host, "[") && strings.Contains(u.Hostname(), ":") {
		return false
	}
	if !strings.Contains(strings.TrimPrefix(u.Host, "["+u.Hostname()+"]"), ":") {
		return true
	}
	port, err := strconv.Atoi(u.Port())
	return err == nil && 1 <= port && port <= 65535
}

// DisplayHost is the host of address as clients show it beside a remote
// user's name (ext:remote): lowercase, with its port unless the port is the
// scheme's default, so that two servers on one host stay apart, such as
// b.example:8443 for wss://b.example:8443/ws, and irc.libera.chat for
// ircs://irc.libera.chat:6697. It is "" for what is no address.
func DisplayHost(address string) string {
	normalized, err := NormalizeAddress(address)
	if err != nil {
		return ""
	}
	u, err := url.Parse(normalized)
	if err != nil {
		return ""
	}
	if port := u.Port(); port != "" && port == defaultPorts[u.Scheme] {
		return strings.ToLower(u.Hostname())
	}
	return strings.ToLower(u.Host)
}

// defaultPorts are the default ports of the schemes that links' addresses
// use.
var defaultPorts = map[string]string{
	"ws": "80", "http": "80", "wss": "443", "https": "443",
	"irc": "6667", "ircs": "6697",
}

// IDHost is the host of a server's address as the user_ids of its users
// end with it ("Addresses"): the host, lowercased, and the port as
// written, even the scheme's own, such as b.example:8443 for
// wss://b.example:8443/ws. It is not the host a client shows (DisplayHost),
// which leaves a default port out. It is "" for what is no such address:
// without scheme:// and a host, or with user information.
//
// Mentioned reads a remote user's text with it ("Reading text").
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
	return lowerHost(authority)
}

// lowerHost lowercases a host, and keeps its port as written, as IDHost
// reads the host of an address and NormalizeAddress normalizes one.
func lowerHost(hostport string) string {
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
