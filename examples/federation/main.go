// Command federation is a prototype of the trusted federation recipe
// (recipes/trusted_federation.md) built only from the bridge API that
// package aprond offers extensions: links (Host.Remote), remote users
// (Link.User), copies and the message index (WithRemote, Link.Find,
// Record, Remotes), delegation (Link.Actor), FollowBy with
// Link.Outbound, and package aprond/bridge. It shares a room of one Apron
// server, the owner, with another, the mirror, over the network, with no
// change to the server.
//
// It is a feasibility prototype, not a federation implementation: what it
// does differently from the recipe, and what a real implementation
// needs, is in README.md.
//
// One extension plays both roles, each server running it with its own
// address (--federation.self):
//
//   - The owner (A) lists the mirror servers it trusts
//     (--federation.mirror wss://b.example/ws). For each, it makes a bot,
//     its link account, and binds a link to the mirror's address, whose
//     remote users are the mirror's users, such as bob@b.example. An
//     admin's /federation invite wss://b.example/ws in a room shares it:
//     the bot joins it, and the admin gets an invite, an Appendix A.4 link
//     with the room and, for a mirror with no link token yet, a token of
//     the bot's, which the mirror exchanges for the link token
//     (federation.token). /federation unshare in the room, or removing
//     the bot from it, stops sharing it.
//
//   - The mirror (B): an admin's /federation connect <invite>, in a room of
//     B's, makes it the mirror room. B signs in to A as the bot, reads A's
//     log, every shared room as one, from where it stopped, then live, and
//     writes each record into the mirror room as a remote user of its link
//     to A's address, such as carol@a.example. Its own users' writes in
//     the mirror room go to A, through the method federation.act on the
//     bot's connection, which A carries out as their remote user there.
//     The mirror room stops when A stops sharing the room, when A's room
//     becomes private and the mirror room is public, or on /federation
//     unshare in it.
//
// The owner, then the mirror:
//
//	go run ./examples/federation --federation.self wss://a.example/ws \
//	  --federation.mirror wss://b.example/ws
//	go run ./examples/federation --federation.self wss://b.example/ws --delegation federation
package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aproncmd"
	"github.com/apron-chat/apron-server-go/aprond"
)

func main() { aproncmd.Main(&Federation{}) }

// Federation shares rooms between Apron servers, as their owner, their
// mirror, or both.
type Federation struct {
	Settings struct {
		Self    string   `long:"self" description:"This server's own address, such as wss://a.example/ws, which its users' remote user_ids end with on other servers"`
		Mirrors []string `long:"mirror" description:"The address of a server that may mirror this server's rooms, once an admin invites it to one (repeatable)"`
		Dial    []string `long:"dial" description:"<address>=<url>: connect to the server at address at url instead (repeatable), such as an internal URL"`
		// LinkMessagesPerMinute bounds what a mirror's users post here
		// together, as a burst refilled over a minute.
		LinkMessagesPerMinute int `long:"link-messages-per-minute" description:"The most messages a mirror's users post here together, a minute (0 for 600)"`
	}

	host *aprond.Host
	self string
	// dial maps an owner's address to the URL to connect to it at.
	dial map[string]string
	// least is the first wait before connecting again (a test shortens it).
	least time.Duration

	mu sync.Mutex
	// peers are the other servers, by their normalized address.
	peers map[string]*peer
	// bindMu serializes binding links, so that a binding never undoes a
	// later one with the rooms it read before it.
	bindMu sync.Mutex
}

// peer is another server: a mirror of this one's rooms (owner role), an
// owner of rooms this one mirrors (mirror role), or both. One link to its
// address serves both roles, as a server has one link for each address.
type peer struct {
	f       *Federation
	address string
	link    *aprond.Link

	// Owner role: the bot the mirror signs in as, and the rooms of this
	// server it shares with the mirror. Guarded by Federation.mu.
	bot        *aprond.Bot
	ownerRooms []string
	// shared is the log_id each room was last shared at, since this start.
	shared map[string]apron.LogID
	// linkToken is the ID of the bot's one link token, which the mirror
	// signs in with once it has exchanged its invite's (federation.token).
	linkToken string
	// newUsers are when the link made each remote user in the last
	// minute. Guarded by newUsersMu.
	newUsersMu sync.Mutex
	newUsers   []time.Time
	// acted are the latest edits and deletions the link carried out, as
	// <user_id>:<id> (actParams.ID), each in its slot of a ring of
	// maxActed, which the store keeps a key each of (keepActed), and by
	// their IDs; actedSeq numbers the next. Guarded by actedMu.
	actedMu    sync.Mutex
	actedRing  []string
	actedSlots map[string]int
	actedSeq   int64

	// Mirror role, nil when this server mirrors none of the peer's rooms.
	mirror *mirror
}

func (*Federation) Name() string { return "federation" }
func (f *Federation) Flags() any { return &f.Settings }
func (f *Federation) Init(r *aprond.Registrar) error {
	if f.Settings.Self == "" {
		return errors.New("set --federation.self, this server's own address")
	}
	self, err := apron.NormalizeAddress(f.Settings.Self)
	if err != nil {
		return err
	}
	f.host, f.self, f.peers, f.dial = r.Host, self, make(map[string]*peer), make(map[string]string)
	if f.least == 0 {
		f.least = time.Second
	}
	for _, pair := range f.Settings.Dial {
		address, target, ok := strings.Cut(pair, "=")
		normalized, err := apron.NormalizeAddress(address)
		if !ok || err != nil {
			return fmt.Errorf("--federation.dial %q: want <address>=<url>", pair)
		}
		f.dial[normalized] = target
	}
	// Owner role: a bot and a link for each mirror, with the rooms shared
	// with it, kept in the store.
	for _, address := range f.Settings.Mirrors {
		normalized, err := apron.NormalizeAddress(address)
		if err != nil {
			return err
		}
		p := f.peer(normalized)
		_, _ = r.Store().Get(ownerKey(normalized), &p.ownerRooms)
		_, _ = r.Store().Get(ownerTokenKey(normalized), &p.linkToken)
		if err := p.loadActed(r.Store()); err != nil {
			return err
		}
		p.bot, err = r.Bot(botID(normalized), aprond.BotOptions{
			Name:  "Link to " + hostOf(normalized),
			Scope: &aprond.RoomScope{Rooms: p.ownerRooms},
		})
		if err != nil {
			return err
		}
	}
	// Mirror role: the owners whose rooms this server mirrors.
	for _, key := range r.Store().Keys(mirrorPrefix) {
		address, ok := strings.CutSuffix(strings.TrimPrefix(key, mirrorPrefix), " token")
		if !ok {
			continue
		}
		p := f.peer(address)
		p.mirror = newMirror(f, p)
		if err := p.mirror.load(); err != nil {
			return err
		}
	}
	for _, p := range f.peers {
		if err := f.bind(p); err != nil {
			return err
		}
		if p.mirror != nil {
			p.mirror.start()
		}
	}
	r.Method("federation.act", f.act)
	r.Method("federation.token", f.token)
	r.Command(aprond.Command{
		Name: "federation", Group: aprond.GroupAdmin,
		Available: func(u aprond.User, _ aprond.Room) bool { return u.HasRole(aprond.RoleAdmin) },
		Forms: []aprond.Form{
			{Name: "federation invite", Usage: "/federation invite <address>", Uses: []string{aprond.FieldRoom}, Requires: []string{aprond.FieldRoom},
				Help: "share this room with the server at <address>, which mirrors it", Run: f.invite},
			{Name: "federation connect", Usage: "/federation connect <invite>", Uses: []string{aprond.FieldRoom}, Requires: []string{aprond.FieldRoom},
				Help: "mirror the room an invite of another server shares in this room", Run: f.connect},
			{Name: "federation unshare", Usage: "/federation unshare", Uses: []string{aprond.FieldRoom}, Requires: []string{aprond.FieldRoom},
				Help: "stop sharing this room (owner) or mirroring it (mirror)", Run: f.unshareCommand},
		},
	})
	r.FollowBy(f.partition, f.follow)
	r.OnHistory(f.history)
	return nil
}

// history lets go of what the mirrors keep of the messages whose copies
// history retention discarded here (mirror.forgetDiscarded).
func (f *Federation) history(_ context.Context, floors map[string]apron.LogID) error {
	f.mu.Lock()
	var mirrors []*mirror
	for _, p := range f.peers {
		if p.mirror != nil {
			mirrors = append(mirrors, p.mirror)
		}
	}
	f.mu.Unlock()
	for _, m := range mirrors {
		if err := m.forgetDiscarded(floors); err != nil {
			return err
		}
	}
	return nil
}

// peer returns the peer at the normalized address, made if new.
func (f *Federation) peer(address string) *peer {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.peers[address]
	if p == nil {
		p = &peer{f: f, address: address}
		f.peers[address] = p
	}
	return p
}

// bind binds (again) the link to the peer, with the rooms of both roles:
// the owner's shared rooms, where the mirror's users write here (LinkIn),
// and the mirror rooms, where the owner's records are written, and from
// which this server's users' writes go out (LinkBoth).
func (f *Federation) bind(p *peer) error {
	f.bindMu.Lock()
	defer f.bindMu.Unlock()
	f.mu.Lock()
	var options aprond.LinkOptions
	if len(p.ownerRooms) > 0 {
		options.MessagesPerMinute = cmp.Or(f.Settings.LinkMessagesPerMinute, 600)
	}
	// The remote room of a shared room is its mirror room on the peer,
	// whose room_id the owner does not keep: it names it by its own, in a
	// form no owner's room_id has, so that it is no mirror room's remote
	// room too, when the peer shares a room of the same room_id.
	for _, room := range p.ownerRooms {
		options.Rooms = append(options.Rooms, aprond.LinkRoom{Room: room, Remote: mirrorOf(room), Direction: aprond.LinkIn})
	}
	if p.mirror != nil {
		for _, share := range p.mirror.sharesLocked() {
			options.Rooms = append(options.Rooms, aprond.LinkRoom{Room: share.MirrorRoom, Remote: share.OwnerRoom, Direction: aprond.LinkBoth})
		}
		options.Capabilities = aprond.CapEdits | aprond.CapDeletes | aprond.CapReactions
	}
	f.mu.Unlock()
	link, err := f.host.Remote(p.address, options)
	if err != nil {
		return err
	}
	f.mu.Lock()
	// Binding again returns the same link: it is set once.
	if p.link == nil {
		p.link = link
	}
	f.mu.Unlock()
	return nil
}

// mirrorOf is the remote room of the owner's shared room on the link to
// a mirror (bind): its mirror room there.
func mirrorOf(room string) string { return "mirror of " + room }

// botID is the user_id of the bot the mirror at address signs in as here,
// such as link-b.example.
func botID(address string) string {
	id := "link-" + strings.NewReplacer(":", "-", "[", "", "]", "").Replace(hostOf(address))
	return strings.TrimRight(id, "-.")
}

// hostOf is the host of an address, with its port, if any.
func hostOf(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return address
	}
	return u.Host
}

// requestID is the id of a request sent for a user of this server to the
// owner: <user_id>:<id>, or its hash when longer than 128 bytes, as the
// recipe says, so that the ids of different users never collide, and one
// sent again is a duplicate there (§1.2).
func requestID(userID, id string) string {
	full := userID + ":" + id
	if len(full) <= 128 {
		return full
	}
	sum := sha256.Sum256([]byte(full))
	return "h:" + hex.EncodeToString(sum[:])
}

// Keys of the extension's store.
const (
	// ownerKey(address) holds the rooms shared with the mirror at address.
	ownerPrefix = "owner "
	// mirrorPrefix starts the keys of the mirror role: "<owner> token",
	// "<owner> room <owner room>", and the log_id of the latest record of
	// each copy applied, "<owner> seen <owner room> <message>" and
	// "<owner> reactions <owner room> <message>".
	mirrorPrefix = "mirror "
)

func ownerKey(address string) string { return ownerPrefix + address }

// ownerTokenKey(address) holds the ID of the link token of the mirror at
// address.
func ownerTokenKey(address string) string { return ownerPrefix + "token " + address }

// actedKey(address) starts the keys of the latest edits and deletions
// the link of the mirror at address carried out, one key for each slot
// of their ring (keepActed). A store before held them all in one list
// under it, which loadActed moves to the slots.
func actedKey(address string) string { return ownerPrefix + "acted " + address }

// waitFor bounds how long an outbound write waits for the owner's
// connection before its event is handed again later.
const waitFor = 10 * time.Second

// An invite's token only lets the mirror connect: right after, the mirror
// exchanges it for the link token (federation.token), of which the owner
// keeps one for each mirror, rotated when the mirror asks again, after
// half its lifetime. So a bot's tokens stay few (at most 10 are valid).
const (
	inviteLifetime = 7 * 24 * time.Hour
	linkLifetime   = 365 * 24 * time.Hour
	// linkOverlap is how long a rotated link token keeps signing in.
	linkOverlap = time.Hour
)

// maxUserIDBytes bounds a mirror's user_id, and newUsersPerMinute the
// remote users a mirror makes here in a minute.
const (
	maxUserIDBytes    = 64
	newUsersPerMinute = 60
)

var errNoConnection = errors.New("federation: not connected to the owner")
