package federation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond"
)

// The owner's side: /remote invite makes an invite to share a room, with
// a new token, which binds the link to the address of its first sign-in
// (linkAuth): it makes the link for that address, with its account, if
// there is none, joins it to the room (Link.Share), and adopts the token
// as the account's (Bot.AdoptToken). /remote connect with a mirror's
// invite (links.go) does the same at once, for the invite's address, and
// connects to the mirror. aprond does the rest: the account's requests as
// the mirror's users, its scope, its webhook.

// tokenLifetime is how long a link's token signs in: the recipe's link
// token is never rotated, and each server keeps the latest it used.
const tokenLifetime = 10 * 365 * 24 * time.Hour

// inviteLifetime is how long an invite of /remote invite or /remote
// accept waits for its first sign-in.
const inviteLifetime = 7 * 24 * time.Hour

// keptTokens is how many tokens a link's account keeps, the newest: each
// invite brings one, and a few earlier ones keep working, for invites
// still on their way.
const keptTokens = 4

// pendingInvite is an invite of /remote invite (Room) or /remote accept
// (no Room) that no server signed in with yet: by whom, and when.
type pendingInvite struct {
	Room    string    `json:"room,omitempty"`
	By      string    `json:"by"`
	Created time.Time `json:"created"`
}

// invite is /remote invite in a room this server hosts: an invite with a
// new token, which the server that signs in with it first, a mirror,
// binds to its address.
func (f *Federation) invite(_ context.Context, call *aprond.CommandCall, arg string) error {
	switch {
	case arg != "":
		return call.UsageError("/remote invite takes no address: the server that signs in with the invite first is the one it shares the room with")
	case f.mirrors(call.Room.ID):
		return aprond.InvalidParams("This room mirrors another server's room: only its owner shares it")
	}
	token := aprond.NewLinkToken()
	if err := f.host.Store().Put(keyInvite+tokenKey(token), pendingInvite{Room: call.Room.ID, By: call.User.ID, Created: time.Now()}); err != nil {
		return err
	}
	invite := apron.Link{Server: f.self, Room: call.Room.ID, Token: token}.Apron()
	call.Notice(fmt.Sprintf("An admin of the server to share this room with runs `/remote connect` with this invite there. The first server that connects with it signs in as this server's link for that server: keep it secret, and give it only to the server it is for.\n\n`%s`", invite))
	return nil
}

// share shares the room roomID with the server of p, the link's mirror,
// through its account, which it makes if there is none, and keeps token
// as the account's, with the newest of its others.
func (f *Federation) shareWith(ctx context.Context, p *peer, roomID, token string) error {
	if err := f.bind(p); err != nil {
		return aprond.InvalidParams(err.Error())
	}
	f.mu.Lock()
	account := p.account
	f.mu.Unlock()
	var err error
	if account == nil {
		if account, err = f.makeAccount(ctx, p); err != nil {
			return err
		}
	}
	if err := p.link.Share(ctx, roomID); err != nil {
		return err
	}
	return f.adopt(ctx, account, token, "invite to "+roomID)
}

// adopt makes token one of the account's service tokens, unless it is
// one: the newest are kept, and the others revoked first, so that the
// account holds at most keptTokens with the new one.
func (f *Federation) adopt(ctx context.Context, account *aprond.Bot, token, name string) error {
	if _, ok := account.TokenID(token); ok {
		return nil
	}
	tokens := account.ServiceTokens()
	slices.SortFunc(tokens, func(a, b aprond.ServiceToken) int { return b.Created.Compare(a.Created) })
	for _, t := range tokens[min(len(tokens), keptTokens-1):] {
		if _, err := account.RevokeToken(ctx, t.ID); err != nil {
			return err
		}
	}
	_, err := account.AdoptToken(ctx, token, aprond.ServiceTokenOptions{Name: name, Lifetime: tokenLifetime})
	return err
}

// makeAccount makes the account of p's link, which p signs in as,
// link-<host>, or with -2 and up when that is taken, and keeps that p has
// one.
func (f *Federation) makeAccount(ctx context.Context, p *peer) (*aprond.Bot, error) {
	base := "link-" + strings.NewReplacer(":", "-", "[", "", "]", "").Replace(p.host)
	if len(base) > 56 {
		base = "link"
	}
	var account *aprond.Bot
	var err error
	for n := 1; n <= 20; n++ {
		id := base
		if n > 1 {
			id = fmt.Sprintf("%s-%d", base, n)
		}
		if account, err = p.link.Account(ctx, aprond.LinkAccountOptions{UserID: id, Name: p.host}); err == nil {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	if err := f.host.Store().Put(keyLink+p.address, true); err != nil {
		return nil, err
	}
	f.mu.Lock()
	p.account = account
	f.mu.Unlock()
	return account, nil
}

// unshare is /remote unshare: in a mirror room, the mirror's link leaves
// the owner's room, which stops mirroring it; in a room this server
// shares, every mirror's link leaves it.
func (f *Federation) unshare(ctx context.Context, call *aprond.CommandCall) error {
	if s, ok := f.shareOf(call.Room.ID); ok {
		return s.m.unshare(ctx, s)
	}
	f.mu.Lock()
	var peers []*peer
	for _, p := range f.peers {
		if p.account != nil {
			peers = append(peers, p)
		}
	}
	f.mu.Unlock()
	var stopped []string
	for _, p := range peers {
		left, err := p.link.Unshare(ctx, call.Room.ID)
		if err != nil {
			return err
		}
		if left {
			stopped = append(stopped, p.host)
		}
	}
	if len(stopped) == 0 {
		return aprond.InvalidParams("This room is neither shared with another server nor a mirror room")
	}
	slices.Sort(stopped)
	call.Notice("This room is no longer shared with " + strings.Join(stopped, ", ") + ".")
	return nil
}

// list is /remote list: the rooms this server shares with each mirror,
// and whether the mirror is connected, and the rooms it mirrors of each
// owner, and whether it is connected to the owner.
func (f *Federation) list() string {
	type parts struct {
		*peer
		account *aprond.Bot
		mirror  *mirror
	}
	f.mu.Lock()
	peers := make([]parts, 0, len(f.peers))
	for _, p := range f.peers {
		peers = append(peers, parts{p, p.account, p.mirror})
	}
	f.mu.Unlock()
	slices.SortFunc(peers, func(a, b parts) int { return strings.Compare(a.address, b.address) })
	var lines []string
	for _, p := range peers {
		if p.account != nil {
			shared := p.link.Shared()
			var names []string
			for _, id := range shared {
				if room, ok := f.host.Room(id); ok && room.ParentID == "" {
					names = append(names, fmt.Sprintf("%s (`%s`)", room.Title, id))
				}
			}
			if len(names) == 0 {
				names = []string{"no rooms"}
			}
			lines = append(lines, fmt.Sprintf("- Shared with %s (%s): %s; %s", p.host, p.address, strings.Join(names, ", "), f.mirrorState(p.peer)))
		}
		if m := p.mirror; m != nil {
			for _, s := range m.sharesList() {
				if s.Parent != "" {
					continue
				}
				state := "mirroring, " + m.describeState()
				if s.Stopped {
					state = "stopped"
				}
				title := s.MirrorRoom
				if room, ok := f.host.Room(s.MirrorRoom); ok {
					title = room.Title
				}
				lines = append(lines, fmt.Sprintf("- %s (`%s`) mirrors room `%s` of %s: %s", title, s.MirrorRoom, s.OwnerRoom, p.host, state))
			}
		}
	}
	if len(lines) == 0 {
		return "This server shares no room with another server, and mirrors none."
	}
	return strings.Join(lines, "\n")
}

// mirrorState says whether the mirror p, of rooms of this server's, is
// connected: signed in as its link's account, asleep, with a webhook that
// wakes it, or neither.
func (f *Federation) mirrorState(p *peer) string {
	if p.link.AccountConnected() {
		return "connected"
	}
	id, _ := p.link.AccountID()
	for _, hook := range f.host.Webhooks(id) {
		if hook.State == "on" {
			return "asleep, until a change here wakes it"
		}
	}
	return "not connected"
}

// describeState says whether the mirror is connected to its owner.
func (m *mirror) describeState() string {
	switch m.connState() {
	case MirrorConnected:
		m.mu.Lock()
		byOwner := m.byOwner
		m.mu.Unlock()
		if byOwner {
			return "connected, by " + m.p.host
		}
		return "connected"
	case MirrorAsleep:
		return "asleep, until " + m.p.host + " wakes it"
	case MirrorRefused:
		return "not connected: " + m.p.host + " refused its token, or /remote revoke forgot it"
	}
	return "connecting"
}

// revoke is /remote revoke <address>: as an owner, the tokens of the
// link's account stop signing in, and its connections close, so that the
// mirror no longer connects until a new invite; as a mirror, it forgets
// its token for that owner, and stops connecting, until a new /remote
// connect.
func (f *Federation) revoke(ctx context.Context, call *aprond.CommandCall, address string) error {
	server, err := apron.NormalizeAddress(address)
	if err != nil {
		return call.UsageError("the other server's address: " + err.Error())
	}
	f.mu.Lock()
	p := f.peers[server]
	var account *aprond.Bot
	var m *mirror
	if p != nil {
		account, m = p.account, p.mirror
	}
	f.mu.Unlock()
	if p == nil {
		return aprond.InvalidParams("This server has no link to " + server)
	}
	var done []string
	if account != nil {
		revoked := 0
		for _, t := range account.ServiceTokens() {
			ok, err := account.RevokeToken(ctx, t.ID)
			if err != nil {
				return err
			}
			if ok {
				revoked++
			}
		}
		if err := f.stopDialing(p); err != nil {
			return err
		}
		done = append(done, fmt.Sprintf("revoked %d tokens of %s's link, which no longer signs in until a new invite", revoked, p.host))
	}
	if m != nil {
		if err := m.forgetToken(); err != nil {
			return err
		}
		done = append(done, fmt.Sprintf("forgot the token for %s, which this server no longer connects to until a new /remote connect", p.host))
	}
	if len(done) == 0 {
		return aprond.InvalidParams("This server has no link to " + server)
	}
	call.Notice(strings.ToUpper(done[0][:1]) + strings.Join(done, "; ")[1:] + ".")
	return nil
}

// errNotConnected is a mirror's error while it cannot reach its owner.
var errNotConnected = errors.New("federation: not connected to the owner")

// unreachable is the error a mirror's user gets for a write that could not
// reach the owner.
func unreachable(host string) *aprond.Error {
	return aprond.RetryAfter("The room's owner, "+host+", cannot be reached; try again later", 30*time.Second)
}

// mirrors reports whether the room roomID is a mirror room or thread,
// stopped or not.
func (f *Federation) mirrors(roomID string) bool {
	_, ok := f.shareOf(roomID)
	return ok
}
