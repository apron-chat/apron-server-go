// Package push keeps users' push registrations (PROTOCOL.md §4.9): each
// endpoint's kind, url, keys or webhook settings, push_id, and wake
// scopes, the sign-in that registered it, and when it was last
// registered, which a webpush registration expires a while after. A Table
// finds the registrations by user, tracks the ones changed, and keeps
// them in the store; a Day counts the pushes a user's endpoints accepted
// on one UTC day.
//
// Delivery itself is webpush's and the server's, and who is woken, and the
// unread counts, the server's. A Table is not safe for concurrent use: the
// server calls it holding its lock.
package push

import (
	"cmp"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond/internal/webpush"
	"github.com/apron-chat/apron-server-go/store"
)

const (
	// EntryKind is the kind of the store entries that hold registrations,
	// named by Key, or by the url alone before registrations belonged to
	// their user.
	EntryKind = "push"
	// MaxPerUser bounds one user's registrations, of every kind.
	MaxPerUser = 10
	// Expiry is how long a webpush registration lasts unless registered
	// again; clients register on each connection. A webhook needs no
	// renewal (§4.9.4).
	Expiry = 30 * 24 * time.Hour
)

// The push kinds (§4.9.3, §4.9.4).
const (
	WebPush = "webpush"
	Webhook = "webhook"
)

// Kinds lists the push kinds this server implements, in the order
// server.push offers them; Retired those it no longer does, whose stored
// registrations Restore deletes. A stored registration of any other kind,
// such as one a newer server stored, is no business of this server's
// (Known).
var (
	Kinds   = []string{WebPush, Webhook}
	Retired = []string{"relay"}
)

// Known reports whether kind is one this server implements or retired.
func Known(kind string) bool {
	return slices.Contains(Kinds, kind) || slices.Contains(Retired, kind)
}

// The formats of a webhook's calls (§4.9.4).
const (
	FormatFull  = "full"
	FormatKnock = "knock"
)

// Wake is a set of wake scopes (§4.9.2).
type Wake uint8

const (
	Mentions Wake = 1 << iota
	Replies
	Private
	Joined
	Records
	// Urgent are the scopes that push with Urgency high; joined is normal
	// (§4.9.3).
	Urgent = Mentions | Replies | Private
	// Messages are the scopes that select new messages.
	Messages = Mentions | Replies | Private | Joined
)

// wakeNames lists the scopes this server implements, in the order
// server.push advertises them.
var wakeNames = []struct {
	name  string
	scope Wake
}{{"mentions", Mentions}, {"replies", Replies}, {"private", Private}, {"joined", Joined}, {"records", Records}}

// Supported is the set of scopes this server supports for a kind (§4.9.2),
// none for a kind it does not offer.
func Supported(kind string) Wake {
	switch kind {
	case WebPush:
		return Messages
	case Webhook:
		return Messages | Records
	}
	return 0
}

// Default is the scopes of a registration of a kind without wake
// (§4.9.2): mentions and replies, and private for a webhook.
func Default(kind string) Wake {
	if kind == Webhook {
		return Mentions | Replies | Private
	}
	return Mentions | Replies
}

// Names lists the scopes in a set, in advertised order.
func (w Wake) Names() []string {
	names := []string{}
	for _, scope := range wakeNames {
		if w&scope.scope != 0 {
			names = append(names, scope.name)
		}
	}
	return names
}

// ParseWake reads a wake list, ignoring scopes this server does not
// implement (§4.9.2).
func ParseWake(names []string) Wake {
	var wake Wake
	for _, name := range names {
		for _, scope := range wakeNames {
			if scope.name == name {
				wake |= scope.scope
			}
		}
	}
	return wake
}

// Registration is one push endpoint of a user (§4.9.1), identified by the
// user and its url.
type Registration struct {
	// User is the user_id of the user it pushes to.
	User string
	Kind string
	URL  string
	// PushID is a webpush registration's push_id.
	PushID string
	// Device is the key of the /invite-device token the registering
	// connection signed in with, zero for none, so replacing that token
	// removes only the registrations it made.
	Device [32]byte
	// Session is the key of the session token the registering connection
	// signed in or resumed with, zero for none, so ending that session
	// removes the registrations it made.
	Session [32]byte
	// Service is the key of the service token the registering connection
	// signed in with, zero for none, so revoking that token removes the
	// webhook it made, and a rotation hands it to the replacement.
	Service [32]byte
	// Keys, for webpush, encrypt the payload.
	Keys *webpush.Keys
	Wake Wake
	// Renewed is when the client last registered it; a webpush
	// registration expires Expiry later.
	Renewed time.Time

	// A webhook's settings and state (§4.9.4): its format, its endpoint
	// ID, the address of the server it was registered on (§1), whether
	// its url passed a verification, whether its calls are paused,
	// whether it is failing, and the last failure.
	Format     string
	EndpointID string
	Server     string
	Verified   bool
	Paused     bool
	Failing    bool
	Error      string
}

// New returns a registration as p has it.
func New(p Registration) *Registration {
	return &p
}

// Key identifies a registration: its user and url, which holds no space.
func Key(userID, url string) string { return userID + " " + url }

// Live reports whether the registration has not expired at now: a
// webhook never expires.
func (p *Registration) Live(now time.Time) bool {
	return p.Kind == Webhook || now.Before(p.Renewed.Add(Expiry))
}

// State is a webhook's state (§4.9.4): "paused" while its calls are
// paused, "verifying" until its url passes a verification, "failing" once
// the server gave up on a verification or a call, and "on" otherwise.
func (p *Registration) State() string {
	switch {
	case p.Paused:
		return "paused"
	case p.Failing:
		return "failing"
	case !p.Verified:
		return "verifying"
	}
	return "on"
}

// Target is where the deliverer sends a webpush registration's pushes.
func (p *Registration) Target() webpush.Target {
	return webpush.Target{UserID: p.User, URL: p.URL, Keys: p.Keys}
}

// Day counts the pushes a user's endpoints accepted on one UTC day.
type Day struct {
	day   string
	count int
}

// Count is how many pushes were accepted on now's UTC day.
func (d *Day) Count(now time.Time) int {
	if day := now.UTC().Format(time.DateOnly); day != d.day {
		d.day, d.count = day, 0
	}
	return d.count
}

// Accepted counts a push accepted at now.
func (d *Day) Accepted(now time.Time) {
	d.Count(now)
	d.count++
}

// Table is the registrations, by user and url, and the webhooks by
// endpoint ID.
type Table struct {
	byKey      map[string]*Registration
	byUser     map[string]map[string]*Registration
	byEndpoint map[string]*Registration
	// dirty are the keys added, changed, or removed since Entries last
	// took them.
	dirty map[string]struct{}
	// logger logs what cannot be stored.
	logger *slog.Logger
}

// NewTable returns an empty table.
func NewTable(logger *slog.Logger) *Table {
	if logger == nil {
		logger = slog.Default()
	}
	return &Table{
		logger: logger,
		byKey:  make(map[string]*Registration), byUser: make(map[string]map[string]*Registration),
		byEndpoint: make(map[string]*Registration), dirty: make(map[string]struct{}),
	}
}

// Len counts the registrations.
func (t *Table) Len() int { return len(t.byKey) }

// Get returns userID's registration of url, or nil.
func (t *Table) Get(userID, url string) *Registration { return t.byUser[userID][url] }

// Endpoint returns the webhook with the endpoint ID, or nil.
func (t *Table) Endpoint(id string) *Registration { return t.byEndpoint[id] }

// Webhooks yields every webhook, in no order.
func (t *Table) Webhooks() iter.Seq[*Registration] { return maps.Values(t.byEndpoint) }

// Users counts the users with registrations.
func (t *Table) Users() int { return len(t.byUser) }

// UserIDs yields the user_id of each user with registrations, in no order.
func (t *Table) UserIDs() iter.Seq[string] { return maps.Keys(t.byUser) }

// Count counts userID's registrations.
func (t *Table) Count(userID string) int { return len(t.byUser[userID]) }

// Of lists userID's registrations by url, so deliveries go out in a stable
// order.
func (t *Table) Of(userID string) []*Registration {
	registrations := t.byUser[userID]
	return slices.SortedFunc(maps.Values(registrations), func(a, b *Registration) int {
		return cmp.Compare(a.URL, b.URL)
	})
}

// Oldest returns userID's registration least recently registered, or nil.
func (t *Table) Oldest(userID string) *Registration {
	var oldest *Registration
	for _, p := range t.byUser[userID] {
		if oldest == nil || p.Renewed.Before(oldest.Renewed) {
			oldest = p
		}
	}
	return oldest
}

// Expired lists the registrations expired at now.
func (t *Table) Expired(now time.Time) []*Registration {
	var expired []*Registration
	for _, key := range slices.Sorted(maps.Keys(t.byKey)) {
		if p := t.byKey[key]; !p.Live(now) {
			expired = append(expired, p)
		}
	}
	return expired
}

// Add keeps p, replacing its user's registration of the same url, of any
// kind (§4.9.1).
func (t *Table) Add(p *Registration) {
	key := Key(p.User, p.URL)
	if old := t.byKey[key]; old != nil && old.EndpointID != "" && t.byEndpoint[old.EndpointID] == old {
		delete(t.byEndpoint, old.EndpointID)
	}
	t.byKey[key] = p
	if t.byUser[p.User] == nil {
		t.byUser[p.User] = make(map[string]*Registration)
	}
	t.byUser[p.User][p.URL] = p
	if p.Kind == Webhook && p.EndpointID != "" {
		t.byEndpoint[p.EndpointID] = p
	}
	t.dirty[key] = struct{}{}
}

// Changed marks p, which the table keeps, as changed, so that Entries
// stores it again.
func (t *Table) Changed(p *Registration) {
	if key := Key(p.User, p.URL); t.byKey[key] == p {
		t.dirty[key] = struct{}{}
	}
}

// Remove forgets p, if it is still the one kept, and reports whether it
// was.
func (t *Table) Remove(p *Registration) bool {
	key := Key(p.User, p.URL)
	if t.byKey[key] != p {
		return false
	}
	delete(t.byKey, key)
	delete(t.byUser[p.User], p.URL)
	if len(t.byUser[p.User]) == 0 {
		delete(t.byUser, p.User)
	}
	if p.EndpointID != "" && t.byEndpoint[p.EndpointID] == p {
		delete(t.byEndpoint, p.EndpointID)
	}
	t.dirty[key] = struct{}{}
	return true
}

// stored is a registration as the store keeps it.
type stored struct {
	User   string `json:"user"`
	Kind   string `json:"kind"`
	URL    string `json:"url,omitzero"`
	PushID string `json:"push_id,omitzero"`
	// Device is the hex SHA-256 of the /invite-device token the registering
	// connection signed in with.
	Device string `json:"device,omitzero"`
	// Session is the hex SHA-256 of the session token it signed in with,
	// and Service that of the service token.
	Session string `json:"session,omitzero"`
	Service string `json:"service,omitzero"`
	// P256DH and Auth are the subscription's keys, in base64url.
	P256DH string `json:"p256dh,omitzero"`
	Auth   string `json:"auth,omitzero"`
	// Wake lists the registration's scopes.
	Wake    []string  `json:"wake"`
	Renewed time.Time `json:"renewed,omitzero"`
	// A webhook's settings and state.
	Format     string `json:"format,omitzero"`
	EndpointID string `json:"endpoint_id,omitzero"`
	Server     string `json:"server,omitzero"`
	Verified   bool   `json:"verified,omitzero"`
	Paused     bool   `json:"paused,omitzero"`
	Failing    bool   `json:"failing,omitzero"`
	Error      string `json:"error,omitzero"`
}

func hexKey(key [32]byte) string {
	if key == [32]byte{} {
		return ""
	}
	return hex.EncodeToString(key[:])
}

func parseHexKey(text string) [32]byte {
	if key, err := hex.DecodeString(text); err == nil && len(key) == 32 {
		return [32]byte(key)
	}
	return [32]byte{}
}

// Entries returns the store entries of the registrations added, changed,
// or removed since it was last called.
func (t *Table) Entries() []store.Entry {
	if len(t.dirty) == 0 {
		return nil
	}
	entries := make([]store.Entry, 0, len(t.dirty))
	for key := range t.dirty {
		entry := store.Entry{Kind: EntryKind, ID: key}
		if p := t.byKey[key]; p != nil {
			s := stored{
				User: p.User, Kind: p.Kind, URL: p.URL, PushID: p.PushID,
				Device: hexKey(p.Device), Session: hexKey(p.Session), Service: hexKey(p.Service),
				Wake: p.Wake.Names(), Renewed: p.Renewed,
				Format: p.Format, EndpointID: p.EndpointID, Server: p.Server,
				Verified: p.Verified, Paused: p.Paused, Failing: p.Failing, Error: p.Error,
			}
			if p.Keys != nil {
				s.P256DH, s.Auth = webpush.EncodeBase64URL(p.Keys.P256DH), webpush.EncodeBase64URL(p.Keys.Auth)
			}
			value, err := apron.Marshal(s)
			if err != nil {
				t.logger.Error("cannot encode state for the store", "kind", EntryKind, "id", key, "error", err)
				continue
			}
			entry.Value = value
		}
		entries = append(entries, entry)
	}
	clear(t.dirty)
	return entries
}

// Snapshot returns the store entries of every registration, as Entries does
// those that changed.
func (t *Table) Snapshot() []store.Entry {
	for key := range t.byKey {
		t.dirty[key] = struct{}{}
	}
	return t.Entries()
}

// Restore takes the stored registrations that keep accepts, such as those
// of a user that returns and has not expired, and deletes the others from
// the store: those keep refuses, and those this version no longer takes,
// such as the retired kind relay, and registrations whose scopes this
// server supports none of for their kind (§4.9.2), such as one that woke
// only for the retired badge. A registration stored by its url alone is
// kept by Key, and the entry of its url stays.
func (t *Table) Restore(entries map[string]jsontext.Value, keep func(*Registration) bool) error {
	for id, raw := range entries {
		var s stored
		if err := json.Unmarshal(raw, &s); err != nil {
			return fmt.Errorf("stored %s %q: %w", EntryKind, id, err)
		}
		p := New(Registration{
			User: s.User, Kind: s.Kind, URL: s.URL, PushID: s.PushID,
			Device: parseHexKey(s.Device), Session: parseHexKey(s.Session), Service: parseHexKey(s.Service),
			Wake: ParseWake(s.Wake) & Supported(s.Kind), Renewed: s.Renewed,
			Format: s.Format, EndpointID: s.EndpointID, Server: s.Server,
			Verified: s.Verified, Paused: s.Paused, Failing: s.Failing, Error: s.Error,
		})
		if s.P256DH != "" {
			keys, err := webpush.ParseKeys(s.P256DH, s.Auth)
			if err != nil {
				return fmt.Errorf("stored %s %q: %w", EntryKind, id, err)
			}
			p.Keys = &keys
		}
		usable := p.Wake != 0 && (p.Kind == WebPush && p.Keys != nil || p.Kind == Webhook && p.EndpointID != "" && t.byEndpoint[p.EndpointID] == nil)
		if usable && keep(p) {
			t.Add(p)
		} else {
			t.dirty[id] = struct{}{}
		}
	}
	return nil
}
