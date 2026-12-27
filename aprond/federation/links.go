package federation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/client"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/aprond"
)

// Invites and link sign-ins. Either server makes a link's token, in an
// invite, and either server opens the link's connection (the recipe's
// "Setting up", "Who connects", and "Link connections"):
//
//   - The owner's /remote invite, in the room to share, which the mirror
//     uses with /remote connect, and dials the owner. The owner binds the
//     link to the address of the invite's first sign-in (linkAuth,
//     bindInvite).
//   - The mirror's /remote accept, which the owner uses with /remote
//     connect in the room to share, and dials the mirror (connectMirror),
//     signed in there as the link's account here (Link.DialAccount). The
//     mirror binds the link to the address of the invite's first sign-in
//     (bindAccept), turns the connection around, and reads the owner's
//     rooms on it as on one it opened (mirror.accept). It makes a mirror
//     room for each room the link has joined, with the admin who made the
//     invite as the creator.
//
// Every sign-in states the signer's address, and a token signs in only
// for the address it is bound to. One invite makes one link: its first
// sign-in binds it.

// Store keys of invites that wait for their first sign-in, and of the
// mirrors this server connects to as their owner.
const (
	keyInvite = "invite " // + tokenKey: a pendingInvite of /remote invite
	keyAccept = "accept " // + tokenKey: a pendingInvite of /remote accept
	keyDial   = "dial "   // + address: the token this server dials that mirror with
)

// tokenKey is the store key of a token, which the store keeps not.
func tokenKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// linkAuth answers a server's sign-in with a token that signs nobody in
// here (aprond.LinkAuthFunc): the first of an invite of /remote invite,
// which binds the link, and signs in as its account; and an owner's,
// connecting to this server as its mirror, with the token of a mirror's
// link, or of an invite of /remote accept, whose connection it turns
// around.
func (f *Federation) linkAuth(ctx context.Context, token, stated string) (func(server.Transport), error) {
	// One at a time, so that an invite binds one link.
	f.bindMu.Lock()
	defer f.bindMu.Unlock()
	kv := f.host.Store()
	key := tokenKey(token)
	var invite pendingInvite
	if ok, err := kv.Get(keyInvite+key, &invite); err != nil {
		return nil, err
	} else if ok {
		return nil, f.bindInvite(ctx, key, token, stated, invite)
	}
	if m := f.mirrorWith(token); m != nil {
		if m.p.address != stated {
			return nil, aprond.Denied("This token is the link of another server")
		}
		return m.accept, nil
	}
	if ok, err := kv.Get(keyAccept+key, &invite); err != nil {
		return nil, err
	} else if ok {
		m, err := f.bindAccept(key, token, stated, invite)
		if err != nil {
			return nil, err
		}
		return m.accept, nil
	}
	return nil, nil
}

// checkPeer checks the address of a server that signs in with an invite,
// or whose invite an admin uses: another server's, whose host its users'
// user_ids here can end with.
func (f *Federation) checkPeer(address string) error {
	parsed, _ := url.Parse(address)
	switch {
	case address == f.self:
		return aprond.Denied("That is this server's own address")
	case parsed == nil || parsed.Scheme != "ws" && parsed.Scheme != "wss":
		return aprond.InvalidParams(fmt.Sprintf("%q is no ws: or wss: address", address))
	}
	if _, err := apron.RemoteUserID("x", address); err != nil {
		return aprond.InvalidParams(err.Error())
	}
	return nil
}

// expired drops an invite past its lifetime, and reports whether it was.
func (f *Federation) expired(prefix, key string, invite pendingInvite) bool {
	if time.Since(invite.Created) < inviteLifetime {
		return false
	}
	if err := f.host.Store().Delete(prefix + key); err != nil {
		f.host.Logger().Warn("forgetting an expired invite", "error", err)
	}
	return true
}

// bindInvite binds the link of an invite of /remote invite to stated, at
// its first sign-in: the link for that address shares the invite's room,
// with the token as its account's.
func (f *Federation) bindInvite(ctx context.Context, key, token, stated string, invite pendingInvite) error {
	if f.expired(keyInvite, key, invite) {
		return aprond.Denied("This invite expired; ask for a new one")
	}
	if err := f.checkPeer(stated); err != nil {
		return err
	}
	if f.mirrors(invite.Room) {
		return aprond.InvalidParams("The invite's room mirrors another server's room now: only its owner shares it")
	}
	p := f.peer(stated)
	if err := f.shareWith(ctx, p, invite.Room, token); err != nil {
		return err
	}
	if err := f.host.Store().Delete(keyInvite + key); err != nil {
		return err
	}
	f.host.Logger().Info("an invite bound its link", "room", invite.Room, "server", stated, "by", invite.By)
	return nil
}

// mirrorWith is the mirror whose link's token is token, nil for none.
func (f *Federation) mirrorWith(token string) *mirror {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.peers {
		if m := p.mirror; m != nil && m.token != "" && m.token == token {
			return m
		}
	}
	return nil
}

// bindAccept binds the link of an invite of /remote accept to stated, the
// owner's address, at its first sign-in: this server mirrors the rooms
// the link has joined there, made by the admin who made the invite.
func (f *Federation) bindAccept(key, token, stated string, invite pendingInvite) (*mirror, error) {
	if f.expired(keyAccept, key, invite) {
		return nil, aprond.Denied("This invite expired; ask for a new one")
	}
	if err := f.checkPeer(stated); err != nil {
		return nil, err
	}
	p := f.peer(stated)
	f.mu.Lock()
	if p.mirror == nil {
		p.mirror = newMirror(f, p)
	}
	m := p.mirror
	m.token, m.acceptedBy = token, invite.By
	err := m.saveLocked()
	f.mu.Unlock()
	if err == nil {
		err = f.bind(p)
	}
	if err == nil {
		err = f.host.Store().Delete(keyAccept + key)
	}
	if err != nil {
		return nil, err
	}
	f.host.Logger().Info("an invite bound its link", "owner", stated, "by", invite.By)
	return m, nil
}

// acceptCommand is /remote accept, on a mirror: an invite with a new
// token, and this server's address, which an owner uses with /remote
// connect in a room to share, and connects to this server with.
func (f *Federation) acceptCommand(call *aprond.CommandCall, arg string) error {
	if arg != "" {
		return call.UsageError("/remote accept takes nothing more")
	}
	token := aprond.NewLinkToken()
	if err := f.host.Store().Put(keyAccept+tokenKey(token), pendingInvite{By: call.User.ID, Created: time.Now()}); err != nil {
		return err
	}
	invite := apron.Link{Server: f.self, Token: token}.Apron()
	call.Notice(fmt.Sprintf("An admin of the server that hosts the rooms to share runs `/remote connect` with this invite in each room to share, or puts it in that server's configuration. That server then connects to this one, which mirrors those rooms, with you as their creator. The first server that connects with it is the one this server mirrors: keep it secret, and give it only to the server it is for.\n\n`%s`", invite))
	return nil
}

// connectMirror is /remote connect, on an owner, with a mirror's invite of
// /remote accept, in the room to share: the link for the invite's address
// shares the room, with the invite's token as its account's, and this
// server connects to the mirror, and stays connected.
func (f *Federation) connectMirror(ctx context.Context, call *aprond.CommandCall, invite apron.Link) error {
	address, err := apron.NormalizeAddress(invite.Server)
	if err != nil {
		return aprond.InvalidParams("The invite names no server: " + err.Error())
	}
	if err := f.checkPeer(address); err != nil {
		return err
	}
	if f.mirrors(call.Room.ID) {
		return aprond.InvalidParams("This room mirrors another server's room: only its owner shares it")
	}
	p := f.peer(address)
	if err := f.shareWith(ctx, p, call.Room.ID, invite.Token); err != nil {
		return err
	}
	if err := f.host.Store().Put(keyDial+address, invite.Token); err != nil {
		return err
	}
	f.dialMirror(p, invite.Token)
	call.Notice(fmt.Sprintf("This room is shared with %s now. This server connects to it, and %s mirrors the room.", p.host, p.host))
	return nil
}

// dialMirror keeps a connection to the mirror p open, signed in there with
// token as the link's account here, unless it does with that token.
func (f *Federation) dialMirror(p *peer, token string) {
	f.mu.Lock()
	if p.dialing != nil && p.dialToken == token {
		f.mu.Unlock()
		return
	}
	if p.dialing != nil {
		p.dialing()
	}
	ctx, cancel := context.WithCancel(f.host.Context())
	p.dialing, p.dialToken = cancel, token
	link := p.link
	f.mu.Unlock()
	logger := f.host.Logger()
	f.host.Go(func(context.Context) {
		err := link.DialAccount(ctx, aprond.DialAccountOptions{
			Token: token, From: f.self, URL: f.dialURL(p.address),
			OnState: func(state server.LinkState) {
				if state.Connected {
					logger.Info("connected to a mirror", "mirror", p.address)
				} else {
					logger.Info("the connection to a mirror ended", "mirror", p.address, "error", state.Err, "retry", state.Retry)
				}
			},
		})
		if ctx.Err() == nil {
			logger.Warn("this server no longer connects to a mirror", "mirror", p.address, "error", err)
		}
	})
}

// stopDialing stops connecting to the mirror p, and forgets that it did.
func (f *Federation) stopDialing(p *peer) error {
	f.mu.Lock()
	cancel := p.dialing
	p.dialing, p.dialToken = nil, ""
	f.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	return f.host.Store().Delete(keyDial + p.address)
}

// accepted is an owner's connection to this server, turned around, on
// which the mirror reads the owner's rooms.
type accepted struct {
	conn *client.Conn
	q    *frameQueue
}

// errPreempted ends a session for an owner's connection, which the mirror
// keeps rather than its own, or an earlier one of the owner's.
var errPreempted = errors.New("federation: the owner connected")

// accept runs the mirror on an owner's connection, turned around: once
// the owner's server frame arrives, the mirror's goroutine takes it from
// the session under way, if any.
func (m *mirror) accept(t server.Transport) {
	base := m.f.host.Context()
	ctx, cancel := context.WithTimeout(base, m.f.within)
	defer cancel()
	q := newFrameQueue()
	conn, err := client.Open(ctx, t, client.OnFrame(q.push))
	if err != nil {
		_ = t.Close()
		m.f.host.Logger().Info("an owner's connection ended before its server frame", "owner", m.p.address, "error", err)
		return
	}
	m.start()
	select {
	case m.accepted <- accepted{conn, q}:
	case <-conn.Done():
	case <-base.Done():
		_ = conn.Close()
	}
}
