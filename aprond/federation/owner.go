package federation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/bridge"
)

// The owner's side: /remote invite shares a room with a mirror server,
// through the link for its address, which it makes, with its account, if
// there is none, and joins to the room (Link.Share); the invite carries a
// new token of the account's. aprond does the rest: the account's
// requests as the mirror's users, its scope, its webhook.

// tokenLifetime is how long an invite's token signs in: the recipe's link
// token is never rotated, and a mirror keeps the latest it was given.
const tokenLifetime = 10 * 365 * 24 * time.Hour

// keptTokens is how many tokens a link's account keeps, the newest: each
// invite issues one, and a few earlier ones keep working, for invites
// still on their way.
const keptTokens = 4

// invite is /remote invite <address> in a room this server hosts.
func (f *Federation) invite(ctx context.Context, call *aprond.CommandCall, address string) error {
	server, err := remote.NormalizeAddress(address)
	switch {
	case err != nil:
		return call.UsageError("the address of the other server, such as wss://chat.example/ws: " + err.Error())
	case server == f.self:
		return aprond.InvalidParams("That is this server's own address")
	case f.mirrors(call.Room.ID):
		return aprond.InvalidParams("This room mirrors another server's room: only its owner shares it")
	}
	if _, err := remote.UserID("x", server); err != nil {
		return aprond.InvalidParams(err.Error())
	}
	p := f.peer(server)
	// Before the link is bound and gets an account, which would stay.
	if err := f.host.MayShare(call.Room.ID); err != nil {
		return err
	}
	if err := f.bind(p); err != nil {
		return aprond.InvalidParams(err.Error())
	}
	f.mu.Lock()
	account := p.account
	f.mu.Unlock()
	if account == nil {
		if account, err = f.makeAccount(ctx, p); err != nil {
			return err
		}
	}
	if err := p.link.Share(ctx, call.Room.ID); err != nil {
		return err
	}
	// The newest tokens are kept, and the others revoked first, so that
	// the account holds at most keptTokens with the new one.
	tokens := account.ServiceTokens()
	slices.SortFunc(tokens, func(a, b aprond.ServiceToken) int { return b.Created.Compare(a.Created) })
	for _, t := range tokens[min(len(tokens), keptTokens-1):] {
		if _, err := account.RevokeToken(ctx, t.ID); err != nil {
			return err
		}
	}
	token, err := account.IssueToken(ctx, aprond.ServiceTokenOptions{Name: "invite to " + call.Room.ID, Lifetime: tokenLifetime})
	if err != nil {
		return err
	}
	invite := "https://link.apron.chat/#server=" + bridge.LinkValue(f.self) + "&room=" + bridge.LinkValue(call.Room.ID) + "&token=" + bridge.LinkValue(token.Token)
	call.Notice(fmt.Sprintf("This room is shared with %s now. An admin there runs `/remote connect` with this invite, which signs in as this server's link for %s: keep it secret.\n\n`%s`", p.host, p.host, invite))
	return nil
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
	if err := f.host.Store().Put(linkKey(p.address), true); err != nil {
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
				state := m.describeState()
				if s.stopped() {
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

// describeState says whether the mirror's rooms that did not stop mirror,
// and whether it is connected to its owner.
func (m *mirror) describeState() string {
	switch m.connState() {
	case MirrorConnected:
		return "mirroring, connected"
	case MirrorAsleep:
		return "mirroring, asleep, until " + m.p.host + " wakes it"
	case MirrorRefused:
		return "stopped: " + m.p.host + " refused its token, until a new /remote connect"
	case MirrorRevoked:
		return "mirroring, revoked: /remote revoke forgot its token, until a new /remote connect"
	}
	return "mirroring, connecting"
}

// revoke is /remote revoke <address>: as an owner, the tokens of the
// link's account stop signing in, and its connections close, so that the
// mirror no longer connects until a new invite; as a mirror, it forgets
// its token for that owner, and stops connecting, until a new /remote
// connect, and, if it is connected, has the link leave the owner's rooms
// first, so that the owner knows (mirror.forgetToken).
func (f *Federation) revoke(ctx context.Context, call *aprond.CommandCall, address string) error {
	server, err := remote.NormalizeAddress(address)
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
	if n, err := f.retire(ctx, p); err != nil {
		return err
	} else if n > 0 {
		done = append(done, fmt.Sprintf("forgot the %d users of %s here", n, p.host))
	}
	call.Notice(strings.ToUpper(done[0][:1]) + strings.Join(done, "; ")[1:] + ".")
	return nil
}

// retire forgets the remote users of p's link (Link.ForgetUsers) once
// neither of p's roles goes on: p may sign in to no room this server
// shares, as every token of its link's account is revoked, if it has one;
// and this server mirrors no room of p's, as it has no token for p, p
// refused its token, or every mirror room of p's stopped. They stand for
// p's users, whom p knows, and the server keeps no copy of them past the
// link's need: a new invite, or /remote connect, makes them again as p's
// link writes as them, or the mirror applies p's records as them. The
// mirror rooms of p's that did not stop take their members from p's list
// again, at the next connection that p takes (relist). Each start runs
// it too (Init), for a crash that came between the end and it. It returns
// how many it forgot.
func (f *Federation) retire(ctx context.Context, p *peer) (int, error) {
	f.mu.Lock()
	account, m, link := p.account, p.mirror, p.link
	f.mu.Unlock()
	if link == nil || account != nil && len(account.ServiceTokens()) > 0 {
		return 0, nil
	}
	if m != nil {
		if !m.ended() {
			return 0, nil
		}
		if err := m.relist(); err != nil {
			return 0, err
		}
	}
	n, err := link.ForgetUsers(ctx)
	if m != nil && err == nil {
		err = m.forgetIDs()
	}
	if n > 0 {
		f.host.Logger().Info("forgot the users of a server whose link ended", "server", p.address, "users", n)
	}
	return n, err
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
