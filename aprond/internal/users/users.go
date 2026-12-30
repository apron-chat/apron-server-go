// Package users keeps what the server keeps of each user across its
// connections and restarts (PROTOCOL.md §3.3): the profile, the identities
// that prove an account and what each sign-in scheme keeps with them, the
// roles they grant, the status (§4.5) and mutes, the rooms left and the
// rooms that count toward unread (§4.9), and what made the account: the
// principal that owns it, as its bot or as a remote user, an invitation,
// the rooms a scope limits it to, and the apps and links it allowed. A
// Table finds users by user_id and accounts by the identities that prove
// them, tracks the users changed, and keeps them in the store, guests
// too, which the server retires at its next start. It also ends its
// users' timed mutes, publishes their coalesced statuses, and holds back
// the pushes of their unread counts, on timers that call the server back
// (Timers).
//
// A Table knows its users only as values of the type U, such as the
// server's user state, which holds a User with the user's live links:
// connections and joined rooms. It is not safe for concurrent use: the
// server calls it holding its lock.
package users

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond/internal/invitations"
	"github.com/apron-chat/apron-server-go/aprond/internal/presence"
	"github.com/apron-chat/apron-server-go/aprond/internal/rooms"
	"github.com/apron-chat/apron-server-go/internal/auth/email"
	"github.com/apron-chat/apron-server-go/internal/auth/external"
	"github.com/apron-chat/apron-server-go/internal/auth/passkey"
	"github.com/apron-chat/apron-server-go/internal/authn"
	"github.com/apron-chat/apron-server-go/store"
)

// EntryKind is the kind of the store entries that hold users, named by
// their user_ids.
const EntryKind = "user"

// User is what the server keeps of a user.
type User struct {
	Name   string
	Avatar string
	Ext    apron.Ext
	// Identities are what prove the account, by scheme: its email address,
	// its passkeys' user handle, its external sign-in. A guest has none.
	// Records are what each scheme keeps with the account, such as passkey
	// credentials.
	Identities map[string]string
	Records    map[string]jsontext.Value
	// Granted are the roles the account's identities grant it, by scheme,
	// as of each identity's latest proof (authn.Proof.Roles), such as an
	// external sign-in's (§4.12).
	Granted map[string][]string
	// Created is when the user was made; zero for users stored before it
	// was kept.
	Created time.Time
	// Owner is the principal that manages the user, by its ID, such as
	// ~ext:irc-bridge for an extension, "" for a person or a guest, who
	// manages themself: the principal made the user, which no person
	// signs up for. Bot marks an owned user that is an extension's bot,
	// which holds the "bot" role (§3.3.4). Remote is set on a remote user
	// (ext:remote), which stands for a user of the remote server that the
	// owner's link writes for, and which no credential proves and nobody
	// signs in as; Forgotten on what an earlier version kept of one its
	// owner retired, which aprond deletes as it restores it, as it keeps
	// nothing of one any more. Link is set on a link's account, an owned bot: the
	// address of the remote server whose link it is, which that server
	// signs in as (ext:remote, trusted federation).
	Owner     string
	Bot       bool
	Remote    Remote
	Forgotten bool
	Link      string
	// Enrolled is what the invitation that made the account left with it,
	// nil if none did.
	Enrolled *invitations.Enrollment
	// Tier is the name of the user's tier (aprond.Tier), "" for the
	// default, a guest's or a member's.
	Tier string
	// Scope limits the rooms the account may see, nil for none.
	// ViewChanged is the log_id last issued when what the user may see
	// last changed, 0 for never: a room_list's latest_log_id up to it may
	// miss the rooms the user sees since, or not (§4.2.1).
	Scope       *rooms.Scope
	ViewChanged int64
	// Consents are the https redirect URIs of apps the account allowed on
	// the external sign-in page, with when, in Unix milliseconds.
	Consents map[string]int64
	// Delegations are the links the account allowed to act as it, by the
	// address of the remote server each writes for; Asks are the links'
	// asks to, by the same address, that wait for the account's next
	// connection.
	Delegations map[string]Delegation
	Asks        map[string]Ask
	// LeftAt maps each room the user left, and has not rejoined, to the
	// log_id of the leave, for room_list's `left` (§4.2.1); Pings maps the
	// rooms they have not joined where a message mentioned or replied to
	// them to the log_id of the first such message, for unread counts
	// (§4.9).
	LeftAt map[string]int64
	Pings  map[string]int64
	// Removed maps each room another user removed this remote user from,
	// and no one added it to again, to the log_id of the removal: its
	// next write there does not join it again (ext:remote).
	Removed map[string]int64
	// Presence is the status: the chosen status (§4.5.1), and the shown
	// status as published, with its seen (§4.5.2).
	Presence presence.State
	// Mute and RoomMutes are the user's mutes, everywhere and of rooms by
	// room_id (§4.5).
	Mute      Mute
	RoomMutes map[string]Mute
}

// New returns a new user named name, made at now.
func New(name string, now time.Time) User {
	return User{
		Name:      name,
		Created:   now,
		LeftAt:    make(map[string]int64),
		Pings:     make(map[string]int64),
		Presence:  presence.New(),
		RoomMutes: make(map[string]Mute),
	}
}

// Remote is a remote user's origin (ext:remote): the address of its
// server, normalized, and its exact ID there; Via, the address of the
// link that relays it from there, for a user of another server than the
// link's, "" otherwise; and Bot, set when the network marks it as a bot,
// which gives it the role bot.
type Remote struct {
	Server string `json:"server"`
	Via    string `json:"via,omitzero"`
	UserID string `json:"user_id"`
	Bot    bool   `json:"bot,omitzero"`
}

// Link is the address of the link that writes as the remote user: Via,
// for a relayed one, else Server.
func (r Remote) Link() string {
	if r.Via != "" {
		return r.Via
	}
	return r.Server
}

// Delegation is an account's grant to a link to act as it: the principal
// that holds the link, by its ID, when, in Unix milliseconds, and the
// rooms the link acts as it in, by room_id, which the person consented
// to. A grant names the principal, so that it lapses when another
// principal holds the link's address later.
type Delegation struct {
	Principal string   `json:"principal"`
	At        int64    `json:"at"`
	Rooms     []string `json:"rooms,omitzero"`
}

// Ask is a link's ask to an account to grant it, which waits for the
// account's next connection: the principal that asked, by its ID, the
// room to ask in, the link's reason, and when, in Unix milliseconds.
type Ask struct {
	Principal string `json:"principal"`
	Room      string `json:"room"`
	Reason    string `json:"reason"`
	At        int64  `json:"at"`
}

// Account reports whether the user signed in with a credential (a passkey,
// an email address, or an external identity), an invitation made it, as
// one presented with the token scheme alone makes it with none (Enrolled),
// or it is owned by a principal, so it persists across connections and
// restarts, rather than being a guest.
func (u *User) Account() bool {
	return len(u.Identities) > 0 || u.Enrolled != nil || u.Owned()
}

// Owned reports whether a principal manages the user (Owner): an
// extension's bot or a link's remote user, which the operator let in by
// adding the extension.
func (u *User) Owned() bool { return u.Owner != "" }

// OwnedBy reports whether the principal with the ID owner manages the
// user.
func (u *User) OwnedBy(owner string) bool { return owner != "" && u.Owner == owner }

// IsRemote reports whether the user is a remote user (Remote).
func (u *User) IsRemote() bool { return u.Remote.Server != "" }

// Mute is a mute (§4.5): until a time, forever, or, when zero, none.
type Mute struct {
	Forever bool
	Until   time.Time
}

// Active reports whether the mute is in effect at now.
func (m Mute) Active(now time.Time) bool {
	return m.Forever || now.Before(m.Until)
}

// Holder is the type of the values a Table keeps: a user's state, which
// holds its User.
type Holder interface {
	comparable
	// UserID is the user's user_id, and Kept its User.
	UserID() string
	Kept() *User
}

// Table is the users by user_id, and the accounts by identity.
type Table[U Holder] struct {
	byID       map[string]U
	byIdentity map[authn.Identity]U
	// dirty are the user_ids of the users added, changed, or deleted since
	// Entries last took them.
	dirty  map[string]struct{}
	timers timers[U]
	// logger logs what cannot be stored.
	logger *slog.Logger
}

// NewTable returns an empty table, which calls back timers when a user's
// timer fires.
func NewTable[U Holder](logger *slog.Logger, callbacks Timers[U]) *Table[U] {
	return &Table[U]{
		logger: logger,
		byID:   make(map[string]U), byIdentity: make(map[authn.Identity]U), dirty: make(map[string]struct{}),
		timers: timers[U]{Timers: callbacks, mutes: make(map[string]map[string]*time.Timer), held: make(map[string]*time.Timer), unread: make(map[string]*time.Timer)},
	}
}

// Get returns the user with user_id id, or the zero U.
func (t *Table[U]) Get(id string) U { return t.byID[id] }

// Len counts the users.
func (t *Table[U]) Len() int { return len(t.byID) }

// All lists the users by user_id, in no order.
func (t *Table[U]) All() iter.Seq2[string, U] { return maps.All(t.byID) }

// IDs lists the users' user_ids, sorted.
func (t *Table[U]) IDs() []string { return slices.Sorted(maps.Keys(t.byID)) }

// Add keeps u, a new user, and its identities.
func (t *Table[U]) Add(u U) {
	id := u.UserID()
	t.byID[id] = u
	for scheme, subject := range u.Kept().Identities {
		t.byIdentity[authn.Identity{Scheme: scheme, Subject: subject}] = u
	}
	t.Touch(id)
}

// Delete forgets the user with user_id id, stops its timers, and deletes it
// from the store.
func (t *Table[U]) Delete(id string) {
	t.cancel(id)
	if u, ok := t.byID[id]; ok {
		for scheme, subject := range u.Kept().Identities {
			if identity := (authn.Identity{Scheme: scheme, Subject: subject}); t.byIdentity[identity] == u {
				delete(t.byIdentity, identity)
			}
		}
	}
	delete(t.byID, id)
	t.Touch(id)
}

// Touch marks the user with user_id id changed, for the store.
func (t *Table[U]) Touch(id string) { t.dirty[id] = struct{}{} }

// ByIdentity returns the account identity proves, or the zero U.
func (t *Table[U]) ByIdentity(identity authn.Identity) U { return t.byIdentity[identity] }

// Identities counts the identities that prove accounts.
func (t *Table[U]) Identities() int { return len(t.byIdentity) }

// SetIdentity makes identity prove u, its account's identity of its scheme,
// with the scheme's record, if not nil.
func (t *Table[U]) SetIdentity(u U, identity authn.Identity, record jsontext.Value) {
	kept := u.Kept()
	if kept.Identities == nil {
		kept.Identities = make(map[string]string)
	}
	kept.Identities[identity.Scheme] = identity.Subject
	if record != nil {
		t.SetRecord(u, identity.Scheme, record)
	}
	t.byIdentity[identity] = u
	t.Touch(u.UserID())
}

// SetRecord sets what scheme keeps with u.
func (t *Table[U]) SetRecord(u U, scheme string, record jsontext.Value) {
	kept := u.Kept()
	if kept.Records == nil {
		kept.Records = make(map[string]jsontext.Value)
	}
	kept.Records[scheme] = record
	t.Touch(u.UserID())
}

// DeleteIdentity forgets u's identity of scheme, and what the scheme kept
// with it.
func (t *Table[U]) DeleteIdentity(u U, scheme string) {
	kept := u.Kept()
	if subject, ok := kept.Identities[scheme]; ok {
		if identity := (authn.Identity{Scheme: scheme, Subject: subject}); t.byIdentity[identity] == u {
			delete(t.byIdentity, identity)
		}
	}
	delete(kept.Identities, scheme)
	delete(kept.Records, scheme)
	t.Touch(u.UserID())
}

// Stored is a user as the store keeps it. A Table reads and writes it;
// it is exported for tests that check what a server stored.
type Stored struct {
	Name        string           `json:"name,omitzero"`
	Avatar      string           `json:"avatar,omitzero"`
	Ext         apron.Ext        `json:"ext,omitzero"`
	AvatarEmbed string           `json:"avatar_embed,omitzero"`
	LeftAt      map[string]int64 `json:"left_at,omitzero"`
	// Identities are what prove the account, by scheme; Records what each
	// scheme keeps with it; and Grants the roles each identity grants it.
	Identities map[string]string         `json:"identities,omitzero"`
	Records    map[string]jsontext.Value `json:"records,omitzero"`
	Grants     map[string][]string       `json:"grants,omitzero"`
	// Passkey, Email, External, and Granted are the identities, and the
	// external sign-in's roles, as servers stored them before Identities:
	// they are stored still, so such a server can read what this one
	// stored, and read where Identities lacks their scheme.
	Passkey jsontext.Value `json:"passkey,omitzero"`
	Email   string         `json:"email,omitzero"`
	// Status is the chosen status (§4.5.1), absent for online; Seen the
	// Unix milliseconds when the shown status others are sent last became
	// offline, absent if unknown, as for users stored before it was kept
	// (§4.5.2); Shown true while that status is other than offline, which a
	// restart after a crash finds still set; and Mute and RoomMutes their
	// mutes.
	// Pings are the rooms they have not joined that count toward unread.
	Status    *string               `json:"status,omitzero"`
	Seen      int64                 `json:"seen,omitzero"`
	Shown     bool                  `json:"shown,omitzero"`
	Mute      *storedMute           `json:"mute,omitzero"`
	RoomMutes map[string]storedMute `json:"room_mutes,omitzero"`
	Pings     map[string]int64      `json:"pings,omitzero"`
	// Created is when the user was made, in Unix milliseconds; absent for
	// users stored before it was kept. Owner is the ID of the principal
	// that manages the user, Bot marks an extension's bot, Remote a remote
	// user's origin, and Forgotten a remote user an earlier version
	// retired, which aprond deletes as it restores it; format 1 kept a
	// bot's extension's name in bot instead, which the upgrade to format 2
	// moves to owner as its principal ID (aprond's storeUpgrades).
	Created   int64  `json:"created,omitzero"`
	Owner     string `json:"owner,omitzero"`
	Bot       bool   `json:"bot,omitzero"`
	Remote    Remote `json:"remote,omitzero"`
	Forgotten bool   `json:"forgotten,omitzero"`
	// Link is the address of the link whose account the user is.
	Link string `json:"link,omitzero"`
	// Enrolled is what the invitation that made the account left with it.
	Enrolled *invitations.Enrollment `json:"enrolled,omitzero"`
	// Tier is the account's tier, absent for none, as in stores from
	// before tiers were kept.
	Tier string `json:"tier,omitzero"`
	// Scope is the rooms the account is limited to, and ViewChanged the
	// log_id when what it may see last changed.
	Scope       *storedScope `json:"scope,omitzero"`
	ViewChanged int64        `json:"view_changed,omitzero"`
	// Consents are the hosts of apps the account allowed on the external
	// sign-in page, with when, in Unix milliseconds.
	Consents map[string]int64 `json:"consents,omitzero"`
	// Delegations are the links the account allowed to act as it, by the
	// address of the remote server each writes for.
	Delegations map[string]Delegation `json:"delegations,omitzero"`
	Asks        map[string]Ask        `json:"asks,omitzero"`
	Removed     map[string]int64      `json:"removed,omitzero"`
	External    string                `json:"external,omitzero"`
	Granted     []string              `json:"granted,omitzero"`
}

type storedMute struct {
	Forever bool      `json:"forever,omitzero"`
	Until   time.Time `json:"until,omitzero"`
}

type storedScope struct {
	Rooms   []string `json:"rooms"`
	Threads bool     `json:"threads,omitzero"`
}

// storedOf is u as the store keeps it at now, with the ID of its avatar's
// hosted embed, if any: mutes that ran out are left out.
func storedOf(u *User, avatarEmbed string, now time.Time) Stored {
	s := Stored{
		Name: u.Name, Avatar: u.Avatar, Ext: u.Ext, AvatarEmbed: avatarEmbed, LeftAt: u.LeftAt, Pings: u.Pings,
		Seen: u.Presence.Seen, Shown: u.Presence.Status != presence.Offline,
		Owner: u.Owner, Bot: u.Bot, Remote: u.Remote, Forgotten: u.Forgotten, Link: u.Link, Identities: u.Identities, Records: u.Records, Grants: u.Granted,
		Email: u.Identities[email.Name], External: u.Identities[external.Name],
		Passkey: u.Records[passkey.Name], Granted: u.Granted[external.Name],
		Enrolled: u.Enrolled, Consents: u.Consents, Delegations: u.Delegations, Asks: u.Asks, Removed: u.Removed, ViewChanged: u.ViewChanged,
		Tier: u.Tier,
	}
	if u.Scope != nil {
		s.Scope = &storedScope{Rooms: u.Scope.Rooms(), Threads: u.Scope.Threads()}
	}
	if !u.Created.IsZero() {
		s.Created = u.Created.UnixMilli()
	}
	if status := u.Presence.Chosen; status != presence.Online {
		s.Status = &status
	}
	if u.Mute.Active(now) {
		s.Mute = &storedMute{Forever: u.Mute.Forever, Until: u.Mute.Until}
	}
	for id, mute := range u.RoomMutes {
		if mute.Active(now) {
			if s.RoomMutes == nil {
				s.RoomMutes = make(map[string]storedMute)
			}
			s.RoomMutes[id] = storedMute{Forever: mute.Forever, Until: mute.Until}
		}
	}
	return s
}

// Entries returns the store entries of the users added, changed, or
// deleted since it was last called, naming each one's avatar embed by
// avatarEmbed, "" for none.
func (t *Table[U]) Entries(avatarEmbed func(U) string) []store.Entry {
	if len(t.dirty) == 0 {
		return nil
	}
	now := time.Now()
	entries := make([]store.Entry, 0, len(t.dirty))
	for id := range t.dirty {
		entry := store.Entry{Kind: EntryKind, ID: id}
		if u, ok := t.byID[id]; ok {
			value, err := apron.Marshal(storedOf(u.Kept(), avatarEmbed(u), now))
			if err != nil {
				t.logger.Error("cannot encode state for the store", "kind", EntryKind, "id", id, "error", err)
				continue
			}
			entry.Value = value
		}
		entries = append(entries, entry)
	}
	clear(t.dirty)
	return entries
}

// Snapshot returns the store entries of every user, as Entries does those
// that changed.
func (t *Table[U]) Snapshot(avatarEmbed func(U) string) []store.Entry {
	for id := range t.byID {
		t.dirty[id] = struct{}{}
	}
	return t.Entries(avatarEmbed)
}

// Restore takes the stored users, as user makes each one's state from its
// User, and returns the IDs of the hosted embeds behind their avatars, by
// user_id. A restored user is not connected: its status is restored as
// such (presence.State.Restore), at now, which stores it again if the
// server stopped while it was connected. A user stored by a server from
// before Identities has its email address, passkeys, external identity,
// and the external sign-in's roles in fields of their own, and is stored
// again with them as identities. A status this server does not support is
// restored as "", as when it is chosen.
func (t *Table[U]) Restore(entries map[string]jsontext.Value, user func(id string, stored User) U, now time.Time) (avatarEmbeds map[string]string, err error) {
	avatarEmbeds = make(map[string]string)
	for id, raw := range entries {
		var s Stored
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, fmt.Errorf("stored %s %q: %w", EntryKind, id, err)
		}
		restored := New(s.Name, time.Time{})
		restored.Avatar, restored.Ext, restored.Owner, restored.Bot = s.Avatar, s.Ext, s.Owner, s.Bot
		restored.Remote, restored.Forgotten, restored.Link = s.Remote, s.Forgotten, s.Link
		if s.Created != 0 {
			restored.Created = time.UnixMilli(s.Created)
		}
		migrated, err := restoreIdentities(&restored, s)
		if err != nil {
			return nil, fmt.Errorf("stored %s %q: %w", EntryKind, id, err)
		}
		if s.Scope != nil {
			restored.Scope = rooms.NewScope(s.Scope.Rooms, s.Scope.Threads)
		}
		restored.ViewChanged, restored.Tier = s.ViewChanged, s.Tier
		restored.Enrolled, restored.Consents, restored.Delegations, restored.Asks = s.Enrolled, s.Consents, s.Delegations, s.Asks
		restored.Removed = s.Removed
		if s.LeftAt != nil {
			restored.LeftAt = s.LeftAt
		}
		if s.Pings != nil {
			restored.Pings = s.Pings
		}
		switch {
		case s.Status != nil && presence.Settable(*s.Status):
			restored.Presence.Chosen = *s.Status
		case s.Status != nil:
			restored.Presence.Chosen = presence.None
		}
		restored.Presence.Seen = s.Seen
		if s.Mute != nil {
			restored.Mute = Mute{Forever: s.Mute.Forever, Until: s.Mute.Until}
		}
		for room, mute := range s.RoomMutes {
			restored.RoomMutes[room] = Mute{Forever: mute.Forever, Until: mute.Until}
		}
		u := user(id, restored)
		t.byID[id] = u
		for scheme, subject := range u.Kept().Identities {
			t.byIdentity[authn.Identity{Scheme: scheme, Subject: subject}] = u
		}
		if u.Kept().Presence.Restore(s.Shown, now) || migrated {
			t.Touch(id)
		}
		if s.AvatarEmbed != "" {
			avatarEmbeds[id] = s.AvatarEmbed
		}
	}
	return avatarEmbeds, nil
}

// restoreIdentities gives a stored user its identities, their records, the
// roles they grant, and those stored in the fields of servers from before
// Identities, and reports whether it took any from those, which are
// stored again as identities.
func restoreIdentities(u *User, s Stored) (migrated bool, err error) {
	u.Identities, u.Records, u.Granted = maps.Clone(s.Identities), maps.Clone(s.Records), maps.Clone(s.Grants)
	legacy := map[string]string{email.Name: s.Email, external.Name: s.External}
	if len(s.Passkey) > 0 && u.Identities[passkey.Name] == "" {
		var old struct {
			Handle []byte `json:"handle"`
		}
		if err := json.Unmarshal(s.Passkey, &old); err != nil {
			return false, err
		}
		legacy[passkey.Name] = passkey.Subject(old.Handle)
		if u.Records == nil {
			u.Records = make(map[string]jsontext.Value)
		}
		u.Records[passkey.Name] = s.Passkey
	}
	for scheme, subject := range legacy {
		if subject == "" || u.Identities[scheme] != "" {
			continue
		}
		if u.Identities == nil {
			u.Identities = make(map[string]string)
		}
		u.Identities[scheme] = subject
		migrated = true
	}
	if len(s.Granted) > 0 && s.Grants == nil {
		u.Granted = map[string][]string{external.Name: s.Granted}
		migrated = true
	}
	return migrated, nil
}

// ImportOwner owns the accounts that an archive's import makes for its
// users who have none here (aprond's ImportArchive): placeholders, which
// keep a user's name, avatar, and rooms, and which no credential proves,
// nobody signs in as, and no extension acts as. It is a system identity
// under the prefix PROTOCOL.md reserves (Appendix A.3), as an extension's
// is, so that a placeholder is an account (User.Account), which a restore
// keeps, rather than a guest, which it retires.
const ImportOwner = "~import"

// Imported is the store entry of a placeholder account named id that an
// archive's import makes (ImportOwner), made at now.
func Imported(id, name, avatar string, ext apron.Ext, bot bool, now time.Time) store.Entry {
	u := New(name, now)
	u.Avatar, u.Ext, u.Owner, u.Bot = avatar, ext, ImportOwner, bot
	value, _ := apron.Marshal(storedOf(&u, "", now))
	return store.Entry{Kind: EntryKind, ID: id, Value: value}
}
