package aprond

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/time/rate"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/aprond/internal/rooms"
	"github.com/apron-chat/apron-server-go/aprond/internal/users"
	"github.com/apron-chat/apron-server-go/store"
)

// Links to remote networks. A bridge to a network that does not speak
// Apron, such as IRC, writes here for it as the trusted federation
// recipe's link writes for a remote Apron server
// (recipes/trusted_federation.md), with the draft extension ext:remote's
// shapes:
//
//   - The extension binds a link to the remote server's or network's
//     address (Host.Remote), its stable identity, such as
//     irc://libera.chat, which no other link holds. The link is the principal that acts for that
//     server (delegation.go), on a pool of connections of its own
//     (principal.go), signed in as the extension's system identity.
//   - Each user of the remote network is a remote user here (Link.User),
//     known by its exact ID there, from which the server derives its
//     user_id, <id>@<host[:port]>, such as alice@irc.libera.chat:6697,
//     owned by the link, which no one signs in as, and whose user_id is
//     no one's but a user's of that server, one at a time, and the same
//     each time the link makes it (newRemoteUserIDLocked). Its user
//     objects, current and recorded, and
//     its messages carry ext.remote {server, user_id}, which the server
//     sets, user_id its exact ID.
//   - A person here who granted the link (/delegate, account.delegate) is
//     acted as by it (Link.Actor): what it writes as them is a copy of
//     what they wrote on the remote network, with ext.remote {server,
//     room_id, message_id}, and no user_id.
//   - The link acts only in its rooms (LinkOptions.Rooms), each a room
//     here bridged to a room on the network the way its direction says,
//     and keeps an index of the remote messages it wrote or sent
//     (index.go), which makes its writes safe to send again.
//
// remote is a key only the server writes (serverExtKeys): it drops it
// from what every request writes, and stamps it on what a link writes,
// taking only room_id, message_id, and at from the link's request
// (remoteOf), so that no client, nor extension, claims to come from
// another server. A bridge tells what came from its network by
// Event.Link, which names the link whose act wrote a record, and
// Event.LinkRoom, the remote room the act was for, and by
// ext.remote.server, which no one else can write, and so relays nothing
// back.
//
// The server advertises capability ext:remote once it has a link, as the
// capability covers the shapes clients see, remote users and copies,
// which a server that only bridges has too: a client with it shows where
// a user or a message is from, and one without shows them as ordinary
// users and messages. The recipe's link protocol is linkaccount.go's (a
// link's account, which a remote Apron server signs in as) and
// hosted.go's (the rooms a mirror's link mirrors); its invites, mirror
// rooms, and the mirror's side are package aprond/federation's.

// Link is an extension's binding to a remote server (Host.Remote), the
// principal that writes for it: it makes and acts as the server's users
// here, its remote users, and acts as the people here who granted it, in
// the rooms its options list. A Link is safe for concurrent use.
type Link struct {
	host    *Host
	address string
	// suffix is what follows the @ of its remote users' user_ids: the
	// host of address, with its port, if any.
	suffix string
	acting *actingPool
	// options are the link's scope, limit, and capabilities, guarded by
	// s.mu, and rooms its rooms by room_id; posts is its limit on new
	// messages, nil for none.
	options LinkOptions
	rooms   map[string]LinkRoom
	posts   *rate.Limiter
	// accountPosts is the limit on the account's new messages
	// (LinkOptions.AccountMessagesPerMinute), nil for none; newUsers the
	// limit on the remote users it makes (LinkOptions.RemoteUsersPerMinute),
	// nil for none.
	accountPosts *rate.Limiter
	newUsers     *rate.Limiter
	// typing is the link's feed of typing (OnTyping), nil until it has
	// one; revoked its feed of revocations (OnRevoke), likewise.
	typing  *typingFeed
	revoked *revokeFeed
}

// LinkOptions are a link's scope, its limit, and what its remote network
// takes of what happens here (Host.Remote).
type LinkOptions struct {
	// Rooms are the rooms the link may act in, each a room here, by
	// room_id, with its room on the remote network and the direction the
	// link bridges it, threads of each included but private ones, which
	// not every member
	// of the room sees, and their threads. Its remote users, and the
	// people who granted it, act as the link only there: a request of
	// theirs in a room they see outside them is denied, with the error
	// data {"ext": {"remote": "not_joined"}} of ext:remote, and one in a
	// room they do not see, or that does not exist, is invalid_params, as
	// an unknown room's is (§1.1). One the direction does not allow, or in
	// a room the person did not grant, is denied without that data. The
	// rooms are named in the consent the server asks of a person
	// (/delegate), and a grant covers only the rooms named when the person
	// made it. No rooms is no room. A room that a later Host.Remote leaves
	// out, or every room once the link unbinds, the link's remote users
	// leave, with its threads.
	//
	// A room here is bridged to one remote room, and a remote room to one
	// room here: Host.Remote refuses two of the same room, or of the same
	// remote room. Bridging a room here to several remote rooms may come
	// later, as LinkRooms that share a Room, which this shape holds
	// already. A remote room is bridged into one room here for each link,
	// for good, as Find, Linked, and Record assume: a remote message is
	// one message here.
	Rooms []LinkRoom
	// MessagesPerMinute bounds the new messages the link posts, as any of
	// its remote users and the people who granted it, together, a burst
	// of it refilled evenly over a minute, beyond each user's own limit
	// (Config.MessagesPerMinute); 0 for no bound but theirs. A post beyond
	// it is retry_after.
	MessagesPerMinute int
	// AccountMessagesPerMinute bounds likewise the new messages that the
	// link's account (Link.Account) posts as the link's remote users, from
	// the network, such as a trusted federation mirror's, together, beyond
	// MessagesPerMinute and each user's own limit, so that a remote server
	// that makes a new remote user for each message is held to it; 0 for
	// none.
	AccountMessagesPerMinute int
	// RemoteUsersPerMinute bounds the new remote users that the link's
	// account (Link.Account) makes, from the network, as its requests name
	// them with ext.remote.user_id, a burst of it refilled evenly over a
	// minute, so that a remote server that names a new user with each
	// write is held to it; 0 for no bound. Past it, such a request is
	// retry_after, makes no user, and the link's users that exist go on.
	// It does not bound the users the extension makes itself (Link.User),
	// such as of what a remote server it chose to mirror says.
	RemoteUsersPerMinute int
	// MaxRemoteUsers bounds the remote users the link has at once, of its
	// server and relayed by it, apart from the accounts here and any
	// limit on them: 0 for the default, DefaultMaxRemoteUsers, and a
	// negative number for no bound. At it, User refuses a new user
	// (ErrRemoteUserLimit), and its users that exist go on; one it forgets
	// (Forget, ForgetUsers) makes room for another.
	MaxRemoteUsers int
	// NotRelayed are the addresses of servers whose users the link does
	// not relay (Link.User with RemoteUserKey.Server), such as this
	// server's own, as other servers dial it: a user of one is someone
	// here, not the link's to write as. User refuses one with an error
	// that is ErrMayNotAct, and a request of the link's account naming one
	// is denied.
	NotRelayed []string
	// Capabilities are what the remote network shows of what happens here
	// beyond new messages, which the server sends the link only of
	// (Outbound, OnTyping).
	Capabilities Capabilities
}

// LinkRoom is a room a link may act in (LinkOptions.Rooms): Room is its
// room_id here, Remote its room on the remote network, such as an IRC
// channel, which is what the server tells the link's writes there apart
// by (Event.LinkRoom), and names the room it sends out to
// (Link.Outbound), and Direction the way the link bridges them.
type LinkRoom struct {
	Room, Remote string
	Direction    Direction
	// Hosted marks a room here that mirrors its remote room, which the
	// remote server hosts and is the authority for, as trusted
	// federation's mirror room or thread is: the link applies there, as
	// anyone here, without a grant, what they sent through it, and the
	// remote server's changes of their copies (Link.ApplyAs), and the
	// room's records carry ext.remote with the link's server and the
	// remote room (room_id), and no links of its own. It goes with LinkIn.
	Hosted bool
}

// Direction is the way a link bridges a room (LinkRoom). Its zero value
// is no direction, which Host.Remote refuses, so that a room listed
// without one is not taken to be bridged both ways.
type Direction uint8

const (
	// LinkIn brings the remote room in: the link writes here what is
	// said there, posting, editing, deleting, reacting, typing, joining,
	// and leaving as its remote users and the people who granted it.
	LinkIn Direction = 1 << iota
	// LinkOut sends the room out: the link reads it, as the people who
	// granted it (History), records what it sent there (Link.Record), and
	// the server sends it the room's records (Outbound) and typing.
	LinkOut
	// LinkBoth bridges the room both ways, LinkIn and LinkOut.
	LinkBoth = LinkIn | LinkOut
)

// covers reports whether d allows what want does.
func (d Direction) covers(want Direction) bool { return d&want == want }

// Capabilities are what a link's remote network shows of what happens
// here beyond new messages (LinkOptions.Capabilities): the server sends
// the link nothing it cannot show, so a bridge to a network without
// deletions, such as IRC, is not handed deletions to drop. An EventKind
// that comes later goes out only to a link that declares the bit it
// comes with.
type Capabilities uint32

const (
	// CapEdits: the network shows edits of messages, or the bridge shows
	// them its own way, such as IRC's line of the new text
	// (bridge.EditSuffix).
	CapEdits Capabilities = 1 << iota
	// CapDeletes: the network shows deletions of messages, and moves of
	// messages out of the link's rooms, which are deletions there.
	CapDeletes
	// CapReactions: the network shows reactions.
	CapReactions
	// CapMemberships: the network shows joins and leaves.
	CapMemberships
	// CapTyping: the network shows typing (OnTyping).
	CapTyping
)

// Remote binds the extension to the remote server or network at address,
// such as irc://libera.chat for an IRC network, https://slack.com for
// Slack, or https://hooks.example for a network of webhooks, with
// options, and returns the link that writes for it.
//
// The address is the network's stable identity, not where the bridge
// connects to it: it is what ext.remote.server holds on everything the
// link writes, and its host ends the user_ids of the network's users
// here, for good. By convention it names the network, without a port,
// and the server the bridge dials, such as ircs://irc.libera.chat:6697,
// is configured apart, so that a bridge that dials another server, or
// port, of the same network keeps its users and its index. One that
// must change it moves what the server keeps for the old one
// (MoveLink).
//
// The address is normalized
// (apron.NormalizeAddress): its scheme and host lowercased, its port and
// path kept as written. An extension may bind several, during Init or
// later, such as when an admin shares a room with a network; binding an
// address again returns its link, with the options given now, which
// replace its earlier ones. It is refused for an address with user
// information (@), a query, a fragment, or whitespace, or without a host;
// for one whose host and port a mention cannot end with
// (apron.RemoteUserID); for one whose host and port another link holds,
// this extension's or another's, as their remote users' user_ids would be
// one; and for a room in options that does not exist, has no remote room
// or no direction, or whose room or remote room another of them names
// too.
//
// Links are not stored: an extension binds its links again at each start,
// those it made at run time too, from what it keeps (Host.Store). What
// the server keeps for a link is kept by its address, and waits for it
// meanwhile: its remote users, the people's grants, the message index
// (Link.Find), and the asks to delegate (RequestDelegation).
func (h *Host) Remote(address string, options LinkOptions) (*Link, error) {
	normalized, err := apron.NormalizeAddress(address)
	if err != nil {
		return nil, err
	}
	probe, err := apron.RemoteUserID("x", normalized)
	if err != nil {
		return nil, err
	}
	_, suffix, _ := strings.Cut(probe, "@")
	options.Rooms = slices.Clone(options.Rooms)
	rooms := make(map[string]LinkRoom, len(options.Rooms))
	remotes := make(map[string]bool, len(options.Rooms))
	for _, room := range options.Rooms {
		switch {
		case room.Remote == "":
			return nil, fmt.Errorf("apron: the link's room %q has no remote room", room.Room)
		case room.Direction == 0 || room.Direction&^LinkBoth != 0:
			return nil, fmt.Errorf("apron: the link's room %q has no direction (LinkIn, LinkOut, or LinkBoth): %d", room.Room, room.Direction)
		case rooms[room.Room] != (LinkRoom{}):
			return nil, fmt.Errorf("apron: the link lists room %q twice; a room is bridged to one remote room", room.Room)
		case remotes[room.Remote]:
			return nil, fmt.Errorf("apron: the link lists remote room %q twice; a remote room is bridged to one room", room.Remote)
		}
		rooms[room.Room], remotes[room.Remote] = room, true
	}
	s := h.s
	s.mu.Lock()
	defer s.unlock()
	if s.closed {
		return nil, ErrServerClosed
	}
	for _, room := range options.Rooms {
		switch r := s.rooms.Get(room.Room); {
		case r == nil:
			return nil, fmt.Errorf("apron: the link's room %q does not exist", room.Room)
		case s.confinedLocked(r):
			return nil, fmt.Errorf("apron: the link's room %q is one that newcomers may see, which no link shares (OnlyRooms)", room.Room)
		}
	}
	l := s.links[normalized]
	fresh := l == nil
	switch {
	case l != nil && l.host != h:
		return nil, fmt.Errorf("apron: extension %s links to %s already", l.host.name, normalized)
	case l == nil && s.linkHosts[suffix] != nil:
		other := s.linkHosts[suffix]
		return nil, fmt.Errorf("apron: %s is the host of %s, which extension %s links to already", suffix, other.address, other.host.name)
	case l == nil:
		p := extensionPrincipal(h.name)
		p.server = normalized
		l = &Link{host: h, address: normalized, suffix: suffix}
		l.acting = newActingPool(h, p)
		if s.links == nil {
			s.links, s.linkHosts = make(map[string]*Link), make(map[string]*Link)
		}
		s.links[normalized], s.linkHosts[suffix] = l, l
		s.loadGrantsLocked(l)
		s.loadSentLocked(l)
		if len(s.links) == 1 {
			// The server has a link now: its frame lists ext:remote.
			s.announceFramesLocked(everyView)
		}
	}
	// The rooms whose links changed, those l had or has now but not both,
	// are announced with their links now.
	changed := make(map[string]bool)
	for id := range l.rooms {
		if _, ok := rooms[id]; !ok {
			changed[id] = true
		}
	}
	for id := range rooms {
		if _, ok := l.rooms[id]; !ok {
			changed[id] = true
		}
	}
	if fresh {
		// The rooms its account has joined are its own from now on.
		if u := l.accountLocked(); u != nil {
			for id := range u.joined {
				changed[id] = true
			}
		}
	}
	for id, room := range l.rooms {
		if rooms[id] != room {
			changed[id] = true
		}
	}
	for id, room := range rooms {
		if l.rooms[id] != room {
			changed[id] = true
		}
	}
	l.options, l.rooms = options, rooms
	s.hostLocked(l)
	s.shareLocked(l, changed)
	s.announceSharedLocked(changed)
	l.posts = nil
	if limit := options.MessagesPerMinute; limit > 0 {
		l.posts = rate.NewLimiter(rate.Every(time.Minute/time.Duration(limit)), limit)
	}
	switch limit := options.AccountMessagesPerMinute; {
	case limit <= 0:
		l.accountPosts = nil
	case l.accountPosts == nil || l.accountPosts.Burst() != limit:
		// Kept as it is across binds of the same limit, which a
		// remote server's flood would otherwise reset.
		l.accountPosts = rate.NewLimiter(rate.Every(time.Minute/time.Duration(limit)), limit)
	}
	switch limit := options.RemoteUsersPerMinute; {
	case limit <= 0:
		l.newUsers = nil
	case l.newUsers == nil || l.newUsers.Burst() != limit:
		l.newUsers = rate.NewLimiter(rate.Every(time.Minute/time.Duration(limit)), limit)
	}
	s.leaveUnlinkedLocked(l)
	return l, nil
}

// MoveLink re-homes what the server keeps for the link at the address
// from to the link at to, which the extension binds now (Remote), such as
// once a bridge names its network by a stable address, irc://libera.chat,
// rather than the server it dialed, ircs://irc.libera.chat:6697: the
// remote users the extension's link at from made, of its server or
// relayed by it, are the link at to's, of its server or relayed by it;
// the grants and asks of people to the link at from, which the
// extension's link held, are to the link at to; and the message index's
// entries of the link at from are the link at to's. It returns once that
// is stored. A remote user keeps its user_id, which is never another's,
// and those who see it are told of its ext.remote now (a user
// notification); one the link at from relayed from to is to's own, without
// via. What was written before keeps its ext.remote, as history, and its
// Event.Link: from is to's alias for good, which the store keeps, so that
// what the link wrote under from, and what is from its server under from,
// is its own, which Outbound does not send back out to it, as a bridge
// reading the log again after the move would otherwise do (an alias
// that a link is bound to again is that link's while it is). Links are
// bound again at each start, so an extension moves a link once, at the
// start that first binds its new address, and keeps that it did. It moves
// only what the server keeps: what the extension keeps itself by the
// link's address, in its store (Host.Store), such as package bridge's
// claims (bridge.Claims) and its Outbox's sends under way, stays under
// the old address, for the extension to move, or to let go of.
//
// It is refused for an address that is no address, for a to that the
// extension does not link to, for a from that a link is bound to now,
// and when the link at to has a remote user, a grant, or an index entry
// already of what it would take from the link at from: the move leaves
// everything as it was then.
func (h *Host) MoveLink(ctx context.Context, from, to string) error {
	from, err := apron.NormalizeAddress(from)
	if err != nil {
		return err
	}
	to, err = apron.NormalizeAddress(to)
	if err != nil {
		return err
	}
	s := h.s
	s.mu.Lock()
	if err := s.moveLinkLocked(h, from, to); err != nil {
		s.unlock()
		return err
	}
	f := s.newFenceLocked()
	s.unlock()
	return f.Wait(ctx)
}

// moveLinkLocked is MoveLink: it checks the whole move first, then makes
// it.
func (s *Server) moveLinkLocked(h *Host, from, to string) error {
	l := s.links[to]
	switch {
	case s.closed:
		return ErrServerClosed
	case from == to:
		return nil
	case l == nil || l.host != h:
		return fmt.Errorf("apron: extension %s does not link to %s", h.name, to)
	case s.links[from] != nil:
		return fmt.Errorf("apron: a link to %s is bound; its extension moves nothing of it", from)
	}
	principal := l.acting.principal.id()
	// The remote users, by their identity at to.
	var moved []*userState
	for _, id := range s.users.IDs() {
		u := s.users.Get(id)
		if !u.IsRemote() || !u.OwnedBy(principal) || u.Remote.Link() != from {
			continue
		}
		server := u.Remote.Server
		if server == from {
			server = to
		}
		if other, ok := s.remoteIDs[remoteKey{server: server, id: u.Remote.UserID}]; ok && other != u.id {
			return fmt.Errorf("apron: the link to %s has the remote user %s of %s already", to, other, u.id)
		}
		moved = append(moved, u)
	}
	for _, id := range s.users.IDs() {
		u := s.users.Get(id)
		if d, ok := u.Delegations[from]; ok && d.Principal == principal {
			if _, ok := u.Delegations[to]; ok {
				return fmt.Errorf("apron: %s granted the link to %s already", u.id, to)
			}
		}
	}
	for key := range s.remoteIndex {
		if key.Link == from {
			if _, ok := s.remoteIndex[rooms.RemoteID{Link: to, Room: key.Room, Message: key.Message}]; ok {
				return fmt.Errorf("apron: the link to %s has the remote message %s of %s already", to, key.Message, key.Room)
			}
		}
	}

	// Each is told to those who see it, with its ext.remote now: of to,
	// or relayed by it, and without via when it is of to.
	for _, u := range moved {
		before := u.views()
		delete(s.remoteIDs, remoteKey{server: u.Remote.Server, id: u.Remote.UserID})
		s.countRemoteLocked(u, -1)
		delete(s.linkUsers[u.Remote.Link()], u.id)
		switch u.Remote.Server {
		case from:
			u.Remote.Server = to
		case to:
			u.Remote.Via = ""
		default:
			u.Remote.Via = to
		}
		s.indexRemoteUserLocked(u)
		s.countRemoteLocked(u, 1)
		s.users.Touch(u.id)
		u.shownFrame = shownFrame{}
		s.notifyProfileLocked(u, nil, before)
	}
	for _, id := range s.users.IDs() {
		u := s.users.Get(id)
		changed := false
		if d, ok := u.Delegations[from]; ok && d.Principal == principal {
			delete(u.Delegations, from)
			u.Delegations[to] = d
			changed = true
		}
		if ask, ok := u.Asks[from]; ok && ask.Principal == principal {
			delete(u.Asks, from)
			if _, waits := u.Asks[to]; !waits {
				u.Asks[to] = ask
			}
			changed = true
		}
		if changed {
			s.users.Touch(u.id)
		}
	}
	// A remote message copied into two rooms maps to the later copy, as
	// it did, and as a restart has it (restoreIndexLocked), whichever
	// order the messages come in.
	// from is to's from now on, and so is every address that was from's.
	if s.linkAliases == nil {
		s.linkAliases = make(map[string]string)
	}
	for old, target := range s.linkAliases {
		if target == from {
			s.linkAliases[old] = to
		}
	}
	s.linkAliases[from] = to
	delete(s.linkAliases, to)
	s.linkAliasesDirty = true
	for _, m := range s.rooms.Messages() {
		if s.rooms.Relink(m.Message, from, to) {
			for _, id := range m.Remotes() {
				if id.Link != to {
					continue
				}
				old := rooms.RemoteID{Link: from, Room: id.Room, Message: id.Message}
				if s.remoteIndex[old] == m {
					delete(s.remoteIndex, old)
				}
				if other := s.remoteIndex[id.RemoteID]; other == nil || logIDOf(other.ID()) < logIDOf(m.ID()) {
					s.remoteIndex[id.RemoteID] = m
				}
			}
		}
	}
	return nil
}

// Moved links. The address a link moved from (Host.MoveLink) is the
// link's alias for good, which the store keeps: what the link wrote under
// it (Event.Link), and what is from its server, or came through it, under
// it (ext.remote's server and via), is the link's own, which Outbound
// does not send back out to it, as those records keep the old address,
// as history. An alias that a link is bound to again is that link's
// while it is bound.

// linkAliasesID is the meta entry of the links' aliases.
const linkAliasesID = "links"

// storedLinks is what the meta entry of the links keeps: the aliases,
// each address a link moved from to the address it moved to.
type storedLinks struct {
	Moved map[string]string `json:"moved"`
}

// linkAliasEntries is the meta entry of the links' aliases, if it
// changed since it was last written.
func (s *Server) linkAliasEntries() []store.Entry {
	if !s.linkAliasesDirty {
		return nil
	}
	s.linkAliasesDirty = false
	return []store.Entry{{Kind: entryMeta, ID: linkAliasesID, Value: encodeJSON(storedLinks{Moved: s.linkAliases})}}
}

// restoreLinkAliasesLocked restores the links' aliases from their meta
// entry, if any.
func (s *Server) restoreLinkAliasesLocked(raw jsontext.Value) error {
	if raw == nil {
		return nil
	}
	var stored storedLinks
	if err := json.Unmarshal(raw, &stored); err != nil {
		return fmt.Errorf("stored %s %q: %w", entryMeta, linkAliasesID, err)
	}
	s.linkAliases = stored.Moved
	return nil
}

// ownLocked reports whether the address is the link's own: its address,
// or one it moved from that no link is bound to now.
func (l *Link) ownLocked(address string) bool {
	s := l.host.s
	return address == l.address || address != "" && s.linkAliases[address] == l.address && s.links[address] == nil
}

// Shared rooms. The server marks a room that links share, either way
// (LinkOptions.Rooms, any Direction), and its threads but private ones,
// which no link acts in (Link.roomLocked), with ext.remote.links, the
// links' addresses, on every room record it sends, room_list's,
// room_update's, history's, and a webhook's full call's, as the
// ext:remote draft has it, so that clients show "Shared with" their
// hosts, rather than reading it from the room's members: a bridge's link
// is no member. A room a link only brings in is shared too, such as a
// channel a bridge copies in alone; but not by a link that hosts it
// (LinkRoom.Hosted), whose room it mirrors: a mirror room carries its
// owner's server and room_id, and the links of others that share it on.
// It is the server's, from its links, as only the server writes remote:
// a logged room record, in history or a webhook's call, carries the
// links of now, not those of when it was logged. A binding that changes
// which links share a room announces the room again, and its threads, to
// those who see them (room_update updated).

// roomRemoteLocked is the ext.remote of the room roomID's records: the
// links that share it (roomLinksLocked), and, for a room that mirrors one
// a link's server hosts (LinkRoom.Hosted), that server and room; zero for
// most rooms.
func (s *Server) roomRemoteLocked(roomID string) apron.Remote {
	remote := s.hostedRooms[roomID]
	remote.Links = s.roomLinksLocked(roomID)
	return remote
}

// roomLinksLocked are the addresses of the links that share the room
// roomID, or the room it is a thread of, sorted, none for most: those
// that list it or a room above it, up to a private one, as roomLocked
// has it. They are shared, and not to be changed.
func (s *Server) roomLinksLocked(roomID string) []string {
	if len(s.sharedRooms) == 0 {
		return nil
	}
	var links []string
	merged := false
	for r := s.rooms.Get(roomID); r != nil; r = r.Parent() {
		if more := s.sharedRooms[r.ID()]; len(more) > 0 {
			if links != nil {
				links, merged = append(slices.Clip(links), more...), true
			} else {
				links = more
			}
		}
		if r.Private() {
			break
		}
	}
	if merged {
		slices.Sort(links)
		links = slices.Compact(links)
	}
	return links
}

// shareLocked keeps sharedRooms as the link l's rooms are now, for the
// rooms of changed: those l lists now and did not, or did and does not.
func (s *Server) shareLocked(l *Link, changed map[string]bool) {
	if len(changed) == 0 {
		return
	}
	if s.sharedRooms == nil {
		s.sharedRooms = make(map[string][]string)
	}
	for id := range changed {
		links := slices.Clone(s.sharedRooms[id])
		i, found := slices.BinarySearch(links, l.address)
		lists := l.listsLocked(id)
		switch {
		case lists && !found:
			links = slices.Insert(links, i, l.address)
		case !lists && found:
			links = slices.Delete(links, i, i+1)
		}
		if len(links) == 0 {
			delete(s.sharedRooms, id)
		} else {
			s.sharedRooms[id] = links
		}
	}
	s.sharedVersion++
}

// hostLocked keeps hostedRooms as the link l's rooms are now: each of its
// hosted rooms mirrors its remote room on l's server, and a room it hosted
// before, and no longer does, mirrors nothing.
func (s *Server) hostLocked(l *Link) {
	for id, remote := range s.hostedRooms {
		if remote.Server == l.address {
			if room, ok := l.rooms[id]; !ok || !room.Hosted {
				delete(s.hostedRooms, id)
			}
		}
	}
	for id, room := range l.rooms {
		if room.Hosted {
			if s.hostedRooms == nil {
				s.hostedRooms = make(map[string]apron.Remote)
			}
			s.hostedRooms[id] = apron.Remote{Server: l.address, RoomID: room.Remote}
		}
	}
	s.sharedVersion++
}

// hostsLocked reports whether the link hosts a room (LinkRoom.Hosted).
func (l *Link) hostsLocked() bool {
	for _, room := range l.rooms {
		if room.Hosted {
			return true
		}
	}
	return false
}

// withRoomLinksLocked is the encoded room record raw of the room roomID
// with the room's ext.remote.links of now, when links share it, and as
// it is otherwise, without decoding it: a logged record, as history and
// a webhook's call send it.
func (s *Server) withRoomLinksLocked(roomID string, raw jsontext.Value) jsontext.Value {
	remote := s.roomRemoteLocked(roomID)
	if remote.Equal(apron.Remote{}) {
		return raw
	}
	var room map[string]jsontext.Value
	if json.Unmarshal(raw, &room) != nil {
		return raw
	}
	var ext extObject
	if value, ok := room["ext"]; ok && json.Unmarshal(value, &ext) != nil {
		return raw
	}
	room["ext"] = encodeJSON(ext.With(apron.RemoteExt, remote))
	return encodeJSON(room)
}

// announceSharedLocked announces the rooms of ids again, sorted, with
// their threads but private ones, once each: those whose links changed.
func (s *Server) announceSharedLocked(ids map[string]bool) {
	seen := make(map[*roomState]bool)
	var announce func(r *roomState)
	announce = func(r *roomState) {
		if seen[r] {
			return
		}
		seen[r] = true
		s.announceRoomLocked(r, nil)
		for _, thread := range r.Children() {
			if !thread.Private() {
				announce(thread)
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		if r := s.rooms.Get(id); r != nil {
			announce(r)
		}
	}
}

// leaveUnlinkedLocked makes the remote users of l leave the rooms that
// are not l's now (roomLocked), with their threads, as they would leave
// themselves: not as removals, so that the link brings them back with
// their next write once the room is its again. A room above one of l's,
// which a remote user joined to see the thread that is l's (autoJoinLocked),
// is kept. It follows each binding (Remote), the first one after a start
// too, as links are not stored: a link whose rooms shrank while the
// server was down, or that its extension binds again with no rooms, takes
// its remote users out of the rooms it no longer has. A link its
// extension does not bind again keeps their memberships until it does.
func (s *Server) leaveUnlinkedLocked(l *Link) {
	principal := l.acting.principal.id()
	users := s.linkUsers[l.address]
	for id, u := range users {
		if u.retired || !u.IsRemote() || u.Remote.Link() != l.address {
			delete(users, id) // retired, or moved away since
			continue
		}
		if !u.OwnedBy(principal) || len(u.joined) == 0 {
			continue
		}
		s.leaveRoomsLocked(u, l.keepsLocked)
	}
}

// keepsLocked reports whether the link's remote users stay in r: one of
// the link's rooms (roomLocked), or a room above one.
func (l *Link) keepsLocked(r *roomState) bool {
	if _, ok := l.roomLocked(r); ok {
		return true
	}
	for _, id := range l.roomIDsLocked() {
		for above := l.host.s.rooms.Get(id); above != nil; above = above.Parent() {
			if above == r {
				return true
			}
		}
	}
	return false
}

// leaveRoomsLocked makes u leave each room it is a member of that keep
// does not keep, oldest first.
func (s *Server) leaveRoomsLocked(u *userState, keep func(r *roomState) bool) {
	rooms := slices.SortedFunc(maps.Values(u.joined), func(a, b *roomState) int {
		return cmp.Compare(a.Log().Created(), b.Log().Created())
	})
	for _, r := range rooms {
		if r.Member(u.id) != nil && !keep(r) {
			s.leaveLocked(u, r)
		}
	}
}

// Options are the link's options (Remote), its rooms its own copy.
func (l *Link) Options() LinkOptions {
	s := l.host.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	options := l.options
	options.Rooms = slices.Clone(options.Rooms)
	return options
}

// roomLocked is the link's room that r is, or is a thread of, and
// whether it has one. A private thread of the link's room, or a thread of
// one, is not the link's: every member of its room does not see it, and a
// link acts only where they all do, so that nothing of it goes to the
// remote network.
func (l *Link) roomLocked(r *roomState) (LinkRoom, bool) {
	if room, ok := l.accountRoomLocked(r); ok {
		return room, true
	}
	for ; r != nil; r = r.Parent() {
		if room, ok := l.rooms[r.ID()]; ok {
			return room, true
		}
		if r.Private() {
			return LinkRoom{}, false
		}
	}
	return LinkRoom{}, false
}

// outRoomLocked is the link's room that the room roomID is, or is a
// thread of, when the link sends it out, and whether it does.
func (l *Link) outRoomLocked(roomID string) (LinkRoom, bool) {
	room, ok := l.roomLocked(l.host.s.rooms.Get(roomID))
	return room, ok && room.Direction.covers(LinkOut)
}

// mayActLocked reports whether the link acts in the room roomID, or its
// thread, the way want says.
func (l *Link) mayActLocked(roomID string, want Direction) bool {
	room, ok := l.roomLocked(l.host.s.rooms.Get(roomID))
	return ok && room.Direction.covers(want)
}

// Address is the remote server's address, normalized: what ext.remote's
// server holds on what the link writes.
func (l *Link) Address() string { return l.address }

// RemoteUserKey is who a remote user is (Link.User, Link.UserID): the
// server or network it is from, and its exact ID there, together. Two
// keys of one ID and two servers are two users.
type RemoteUserKey struct {
	// Server is the address of the server or network the user is from,
	// when it is not the link's: a user the link's remote server relays
	// from another, such as a user of an IRC network that a remote Apron
	// server bridges, which the link mirrors. "" is the link's own, as is
	// its address. A server that another link of this server's links to
	// is refused: its users are that link's.
	Server string
	// ID is the user's exact ID on Server, as Link.User says.
	ID string
}

// RemoteUserOptions describe a remote user when it is made.
type RemoteUserOptions struct {
	// Name and Avatar are the user's display name and avatar when it is
	// made: an https: URL or a small data:image URL (§4.8.6), or "" for
	// none. Later changes go through its Actor's SetProfile.
	Name, Avatar string
	// Bot is set for a user the network marks as a bot, such as a Slack
	// user with is_bot or a Discord bot: it holds the role bot (§3.3.4),
	// as the recipe lets a server give one, so that clients show it as
	// one. It is not the extension's bot, which Registrar.Bot makes.
	Bot bool
}

// maxRemoteIDBytes bounds a remote user's exact ID (Link.User), and the
// part of its user_id before the @.
const maxRemoteIDBytes = 256

// ErrRemoteUserTaken is the error of Link.User for a remote user that
// another link, or another extension's, made, or took over: it belongs to
// that link, which alone writes as it, as ext:remote says, such as when
// two links bridge one network; and for a user relayed from a server that
// another link of this server's links to. It is ErrMayNotAct.
var ErrRemoteUserTaken = fmt.Errorf("%w: the remote user belongs to another link", ErrMayNotAct)

// ErrRemoteUserLimit is the error of Link.User for a new remote user of a
// link that has as many as it may (LinkOptions.MaxRemoteUsers). It is
// ErrMayNotAct.
var ErrRemoteUserLimit = fmt.Errorf("%w: the link has as many remote users as it may", ErrMayNotAct)

// DefaultMaxRemoteUsers is the remote users a link has at once at most,
// when its options name no bound (LinkOptions.MaxRemoteUsers).
const DefaultMaxRemoteUsers = 10000

// remoteKey is a remote user's identity, by which the server finds it
// (Server.remoteIDs): the address of its server, and its exact ID there.
type remoteKey struct {
	server, id string
}

// checkRemoteID refuses an exact ID that is no remote user's (Link.User).
func checkRemoteID(id string) error {
	if id == "" || len(id) > maxRemoteIDBytes || !utf8.ValidString(id) || strings.ContainsFunc(id, unicode.IsControl) {
		return fmt.Errorf("apron: a remote user's ID is 1 to %d bytes of UTF-8, without control characters", maxRemoteIDBytes)
	}
	return nil
}

// remoteLocal is the part before the @ of the user_id of a remote user
// whose exact ID is id, before any suffix: id, case and all, with each
// character Appendix A.3 does not let an ID hold as _, a first character
// that may not start one too, such as IRC's [ ] \ ` ^ { | }, or a
// letter beyond ASCII.
func remoteLocal(id string) string {
	var b strings.Builder
	for _, r := range id {
		ok := 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || r == '_'
		if !ok && b.Len() > 0 {
			ok = r == '.' || r == '+' || r == ':' || r == '-'
		}
		if ok {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// indexRemoteUserLocked adds the remote user u to the server's map of
// remote users by identity (Server.remoteIDs). The first user of an
// identity stays, as a store from before exact IDs could have two.
func (s *Server) indexRemoteUserLocked(u *userState) {
	key := remoteKey{server: u.Remote.Server, id: u.Remote.UserID}
	if s.remoteIDs == nil {
		s.remoteIDs = make(map[remoteKey]string)
	}
	if _, ok := s.remoteIDs[key]; !ok {
		s.remoteIDs[key] = u.id
	}
	if s.remoteFolded == nil {
		s.remoteFolded = make(map[string]string)
	}
	s.remoteFolded[strings.ToLower(u.id)] = u.id
	s.indexLinkUserLocked(u)
}

// indexLinkUserLocked adds the remote user u to the users of the link
// that relays it now (Server.linkUsers).
func (s *Server) indexLinkUserLocked(u *userState) {
	address := u.Remote.Link()
	if s.linkUsers == nil {
		s.linkUsers = make(map[string]map[string]*userState)
	}
	if s.linkUsers[address] == nil {
		s.linkUsers[address] = make(map[string]*userState)
	}
	s.linkUsers[address][u.id] = u
}

// countRemoteLocked counts n more of the remote user u, 1 as it is made
// or comes to its link, -1 as it goes: among the server's remote users
// (Stats.RemoteUsers), and those of the link that relays it now
// (users.Remote.Link), which its cap bounds (LinkOptions.MaxRemoteUsers).
func (s *Server) countRemoteLocked(u *userState, n int) {
	s.remoteUsers += n
	address := u.Remote.Link()
	if s.linkRemoteUsers == nil {
		s.linkRemoteUsers = make(map[string]int)
	}
	if s.linkRemoteUsers[address] += n; s.linkRemoteUsers[address] <= 0 {
		delete(s.linkRemoteUsers, address)
	}
}

// admitUserLocked admits one more remote user of the link's, or refuses
// it: at its cap (LinkOptions.MaxRemoteUsers), with ErrRemoteUserLimit,
// and, for one the link's account names (limited), past its limit
// (LinkOptions.RemoteUsersPerMinute), with retry_after, so that neither
// makes any user, and neither takes one the link has. It returns what it
// took of the limit, to give back if the user is not made after all, nil
// for none.
func (l *Link) admitUserLocked(limited bool) (*rate.Reservation, error) {
	s := l.host.s
	limit := l.options.MaxRemoteUsers
	if limit == 0 {
		limit = DefaultMaxRemoteUsers
	}
	if limit > 0 && s.linkRemoteUsers[l.address] >= limit {
		return nil, ErrRemoteUserLimit
	}
	if !limited || l.newUsers == nil {
		return nil, nil
	}
	now := time.Now()
	reservation := l.newUsers.ReserveN(now, 1)
	if delay := reservation.DelayFrom(now); delay > 0 {
		reservation.CancelAt(now)
		return nil, RetryAfter("Too many new remote users from this link; slow down", delay)
	}
	return reservation, nil
}

// remoteUserLocked is the remote user of the identity key
// (Server.remoteIDs), nil for none. An entry that names no user of that
// identity is stale: the user is found again among the users, the first
// by user_id, as a start indexes them, and with repair, which needs s.mu
// held for writing, the entry names it from then on, or goes.
func (s *Server) remoteUserLocked(key remoteKey, repair bool) *userState {
	userID, ok := s.remoteIDs[key]
	if !ok {
		return nil
	}
	of := func(u *userState) bool {
		return u != nil && u.IsRemote() && u.Remote.Server == key.server && u.Remote.UserID == key.id
	}
	if u := s.users.Get(userID); of(u) {
		return u
	}
	var found *userState
	for _, id := range s.users.IDs() {
		if u := s.users.Get(id); of(u) {
			found = u
			break
		}
	}
	switch {
	case !repair:
	case found != nil:
		s.remoteIDs[key] = found.id
	default:
		delete(s.remoteIDs, key)
	}
	return found
}

// newRemoteUserIDLocked is the user_id of a new remote user of the exact
// ID id on the server at address, the same whenever it is made, as
// ext:remote has servers derive it, so that one its link forgot, or that
// a server keeping remote users in memory alone lost, comes back with it:
// id itself, @, and the host of address with its port, if any, when id
// is one a user_id holds before its @ (apron.RemoteUserID); otherwise
// remoteLocal of id, truncated, - and remoteHash of id, such as
// foo_bar-aahtrx@irc.libera.chat for IRC's foo[bar. The one case that
// depends on order is two IDs that a user_id holds, which are the same
// ignoring case, as only a bridge's network makes, such as Alice and
// alice: the one made second takes the form with the hash, as user_ids
// are told apart ignoring case. No one but a remote user of that host
// has a user_id with that @host: none a person or guest takes has an @
// (accounts.Requestable), and no two links share a host. So it is not
// kept among the user_ids used (accounts.IDs).
func (s *Server) newRemoteUserIDLocked(id, address string) (string, error) {
	free := func(userID string) bool {
		_, taken := s.remoteFolded[strings.ToLower(userID)]
		return !taken && s.users.Get(userID) == nil && !s.roomNamedLocked(userID)
	}
	local := remoteLocal(id)
	if local == id {
		userID, err := apron.RemoteUserID(local, address)
		if err != nil {
			return "", err
		}
		if free(userID) {
			return userID, nil
		}
	}
	suffix := "-" + remoteHash(id)
	userID, err := apron.RemoteUserID(local[:min(len(local), maxRemoteIDBytes-len(suffix))]+suffix, address)
	if err != nil {
		return "", err
	}
	if !free(userID) {
		return "", fmt.Errorf("apron: the user_id %s of the remote user %q is another remote user's", userID, id)
	}
	return userID, nil
}

// remoteHash tells apart the user_ids of remote users whose exact IDs a
// user_id does not hold as they are (newRemoteUserIDLocked): the first 6
// characters of the lowercase base32 (RFC 4648, without padding) of the
// SHA-256 of the exact ID's UTF-8 bytes.
func remoteHash(id string) string {
	sum := sha256.Sum256([]byte(id))
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:]))[:6]
}

// User returns the Actor of the link's remote user key: a user that
// stands for a user of the remote server, so that what they say there is
// posted here as theirs. The first call with a key makes the user, with
// options, and returns once it is stored; later calls, at this start or a
// later one, return the same user, and ignore options. One that Forget
// forgot is made again, with options, as new: the remote server is where
// the user is known, and the link makes it again as it writes as it.
// Each new user counts toward the link's cap (MaxRemoteUsers), which
// refuses it past it.
//
// key.ID is the user's exact ID on the remote network, such as an IRC
// account, or a Slack workspace's and user's IDs, T0123:U0456: the
// network's own, opaque, at most 256 bytes of UTF-8, without control
// characters, compared exactly, case and all, so that the network's
// users are told apart as the network tells them. A bridge names a user
// by an ID the network authenticates, such as an IRC account rather than
// a nick, which anyone may take, so that no one becomes another here by
// taking their name there; and folds an ID that the network compares
// ignoring case itself. ext.remote.user_id holds it.
//
// The server derives the user's user_id from key.ID, as ext:remote says,
// the same each time it makes the user: the ID itself, @, and the host
// of the link's address with its port, if any, such as
// alice@irc.libera.chat (apron.RemoteUserID), when a user_id holds the ID
// as it is; and otherwise the ID with each character a mention does not
// hold (Appendix A.3) as _, -, and 6 characters of a hash of the exact ID,
// such as foo_bar-aahtrx@irc.libera.chat for IRC's foo[bar, so that it
// is not foo_bar's. user_ids are told apart ignoring case, so that no
// one passes for another: of two IDs a user_id holds that are the same
// ignoring case, such as Alice and alice, which only a bridge's network
// has, the one made second takes the form with the hash, alice-fpmans,
// the one case where order counts. The same key maps to the same user_id
// across restarts, as the user keeps it (UserID), and again once the
// link forgot it and makes it again.
//
// A link may relay users of other servers than its own, which its remote
// server relays (RemoteUserKey.Server), such as a remote Apron server's
// users that are bridged there from an IRC network: such a user's
// user_id ends with the host of the server it is from, where it is from,
// not the link that writes for it, and its ext.remote has that server,
// with via the link's address.
//
// A remote user is owned by the link that made it (User.Owner,
// User.Remote), and is its alone: no other link or extension gets its
// Actor, and User of another link for its key, such as a second path to
// the same network, is refused (ErrRemoteUserTaken). Two exceptions make
// the direct path win, as ext:remote says. A link relays no user of a
// server that another link here links to (ErrRemoteUserTaken), so that a
// remote Apron server cannot take the users of a network this server
// bridges itself. And the link to a server takes over a user of it that
// another link relayed before, such as before the link was bound: the
// user keeps its user_id, and is the link's from then on, without via
// (a user notification tells those who see it), leaving the rooms that
// are not the link's; the other link's User and Actor of it are refused
// after that. It is an
// ordinary member otherwise, which joins rooms, posts, reacts, and
// changes its profile under the same rules and limits as anyone, but it
// is no bot, holds no role but those Config.Roles grants its user_id, and
// is no guest: it is kept, and counted apart from accounts
// (Stats.RemoteUsers), until its link forgets it (Forget, ForgetUsers).
// No credential proves it and nobody signs in as it, by any scheme or
// token. Its user_id, which ends with its server's host, is no one's here
// but a user of that server's, and one user's at a time, ignoring case;
// as it derives from the exact ID, that ID gets it back when the link
// makes it again. Once the link forgot it, another user of that server
// can get one that is the same ignoring case, which only IDs that are
// the same ignoring case, or one made up to match the form with the hash,
// lead to. It shows offline, as its link acts as it, and is not it. Its user objects, current and recorded, and its
// messages carry ext.remote with its server and ID, which the server
// sets. It joins no room until it joins one.
func (l *Link) User(ctx context.Context, key RemoteUserKey, options RemoteUserOptions) (*Actor, error) {
	return l.user(ctx, key, options, false)
}

// user is User, which holds a new user to the link's limit on those its
// account names (LinkOptions.RemoteUsersPerMinute) when limited is set,
// as for a request of its account's (linkActing).
func (l *Link) user(ctx context.Context, key RemoteUserKey, options RemoteUserOptions, limited bool) (*Actor, error) {
	id := key.ID
	if err := checkRemoteID(id); err != nil {
		return nil, err
	}
	origin, err := l.origin(key)
	if err != nil {
		return nil, err
	}
	if origin != l.address && l.notRelayed(origin) {
		return nil, fmt.Errorf("%w: the link does not relay users of %s", ErrMayNotAct, origin)
	}
	if options.Avatar != "" && !validAvatar(options.Avatar) {
		return nil, fmt.Errorf("apron: a remote user's avatar is an https: URL or a data:image URL of at most %d bytes", maxAvatarDataURLBytes)
	}
	s := l.host.s
	// The link's user, which exists for most calls, is found under the
	// read lock, so that a link's writes, each of which finds its user
	// first, do not take turns at the write lock for it.
	s.mu.RLock()
	u := s.remoteUserLocked(remoteKey{server: origin, id: id}, false)
	if !s.closed && u != nil && l.ownsLocked(u) && (origin == l.address || s.links[origin] == nil) {
		s.mu.RUnlock()
		return l.acting.actor(u.id), nil
	}
	s.mu.RUnlock()
	owner := l.acting.principal.id()
	s.mu.Lock()
	if s.closed {
		s.unlock()
		return nil, ErrServerClosed
	}
	if other := s.links[origin]; origin != l.address && other != nil {
		s.unlock()
		return nil, fmt.Errorf("%w: this server links to %s itself, which extension %s holds", ErrRemoteUserTaken, origin, other.host.name)
	}
	u = s.remoteUserLocked(remoteKey{server: origin, id: id}, true)
	takeOver := u != nil && !l.ownsLocked(u) && origin == l.address && u.Remote.Via != ""
	switch {
	case u != nil && !l.ownsLocked(u) && !takeOver:
		s.unlock()
		return nil, fmt.Errorf("%w: %s is %s's", ErrRemoteUserTaken, u.id, u.Owner)
	case u != nil && !takeOver:
		s.unlock()
		return l.acting.actor(u.id), nil
	}
	// The link has one more remote user from here on, which it may not.
	admitted, err := l.admitUserLocked(limited)
	if err != nil {
		s.unlock()
		return nil, err
	}
	switch {
	case takeOver:
		s.takeOverRemoteLocked(l, u)
		s.grantRolesLocked(u)
	default:
		userID, err := s.newRemoteUserIDLocked(id, origin)
		if err != nil {
			if admitted != nil {
				admitted.Cancel()
			}
			s.unlock()
			return nil, err
		}
		u = s.newAccountLocked(newAccount{userID: userID, name: options.Name, owner: owner})
		u.Remote = users.Remote{Server: origin, UserID: id, Bot: options.Bot}
		if origin != l.address {
			u.Remote.Via = l.address
		}
		u.Avatar = options.Avatar
		// A link's user does not see the rooms newcomers may (linkUser).
		u.view = s.viewOfLocked(u)
		s.indexRemoteUserLocked(u)
		s.grantRolesLocked(u)
		s.countRemoteLocked(u, 1)
	}
	userID := u.id
	// The user's entry, and its leaves of a takeover, which are records,
	// are what this lock stored: no room's entry need be.
	f := s.newBatchFenceLocked()
	s.unlock()
	if err := f.Wait(ctx); err != nil {
		return nil, err
	}
	return l.acting.actor(userID), nil
}

// takeOverRemoteLocked makes u, a remote user of l's server that another
// link relays (Link.User), l's: its owner is l's principal, and its via
// goes, while its user_id stays. The other link's Actor of it is refused
// from then on, and it leaves the rooms that are not l's, as l's remote
// users do (leaveUnlinkedLocked); those who see it are told of its
// ext.remote.
func (s *Server) takeOverRemoteLocked(l *Link, u *userState) {
	if other := s.links[u.Remote.Via]; other != nil {
		other.acting.forget(u.id)
	}
	before := u.views()
	s.countRemoteLocked(u, -1)
	delete(s.linkUsers[u.Remote.Link()], u.id)
	u.Owner, u.Remote.Via = l.acting.principal.id(), ""
	s.countRemoteLocked(u, 1)
	s.indexLinkUserLocked(u)
	u.shownFrame = shownFrame{}
	s.users.Touch(u.id)
	s.notifyProfileLocked(u, nil, before)
	s.leaveRoomsLocked(u, l.keepsLocked)
}

// notRelayed reports whether the link may not relay the users of the
// server at origin (LinkOptions.NotRelayed).
func (l *Link) notRelayed(origin string) bool {
	s := l.host.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, address := range l.options.NotRelayed {
		if normalized, err := apron.NormalizeAddress(address); err == nil && normalized == origin {
			return true
		}
	}
	return false
}

// ownsLocked reports whether u is one of the link's remote users.
func (l *Link) ownsLocked(u *userState) bool {
	return u.IsRemote() && u.OwnedBy(l.acting.principal.id()) && u.Remote.Link() == l.address
}

// origin is the address of the server of the remote user key, normalized:
// the link's own for none.
func (l *Link) origin(key RemoteUserKey) (string, error) {
	if key.Server == "" {
		return l.address, nil
	}
	return apron.NormalizeAddress(key.Server)
}

// UserID returns the user_id of the link's remote user key (User), and
// reports whether the link has it.
func (l *Link) UserID(key RemoteUserKey) (string, bool) {
	origin, err := l.origin(key)
	if err != nil {
		return "", false
	}
	s := l.host.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	u := s.remoteUserLocked(remoteKey{server: origin, id: key.ID}, false)
	if u == nil {
		return "", false
	}
	return u.id, l.ownsLocked(u)
}

// Actor returns the Actor of the user userID, which the link acts as:
// one of its remote users (User), or a person's account that granted the
// link to act as it (/delegate, account.delegate), which the operator
// lets the extension do too (Config.Delegation). Each call for a user
// returns the same Actor, until the link may no longer act as it. It is
// refused, with an error that is ErrMayNotAct, for anyone else: a
// guest, a bot, another link's remote user, one it forgot, an account
// that has not granted it (ErrNotDelegated), or any account when the
// operator does not let the extension act as people
// (ErrDelegationDisabled). Each request of the Actor is checked again,
// so that one revoked since is refused.
//
// The Actor of a person's account acts with the account's rooms, scope,
// rules, and limits, in the link's rooms that the person granted it,
// but may not manage it: no account.* method, /invite-device, /delegate,
// push registration, `me`, `status`, or /avatar (its SetProfile is
// refused), and opens no connection (Connect, Conn). It does not count
// toward the account's presence (§4.5), as the person may well be away.
// What it posts is a copy of what the person wrote on the remote
// network: it carries ext.remote with the link's server, and the
// room_id, message_id, and at there that WithRemote names.
func (l *Link) Actor(ctx context.Context, userID string) (*Actor, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := l.host.s
	s.mu.RLock()
	_, err := s.mayActAsLocked(l.acting.principal, s.users.Get(userID))
	s.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	return l.acting.actor(userID), nil
}

// Delegated reports whether the link may act as the person's account
// userID now: the person granted it, the operator lets the extension act
// as people, and the account may sign in. A bridge posts as the person
// while it is so, and as their remote user otherwise.
func (l *Link) Delegated(userID string) bool {
	s := l.host.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, err := s.mayActAsLocked(l.acting.principal, s.users.Get(userID))
	return err == nil && d.grant == grantDelegated
}

// Forget forgets the link's remote user userID, such as one gone from
// the remote network, whose user_id UserID, or its Actor, gives: its
// sessions close, it leaves every room, logging each leave, and the
// server keeps nothing of it from then on, its profile, its entry in the
// store, its Actor, which is refused, its limits, and its requests kept
// for deduplication, and Stats no longer counts it, nor the link's cap
// (LinkOptions.MaxRemoteUsers). What it wrote stays, as each record
// carries a copy of its author. The remote server is where the user is
// known: User makes it again, with the same user_id, as the link writes
// as it again. Forget returns once that is stored, and does nothing for
// a user_id that is no remote user of the link's.
func (l *Link) Forget(ctx context.Context, userID string) error {
	s := l.host.s
	s.mu.Lock()
	if u := s.users.Get(userID); u != nil && l.ownsLocked(u) {
		s.forgetRemoteLocked(u)
	}
	// Its leaves are records, which a room's entry may lag behind.
	f := s.newBatchFenceLocked()
	s.unlock()
	return f.Wait(ctx)
}

// ForgetUsers forgets every remote user of the link's, of its server and
// relayed by it, as Forget does each, at once, and returns how many, once
// that is stored: such as when the remote server's link here ends for
// good, as trusted federation's does once its tokens are revoked, so that
// what the server keeps for it goes with it. A link that is only
// disconnected keeps its users, which it goes on writing as.
func (l *Link) ForgetUsers(ctx context.Context) (int, error) {
	s := l.host.s
	s.mu.Lock()
	if s.closed {
		s.unlock()
		return 0, ErrServerClosed
	}
	var forgotten []*userState
	for _, u := range s.linkUsers[l.address] {
		if !u.retired && l.ownsLocked(u) {
			forgotten = append(forgotten, u)
		}
	}
	slices.SortFunc(forgotten, func(a, b *userState) int { return strings.Compare(a.id, b.id) })
	for _, u := range forgotten {
		s.forgetRemoteLocked(u)
	}
	f := s.newBatchFenceLocked()
	s.unlock()
	return len(forgotten), f.Wait(ctx)
}

// forgetRemoteLocked forgets the remote user u (Link.Forget): its
// sessions close, it leaves every room, and what the server keeps of it
// goes (retireLocked), its link's Actor of it, and its place in the
// remote users' indexes and counts.
func (s *Server) forgetRemoteLocked(u *userState) {
	s.mustHoldLock()
	for c := range u.clients {
		if c.session != nil {
			c.session.setErr(ErrMayNotAct)
		}
		c.closeWithError(Denied("The link forgot this remote user"))
	}
	key := remoteKey{server: u.Remote.Server, id: u.Remote.UserID}
	if s.remoteIDs[key] == u.id {
		delete(s.remoteIDs, key)
	}
	delete(s.remoteFolded, strings.ToLower(u.id))
	delete(s.linkUsers[u.Remote.Link()], u.id)
	s.countRemoteLocked(u, -1)
	if l := s.links[u.Remote.Link()]; l != nil {
		l.acting.forget(u.id)
	}
	s.retireLocked(u)
}

// Revoke revokes the person's grant to the link to act as the account
// userID, if any, and returns once that is stored, as the person's
// /undelegate does: Actor, and the requests of the account's Actor, are
// refused until the person grants it again. A bridge drops a grant it no longer needs with it,
// such as once the person released the remote ID it acted as them for.
func (l *Link) Revoke(ctx context.Context, userID string) error {
	s := l.host.s
	s.mu.Lock()
	if u := s.users.Get(userID); u != nil {
		s.revokeDelegationLocked(u, l.address, l.acting.principal.id())
	}
	f := s.newFenceLocked()
	s.unlock()
	return f.Wait(ctx)
}

// RequestDelegation asks the person with the account userID to grant the
// link to act as them, as a bridge does once they proved that a remote
// ID is theirs, such as an IRC nick. The server, not the extension, words
// the ask: a ~private notice in the room roomID that names the extension
// and the remote server, quotes reason, says what the grant lets the link
// do, and where, and gives the command that grants it, /delegate
// <address>, which only the person can run. The extension observes the
// grant with Delegated.
//
// The ask goes to each connection the person has open, and returns once
// queued. With none open, it is stored, and sent at their next sign-in,
// once the link is bound then (Host.Remote), and then forgotten: so a
// person who proved a remote ID while away is asked when they are back.
// One ask waits for each link and person, the latest; one to a person
// who granted the link already, in all of its rooms, does nothing.
//
// It is refused, with ErrDelegationDisabled, when the operator does not
// let the extension act as people; and for a user that is no person's
// account, or that does not see roomID.
func (l *Link) RequestDelegation(ctx context.Context, userID, roomID, reason string) error {
	s := l.host.s
	s.mu.Lock()
	u := s.users.Get(userID)
	switch {
	case !s.delegationsLocked(l.host.name):
		s.unlock()
		return ErrDelegationDisabled
	case u == nil || !u.Account() || u.Owned():
		s.unlock()
		return fmt.Errorf("apron: %q is no person's account", userID)
	case s.visibleRoomLocked(u, roomID) == nil:
		s.unlock()
		return fmt.Errorf("apron: %s does not see room %q", userID, roomID)
	case s.grantedLocked(l, u):
		s.unlock()
		return nil
	}
	ask := users.Ask{Principal: l.acting.principal.id(), Room: roomID, Reason: truncateText(strings.TrimSpace(reason), maxAskReasonBytes), At: time.Now().UnixMilli()}
	if s.askLocked(l, u, ask) {
		if _, stored := u.Asks[l.address]; stored {
			delete(u.Asks, l.address)
			s.users.Touch(u.id)
		}
		s.unlock()
		return nil
	}
	if u.Asks == nil {
		u.Asks = make(map[string]users.Ask)
	}
	u.Asks[l.address] = ask
	s.users.Touch(u.id)
	f := s.newFenceLocked()
	s.unlock()
	return f.Wait(ctx)
}

// maxAskReasonBytes bounds the reason an ask to delegate quotes, which is
// stored with the account until it is sent.
const maxAskReasonBytes = 1000

// truncateText cuts text to at most n bytes, at a rune boundary.
func truncateText(text string, n int) string {
	if len(text) <= n {
		return text
	}
	for n > 0 && !utf8.RuneStart(text[n]) {
		n--
	}
	return text[:n]
}

// grantedLocked reports whether u granted l in every room it has now.
func (s *Server) grantedLocked(l *Link, u *userState) bool {
	d, ok := u.Delegations[l.address]
	if !ok || d.Principal != l.acting.principal.id() {
		return false
	}
	for id := range l.rooms {
		if !slices.Contains(d.Rooms, id) {
			return false
		}
	}
	return true
}

// askLocked sends the ask to u's own connections open now, and reports
// whether it reached one.
func (s *Server) askLocked(l *Link, u *userState, ask users.Ask) bool {
	var quoted strings.Builder
	for line := range strings.SplitSeq(ask.Reason, "\n") {
		quoted.WriteString("> " + line + "\n")
	}
	text := fmt.Sprintf("**%s** asks to act as you for `%s`. It says:\n\n%s\nTo let it, run `/delegate %s`. %s",
		l.host.name, l.address, quoted.String(), l.address, s.delegationScopeLocked(l))
	sent := false
	for c := range u.clients {
		if c.delegation.delegated() || c.session != nil {
			continue
		}
		c.enqueue(privateNotice(ask.Room, text))
		sent = true
	}
	return sent
}

// deliverAsksLocked sends the asks to delegate that wait for u, who has
// just signed in on c, a connection of their own, and forgets them: each
// of a link bound now by the principal that asked, in a room u still
// sees. The asks of a link that is not bound wait for a later sign-in.
func (s *Server) deliverAsksLocked(c *client) {
	u := c.user
	if len(u.Asks) == 0 || c.delegation.delegated() || c.session != nil {
		return
	}
	for _, address := range slices.Sorted(maps.Keys(u.Asks)) {
		ask := u.Asks[address]
		l := s.links[address]
		if l == nil || l.acting.principal.id() != ask.Principal {
			continue
		}
		if !s.grantedLocked(l, u) && s.visibleRoomLocked(u, ask.Room) != nil {
			s.askLocked(l, u, ask)
		}
		delete(u.Asks, address)
		s.users.Touch(u.id)
	}
	if len(u.Asks) == 0 {
		u.Asks = nil
	}
}

// delegationScopeLocked says what a grant to l lets it do, and where, as
// mayActAsLocked, delegation, and inScopeLocked enforce it, in the words
// the server's notices use.
func (s *Server) delegationScopeLocked(l *Link) string {
	var rooms []string
	for _, id := range slices.Sorted(maps.Keys(l.rooms)) {
		name := "`" + id + "`"
		if r := s.rooms.Get(id); r != nil && r.Record().Title != "" {
			name = r.Record().Title + " (`" + id + "`)"
		}
		switch l.rooms[id].Direction {
		case LinkIn:
			name += ", where it only writes"
		case LinkOut:
			name += ", where it only reads"
		}
		rooms = append(rooms, name)
	}
	where := "In no room: it cannot act as you until the link has rooms, and you allow it again."
	if len(rooms) > 0 {
		where = "Only in these rooms, and their threads: " + strings.Join(rooms, "; ") + ". There, it can read what you read, post, edit, and delete your messages, react, type, join, leave, and make threads, and run commands, all as you."
	}
	return fmt.Sprintf("%s It cannot manage your account, change your profile, avatar, or status, or register for push. `/undelegate %s` revokes it at once.",
		where, l.address)
}

// Consent. A link acts as a person's account only with two consents: the
// operator's, who lists its extension in Config.Delegation, and the
// person's own, a grant to the link, which only the person makes, in a
// request of their own that the server handles: /delegate <address> or
// account.delegate. The extension can only ask (RequestDelegation). The
// grant names the link's rooms when the person made it, which it covers
// alone (inScopeLocked), and is kept with the account until revoked: by
// the person, with /undelegate or account.delegation_revoke, or by the
// extension (Link.Revoke), which refuses the link's next request as the
// account. The link opens no connection as the person, which would be
// sent what they see beyond the link's rooms (connectSession). Signing
// the account out everywhere (Server.SignOut, account.sign_out with
// others) leaves the grant, as Slack's sign-out leaves the apps a person
// allowed: the link's Actor goes on acting as the account, which a
// server whose allowlist no longer admits the account refuses. Whether a
// link may act as the account at all is decided with its other users,
// in mayActAsLocked.

// delegableLocked is the link at address that the person on c may grant,
// or the error that says why not: c is the person's own connection, of
// an account, whose tier shows it every room, as the grant names the
// link's; and the operator lets the link's extension act as people.
func (s *Server) delegableLocked(c *client, address string) (*Link, *Error) {
	if err := s.mayDelegateLocked(c); err != nil {
		return nil, err
	}
	if s.tierOfLocked(c.user).scope != nil {
		return nil, Denied("You can let a link act as you once you see the server's other rooms")
	}
	normalized, err := apron.NormalizeAddress(address)
	if err != nil {
		return nil, invalidParams("%q is no remote server's address", address)
	}
	l := s.links[normalized]
	switch {
	case l == nil:
		return nil, invalidParams("No extension links to %s", normalized)
	case !s.delegationsLocked(l.host.name):
		return nil, Denied("This server does not let " + l.host.name + " act as people")
	}
	return l, nil
}

// mayDelegateLocked refuses a grant or a revocation on c, unless c is a
// person's own connection, of an account: not a guest's, a bot's, a
// remote user's, a restricted service token's, or a link's act as the
// person.
func (s *Server) mayDelegateLocked(c *client) *Error {
	u := c.user
	switch {
	case c.restrictedService():
		return serviceRefusal()
	case !c.delegation.manages():
		return delegateRefusal()
	case u == nil || !u.Account():
		return Denied("Sign in with an account to let a link act as you")
	case u.Owned():
		return Denied("Only a person's account lets a link act as it")
	}
	return nil
}

// grantDelegationLocked records that the person on c grants l to act as
// them, and holds c's frames until it is stored.
func (s *Server) grantDelegationLocked(c *client, l *Link) {
	u := c.user
	if u.Delegations == nil {
		u.Delegations = make(map[string]users.Delegation)
	}
	u.Delegations[l.address] = users.Delegation{Principal: l.acting.principal.id(), At: time.Now().UnixMilli(), Rooms: slices.Sorted(maps.Keys(l.rooms))}
	delete(u.Asks, l.address)
	s.users.Touch(u.id)
	c.fenceLocked()
}

// revokeDelegationLocked forgets u's grant to the link to address, if it
// is the principal's with the ID owner, or any principal's for "", and
// evicts the link's Actor of u. The link opens no connection as a person
// (connectSession), so there is none to close.
func (s *Server) revokeDelegationLocked(u *userState, address, owner string) {
	s.mustHoldLock()
	l := s.links[address]
	if d, ok := u.Delegations[address]; ok && (owner == "" || d.Principal == owner) {
		delete(u.Delegations, address)
		if len(u.Delegations) == 0 {
			u.Delegations = nil
		}
		s.users.Touch(u.id)
		if l != nil && l.revoked != nil && d.Principal == l.acting.principal.id() {
			l.revoked.add(u.id)
		}
	}
	if l != nil {
		l.acting.forget(u.id)
	}
}

// OnRevoke calls fn with the user_id of each person whose grant to the
// link ends, once the server has it: revoked by the person, with
// /undelegate or account.delegation_revoke, or by the extension
// (Revoke). A bridge so lets go of what it holds for the person, such as
// their token on its network, which it revokes there too. fn is called
// on a goroutine of its own, never two calls at once, with a context
// canceled at Shutdown, and a revocation waits for it however long it
// takes. Revocations are not stored: one the server had not handed to fn
// when it stopped, or that came before OnRevoke, is not sent again, so a
// bridge that keeps something for each person also checks Delegated for
// each at its start, as it binds the link. A link has one OnRevoke;
// another call replaces fn.
func (l *Link) OnRevoke(fn func(ctx context.Context, userID string)) {
	s := l.host.s
	s.mu.Lock()
	feed := l.revoked
	if feed == nil {
		feed = &revokeFeed{wake: make(chan struct{}, 1)}
		l.revoked = feed
	}
	s.unlock()
	if feed.fn.Swap(&fn) != nil {
		return
	}
	l.host.Go(func(ctx context.Context) {
		for {
			for _, userID := range feed.take() {
				(*feed.fn.Load())(ctx, userID)
			}
			select {
			case <-feed.wake:
			case <-ctx.Done():
				return
			}
		}
	})
}

// revokeFeed is a link's feed of revocations (OnRevoke): queue holds the
// user_ids that wait for fn, none of which it drops, as a revocation is
// rare, and one a bridge misses leaves a token behind.
type revokeFeed struct {
	mu    sync.Mutex
	queue []string
	wake  chan struct{}
	fn    atomic.Pointer[func(ctx context.Context, userID string)]
}

func (f *revokeFeed) add(userID string) {
	f.mu.Lock()
	f.queue = append(f.queue, userID)
	f.mu.Unlock()
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

func (f *revokeFeed) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	queue := f.queue
	f.queue = nil
	return queue
}

// delegateCommand runs /delegate: with an address, it grants the link to
// that remote server to act as the person who runs it, and says in a
// ~private notice what that lets it do; without, it lists their grants.
func (s *Server) delegateCommand(c *client, r *roomState, _ *apron.Body, args, _ string) (apron.CommandResult, *Error) {
	address := strings.TrimSpace(args)
	if address == "" {
		if err := s.mayDelegateLocked(c); err != nil {
			return apron.CommandResult{}, err
		}
		c.enqueue(privateNotice(r.ID(), s.delegationsNoticeLocked(c.user)))
		return apron.CommandResult{}, nil
	}
	l, err := s.delegableLocked(c, address)
	if err != nil {
		return apron.CommandResult{}, err
	}
	s.grantDelegationLocked(c, l)
	c.enqueue(privateNotice(r.ID(), fmt.Sprintf("You let **%s** act as you for `%s`. %s", l.host.name, l.address, s.delegationScopeLocked(l))))
	return apron.CommandResult{}, nil
}

// undelegateCommand runs /undelegate <address>: it revokes the person's
// grant to the link to that remote server.
func (s *Server) undelegateCommand(c *client, r *roomState, _ *apron.Body, args, _ string) (apron.CommandResult, *Error) {
	address, err := s.revokeOwnLocked(c, strings.TrimSpace(args))
	if err != nil {
		return apron.CommandResult{}, err
	}
	c.enqueue(privateNotice(r.ID(), "The link to `"+address+"` no longer acts as you."))
	return apron.CommandResult{}, nil
}

// revokeOwnLocked revokes the grant of the person on c to the link to
// address, and returns the address normalized, or the error of one they
// did not grant. It needs no reauthentication, as it only takes access
// away.
func (s *Server) revokeOwnLocked(c *client, address string) (string, *Error) {
	if err := s.mayDelegateLocked(c); err != nil {
		return "", err
	}
	normalized, err := apron.NormalizeAddress(address)
	if err != nil {
		return "", invalidParams("Usage: /undelegate <address>")
	}
	if _, ok := c.user.Delegations[normalized]; !ok {
		return "", invalidParams("You have not let %s act as you", normalized)
	}
	s.revokeDelegationLocked(c.user, normalized, "")
	c.fenceLocked()
	return normalized, nil
}

// delegationsNoticeLocked lists u's grants, for /delegate.
func (s *Server) delegationsNoticeLocked(u *userState) string {
	if len(u.Delegations) == 0 {
		return "No link acts as you. `/delegate <address>` lets one."
	}
	lines := []string{"These links act as you; `/undelegate <address>` stops one:"}
	for _, entry := range s.delegationEntriesLocked(u) {
		lines = append(lines, fmt.Sprintf("- `%s`, by %s, since %s", entry.Link, cmp.Or(entry.Extension, "a link no extension holds now"),
			time.UnixMilli(entry.Allowed).UTC().Format(time.DateOnly)))
	}
	return strings.Join(lines, "\n")
}

// delegationEntry is a link an account granted (account.delegations): its
// remote server's address, the extension that holds it, if any still
// does, and when, in Unix milliseconds.
type delegationEntry struct {
	Link      string `json:"link"`
	Extension string `json:"extension,omitempty"`
	Allowed   int64  `json:"allowed"`
}

// delegationEntriesLocked lists u's grants by address.
func (s *Server) delegationEntriesLocked(u *userState) []delegationEntry {
	list := []delegationEntry{}
	for _, address := range slices.Sorted(maps.Keys(u.Delegations)) {
		d := u.Delegations[address]
		entry := delegationEntry{Link: address, Allowed: d.At}
		if l := s.links[address]; l != nil && l.acting.principal.id() == d.Principal {
			entry.Extension = l.host.name
		}
		list = append(list, entry)
	}
	return list
}

// listDelegations answers account.delegations: the links the account
// granted, each by its remote server's address, with the extension that
// holds it and when.
func (s *Server) listDelegations(c *client, _ *server.Request, reply server.Reply[any]) *Error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := accountLocked(c); err != nil {
		return err
	}
	_ = reply.Send(map[string]any{"delegations": s.delegationEntriesLocked(c.user)})
	return nil
}

// delegate answers account.delegate: it grants the link to `link`, a
// remote server's address, to act as the account, as /delegate does, and
// answers {} once that is stored.
func (s *Server) delegate(c *client, r *server.Request, reply server.Reply[any]) *Error {
	address, err := parseString(r.Fields(), "link", required)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.unlock()
	l, err := s.delegableLocked(c, address)
	if err != nil {
		return err
	}
	s.grantDelegationLocked(c, l)
	_ = reply.Send(apron.OK{})
	return nil
}

// revokeDelegation answers account.delegation_revoke: it revokes the
// account's grant to the link to `link`, as /undelegate does, and answers
// {} once that is stored.
func (s *Server) revokeDelegation(c *client, r *server.Request, reply server.Reply[any]) *Error {
	address, err := parseString(r.Fields(), "link", required)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.unlock()
	if _, err := s.revokeOwnLocked(c, address); err != nil {
		return err
	}
	_ = reply.Send(apron.OK{})
	return nil
}

// mayDelegateFormLocked reports whether c may use /delegate: a person's
// own connection, whose tier shows them every room, on a server with a
// link whose extension the operator lets act as people.
func (s *Server) mayDelegateFormLocked(c *client) bool {
	if s.mayDelegateLocked(c) != nil || s.tierOfLocked(c.user).scope != nil {
		return false
	}
	for _, l := range s.links {
		if s.delegationsLocked(l.host.name) {
			return true
		}
	}
	return false
}

// Marking with ext:remote. The server sets remote on what a link writes,
// and on every user object of its remote users; it drops it from every
// write (clientExt, serverExtKeys), so that only the server's stands.

// remote is u's ext.remote, as its user objects and messages carry it,
// or zero for a user that is no remote user.
func (u *userState) remote() apron.Remote {
	if u.Link != "" {
		// A link's account: its server alone.
		return apron.Remote{Server: u.Link}
	}
	if !u.IsRemote() {
		return apron.Remote{}
	}
	return apron.Remote{Server: u.Remote.Server, Via: u.Remote.Via, UserID: u.Remote.UserID}
}

// userExt is the ext of u's current user objects: its own, but remote,
// which only a remote user's carries, as the server sets it
// (ext:remote), whatever a client wrote there before the server kept the
// key for itself.
func (u *userState) userExt() extObject {
	_, stale := u.Ext[apron.RemoteExt]
	marked := u.IsRemote() || u.Link != ""
	if !marked && !stale {
		return maps.Clone(u.Ext)
	}
	ext := maps.Clone(u.Ext)
	delete(ext, apron.RemoteExt)
	if marked {
		ext = ext.With(apron.RemoteExt, u.remote())
	}
	if len(ext) == 0 {
		return nil
	}
	return ext
}

// recordedExt is the ext of u's recorded user objects (from): remote
// alone, for a remote user, and none for anyone else.
func (u *userState) recordedExt() extObject {
	if !u.IsRemote() && u.Link == "" {
		return nil
	}
	return extObject{}.With(apron.RemoteExt, u.remote())
}

// remoteOf is the ext.remote that a save by c as u stamps on what it
// saves, and whether it stamps one. A new message of a remote user's
// carries its server and user_id, and one a link posts as a person who
// granted it is a copy, with the link's server and no user_id; each with
// the room_id, message_id, and at on the remote server that the write
// names (WithRemote), if any. An edit keeps the remote its message has,
// those it names replacing the stored ones, and never gives one to a
// message that has none: a link's edit of what a person wrote here
// leaves it theirs, not a copy. A save onto a tombstone, which has no
// ext, is stamped as a new message is. The server, not the request, sets
// server and user_id. Nothing is stamped on anyone else's save.
func remoteOf(c *client, u *userState, previous *roomlog.Message, named apron.Remote) (apron.Remote, bool) {
	var remote apron.Remote
	switch {
	case previous != nil && !previous.Deleted:
		stored, _ := previous.Ext.Remote()
		if stored.Server == "" || c.delegation.link() == "" {
			return apron.Remote{}, false
		}
		remote = stored
	case u.IsRemote():
		remote = u.remote()
	case c.delegation.link() != "":
		remote = apron.Remote{Server: c.delegation.link()}
	default:
		return apron.Remote{}, false
	}
	if named.RoomID != "" {
		remote.RoomID = named.RoomID
	}
	if named.MessageID != "" {
		remote.MessageID = named.MessageID
	}
	if named.At != 0 {
		remote.At = named.At
	}
	return remote, true
}

// namedRemote is the remote that a save by c names, as its request's own
// ext carries it under remote (WithRemote), when c is a link's act, and
// the link's index key of the remote message, when it has an ID: the
// room_id, message_id, and at alone, as the server sets the rest.
func namedRemote(c *client, write extObject) (apron.Remote, rooms.RemoteID) {
	link := c.delegation.link()
	if link == "" {
		return apron.Remote{}, rooms.RemoteID{}
	}
	var fields struct {
		RoomID    string         `json:"room_id"`
		MessageID string         `json:"message_id"`
		At        jsontext.Value `json:"at"`
	}
	if raw, ok := write[apron.RemoteExt]; !ok || json.Unmarshal(raw, &fields) != nil {
		return apron.Remote{}, rooms.RemoteID{}
	}
	// An at that is no time in log_id form is left out, and the rest kept.
	var at apron.LogID
	if len(fields.At) > 0 && json.Unmarshal(fields.At, &at) != nil {
		at = 0
	}
	named := apron.Remote{RoomID: fields.RoomID, MessageID: fields.MessageID, At: at}
	if named.MessageID == "" {
		return named, rooms.RemoteID{}
	}
	return named, rooms.RemoteID{Link: link, Room: named.RoomID, Message: named.MessageID}
}

// replayLocked answers a new post as u in the room roomID of the remote
// message key that the link's index has already: with the message posted
// before, its author's, or else the error that refuses it. It returns 0
// for a post that is no resend: of a remote message the index does not
// have, or has in another of the link's rooms, which is not the room of
// key's remote room, such as once the link bridges that remote room to
// another room here, which the post copies the message to, and which the
// index maps to the post from then on (Link.Find). A message in a room
// that is none of the link's, such as one moved out of them since, or in
// the room of key's remote room, is the one the network sends again.
func (s *Server) replayLocked(u *userState, roomID string, key rooms.RemoteID, replacing bool) (apron.LogID, *Error) {
	if replacing || key == (rooms.RemoteID{}) {
		return 0, nil
	}
	m := s.remoteMessageLocked(key)
	if m == nil {
		return 0, nil
	}
	if l := s.links[key.Link]; l != nil && m.RoomID() != roomID {
		if room, ok := l.roomLocked(s.rooms.Get(m.RoomID())); ok && room.Remote != key.Room {
			return 0, nil
		}
	}
	switch {
	case m.Owner() != u.id:
		return 0, Denied(fmt.Sprintf("The remote message %s of %s was posted here by another user", key.Message, key.Room))
	}
	return logIDOf(m.ID()), nil
}

// lockAs takes s.mu for a request of c, whose records name the link of
// c's act, if any (Event.Link): unlock clears it.
func (s *Server) lockAs(c *client) {
	s.mu.Lock()
	s.log.Writer = c.delegation.link()
	s.lockedAs = c
}

// writingAsLocked runs fn, whose records name the link at address, if
// not "" (Event.Link): records the server writes later for a link's act,
// such as the snapshot of its upload once written, or its live text once
// it starts.
func (s *Server) writingAsLocked(address string, fn func()) {
	previous := s.log.Writer
	s.log.Writer = address
	defer func() { s.log.Writer = previous }()
	fn()
}

// postRefusalLocked is the error that a new message by c, a remote user's
// act, would get now for its limits (admitPostLocked,
// admitLinkPostLocked), nil when it would pass, without taking from them:
// a post joins its remote user to its room first (autoJoinLocked), which
// a post refused for its limits does not.
func (s *Server) postRefusalLocked(c *client) *Error {
	if c.delegation.grant != grantOwner || !c.user.IsRemote() {
		// Joins no room (autoJoinLocked).
		return nil
	}
	if limit := s.config.MessagesPerMinute; limit > 0 && c.user.posts != nil {
		if delay := wouldWait(c.user.posts); delay > 0 {
			return RetryAfter("Too many messages; slow down", delay)
		}
	}
	if l := s.links[c.delegation.link()]; l != nil {
		return l.postRefusalLocked(c.viaAccount)
	}
	return nil
}

// postRefusalLocked is the error that a new message of the link's act
// would get now for the link's own limits, nil when it would pass, without
// taking from them: of its account's, as a remote user, when viaAccount
// is set.
func (l *Link) postRefusalLocked(viaAccount bool) *Error {
	limiters := []*rate.Limiter{l.posts}
	if viaAccount {
		limiters = append(limiters, l.accountPosts)
	}
	for _, limiter := range limiters {
		if limiter == nil {
			continue
		}
		if delay := wouldWait(limiter); delay > 0 {
			return RetryAfter("Too many messages from this link; slow down", delay)
		}
	}
	return nil
}

// wouldWait is how long one more event of limiter would wait now, without
// taking it.
func wouldWait(limiter *rate.Limiter) time.Duration {
	now := time.Now()
	reservation := limiter.ReserveN(now, 1)
	defer reservation.CancelAt(now)
	return reservation.DelayFrom(now)
}

// admitLinkPostLocked applies the link's own limits on new messages
// (LinkOptions.MessagesPerMinute, and AccountMessagesPerMinute for its
// account's) to a post by c, a link's act.
func (s *Server) admitLinkPostLocked(c *client) *Error {
	l := s.links[c.delegation.link()]
	if l == nil {
		return nil
	}
	limiters := []*rate.Limiter{l.posts}
	if c.viaAccount {
		limiters = append(limiters, l.accountPosts)
	}
	now := time.Now()
	var reserved []*rate.Reservation
	for _, limiter := range limiters {
		if limiter == nil {
			continue
		}
		reservation := limiter.ReserveN(now, 1)
		reserved = append(reserved, reservation)
		if delay := reservation.DelayFrom(now); delay > 0 {
			for _, r := range reserved {
				r.CancelAt(now)
			}
			return RetryAfter("Too many messages from this link; slow down", delay)
		}
	}
	return nil
}

// Joining remote users. A remote user's first write in a room of its
// link's, a post or a reaction, joins it to the room, also after it left,
// as ext:remote says, so that a bridge need not track who joined: and,
// in a thread, to the private rooms above it that it needs to see the
// thread. One that another user removed from the room is not joined
// again, until someone adds it: its writes there are refused, with
// ext:remote's error data "removed". A person's account is never joined
// on their behalf: joining a room is a bigger act than a post, which the
// person makes; a post as them in a room they see and have not joined is
// posted as theirs would be, without joining.

// autoJoinLocked joins u, the remote user c acts as, to the room roomID
// and the private rooms above it, before a write there, unless it is a
// member already, or another user removed it.
func (s *Server) autoJoinLocked(c *client, roomID string) *Error {
	u := c.user
	if c.delegation.grant != grantOwner || !u.IsRemote() {
		return nil
	}
	r := s.rooms.Get(roomID)
	if r == nil || s.inScopeLocked(c.delegation, u, roomID, LinkIn) != nil {
		return nil
	}
	var chain []*roomState
	for room := r; room != nil; room = room.Parent() {
		if room == r || (room.Private() && room.Member(u.id) == nil) {
			chain = append(chain, room)
		}
	}
	for _, room := range chain {
		if _, removed := u.Removed[room.ID()]; removed {
			return removedError(room.ID())
		}
	}
	for i := len(chain) - 1; i >= 0; i-- {
		if chain[i].Member(u.id) == nil && chain[i].InScope(u.MemberScope()) {
			s.joinLocked(u, chain[i])
		}
	}
	return nil
}

// removedError is the error of a remote user's write in a room another
// user removed it from, with ext:remote's error data.
func removedError(roomID string) *Error {
	return &Error{
		Code:    CodeDenied,
		Message: fmt.Sprintf("This remote user was removed from room %q", roomID),
		Data:    map[string]any{"ext": map[string]any{apron.RemoteExt: "removed"}},
	}
}

// linkMentionsLocked keeps, of the mentions of a link's act in the room
// r, those of the members of r, or of a room it is a thread of, and drops
// the others: what a remote network says is written here by a link, whose
// bridge maps the network's mentions to users here, and a mention reaches
// anyone who sees the room, even one who has not joined it (§4.9), so a
// network's user, or a bridge's mistake, would otherwise ping anyone here.
// A mention in the text is no mention (§3.5.5): body.mentions alone pings.
// Another Apron server's mentions stand (federatedLocked).
func (s *Server) linkMentionsLocked(body *apron.Body, r *roomState) {
	if len(body.Mentions) == 0 {
		return
	}
	body.Mentions = slices.DeleteFunc(body.Mentions, func(id string) bool {
		for room := r; room != nil; room = room.Parent() {
			if room.Member(id) != nil {
				return false
			}
		}
		return true
	})
	if len(body.Mentions) == 0 {
		body.Omit(apron.BodyMentions)
	}
}

// federatedLocked reports whether what the link at address writes in r
// is another Apron server's, whose mentions are its users' and stand as
// they are: the link has an account, which that server signs in as, or r
// is a room the link mirrors (LinkRoom.Hosted), whose owner wrote them.
// A remote user of such a link mentions whom it likes, as a user here
// does, and the IDs of users of the remote server that are no users here
// ping no one.
func (s *Server) federatedLocked(address string, r *roomState) bool {
	l := s.links[address]
	if l == nil {
		return false
	}
	if l.accountLocked() != nil {
		return true
	}
	room, ok := l.roomLocked(r)
	return ok && room.Hosted
}

// mirrorsLocked reports whether the link at address mirrors r
// (LinkRoom.Hosted): what it writes there is a copy of the owner's
// message, whose embeds the server keeps as the owner sent them
// (resolveEmbedsLocked). Only the extension writes as the link there,
// through its Actors, as no one signs in as a remote user, and the
// people's own writes there are taken over (Registrar.TakeOver).
func (s *Server) mirrorsLocked(address string, r *roomState) bool {
	l := s.links[address]
	if l == nil {
		return false
	}
	room, ok := l.roomLocked(r)
	return ok && room.Hosted
}

// noPushKey is the context key of a post that pushes nothing
// (WithoutPush), which only an in-process caller sets.
type noPushKey struct{}

// withoutPush reports whether the request whose context ctx is posts
// without pushing.
func withoutPush(ctx context.Context) bool {
	return ctx != nil && ctx.Value(noPushKey{}) != nil
}

// stampRemote is ext with remote under ext.remote; ext is not changed.
func stampRemote(ext extObject, remote apron.Remote) extObject {
	return ext.With(apron.RemoteExt, remote)
}

// Scope. A link acts only in its rooms (LinkOptions.Rooms), and by a
// person's grant only in those named when they granted it, so that a
// link whose options grow later does not act beyond what the person
// consented to. Every request of a link's act, its Actors' and its
// Sessions', is checked against them before it is served (linkScope),
// by the room it names, and the room of the message it names: writes
// need LinkIn, and reading history LinkOut. A link's act may also change
// its profile and status, by the delegation's rules, and nothing else:
// no room_list, nor an extension's methods, which would read or change
// what lies beyond its rooms.

// notJoined is the error of a link's act in a room it sees and is not
// in, with ext:remote's error data, which tells a mirror to stop
// mirroring the room.
func notJoined(roomID string) *Error {
	return &Error{
		Code:    CodeDenied,
		Message: fmt.Sprintf("The link does not act in room %q", roomID),
		Data:    map[string]any{"ext": map[string]any{apron.RemoteExt: "not_joined"}},
	}
}

// inScopeLocked refuses an act by d as u in the room roomID, or its
// thread, the way want says, unless d's link has the room so, and, by a
// person's grant, the person granted it there. A room that does not
// exist, or that neither the link nor u sees, is invalid_params, as an
// unknown room is, so that its ID tells nothing (§1.1); one that u sees
// outside the link's rooms, a private thread of one of them too, is
// denied with not_joined (notJoined). A room the link has, but not the
// way want says, or that the person did not grant, is denied without it:
// the link is in the room, and a mirror keeps mirroring it.
func (s *Server) inScopeLocked(d delegation, u *userState, roomID string, want Direction) *Error {
	l := s.links[d.link()]
	r := s.rooms.Get(roomID)
	var room LinkRoom
	ok := false
	if l != nil {
		room, ok = l.roomLocked(r)
	}
	switch {
	case !ok && (r == nil || s.visibleRoomLocked(u, roomID) == nil):
		return invalidParams("Unknown room %q", roomID)
	case !ok:
		return notJoined(roomID)
	case !room.Direction.covers(want):
		return Denied(fmt.Sprintf("The link does not bridge room %q that way", roomID))
	}
	switch {
	case d.grant == grantHosted && !room.Hosted:
		return Denied(fmt.Sprintf("The link applies writes as people only in the rooms it mirrors, and not in %q", roomID))
	case d.grant == grantDelegated:
		granted := u.Delegations[l.address].Rooms
		for ; r != nil && !slices.Contains(granted, r.ID()); r = r.Parent() {
		}
		if r == nil {
			return Denied(fmt.Sprintf("The person did not grant the link room %q", roomID))
		}
	}
	return nil
}

// linkScope refuses a request r of c, a link's act, that is outside the
// link's rooms (inScopeLocked).
func (s *Server) linkScope(c *client, r *server.Request) *Error {
	d := c.delegation
	fields := r.Fields()
	room := func(name string) (string, *Error) {
		id, err := parseString(fields, name, optional)
		if err != nil {
			return "", err
		}
		if id == "" && name == "room_id" && r.Method != "history" && r.Method != "room_set" {
			// As the request runs (roomFor).
			id = s.defaultRoomLocked(c.user).ID()
		}
		return id, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	u := c.user
	if d.grant == grantHosted {
		if err := s.appliedLocked(d, u, r.Method, fields); err != nil {
			return err
		}
	}
	messageRoom := func() (string, bool) {
		id, _ := parseString(fields, "message_id", optional)
		if m := s.visibleMessageLocked(u, id); m != nil {
			return m.RoomID(), true
		}
		return "", false
	}
	switch r.Method {
	case "me", "status":
		return nil
	case "message", "room_join", "room_leave", "command":
		roomID, err := room("room_id")
		if err != nil {
			return err
		}
		if err := s.inScopeLocked(d, u, roomID, LinkIn); err != nil {
			return err
		}
		if roomID, ok := messageRoom(); ok && r.Method == "message" {
			return s.inScopeLocked(d, u, roomID, LinkIn)
		}
		return nil
	case "reactions":
		if roomID, ok := messageRoom(); ok {
			return s.inScopeLocked(d, u, roomID, LinkIn)
		}
		return nil
	case "room_set":
		roomID, err := room("room_id")
		if err == nil && roomID == "" {
			roomID, err = room("parent_room_id")
		}
		if err != nil {
			return err
		}
		return s.inScopeLocked(d, u, roomID, LinkIn)
	case "history":
		roomID, err := room("room_id")
		if err != nil {
			return err
		}
		if roomID == "" {
			return Denied("A link reads the history of one of its rooms at a time")
		}
		return s.inScopeLocked(d, u, roomID, LinkOut)
	}
	return Denied("A link acts only in its rooms, and " + r.Method + " is not of a room")
}

// Typing is someone typing in one of a link's rooms (Link.OnTyping).
type Typing struct {
	// RoomID is the room, and UserID who types there.
	RoomID, UserID string
	// For is how long to show them typing, 0 when they stopped.
	For time.Duration
}

// typingFeed is a link's feed of typing (OnTyping): queue holds what
// waits for fn, and drops what does not fit, as typing that comes late
// is wrong.
type typingFeed struct {
	queue chan Typing
	fn    atomic.Pointer[func(ctx context.Context, t Typing)]
}

// typingQueue bounds the typing waiting for a link's OnTyping.
const typingQueue = 64

// OnTyping calls fn with the typing (§4.6) in each room the link sends
// out (LinkOptions.Rooms, LinkOut), once it declares CapTyping, of anyone
// but its own acts, so that a bridge shows it on its network: on a
// goroutine of its own, never two calls at once, with a context canceled
// at Shutdown. Typing is not logged, so none is sent again after a
// restart, and typing that falls behind fn is dropped. A link has one
// OnTyping; another call replaces fn.
func (l *Link) OnTyping(fn func(ctx context.Context, t Typing)) {
	s := l.host.s
	s.mu.Lock()
	feed := l.typing
	if feed == nil {
		feed = &typingFeed{queue: make(chan Typing, typingQueue)}
		l.typing = feed
	}
	s.unlock()
	if feed.fn.Swap(&fn) != nil {
		return
	}
	l.host.Go(func(ctx context.Context) {
		for {
			select {
			case t := <-feed.queue:
				(*feed.fn.Load())(ctx, t)
			case <-ctx.Done():
				return
			}
		}
	})
}

// linkRoomLocked is the room on the remote network of the link at
// address that its act writing a record of the rooms rooms was for
// (Event.LinkRoom): the Remote of the link's room the record is of, the
// room a message is in now first, for a move, or "" for none.
func (s *Server) linkRoomLocked(address string, rooms []string) string {
	l := s.links[address]
	if l == nil {
		return ""
	}
	for i := len(rooms) - 1; i >= 0; i-- {
		if room, ok := l.roomLocked(s.rooms.Get(rooms[i])); ok {
			return room.Remote
		}
	}
	return ""
}

// relayTypingLocked queues typing by the act d in the room r for the
// links that take it: those that send r out, declare CapTyping, and
// have OnTyping, but d's own.
func (s *Server) relayTypingLocked(d delegation, u *userState, r *roomState, typing apron.Typing) {
	for _, l := range s.links {
		if l.typing == nil || l.options.Capabilities&CapTyping == 0 || d.link() == l.address || !l.mayActLocked(r.ID(), LinkOut) {
			continue
		}
		select {
		case l.typing.queue <- Typing{RoomID: r.ID(), UserID: u.id, For: typing.Duration()}:
		default:
		}
	}
}

// Outbound is the rooms on the remote network that the event e goes out
// to, as a bridge sends it there, none for one the link does not send:
// it is a record of a room the link does not send out
// (LinkOptions.Rooms, LinkOut), or one the link's own act wrote for the
// remote room it would go out to (Event.Link, Event.LinkRoom), which
// came from there, or one that is from the link's remote server, or came
// through it (ext.remote's server or via): a message, or reactions, that
// another link's act wrote so, such as a remote Apron server's link
// relaying the network's users, so that two servers that bridge one
// network, and share a room, do not loop, and a join or a leave of the
// link's remote users, whoever wrote it; or one of a kind the network
// does not show (LinkOptions.Capabilities): an edit without CapEdits, a
// deletion without CapDeletes, reactions without CapReactions, a join or
// a leave without CapMemberships, and a room's record; or a message's
// record that a later deletion redacted (Event.Redacted), which the
// deletion's own event follows. It is FollowBy's
// partition for a bridge, which so sends each remote room its events in
// order, and holds up no remote room for another's, and is handed the
// remote room with each event:
//
//	r.FollowBy(link.Outbound, b.send)
//
// A record of a thread is the thread's room's, and a move goes out to the
// remote room of the room the message moved to, where it is new, which
// needs no capability; and to that of the room it left, when that is
// another of the link's rooms, as a deletion does (it needs CapDeletes):
// the message is gone from there, and the bridge deletes its copies on
// the network there (Remotes), as it does a deletion's. A move between
// two of the link's rooms goes out to both. A bridge tells the remote
// room the message left by Moved, as the message's room_id
// (DecodeMessage) is the room it moved to.
func (l *Link) Outbound(e Event) []string {
	var remotes []string
	for _, out := range l.outbound(e) {
		remotes = append(remotes, out.remote)
	}
	return remotes
}

// Moved reports whether the event e, which Outbound sends out to the
// remote room remote, moves a message out of the link's room of remote:
// the bridge deletes the message's copies there, as it does a deletion's.
// It is false for an event Outbound sends nowhere, such as a Redacted one.
func (l *Link) Moved(e Event, remote string) bool {
	for _, out := range l.outbound(e) {
		if out.remote == remote {
			return out.left
		}
	}
	return false
}

// outRoom is a remote room an event goes out to (Link.outbound), and
// whether it is the one of the room a message moved out of.
type outRoom struct {
	remote string
	left   bool
}

// recordOrigin is the ext of a record's message or user, of which
// Outbound reads where it is from (ext.remote's server and via).
type recordOrigin struct {
	Remote struct {
		Server string `json:"server"`
		Via    string `json:"via"`
	} `json:"remote"`
}

// outbound is the remote rooms that Outbound names, each with whether the
// event moves a message out of its room: that of the room it is of, or a
// message moved to, and that of the room a message moved out of.
func (l *Link) outbound(e Event) []outRoom {
	if len(e.Rooms) == 0 || e.Redacted {
		return nil
	}
	s := l.host.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	// Most events are of rooms the link does not send out, which need no
	// decoding to tell: an event goes out only to a room of its own.
	if !slices.ContainsFunc(e.Rooms, func(id string) bool {
		_, ok := l.outRoomLocked(id)
		return ok
	}) {
		return nil
	}
	roomID, want := e.Rooms[len(e.Rooms)-1], Capabilities(0)
	var from string
	// mine reports whether what a record carries is from the link's own
	// remote server, or came through it, under its address or one it
	// moved from: never sent back to it, so that two servers that bridge
	// one network, and share a room, do not loop.
	mine := func(o recordOrigin) bool {
		return l.ownLocked(o.Remote.Server) || l.ownLocked(o.Remote.Via)
	}
	// relayed reports whether a record of a message, or of reactions,
	// that some link's act wrote is from the link's own remote server
	// (mine): the rule is for what links write alone, as a message keeps
	// its ext.remote through the edits and moves of anyone here, such as
	// a person's own edit of what the link's Actor posted as them, which
	// goes out.
	relayed := func(o recordOrigin) bool {
		return e.Link != "" && mine(o)
	}
	switch e.Kind {
	case EventMessage:
		var m struct {
			RoomID    string       `json:"room_id"`
			PrevLogID string       `json:"prev_log_id"`
			Deleted   bool         `json:"deleted"`
			Ext       recordOrigin `json:"ext"`
		}
		if json.Unmarshal(e.Record, &m) != nil || relayed(m.Ext) {
			return nil
		}
		roomID = m.RoomID
		// A move's record is in both rooms' logs: the other is the room
		// it left.
		for _, id := range e.Rooms {
			if id != m.RoomID {
				from = id
			}
		}
		switch {
		case m.Deleted:
			want = CapDeletes
		case m.PrevLogID != "" && from == "":
			want = CapEdits
		}
	case EventReactions:
		var r struct {
			Reactions []struct {
				From struct {
					Ext recordOrigin `json:"ext"`
				} `json:"from"`
			} `json:"reactions"`
		}
		if json.Unmarshal(e.Record, &r) != nil {
			return nil
		}
		// Reaction sets go out unless every one is from the link's server.
		ours := true
		for _, set := range r.Reactions {
			ours = ours && relayed(set.From.Ext)
		}
		if ours {
			return nil
		}
		want = CapReactions
	case EventMembership:
		var m struct {
			Members []struct {
				User struct {
					Ext recordOrigin `json:"ext"`
				} `json:"user"`
			} `json:"members"`
		}
		if json.Unmarshal(e.Record, &m) != nil {
			return nil
		}
		// A membership is of the remote user it names, whoever wrote it,
		// such as the leaves of Forget: it never goes back to its network.
		ours := true
		for _, member := range m.Members {
			ours = ours && mine(member.User.Ext)
		}
		if ours {
			return nil
		}
		want = CapMemberships
	default:
		return nil
	}
	// echo reports whether the record came from the remote room it would
	// go out to: the link's own act wrote it there, under its address or
	// one it moved from, or in a room the server knows no remote room of,
	// which it does not send out either.
	echo := func(room LinkRoom) bool {
		return l.ownLocked(e.Link) && (e.LinkRoom == "" || e.LinkRoom == room.Remote)
	}
	if l.options.Capabilities&want != want {
		return nil
	}
	var out []outRoom
	to, in := l.outRoomLocked(roomID)
	if in && !echo(to) {
		out = append(out, outRoom{remote: to.Remote})
	}
	// The room a message left, when it is another remote room's: a move
	// by the link's own act for either room came from the network, which
	// moved it there itself.
	if left, ok := l.outRoomLocked(from); ok && from != "" && l.options.Capabilities&CapDeletes != 0 &&
		!(in && left.Remote == to.Remote) && !echo(left) && !(in && echo(to)) {
		out = append(out, outRoom{remote: left.Remote, left: true})
	}
	return out
}
