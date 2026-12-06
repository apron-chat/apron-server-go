// Package bridge is what a bridge to a network that does not speak Apron
// needs besides what package aprond enforces (SERVER.md, "Bridging a
// network"): proof that an ID on the remote network is a person's here
// (Claims); and the parts each bridge writes otherwise, which its
// examples share: sending out to the network in order, throttled, and
// once (Outbox, Reconnect), naming the people here there (Identities),
// the mentions in a message's text in the network's form (MapMentions),
// whom the network's text mentions, by a convention of its own
// (Mentioner, AtMentions),
// and the network's limits on what a message is (Split, Quote,
// EditSuffix, Unchanged).
//
// The server owns what must hold whatever a bridge does: who a link may
// act as, the person's consent and its revocation, and the ext.remote
// that marks what the link writes (aprond.Link). Claims is the bridge's
// side of a person's consent, which a bridge may write otherwise, such
// as with its network's own proof of an account: NickServ's (WHOIS 330),
// or IRCv3's account-tag. It takes a proof of any kind: a code said on
// the remote network as the ID (Start, Prove), a sign-in to the network
// that names the ID at its end, such as OAuth's (Begin, Complete), or one
// the bridge made itself (Confirm); and asks for the grant only after it,
// so that no grant waits on a proof that never comes.
//
// The IDs it takes are the network's exact IDs of its users, as
// aprond.Link.User takes them, and only those the network authenticates:
// an IRC account, which its owner signs in to, and never a bare nick,
// which anyone may take once its holder leaves, and so would be taken
// with the claim of the person who held it, and their grant.
package bridge

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/apron-chat/apron-server-go/aprond"
)

// CodeLifetime is how long a claim under way waits for its proof: a code
// that Start gives, or a sign-in that Begin starts.
const CodeLifetime = 10 * time.Minute

// The store keys of a link's claims, each its prefix, the link's
// address, and a space: claimPrefix then the remote ID, for a
// proved one; codePrefix then the remote ID, for one that
// waits for its code (Start); and statePrefix then the state, for one
// that waits for its sign-in's end (Begin).
const (
	claimPrefix = "claim "
	codePrefix  = "claim-code "
	statePrefix = "claim-state "
)

// Claims are the IDs on a link's remote network that people here proved
// theirs, kept in the extension's store (aprond.Host.Store), and the
// proofs under way, kept there too, so that a restart loses none. Claims
// is safe for concurrent use.
//
// A remote ID is the user's exact ID on the link's own network, as
// aprond.Link.User takes it (aprond.RemoteUserKey.ID, with no Server),
// and one the network authenticates, such as an IRC account,
// Slack's team and user IDs, or a webhook network's user that its secret
// vouches for: a claim gives the person all that the ID says there from
// then on, so an ID that anyone can take, such as an IRC nick of no
// account, is never claimed, as whoever takes it later would post as the
// person. The bridge decides which IDs are so; Claims takes what it is
// given. A user the link relays from another server
// (aprond.RemoteUserKey.Server) is no remote ID: no one claims it, and
// no claim acts as it.
type Claims struct {
	host *aprond.Host
	link *aprond.Link

	// mu makes each proof take its claim under way once.
	mu sync.Mutex
}

// pending is a claim under way: the person who claims, the room they
// asked in, where the server asks them for the grant, the code, if any,
// and when it expires, in Unix milliseconds.
type pending struct {
	UserID  string `json:"user_id"`
	RoomID  string `json:"room_id"`
	Code    string `json:"code,omitempty"`
	Expires int64  `json:"expires"`
}

func (p pending) expired() bool { return time.Now().UnixMilli() >= p.Expires }

// New returns the claims of the link, which the extension of host holds.
func New(host *aprond.Host, link *aprond.Link) *Claims {
	return &Claims{host: host, link: link}
}

// key is the store key of the link's entry of kind prefix for id: a
// remote ID as the bridge gives it, case and all, the exact ID of its
// remote user (aprond.Link.User), which a bridge to a network that tells
// IDs apart ignoring case, such as IRC's accounts, folds itself.
func (c *Claims) key(prefix, id string) string {
	return prefix + c.link.Address() + " " + id
}

// begin keeps a claim under way under key, and lets go of those that
// expired, of any kind, so that abandoned ones do not pile up.
func (c *Claims) begin(key string, p pending) error {
	kv := c.host.Store()
	for _, prefix := range []string{codePrefix, statePrefix} {
		for _, other := range kv.Keys(c.key(prefix, "")) {
			var old pending
			if ok, err := kv.Get(other, &old); ok && (err != nil || old.expired()) {
				_ = kv.Delete(other)
			}
		}
	}
	return kv.Put(key, p)
}

// take returns the claim under way under key, and lets go of it, if it
// is there and has not expired and accept takes it.
func (c *Claims) take(key string, accept func(pending) bool) (pending, bool) {
	kv := c.host.Store()
	c.mu.Lock()
	defer c.mu.Unlock()
	var p pending
	if ok, err := kv.Get(key, &p); !ok || err != nil {
		return pending{}, false
	}
	if p.expired() {
		_ = kv.Delete(key)
		return pending{}, false
	}
	if !accept(p) {
		return pending{}, false
	}
	return p, kv.Delete(key) == nil
}

// Start begins the person userID's claim of remoteID, which they make in
// the room roomID, and returns the code to say on the remote network as
// remoteID within CodeLifetime, such as in an IRC channel the bridge
// reads (Prove). A later Start of the same ID replaces it.
func (c *Claims) Start(userID, roomID, remoteID string) (code string, err error) {
	code = rand.Text()[:10]
	p := pending{UserID: userID, RoomID: roomID, Code: code, Expires: time.Now().Add(CodeLifetime).UnixMilli()}
	if err := c.begin(c.key(codePrefix, remoteID), p); err != nil {
		return "", err
	}
	return code, nil
}

// Prove takes text that remoteID said on the remote network, and reports
// whether it was the code of a claim under way of remoteID: then the
// claim is proved (Confirm), and the person it was proved for returned.
// A wrong or expired code proves nothing, and a matching one proves once.
func (c *Claims) Prove(ctx context.Context, remoteID, text string) (userID string, ok bool, err error) {
	code := strings.TrimSpace(text)
	p, ok := c.take(c.key(codePrefix, remoteID), func(p pending) bool {
		return code != "" && subtle.ConstantTimeCompare([]byte(p.Code), []byte(code)) == 1
	})
	if !ok {
		return "", false, nil
	}
	return p.UserID, true, c.Confirm(ctx, remoteID, p.UserID, p.RoomID)
}

// Begin begins the person userID's claim of an ID on the remote network
// that a sign-in there names at its end, such as Sign in with Slack's,
// which they start in the room roomID, and returns the state to carry
// through it, such as OAuth's state parameter, which Complete takes
// within CodeLifetime. It is the state alone that ties the sign-in's end
// to the person, so it is random, and proves once.
func (c *Claims) Begin(userID, roomID string) (state string, err error) {
	state = rand.Text()
	p := pending{UserID: userID, RoomID: roomID, Expires: time.Now().Add(CodeLifetime).UnixMilli()}
	if err := c.begin(c.key(statePrefix, state), p); err != nil {
		return "", err
	}
	return state, nil
}

// ErrUnknownState is the error of Complete with a state that Begin did
// not give, or that expired, or that completed a claim already.
var ErrUnknownState = errors.New("bridge: no sign-in waits for this state; it expired, or was used")

// Complete ends the claim that Begin gave state for: the sign-in proved
// that remoteID is the person's, as the remote network said at its end,
// which the bridge asked it itself, such as with the code OAuth's
// redirect brought. It records the claim and asks for the grant
// (Confirm), and returns the person.
func (c *Claims) Complete(ctx context.Context, state, remoteID string) (userID string, err error) {
	if state == "" || strings.ContainsAny(state, " \n") {
		return "", ErrUnknownState
	}
	p, ok := c.take(c.key(statePrefix, state), func(pending) bool { return true })
	if !ok {
		return "", ErrUnknownState
	}
	return p.UserID, c.Confirm(ctx, remoteID, p.UserID, p.RoomID)
}

// Confirm records that remoteID is the person userID's, as a proof the
// bridge made shows, such as Prove's code or the remote network's own
// account of the ID, and, unless the person granted the link already,
// asks them to (aprond.Link.RequestDelegation) in the room roomID, at once
// or, when they have no connection open, at their next sign-in.
func (c *Claims) Confirm(ctx context.Context, remoteID, userID, roomID string) error {
	if err := c.host.Store().Put(c.key(claimPrefix, remoteID), userID); err != nil {
		return err
	}
	if c.link.Delegated(userID) {
		return nil
	}
	return c.link.RequestDelegation(ctx, userID, roomID,
		"You proved that "+remoteID+" on "+c.link.Address()+" is you. Once you let it, what "+remoteID+" says there is posted here as you, not as "+remoteID+"'s remote user.")
}

// Owner is the person who proved remoteID theirs, if anyone did.
func (c *Claims) Owner(remoteID string) (userID string, ok bool) {
	ok, err := c.host.Store().Get(c.key(claimPrefix, remoteID), &userID)
	return userID, ok && err == nil
}

// IDs are the remote IDs the person userID proved theirs, sorted.
func (c *Claims) IDs(userID string) []string {
	kv := c.host.Store()
	prefix := c.key(claimPrefix, "")
	var ids []string
	for _, key := range kv.Keys(prefix) {
		var owner string
		if ok, _ := kv.Get(key, &owner); ok && owner == userID {
			ids = append(ids, strings.TrimPrefix(key, prefix))
		}
	}
	return ids
}

// ErrNotClaimed is the error of a release of an ID that the person has
// not proved theirs.
var ErrNotClaimed = errors.New("bridge: the ID is not claimed by this person")

// Release ends the person userID's claim of remoteID, which then posts as
// its remote user again, and revokes the link's grant to act as them once
// they claim no other ID, as the bridge needs it no more.
func (c *Claims) Release(ctx context.Context, remoteID, userID string) error {
	if owner, ok := c.Owner(remoteID); !ok || owner != userID {
		return ErrNotClaimed
	}
	if err := c.host.Store().Delete(c.key(claimPrefix, remoteID)); err != nil {
		return err
	}
	if len(c.IDs(userID)) > 0 {
		return nil
	}
	return c.link.Revoke(ctx, userID)
}

// Actor is whom to post what remoteID says on the remote network as: the
// person who proved it theirs, while they let the link act as them, or
// else remoteID's remote user (aprond.Link.User), of the link's own
// network, made with options if it is new, and person is set when it is
// the person. A user the link relays from another server is never a
// claim's: the bridge makes it with aprond.Link.User and its server.
func (c *Claims) Actor(ctx context.Context, remoteID string, options aprond.RemoteUserOptions) (actor *aprond.Actor, person bool, err error) {
	if owner, ok := c.Owner(remoteID); ok && c.link.Delegated(owner) {
		if actor, err := c.link.Actor(ctx, owner); err == nil {
			return actor, true, nil
		}
		// Revoked since: the remote user posts.
	}
	actor, err = c.link.User(ctx, aprond.RemoteUserKey{ID: remoteID}, options)
	return actor, false, err
}
