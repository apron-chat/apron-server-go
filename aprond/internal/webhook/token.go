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
// of the registration whose call carried it, when it expires, in Unix
// milliseconds, and the tags of the rooms its call listed, roomTagBytes
// each, one after another, in base64url.
type tokenPayload struct {
	Endpoint string `json:"e"`
	Rooms    string `json:"r,omitzero"`
	User     string `json:"u"`
	Expires  int64  `json:"x"`
}

// roomTagBytes is the size of a room's tag in a token: 48 bits of an HMAC
// only the Tokens can compute, so that a token names a room in 8
// characters however long its ID, and its holder cannot add one.
const roomTagBytes = 6

// MaxRooms bounds the rooms one token names; Mint leaves out those past it.
const MaxRooms = 256

// Grant is what a valid call token allows: signing in as User, for the
// registration Endpoint, until Expires, and acting in Rooms, the rooms the
// call listed (§4.9.4), beside the account's own. A Grant that Parse
// returns has the rooms' tags only, which NamesRoom checks.
type Grant struct {
	User, Endpoint string
	Expires        time.Time
	Rooms          []string
	tags           []byte
}

func (t *Tokens) mac(payload []byte) []byte {
	m := hmac.New(sha256.New, t.secret[:])
	m.Write(payload)
	return m.Sum(nil)
}

// roomTag is a room's tag: the first roomTagBytes of the HMAC of "room:"
// and its ID, which no payload, a JSON object, starts with.
func (t *Tokens) roomTag(roomID string) []byte {
	return t.mac([]byte("room:" + roomID))[:roomTagBytes]
}

// NamesRoom reports whether a grant Parse returned names the room.
func (t *Tokens) NamesRoom(g Grant, roomID string) bool {
	tag := t.roomTag(roomID)
	for i := 0; i+roomTagBytes <= len(g.tags); i += roomTagBytes {
		if hmac.Equal(g.tags[i:i+roomTagBytes], tag) {
			return true
		}
	}
	return false
}

// Mint returns a token for the grant, naming its first MaxRooms rooms.
func (t *Tokens) Mint(g Grant) string {
	var tags []byte
	seen := make(map[string]bool)
	for _, id := range g.Rooms {
		if !seen[id] && len(seen) < MaxRooms {
			seen[id] = true
			tags = append(tags, t.roomTag(id)...)
		}
	}
	payload, _ := json.Marshal(tokenPayload{Endpoint: g.Endpoint, User: g.User, Expires: g.Expires.UnixMilli(), Rooms: base64.RawURLEncoding.EncodeToString(tags)})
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
	tags, err := base64.RawURLEncoding.DecodeString(p.Rooms)
	if err != nil || len(tags)%roomTagBytes != 0 {
		return Grant{}, false
	}
	g := Grant{User: p.User, Endpoint: p.Endpoint, Expires: time.UnixMilli(p.Expires), tags: tags}
	if !now.Before(g.Expires) {
		return Grant{}, false
	}
	return g, true
}
