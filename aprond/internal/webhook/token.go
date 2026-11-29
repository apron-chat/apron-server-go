package webhook

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"strings"
	"time"
)

// TokenPrefix starts every call token, so that the server tells one from
// its other tokens, and people from a session token.
const TokenPrefix = "apron_webhook_"

// Tokens mints and reads call tokens (§4.9.4): bearer tokens that sign in
// as a webhook's account until they expire, for one registration. A token
// is the prefix, the base64url of a small JSON payload, a dot, and the
// base64url of the payload's HMAC-SHA256 under a secret the Tokens made,
// so it needs no storage. The secret lives as long as the Tokens: tokens
// minted before a restart stop working, which their short lifetime makes
// harmless.
type Tokens struct {
	secret [32]byte
}

// NewTokens returns Tokens with a new secret.
func NewTokens() *Tokens {
	t := new(Tokens)
	_, _ = rand.Read(t.secret[:])
	return t
}

// tokenPayload is what a call token carries: its account, the endpoint ID
// of the registration whose call carried it, and when it expires, in Unix
// milliseconds.
type tokenPayload struct {
	Endpoint string `json:"e"`
	User     string `json:"u"`
	Expires  int64  `json:"x"`
}

// Grant is what a valid call token allows: signing in as User, for the
// registration Endpoint, until Expires.
type Grant struct {
	User, Endpoint string
	Expires        time.Time
}

func (t *Tokens) mac(payload []byte) []byte {
	m := hmac.New(sha256.New, t.secret[:])
	m.Write(payload)
	return m.Sum(nil)
}

// Mint returns a token for the grant.
func (t *Tokens) Mint(g Grant) string {
	payload, _ := json.Marshal(tokenPayload{Endpoint: g.Endpoint, User: g.User, Expires: g.Expires.UnixMilli()})
	return TokenPrefix + base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(t.mac(payload))
}

// Parse returns the grant of a token these Tokens minted, unless it is
// expired at now: false for any other string.
func (t *Tokens) Parse(token string, now time.Time) (Grant, bool) {
	rest, ok := strings.CutPrefix(token, TokenPrefix)
	if !ok {
		return Grant{}, false
	}
	encoded, sum, ok := strings.Cut(rest, ".")
	if !ok {
		return Grant{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return Grant{}, false
	}
	mac, err := base64.RawURLEncoding.DecodeString(sum)
	if err != nil || !hmac.Equal(mac, t.mac(payload)) {
		return Grant{}, false
	}
	var p tokenPayload
	if json.Unmarshal(payload, &p) != nil || p.User == "" || p.Endpoint == "" {
		return Grant{}, false
	}
	g := Grant{User: p.User, Endpoint: p.Endpoint, Expires: time.UnixMilli(p.Expires)}
	if !now.Before(g.Expires) {
		return Grant{}, false
	}
	return g, true
}
