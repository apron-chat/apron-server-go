// Package push keeps users' push registrations (PROTOCOL.md §4.9): each
// endpoint's kind, url, keys or webhook settings, push_id, and triggers,
// how its deliveries go (state and reason), the sign-in that registered
// it, and when it was last registered, which a webpush registration expires a while after. A Table
// finds the registrations by user, tracks the ones changed, and keeps
// them in the store; a Day counts the pushes a user's endpoints accepted
// on one UTC day.
//
// Delivery itself is webpush's and the server's, and which messages match
// whose triggers, and the unread counts, the server's. A Table is not safe for concurrent use: the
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
// server.push offers them. A stored registration of any other kind, such
// as one a newer server stored, is no business of this server's (Known).
var Kinds = []string{WebPush, Webhook}

// Known reports whether kind is one this server implements.
func Known(kind string) bool {
	return slices.Contains(Kinds, kind)
}

// The modes of a webhook's calls (§4.9.4).
const (
	ModeFull = "full"
	ModeThin = "thin"
)

// The states of a registration (§4.9.1), and of a webhook (§4.9.4).
const (
	StateOn        = "on"
	StateFailing   = "failing"
	StatePaused    = "paused"
	StateVerifying = "verifying"
)

// Triggers is a set of triggers (§4.9.2).
type Triggers uint8

const (
	Mentions Triggers = 1 << iota
	Replies
	Private
	Joined
	Records
	// Unread selects each change to the user's unread count (§4.9.2),
	// which webpush pushes without a message (§4.9.3).
	Unread
	// Reactions selects other users' new reaction sets (§4.7) in the rooms
	// the user joined (§4.9.2), and with Filters.AllPublicRooms in public
	// rooms too (ext:push_filters).
	Reactions
	// Urgent are the triggers that push with Urgency high; joined is
	// normal (§4.9.3).
	Urgent = Mentions | Replies | Private
	// Messages are the triggers that select new messages.
	Messages = Mentions | Replies | Private | Joined
)

// triggerNames lists the triggers this server implements, in the order
// server.push advertises them.
var triggerNames = []struct {
	name    string
	trigger Triggers
}{{"mentions", Mentions}, {"replies", Replies}, {"private", Private}, {"joined", Joined}, {"reactions", Reactions}, {"records", Records}, {"unread", Unread}}

// Supported is the set of triggers this server supports for a kind
// (§4.9.2), none for a kind it does not offer: reactions only for a
// webhook, as a webpush payload has no reaction (§4.9.3).
func Supported(kind string) Triggers {
	switch kind {
	case WebPush:
		return Messages | Unread
	case Webhook:
		return Messages | Reactions | Records
	}
	return 0
}

// Default is the triggers of a registration of a kind without triggers
// (§4.9.2): mentions and replies, and private for a webhook.
func Default(kind string) Triggers {
	if kind == Webhook {
		return Mentions | Replies | Private
	}
	return Mentions | Replies
}

// Names lists the triggers in a set, in advertised order.
func (t Triggers) Names() []string {
	names := []string{}
	for _, trigger := range triggerNames {
		if t&trigger.trigger != 0 {
			names = append(names, trigger.name)
		}
	}
	return names
}

// ParseTriggers reads a list of triggers, ignoring those this server does
// not implement (§4.9.2).
func ParseTriggers(names []string) Triggers {
	var triggers Triggers
	for _, name := range names {
		for _, trigger := range triggerNames {
			if trigger.name == name {
				triggers |= trigger.trigger
			}
		}
	}
	return triggers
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
	Keys     *webpush.Keys
	Triggers Triggers
	// Filters are the filters of its triggers (ext:push_filters), which
	// registering again replaces.
	Filters Filters
	// Renewed is when the client last registered it; a webpush
	// registration expires Expiry later.
	Renewed time.Time

	// How its deliveries go (§4.9.1): Failing once the server gave up on
	// a delivery, or a webhook's verification, until one succeeds; and
	// Reason, why the latest failed, "verification: " or "delivery: " and
	// why.
	Failing bool
	Reason  string

	// Unread is the unread count last pushed to a webpush registration,
	// and UnreadSent whether one was, so that a change the server looks
	// at pushes again only a count the registration does not have
	// (§4.9.2). Neither is stored.
	Unread     int
	UnreadSent bool

	// A webhook's settings and state (§4.9.4): its mode, its endpoint ID,
	// the address of the server it was registered on (§1), whether its url
	// passed a verification, whether its owner paused its calls, and
	// whether the server stopped them, as they failed for long enough.
	Mode       string
	EndpointID string
	Server     string
	Verified   bool
	Paused     bool
	Stopped    bool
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

// State is the registration's state (§4.9.1, §4.9.4): "paused" while its
// owner pauses a webhook's calls, or the server stopped them; "failing"
// once the server gave up on a delivery or a verification, until one
// succeeds; "verifying" until a webhook's url passes a verification; and
// "on" otherwise.
func (p *Registration) State() string {
	switch {
	case p.Paused, p.Stopped:
		return StatePaused
	case p.Failing:
		return StateFailing
	case p.Kind == Webhook && !p.Verified:
		return StateVerifying
	}
	return StateOn
}

// StateReason is the registration's state, and its reason, which comes
// only while something is wrong (§4.9.1): while it is verifying or
// failing, or paused because the server stopped its failing calls, and
// not while it is on, or paused by its owner.
func (p *Registration) StateReason() (state, reason string) {
	state = p.State()
	switch {
	case state == StateVerifying, state == StateFailing, state == StatePaused && p.Stopped && !p.Paused:
		return state, p.Reason
	}
	return state, ""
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

// Any reports whether any of userID's registrations matches.
func (t *Table) Any(userID string, match func(*Registration) bool) bool {
	for _, p := range t.byUser[userID] {
		if match(p) {
			return true
		}
	}
	return false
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
	// Wake lists the registration's triggers, under their older name,
	// which older servers read.
	Wake    []string  `json:"wake"`
	Renewed time.Time `json:"renewed,omitzero"`
	// Filters are the filters of its triggers, as push_register's
	// params.ext.push_filters has them (ext:push_filters).
	Filters jsontext.Value `json:"filters,omitzero"`
	// A webhook's settings and state. Format is its mode, under its older
	// name, with thin as its older name, knock, which older servers read.
	Format     string `json:"format,omitzero"`
	EndpointID string `json:"endpoint_id,omitzero"`
	Server     string `json:"server,omitzero"`
	Verified   bool   `json:"verified,omitzero"`
	Paused     bool   `json:"paused,omitzero"`
	// Failing and Error are how its deliveries go, of any kind: Error is
	// the reason, under its older name.
	Failing bool   `json:"failing,omitzero"`
	Error   string `json:"error,omitzero"`
	Stopped bool   `json:"stopped,omitzero"`
}

// storedKnock is the stored name of the mode thin.
const storedKnock = "knock"

// storedMode is a mode as the store keeps it, and mode a stored one.
func storedMode(mode string) string {
	if mode == ModeThin {
		return storedKnock
	}
	return mode
}

func mode(stored string) string {
	if stored == storedKnock {
		return ModeThin
	}
	return stored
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
				Wake: p.Triggers.Names(), Filters: p.Filters.Encode(), Renewed: p.Renewed, Failing: p.Failing, Error: p.Reason,
				Format: storedMode(p.Mode), EndpointID: p.EndpointID, Server: p.Server,
				Verified: p.Verified, Paused: p.Paused, Stopped: p.Stopped,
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
// the store: those keep refuses, and those this server cannot use, such as
// one whose triggers this server supports none of for its kind (§4.9.2),
// or one with a filter this server does not apply (ext:push_filters),
// which a registration depends on.
// A registration stored by its url alone is kept by Key, and the entry of
// its url stays.
func (t *Table) Restore(entries map[string]jsontext.Value, keep func(*Registration) bool) error {
	for id, raw := range entries {
		var s stored
		if err := json.Unmarshal(raw, &s); err != nil {
			return fmt.Errorf("stored %s %q: %w", EntryKind, id, err)
		}
		p := New(Registration{
			User: s.User, Kind: s.Kind, URL: s.URL, PushID: s.PushID,
			Device: parseHexKey(s.Device), Session: parseHexKey(s.Session), Service: parseHexKey(s.Service),
			Triggers: ParseTriggers(s.Wake) & Supported(s.Kind), Renewed: s.Renewed,
			Failing: s.Failing, Reason: s.Error,
			Mode: mode(s.Format), EndpointID: s.EndpointID, Server: s.Server,
			Verified: s.Verified, Paused: s.Paused, Stopped: s.Stopped,
		})
		if s.P256DH != "" {
			keys, err := webpush.ParseKeys(s.P256DH, s.Auth)
			if err != nil {
				return fmt.Errorf("stored %s %q: %w", EntryKind, id, err)
			}
			p.Keys = &keys
		}
		filtered := true
		if len(s.Filters) > 0 {
			var keyed Triggers
			var problem string
			p.Filters, keyed, problem = ParseFilters(s.Filters)
			filtered = problem == "" && keyed&^p.Triggers == 0
		}
		usable := filtered && p.Triggers != 0 && (p.Kind == WebPush && p.Keys != nil || p.Kind == Webhook && p.EndpointID != "" && t.byEndpoint[p.EndpointID] == nil)
		if usable && keep(p) {
			t.Add(p)
		} else {
			t.dirty[id] = struct{}{}
		}
	}
	return nil
}
