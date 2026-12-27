// Package federation is trusted federation between Apron servers, as
// apron's recipes/trusted_federation.md has it, with the draft extension
// ext:remote: an extension of aprond, named remote, which is off until
// --remote.self names this server's address.
//
// One server, the owner, hosts a room; another, the mirror, shows it to
// its own users and passes their writes to the owner. A server plays
// either role, for each room, and both at once.
//
// The owner's side is mostly aprond's own (link.go, linkaccount.go): for
// each mirror server, a link bound to its address (Host.Remote), with an
// account the mirror signs in as (Link.Account), which an admin's invite
// joins to a room (Link.Share). The server makes the account's requests
// with ext.remote.user_id act as the mirror's users, and limits it to the
// rooms it has joined. Here: the commands, and which links exist.
//
// Either server makes a link's token, in an invite, and either server
// connects (links.go): the owner's /remote invite, which binds the link
// to the address of its first sign-in, and which the mirror uses with
// /remote connect; or the mirror's /remote accept, which the owner uses
// with /remote connect in the room to share, and then connects to the
// mirror, signed in there as the link's account here
// (Link.DialAccount). The mirror turns such a connection around
// (server.Conn.Swap), and reads on it as on one it opened.
//
// The mirror's side is here (mirror.go, apply.go, forward.go): a
// connection to each owner as its link, which reads the owner's log, every
// shared room as one, and writes each record into the mirror rooms, as
// the owner's users' remote users and as the mirror's own users, through
// the mirror's link to the owner, whose rooms here are hosted
// (LinkRoom.Hosted), as its own users only what they sent (Link.ApplyAs).
// It takes over its users' writes in a mirror room
// (Registrar.TakeOver), sends each to the owner, and answers with the copy
// once the owner's record of it arrives, or with the owner's error. It
// sends its users' joins, leaves, and names in the background, and sleeps
// between writes when the owner offers it a webhook (wake.go), on a
// connection it opened.
package federation

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond"
)

// Name is the extension's name, which its settings' flags start with
// (--remote.self).
const Name = "remote"

// Settings are the extension's settings, which aproncmd reads as the flags
// --remote.self, --remote.linger, --remote.dial, and
// --remote.mirror-messages.
type Settings struct {
	Self   string        `long:"self" description:"This server's address as other Apron servers dial it, such as wss://chat.example/ws: turns on trusted federation, rooms this server hosts for other servers' mirrors and rooms it mirrors, which admins share with /remote"`
	Linger time.Duration `long:"linger" default:"30s" description:"How long a mirror's connection to a room's owner stays open with nothing to do before it closes, when the owner offers a webhook to wake it; 0 stays connected"`
	Dial   []string      `long:"dial" description:"Where to dial a server, as address=url, such as wss://a.example/ws=ws://10.0.0.5:8080/ws, behind a proxy or in tests; repeat for more"`
	// MirrorMessages bounds the new messages each mirror posts here a
	// minute, as all its users together (LinkOptions.
	// AccountMessagesPerMinute); 0 for no bound but each user's own.
	MirrorMessages int `long:"mirror-messages" default:"600" description:"How many new messages a mirror of this server's rooms may post here a minute, as all its users together, beyond each user's own limit; 0 for no bound"`
}

// Federation is the extension. Its zero value, with Settings set, is ready
// to add to a server.
type Federation struct {
	Settings Settings

	host *aprond.Host
	// self is this server's address, normalized; selfHost its host and
	// port, as user_ids of this server's users on others end with; and
	// wakeBase the origin owners call its webhooks at.
	self, selfHost, wakeBase string
	dial                     map[string]string
	// least is the least wait before connecting again; within is how
	// long a write sent to an owner waits for the owner's record, and
	// waitConn for a connection.
	least, within, waitConn time.Duration

	// bindMu is held while a link sign-in is answered (linkAuth).
	bindMu sync.Mutex

	mu sync.Mutex
	// peers are the servers this one links to, by address; rooms the
	// mirror rooms and threads here, stopped ones too, by room_id.
	peers map[string]*peer
	rooms map[string]*share
}

// New returns the extension, with its settings' defaults, which its
// flags have too: a linger of 30 seconds, and 600 messages a minute from
// each mirror. Set Settings.Self to turn it on.
func New() *Federation {
	return &Federation{Settings: Settings{Linger: 30 * time.Second, MirrorMessages: 600}}
}

func (*Federation) Name() string { return Name }

// Flags are the extension's settings, which aproncmd parses as flags and
// reads from the config file's table [remote].
func (f *Federation) Flags() any { return &f.Settings }

// peer is a server this one links to: a mirror of rooms of this server's
// (owner role), whose link has an account, and an owner of rooms this
// server mirrors (mirror role), or both, through one link.
type peer struct {
	address string
	// host is the address's host and port, as its users' user_ids here
	// end with.
	host string
	link *aprond.Link
	// account is the link's account, which the mirror signs in as, nil
	// for an owner whose mirror this server is alone.
	account *aprond.Bot
	mirror  *mirror
	// dialing stops the connection this server keeps to the mirror, as
	// its owner (dialMirror), nil for none; dialToken is its token.
	dialing   context.CancelFunc
	dialToken string
}

// Store keys. Addresses hold no space.
const (
	keyLink   = "link "   // + address: the owner role's link to a mirror
	keyMirror = "mirror " // + address: the mirror role's state for an owner
)

func (f *Federation) Init(r *aprond.Registrar) error {
	if f.Settings.Self == "" {
		return nil
	}
	self, err := apron.NormalizeAddress(f.Settings.Self)
	if err != nil {
		return fmt.Errorf("--remote.self: %w", err)
	}
	parsed, _ := url.Parse(self)
	if parsed.Scheme != "ws" && parsed.Scheme != "wss" {
		return fmt.Errorf("--remote.self: %q is no ws: or wss: address", self)
	}
	f.self, f.selfHost = self, hostOf(self)
	f.wakeBase = "https://" + parsed.Host
	if parsed.Scheme == "ws" {
		f.wakeBase = "http://" + parsed.Host
	}
	f.host = r.Host
	f.dial = make(map[string]string)
	for _, pair := range f.Settings.Dial {
		address, target, ok := strings.Cut(pair, "=")
		normalized, err := apron.NormalizeAddress(address)
		if !ok || err != nil || target == "" {
			return fmt.Errorf("--remote.dial %q: use address=url", pair)
		}
		f.dial[normalized] = target
	}
	f.least = cmp.Or(f.least, time.Second)
	f.within = cmp.Or(f.within, 10*time.Second)
	f.waitConn = cmp.Or(f.waitConn, 5*time.Second)
	f.peers, f.rooms = make(map[string]*peer), make(map[string]*share)
	kv := r.Store()
	for _, key := range kv.Keys(keyLink) {
		p := f.peerLocked(strings.TrimPrefix(key, keyLink))
		if err := f.bind(p); err != nil {
			return err
		}
		if p.account, err = p.link.Account(r.Context(), aprond.LinkAccountOptions{}); err != nil {
			return err
		}
	}
	for _, key := range kv.Keys(keyMirror) {
		p := f.peerLocked(strings.TrimPrefix(key, keyMirror))
		m, err := loadMirror(f, p)
		if err != nil {
			return err
		}
		p.mirror = m
		if err := f.bind(p); err != nil {
			return err
		}
	}
	var dials []*peer
	for _, key := range kv.Keys(keyDial) {
		p := f.peers[strings.TrimPrefix(key, keyDial)]
		var token string
		if _, err := kv.Get(key, &token); err != nil {
			return err
		}
		if p != nil && p.account != nil && token != "" {
			p.dialToken = token
			dials = append(dials, p)
		}
	}
	r.LinkAuth(f.linkAuth)
	r.Command(aprond.Command{
		Name:      "remote",
		Usage:     "/remote invite | accept | connect <invite> | unshare | list | revoke <address>",
		Help:      "Share this room with another Apron server, or mirror one of its rooms (admins)",
		Available: func(u aprond.User, _ aprond.Room) bool { return u.HasRole(aprond.RoleAdmin) },
		Run:       f.command,
	})
	r.TakeOver(f.takeOver)
	r.Follow(f.follow)
	r.OnHistory(f.retained)
	r.OnProfile(f.profileChanged)
	r.Handle("POST "+wakePath+"{key}", wakeHandler{f})
	for _, p := range f.peers {
		if p.mirror != nil {
			p.mirror.start()
		}
	}
	for _, p := range dials {
		token := p.dialToken
		p.dialToken = ""
		f.dialMirror(p, token)
	}
	return nil
}

// peerLocked is the peer at address, made if new; f.mu is held, or Init
// runs.
func (f *Federation) peerLocked(address string) *peer {
	p := f.peers[address]
	if p == nil {
		p = &peer{address: address, host: hostOf(address)}
		f.peers[address] = p
	}
	return p
}

// peer is the peer at address, made if new.
func (f *Federation) peer(address string) *peer {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.peerLocked(address)
}

// bind binds the link to p's address with the mirror rooms and threads of
// p's that mirror now, each hosted, so that the link acts in them as
// anyone; an owner role's rooms are its account's, which need no binding.
func (f *Federation) bind(p *peer) error {
	f.mu.Lock()
	var rooms []aprond.LinkRoom
	if m := p.mirror; m != nil {
		for _, s := range m.shares {
			if !s.Stopped {
				rooms = append(rooms, aprond.LinkRoom{Room: s.MirrorRoom, Remote: s.OwnerRoom, Direction: aprond.LinkIn, Hosted: true})
			}
		}
	}
	f.mu.Unlock()
	slices.SortFunc(rooms, func(a, b aprond.LinkRoom) int { return strings.Compare(a.Room, b.Room) })
	// A mirror's account posts at most MirrorMessages a minute, as all
	// the remote users it makes; and none as this server's own users.
	link, err := f.host.Remote(p.address, aprond.LinkOptions{Rooms: rooms, AccountMessagesPerMinute: f.Settings.MirrorMessages, NotRelayed: []string{f.self}})
	if err != nil {
		return err
	}
	// Remote returns the same link each time: it is set once, before
	// anything reads it unlocked, and never written again.
	f.mu.Lock()
	if p.link != link {
		p.link = link
	}
	f.mu.Unlock()
	return nil
}

// command is /remote, which only admins run.
func (f *Federation) command(ctx context.Context, call *aprond.CommandCall) (map[string]any, error) {
	if !call.User.HasRole(aprond.RoleAdmin) {
		return nil, aprond.Denied("Only an admin shares rooms with other servers")
	}
	verb, arg, _ := strings.Cut(call.Args, " ")
	arg = strings.TrimSpace(arg)
	switch verb {
	case "invite":
		return nil, f.invite(ctx, call, arg)
	case "accept":
		return nil, f.acceptCommand(call, arg)
	case "connect":
		return nil, f.connect(ctx, call, arg)
	case "unshare":
		return nil, f.unshare(ctx, call)
	case "list":
		call.Notice(f.list())
		return nil, nil
	case "revoke":
		return nil, f.revoke(ctx, call, arg)
	}
	return nil, call.UsageError("")
}

// hostOf is the host of an address, with its port, if any, as user_ids of
// its users end with: b.example of wss://b.example/ws.
func hostOf(address string) string {
	probe, err := apron.RemoteUserID("x", address)
	if err != nil {
		parsed, _ := url.Parse(address)
		if parsed != nil {
			return parsed.Host
		}
		return address
	}
	_, host, _ := strings.Cut(probe, "@")
	return host
}

// maxRequestID bounds the request ids a mirror sends an owner.
const maxRequestID = 128

// requestID is the id of a request of the user userID's on the owner,
// from the user's own request id: <user_id>:<id>, or, past 128 bytes, a
// hash of it, which a resend repeats, so that the ids of different users
// never collide, and a resend is a duplicate (§1.2).
func requestID(userID, id string) string {
	full := userID + ":" + id
	if len(full) <= maxRequestID {
		return full
	}
	sum := sha256.Sum256([]byte(full))
	return "h:" + base64.RawURLEncoding.EncodeToString(sum[:])
}

// remoteReason is the reason ext:remote gives an error, such as
// not_joined or removed, "" for none.
func remoteReason(err error) string {
	e, ok := errors.AsType[*apron.Error](err)
	if !ok || e.Data == nil {
		return ""
	}
	var data struct {
		Ext struct {
			Remote string `json:"remote"`
		} `json:"ext"`
	}
	if e.DecodeData(&data) != nil {
		return ""
	}
	return data.Ext.Remote
}

// refusal reports whether err is an error reply that the same request
// would get again: an Apron error but retry_after and internal_error, and
// not the error of a connection that ended.
func refusal(err error) bool {
	e, ok := errors.AsType[*apron.Error](err)
	return ok && e.Code != apron.CodeRetryAfter && e.Code != apron.CodeInternalError && !errors.Is(err, apron.ErrClosed)
}
