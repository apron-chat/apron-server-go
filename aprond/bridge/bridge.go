// Package bridge is what a bridge to a network that does not speak Apron
// needs besides what package aprond enforces (SERVER.md, "Bridging a
// network"): proof that an ID on the remote network is a person's here,
// and the choice, for each message from the remote network, of whom to
// post it as: the person, once they proved the ID and granted the
// bridge's link to act as them, or else the ID's remote user.
//
// The server owns what must hold whatever a bridge does: who a link may
// act as, the person's consent and its revocation, and the ext.remote
// that marks what the link writes (aprond.Link). This package is the
// bridge's side, which a bridge may write otherwise, such as with its
// network's own proof of an account: NickServ's (WHOIS 330), or IRCv3's
// account-tag. Claims takes a proof of either kind, a code said on the
// remote network as the ID (Start, Prove), or one the bridge made itself
// (Confirm), and asks for the grant only after it, so that no grant waits
// on a proof that never comes.
package bridge

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/apron-chat/apron-server-go/aprond"
)

// CodeLifetime is how long a code that Start gives proves its ID.
const CodeLifetime = 10 * time.Minute

// claimPrefix starts the store keys of a link's claims: claim, the link's
// address, and a space, then the remote ID lowercased.
const claimPrefix = "claim "

// Claims are the IDs on a link's remote network that people here proved
// theirs, kept in the extension's store (aprond.Host.Store), and the
// proofs under way. Claims is safe for concurrent use.
type Claims struct {
	host *aprond.Host
	link *aprond.Link

	mu      sync.Mutex
	pending map[string]pending
}

// pending is a claim that waits for its code: the person who claims, the
// room they asked in, where the server asks them for the grant, the code,
// and when it expires.
type pending struct {
	userID, roomID, code string
	expires              time.Time
}

// New returns the claims of the link, which the extension of host holds.
func New(host *aprond.Host, link *aprond.Link) *Claims {
	return &Claims{host: host, link: link, pending: make(map[string]pending)}
}

// key is the store key of the claim of remoteID: IDs are told apart
// ignoring case, as the remote users' are (aprond.Link.User).
func (c *Claims) key(remoteID string) string {
	return claimPrefix + c.link.Address() + " " + strings.ToLower(remoteID)
}

// Start begins the person userID's claim of remoteID, which they make in
// the room roomID, and returns the code to say on the remote network as
// remoteID within CodeLifetime, such as in an IRC channel the bridge
// reads (Prove). A later Start of the same ID replaces it.
func (c *Claims) Start(userID, roomID, remoteID string) string {
	code := rand.Text()[:10]
	c.mu.Lock()
	c.pending[strings.ToLower(remoteID)] = pending{userID: userID, roomID: roomID, code: code, expires: time.Now().Add(CodeLifetime)}
	c.mu.Unlock()
	return code
}

// Prove takes text that remoteID said on the remote network, and reports
// whether it was the code of a claim under way of remoteID: then the
// claim is proved (Confirm), and the person it was proved for returned.
// A wrong or expired code proves nothing, and a matching one proves once.
func (c *Claims) Prove(ctx context.Context, remoteID, text string) (userID string, ok bool, err error) {
	key := strings.ToLower(remoteID)
	c.mu.Lock()
	p, found := c.pending[key]
	ok = found && p.code == strings.TrimSpace(text) && time.Now().Before(p.expires)
	if ok || (found && !time.Now().Before(p.expires)) {
		delete(c.pending, key)
	}
	c.mu.Unlock()
	if !ok {
		return "", false, nil
	}
	return p.userID, true, c.Confirm(ctx, remoteID, p.userID, p.roomID)
}

// Confirm records that remoteID is the person userID's, as a proof the
// bridge made shows, such as Prove's code or the remote network's own
// account of the ID, and, unless the person granted the link already,
// asks them to (aprond.Link.RequestDelegation) in the room roomID. An ask
// that finds them with no connection open fails with
// aprond.ErrNotConnected, and the claim stands: the bridge can ask again.
func (c *Claims) Confirm(ctx context.Context, remoteID, userID, roomID string) error {
	if err := c.host.Store().Put(c.key(remoteID), userID); err != nil {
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
	ok, err := c.host.Store().Get(c.key(remoteID), &userID)
	return userID, ok && err == nil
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
	if err := c.host.Store().Delete(c.key(remoteID)); err != nil {
		return err
	}
	for _, key := range c.host.Store().Keys(claimPrefix + c.link.Address() + " ") {
		var owner string
		if ok, _ := c.host.Store().Get(key, &owner); ok && owner == userID {
			return nil
		}
	}
	return c.link.Revoke(ctx, userID)
}

// Actor is whom to post what remoteID says on the remote network as: the
// person who proved it theirs, while they let the link act as them, or
// else remoteID's remote user (aprond.Link.User), made with options if it
// is new, and person is set when it is the person.
func (c *Claims) Actor(ctx context.Context, remoteID string, options aprond.RemoteUserOptions) (actor *aprond.Actor, person bool, err error) {
	if owner, ok := c.Owner(remoteID); ok && c.link.Delegated(owner) {
		if actor, err := c.link.Actor(ctx, owner); err == nil {
			return actor, true, nil
		}
		// Revoked since: the remote user posts.
	}
	actor, err = c.link.User(ctx, remoteID, options)
	return actor, false, err
}
