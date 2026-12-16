package server

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/apron-chat/apron-server-go/apron"
)

// address is the WebSocket address (§1) a request came to, as the client
// would write it: wss over TLS, ws without, the request's Host, and its
// path as the client sent it, before a handler that strips a prefix, such
// as http.StripPrefix.
func address(r *http.Request) string {
	scheme := "ws"
	if r.TLS != nil {
		scheme = "wss"
	}
	path := r.URL.Path
	if target, err := url.ParseRequestURI(r.RequestURI); err == nil && target.Path != "" {
		path = target.Path
	}
	return (&url.URL{Scheme: scheme, Host: r.Host, Path: path}).String()
}

// BrowserLink returns a Config.Browser that sends a browser that opens the
// server's address to page, such as apron.LinkPage, with that address as
// the link's server, where it chooses an Apron app to open the server in.
// The address is the one the request came to: wss over TLS, ws without,
// its Host, and its path. Behind a reverse proxy that ends TLS or rewrites
// the path, a Browser that names the public address itself is needed.
func BrowserLink(page string) func(r *http.Request) string {
	return func(r *http.Request) string {
		return apron.Link{Server: address(r)}.URL(page)
	}
}

// isHandshake tells whether r asks for a WebSocket: its Connection header
// has the token upgrade, and its Upgrade header websocket (RFC 6455
// §4.2.1).
func isHandshake(r *http.Request) bool {
	return hasToken(r.Header, "Connection", "upgrade") && hasToken(r.Header, "Upgrade", "websocket")
}

func hasToken(h http.Header, key, token string) bool {
	for _, value := range h.Values(key) {
		for part := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}
