package main

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"net/url"
	"slices"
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
	room := call.Room.ID
	f.mu.Lock()
	if !slices.Contains(p.ownerRooms, room) {
		p.ownerRooms = append(p.ownerRooms, room)
	}
	rooms := slices.Clone(p.ownerRooms)
	f.mu.Unlock()
	if err := f.host.Store().Put(ownerKey(address), rooms); err != nil {
		return nil, err
	}
	if err := f.bind(p); err != nil {
		return nil, err
	}
	if err := f.host.SetScope(ctx, p.bot.UserID(), aprond.RoomScope{Rooms: rooms}); err != nil {
		return nil, err
	}
	if err := p.bot.Join(ctx, room); err != nil {
		// A private room takes a member's room_join with the bot's
		// user_id: aprond gives an extension no way to add its bot.
		if bot, _ := f.host.User(p.bot.UserID()); !f.host.Visible(bot, room) {
			return nil, aprond.Denied("This room is private: add @" + bot.ID + " to it first, then invite again")
		}
	}
	// Each invite carries a new token; the earlier ones keep working
	// until they expire, for invites still on their way.
	token, err := p.bot.IssueToken(ctx, aprond.ServiceTokenOptions{Name: "federation with " + address, Lifetime: 365 * 24 * time.Hour})
	if err != nil {
		return nil, err
	}
	invite := "https://link.apron.chat/#server=" + escape(f.self) + "&room=" + escape(room) + "&token=" + escape(token.Token)
	call.Notice("To mirror this room on " + hostOf(address) + ", an admin there runs `/federation connect` with this invite, which signs in as this server's link. Keep it secret: `" + invite + "`")
	return map[string]any{"invite": invite}, nil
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
type actParams struct {
	UserID string         `json:"user_id"`
	Name   string         `json:"name"`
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
	f.mu.Lock()
	var p *peer
	for _, candidate := range f.peers {
		if candidate.bot != nil && candidate.bot.UserID() == call.User.ID {
			p = candidate
		}
	}
	f.mu.Unlock()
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
	actor, err := p.link.User(ctx, params.UserID, aprond.RemoteUserOptions{Name: params.Name})
	switch {
	case errors.Is(err, aprond.ErrRemoteUserIDTaken):
		return nil, aprond.Denied("The user_id " + params.UserID + " of " + p.address + " is someone else's here")
	case err != nil:
		return nil, aprond.InvalidParams(err.Error())
	}
	if u, ok := f.host.User(actor.UserID()); ok && params.Name != "" && u.Name != params.Name && params.Method != "me" {
		if err := actor.SetProfile(ctx, apron.MeParams{Name: apron.To(params.Name)}); err != nil {
			f.host.Logger().Warn("renaming a remote user", "user", actor.UserID(), "error", err)
		}
	}
	return actor.Call(ctx, params.Method, params.Params)
}
