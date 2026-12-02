package main

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond"
)

// The owner's side. The recipe's link is an account of a kind of its own,
// which the mirror signs in as, and whose requests with
// ext.remote.user_id act as the mirror's users. aprond has no such
// account: here the link account is a bot of the extension's, with a
// service token, limited to the shared rooms by its scope, and its
// requests for the mirror's users come as one method of the extension's,
// federation.act, which acts through the extension's link to the
// mirror's address, as a bridge acts for its network.

// invite shares the room the command runs in with the mirror at the
// address it names, which must be one --federation.mirror lists: the
// link acts as the mirror's users there from now on, the bot, the link
// account, joins it, and the admin gets an invite for the mirror's
// admin, in a code span, which no client opens.
func (f *Federation) invite(ctx context.Context, call *aprond.CommandCall) (map[string]any, error) {
	address, err := apron.NormalizeAddress(strings.TrimSpace(call.Args))
	if err != nil {
		return nil, call.UsageError("")
	}
	f.mu.Lock()
	p := f.peers[address]
	f.mu.Unlock()
	if p == nil || p.bot == nil {
		return nil, aprond.InvalidParams(address + " is no mirror this server trusts (--federation.mirror)")
	}
	if f.mirrorOf(call.Room.ID) != nil {
		return nil, aprond.InvalidParams("This room mirrors another server's room: it cannot be shared")
	}
	room := call.Room.ID
	// An invite to a mirror that has no link token yet carries a token,
	// which only lets it connect: it then exchanges it for the link token
	// (federation.token), with which it connects to every later invite's
	// room, so those carry none. The token comes first, so that a refusal
	// (a bot holds at most 10) changes nothing.
	f.mu.Lock()
	linkToken := p.linkToken
	f.mu.Unlock()
	// A link token that no longer signs in (expired, or revoked) is as
	// none: the invite carries a token again.
	linked := slices.ContainsFunc(p.bot.ServiceTokens(), func(t aprond.ServiceToken) bool {
		return t.ID == linkToken && time.Now().Before(t.Expires)
	})
	var token aprond.ServiceToken
	if !linked {
		token, err = p.bot.IssueToken(ctx, aprond.ServiceTokenOptions{Name: "invite of " + address, Lifetime: inviteLifetime})
		if err != nil {
			return nil, aprond.Denied("No invite: " + err.Error() + " (invites " + hostOf(address) + " has not used yet expire in a week)")
		}
	}
	if err := f.share(ctx, p, room); err != nil {
		if token.ID != "" {
			_, _ = p.bot.RevokeToken(context.WithoutCancel(ctx), token.ID)
		}
		return nil, err
	}
	invite := "https://link.apron.chat/#server=" + escape(f.self) + "&room=" + escape(room)
	if token.Token != "" {
		invite += "&token=" + escape(token.Token)
	}
	if token.Token == "" {
		call.Notice("To mirror this room on " + hostOf(address) + ", an admin there runs `/federation connect` with this invite: `" + invite + "`")
		return map[string]any{"invite": invite}, nil
	}
	call.Notice("To mirror this room on " + hostOf(address) + ", an admin there runs `/federation connect` with this invite, which signs in as this server's link. Keep it secret: `" + invite + "`")
	return map[string]any{"invite": invite}, nil
}

// share shares the room with the mirror of p: the link acts as the
// mirror's users there, and the bot, the link account, joins it.
func (f *Federation) share(ctx context.Context, p *peer, room string) error {
	f.mu.Lock()
	if !slices.Contains(p.ownerRooms, room) {
		p.ownerRooms = append(p.ownerRooms, room)
	}
	rooms := slices.Clone(p.ownerRooms)
	if p.shared == nil {
		p.shared = make(map[string]apron.LogID)
	}
	p.shared[room] = f.host.LastLogID()
	f.mu.Unlock()
	if err := f.host.Store().Put(ownerKey(p.address), rooms); err != nil {
		return err
	}
	if err := f.bind(p); err != nil {
		return err
	}
	if err := f.host.SetScope(ctx, p.bot.UserID(), aprond.RoomScope{Rooms: rooms}); err != nil {
		return err
	}
	if err := p.bot.Join(ctx, room); err != nil {
		// A private room takes a member's room_join with the bot's
		// user_id: aprond gives an extension no way to add its bot. The
		// room stays in the bot's scope, so that a member can add it.
		if bot, _ := f.host.User(p.bot.UserID()); !f.host.Visible(bot, room) {
			return aprond.Denied("This room is private: add @" + bot.ID + " to it first, then invite again")
		}
	}
	return nil
}

// unshare stops sharing the room with the mirror of p, if it does: the
// link no longer acts there, its remote users leave the room (not as
// removals), and the bot leaves it, which tells the mirror, whose room
// then stays, with its copies. It reports whether the room was shared.
func (f *Federation) unshare(ctx context.Context, p *peer, room string) bool {
	f.mu.Lock()
	i := slices.Index(p.ownerRooms, room)
	if i >= 0 {
		p.ownerRooms = slices.Delete(p.ownerRooms, i, i+1)
	}
	rooms := slices.Clone(p.ownerRooms)
	f.mu.Unlock()
	if i < 0 {
		return false
	}
	logger := f.host.Logger()
	if err := f.host.Store().Put(ownerKey(p.address), rooms); err != nil {
		logger.Warn("unsharing a room", "room", room, "error", err)
	}
	if err := f.bind(p); err != nil {
		logger.Warn("unsharing a room", "room", room, "error", err)
	}
	if err := f.host.SetScope(ctx, p.bot.UserID(), aprond.RoomScope{Rooms: rooms}); err != nil {
		logger.Warn("unsharing a room", "room", room, "error", err)
	}
	if bot, _ := f.host.User(p.bot.UserID()); f.host.Visible(bot, room) {
		_, _ = p.bot.Call(ctx, "room_leave", apron.RoomLeaveParams{RoomID: room})
	}
	return true
}

// unshareCommand is /federation unshare: in a room this server shares, it
// stops sharing it with every mirror; in a mirror room, it stops mirroring
// it.
func (f *Federation) unshareCommand(ctx context.Context, call *aprond.CommandCall) (map[string]any, error) {
	room := call.Room.ID
	if m := f.mirrorOf(room); m != nil {
		return nil, m.unshare(ctx, room)
	}
	f.mu.Lock()
	peers := make([]*peer, 0, len(f.peers))
	for _, p := range f.peers {
		if p.bot != nil {
			peers = append(peers, p)
		}
	}
	f.mu.Unlock()
	var stopped []string
	for _, p := range peers {
		if f.unshare(ctx, p, room) {
			stopped = append(stopped, hostOf(p.address))
		}
	}
	if len(stopped) == 0 {
		return nil, aprond.InvalidParams("This room is neither shared nor a mirror room")
	}
	call.Notice("This room is no longer shared with " + strings.Join(stopped, ", ") + ".")
	return nil, nil
}

// followLinks unshares a room when its link account leaves it, or is
// removed from it, which is how the recipe's owner admin stops sharing it.
func (f *Federation) followLinks(ctx context.Context, e aprond.Event) error {
	if e.Kind != aprond.EventMembership {
		return nil
	}
	var record apron.Membership
	if err := json.Unmarshal(e.Record, &record); err != nil {
		return aprond.SkipEvent(err)
	}
	for _, member := range record.Members {
		if member.Joined {
			continue
		}
		p := f.linkPeer(member.User.UserID)
		// A leave from before the room was shared again is of the share
		// before.
		if p == nil || record.LogID <= p.sharedAt(record.RoomID) {
			continue
		}
		if f.unshare(ctx, p, record.RoomID) {
			f.host.Logger().Info("the link left a shared room: no longer shared", "room", record.RoomID, "mirror", p.address)
		}
	}
	return nil
}

// sharedAt is the log_id the room was last shared at, since this start:
// a leave of the link's before it is of an earlier share.
func (p *peer) sharedAt(room string) apron.LogID {
	p.f.mu.Lock()
	defer p.f.mu.Unlock()
	return p.shared[room]
}

// linkPeer is the peer whose link account the user is, nil for none.
func (f *Federation) linkPeer(userID string) *peer {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.peers {
		if p.bot != nil && p.bot.UserID() == userID {
			return p
		}
	}
	return nil
}

// token is federation.token, which only a mirror's bot may call: it
// returns the mirror's link token, which replaces the one before it (that
// keeps signing in for linkOverlap more), so that the bot holds one link
// token, besides the invites still on their way.
func (f *Federation) token(ctx context.Context, call *aprond.MethodCall) (any, error) {
	p := f.linkPeer(call.User.ID)
	if p == nil {
		return nil, aprond.Denied("Only a federation link has a link token")
	}
	f.mu.Lock()
	previous := p.linkToken
	f.mu.Unlock()
	options := aprond.ServiceTokenOptions{Name: "federation with " + p.address, Lifetime: linkLifetime}
	var token aprond.ServiceToken
	var err error
	if previous != "" {
		token, err = p.bot.RotateToken(ctx, previous, linkOverlap, options)
	}
	if previous == "" || err != nil {
		token, err = p.bot.IssueToken(ctx, options)
	}
	if err != nil {
		return nil, err
	}
	if err := f.host.Store().Put(ownerTokenKey(p.address), token.ID); err != nil {
		return nil, err
	}
	f.mu.Lock()
	p.linkToken = token.ID
	f.mu.Unlock()
	return map[string]any{"token": token.Token, "expires": token.Expires}, nil
}

// escape escapes an Appendix A.4 link's value: :, /, and the unreserved
// characters stay as they are.
func escape(value string) string {
	return strings.NewReplacer("%3A", ":", "%2F", "/").Replace(url.QueryEscape(value))
}

// actParams are the params of federation.act: a request of the mirror's
// user user_id, its method and params as the protocol has them, with the
// owner's IDs, which the owner carries out as the user's remote user, as
// the recipe's request with ext.remote.user_id. Name is the user's name
// on the mirror, which the remote user takes when it is made, and from
// then on (the recipe's me request).
//
// ID is the mirror's own ID of the write, unique for the user, which the
// request id is made from too: the owner keeps the latest of the edits
// and deletions it carried out in its store, so that one the mirror sends
// again after the owner restarted, when the request id is forgotten
// (§1.2 keeps them in memory), is not saved twice.
type actParams struct {
	UserID string         `json:"user_id"`
	Name   string         `json:"name"`
	ID     string         `json:"id,omitempty"`
	Method string         `json:"method"`
	Params jsontext.Value `json:"params"`
}

// actMethods are the requests a mirror may send for its users. room_set
// (threads), room_join, and room_leave are not in the prototype.
var actMethods = []string{"message", "reactions", "me"}

// act carries out a request of a mirror's user, which only the bot of
// that mirror may send, as the user's remote user, through the link to
// the mirror's address: so the link's scope, the user's rules and limits,
// the remote user's joining on its first write, and the index of the
// messages it posts (a message sent again, with the same
// ext.remote.message_id, posts nothing new) all hold as for any bridged
// network. Its result, or error, is the request's.
func (f *Federation) act(ctx context.Context, call *aprond.MethodCall) (any, error) {
	p := f.linkPeer(call.User.ID)
	if p == nil {
		return nil, aprond.Denied("Only a federation link acts as a mirror's users")
	}
	var params actParams
	if err := call.Decode(&params); err != nil {
		return nil, err
	}
	if !slices.Contains(actMethods, params.Method) || len(params.Params) == 0 {
		return nil, aprond.InvalidParams("federation.act takes user_id, method (message, reactions, or me), and params")
	}
	if len(params.UserID) > maxUserIDBytes {
		return nil, aprond.InvalidParams("A mirror's user_id is at most 64 bytes")
	}
	if _, err := apron.RemoteUserID(params.UserID, p.address); err != nil {
		return nil, aprond.InvalidParams(err.Error())
	}
	// Each remote user is an account kept for good: a mirror makes a
	// bounded number a minute.
	user := aprond.RemoteUserKey{ID: params.UserID}
	if _, ok := p.link.UserID(user); !ok && !p.newUser() {
		return nil, aprond.RetryAfter("Too many new users of "+hostOf(p.address)+" at once", time.Minute)
	}
	actor, err := p.link.User(ctx, user, aprond.RemoteUserOptions{Name: params.Name})
	switch {
	case errors.Is(err, aprond.ErrRemoteUserTaken):
		return nil, aprond.Denied("The user " + params.UserID + " of " + p.address + " is another link's here")
	case err != nil:
		return nil, unavailable(ctx, err)
	}
	if u, ok := f.host.User(actor.UserID()); ok && params.Name != "" && u.Name != params.Name && params.Method != "me" {
		if err := actor.SetProfile(ctx, apron.MeParams{Name: apron.To(params.Name)}); err != nil {
			f.host.Logger().Warn("renaming a remote user", "user", actor.UserID(), "error", err)
		}
	}
	// An edit or a deletion carried out already, sent again.
	var save struct {
		MessageID apron.LogID `json:"message_id"`
	}
	key := ""
	if params.Method == "message" && params.ID != "" && json.Unmarshal(params.Params, &save) == nil && save.MessageID != 0 {
		key = params.UserID + ":" + params.ID
		if p.acted(key) {
			return apron.MessageResult{MessageID: save.MessageID}, nil
		}
	}
	result, err := actor.Call(ctx, params.Method, params.Params)
	if _, refused := errors.AsType[*apron.Error](err); err != nil && !refused {
		return nil, unavailable(ctx, err)
	}
	if err == nil && key != "" {
		if err := p.keepActed(f.host.Store(), key); err != nil {
			f.host.Logger().Warn("keeping an act", "mirror", p.address, "error", err)
		}
	}
	return result, err
}

// maxActed bounds the IDs of the edits and deletions a mirror's link
// carried out that the owner keeps (actParams.ID).
const maxActed = 1024

// acted reports whether the edit or deletion of key was carried out.
func (p *peer) acted(key string) bool {
	p.actedMu.Lock()
	defer p.actedMu.Unlock()
	_, ok := p.actedSlots[key]
	return ok
}

// actedEntry is an act the store keeps in a slot of the ring: its
// number, which tells the latest slot after a restart, and its ID.
type actedEntry struct {
	Seq int64  `json:"seq"`
	ID  string `json:"id"`
}

// keepActed keeps key, the latest maxActed of them, in the store too:
// in the ring's next slot, in place of the oldest, one key written for
// each act.
func (p *peer) keepActed(kv aprond.KV, key string) error {
	p.actedMu.Lock()
	defer p.actedMu.Unlock()
	if _, ok := p.actedSlots[key]; ok {
		return nil
	}
	p.keepActedLocked(p.actedSeq, key)
	p.actedSeq++
	slot := p.actedSlots[key]
	return kv.Put(actedKey(p.address)+" "+strconv.Itoa(slot), actedEntry{Seq: p.actedSeq - 1, ID: key})
}

// keepActedLocked puts key, the act numbered seq, in its slot.
func (p *peer) keepActedLocked(seq int64, key string) {
	if p.actedRing == nil {
		p.actedRing, p.actedSlots = make([]string, maxActed), make(map[string]int)
	}
	slot := int(seq % maxActed)
	if old := p.actedRing[slot]; old != "" && p.actedSlots[old] == slot {
		delete(p.actedSlots, old)
	}
	p.actedRing[slot], p.actedSlots[key] = key, slot
}

// loadActed reads the ring of acts from the store, and moves those that
// a store before kept in one list to it.
func (p *peer) loadActed(kv aprond.KV) error {
	p.actedMu.Lock()
	var entries []actedEntry
	for _, key := range kv.Keys(actedKey(p.address) + " ") {
		var e actedEntry
		if found, err := kv.Get(key, &e); err == nil && found && e.ID != "" {
			entries = append(entries, e)
		}
	}
	slices.SortFunc(entries, func(a, b actedEntry) int { return cmp.Compare(a.Seq, b.Seq) })
	for _, e := range entries {
		p.keepActedLocked(e.Seq, e.ID)
		p.actedSeq = e.Seq + 1
	}
	p.actedMu.Unlock()
	var listed []string
	if found, err := kv.Get(actedKey(p.address), &listed); err != nil || !found {
		return err
	}
	for _, key := range listed {
		if err := p.keepActed(kv, key); err != nil {
			return err
		}
	}
	return kv.Delete(actedKey(p.address))
}

// unavailable is the error of an act the owner could not carry out, not
// one it refused: retry_after while it shuts down, so that the mirror
// sends it again, rather than dropping it as refused; the error itself,
// an internal error, otherwise.
func unavailable(ctx context.Context, err error) error {
	if errors.Is(err, aprond.ErrServerClosed) || ctx.Err() != nil {
		return aprond.RetryAfter("The server is restarting", 5*time.Second)
	}
	return err
}

// newUser reports whether the link may make another remote user now: at
// most newUsersPerMinute in any minute.
func (p *peer) newUser() bool {
	p.newUsersMu.Lock()
	defer p.newUsersMu.Unlock()
	now := time.Now()
	p.newUsers = slices.DeleteFunc(p.newUsers, func(t time.Time) bool { return now.Sub(t) > time.Minute })
	if len(p.newUsers) >= newUsersPerMinute {
		return false
	}
	p.newUsers = append(p.newUsers, now)
	return true
}
