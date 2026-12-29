package remote

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"strings"
)

// Tokens are the mirrors an owner links (server.Config.Links), by the
// token each signs in with, which ranging over it lists, as for printing
// each mirror's invite (apron.Link).
type Tokens map[string]string

// NewTokens returns the links of values, each a mirror's exact address,
// path included, and an optional fragment, such as wss://apron.example/ws#2.
// A token is derived from secret and the whole value, so that it is the
// same across restarts, and changing the value, such as adding #2, revokes
// the token; the fragment is not part of the mirror's address.
func NewTokens(secret []byte, values ...string) (Tokens, error) {
	links := Tokens{}
	for _, value := range values {
		address, _, _ := strings.Cut(value, "#")
		mirror, err := NormalizeAddress(address)
		if err != nil {
			return nil, err
		}
		mac := hmac.New(sha256.New, secret)
		mac.Write([]byte("apron-link " + value))
		links[base64.RawURLEncoding.EncodeToString(mac.Sum(nil))] = mirror
	}
	return links, nil
}

// Mirror is server.Config.Links: the mirror whose link token is.
func (l Tokens) Mirror(_ context.Context, token string) (mirror string, ok bool) {
	mirror, ok = l[token]
	return mirror, ok
}
