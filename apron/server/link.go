package server

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/remote"
)

// A link is a mirror's account on the Server, which the mirror signs in as
// with a token that Config.Links accepts: the owner side of trusted
// federation (shazow/apron recipes/trusted_federation.md). The Server, not
// the backend, serves it, on Local connections that the backend admits as
// any other (OnConnect):
//
//   - the link's member, which is in the room as the link is, and whose
//     frames, but its server frame, the link's connections are sent;
//   - a remote user's, opened for the first request that acts as the user
//     (ext.remote.user_id), on which the user's requests are then made,
//     named by its ext.remote.name; a later request whose ext.remote.name
//     differs renames the user first, with me on its connection, which
//     the backend announces as any rename.
//
// So a backend that admits Local connections, and keeps the Ext a Local
// connection asks for in the user objects it makes of it, so that its
// records carry ext.remote, is an owner as it is. Like an account, the
// link and its remote users stay in the room while no connection of the
// link is open: the mirror reads what it missed with history. The
// member's end, as when the backend removes the link, ends its remote
// users too.
// Either serves the link's request as any of its own, deduplication and
// all (serve): the link picks the connection alone.
type link struct {
	s      *Server
	mirror string

	// opening is held while the member or a remote user's connection
	// opens, which the backend's OnConnect may take a while to do, so that
	// one opens at a time, also for the link's connections at once.
	opening sync.Mutex

	mu     sync.Mutex
	member *Local
	// conns are the link's open connections, which the member's frames
	// go to as they are queued (Conn.tee): replaced, never changed.
	conns []*Conn
	// users are the remote users, by the mirror's user_id.
	users map[string]*remoteUser
}

// remoteUser is a remote user's connection, and the name its link last
// had it take, from ext.remote.name or me, "" for none yet: a request
// whose ext.remote.name differs renames it first (link.serve).
type remoteUser struct {
	conn *Local
	name string
}

// actsAs are the methods a link's request acts as a remote user in, with
// ext.remote.user_id; asLink those it sends as itself, on its member: the
// reads a mirror makes, its webhook's, and its own room_leave, as it
// revokes. A me as itself names it nothing (link.serve).
var (
	actsAs = map[string]bool{"message": true, "reactions": true, "me": true, "room_join": true, "room_leave": true, "room_set": true}
	asLink = map[string]bool{"history": true, "room_list": true, "room_leave": true, "push_register": true, "push_unregister": true, "me": true}
)

// maxRemoteUsers bounds the remote users a link has open at once: a new
// one past it is refused, and those it has go on.
const maxRemoteUsers = 10000

// signInLink signs c in as the link of the mirror at address mirror,
// whose member it opens unless it is open: its auth result is the
// member's user, with the mirror's address in ext.remote.server, which the
// mirror checks. A mirror whose host is another open link's is refused
// (open).
func (s *Server) signInLink(ctx context.Context, c *Conn, r *Request, mirror string) {
	if c.UserID() != "" {
		r.fail(apron.Denied("Already signed in"))
		return
	}
	mirror, err := remote.NormalizeAddress(mirror)
	if err != nil {
		s.logger().Error("apron: Config.Links named no address", "error", err)
		r.fail(internalError())
		return
	}
	v, _ := s.links.LoadOrStore(mirror, &link{s: s, mirror: mirror, users: map[string]*remoteUser{}})
	l := v.(*link)
	// What the member is sent from now on goes after the auth result
	// (§3.2.2), as for any sign-in.
	c.hold()
	defer func() { c.release(r.failed()) }()
	// Before open, which adds c to the link's connections, so that a
	// connection that ends at once is detached.
	c.link.Store(l)
	member, err := l.open(c)
	if err != nil {
		c.link.Store(nil)
		r.fail(s.protocolError(ctx, "auth", err))
		return
	}
	you := member.Identity()
	// The link's user names its mirror, whatever the backend made of the
	// member's ext.
	you.Ext = you.Ext.With(apron.RemoteExt, apron.Remote{Server: mirror})
	c.SetIdentity(you)
	r.reply(apron.AuthResult{You: apron.CurrentUser{User: you}})
}

// open returns the link's member, which it opens unless it is open, and
// adds c to the connections its frames go to, at once, so that the
// member's end, from then on, ends c too. An open member holds the
// mirror's host (Server.linkHosts) until it ends: a mirror whose host
// another holds is refused, as their users' user_ids would be the same.
func (l *link) open(c *Conn) (*Local, error) {
	l.opening.Lock()
	defer l.opening.Unlock()
	l.mu.Lock()
	member := l.member
	if member != nil && member.Err() == nil {
		l.setConns(append(slices.Clip(l.conns), c))
		l.mu.Unlock()
		return member, nil
	}
	l.mu.Unlock()
	if member != nil {
		// Ended, before its goroutine ended the link.
		l.end(member)
	}
	host := apron.IDHost(l.mirror)
	if other, held := l.s.linkHosts.LoadOrStore(host, l.mirror); held && other != l.mirror {
		l.s.logger().Error("apron: Config.Links named two mirrors of one host", "mirror", l.mirror, "other", other)
		return nil, apron.Denied("Another server of this host is linked here")
	}
	// The member's own frames, its server frame and the replies to its
	// calls, stay its own; what the backend sends it once it is open goes
	// to the link's connections, as it is queued (Conn.tee), so that a
	// request's records are queued to them before its result, as to any
	// member (Order).
	member, err := l.local(apron.User{UserID: host, Name: host, Ext: apron.Ext{}.With(apron.RemoteExt, apron.Remote{Server: l.mirror})})
	if err != nil {
		l.s.linkHosts.CompareAndDelete(host, l.mirror)
		return nil, err
	}
	l.mu.Lock()
	l.member = member
	l.setConns([]*Conn{c})
	l.mu.Unlock()
	go func() {
		// A member that ends, such as one removed from the room, ends the
		// link; the next sign-in opens another.
		<-member.Done()
		l.end(member)
	}()
	return member, nil
}

// local opens the link's member, or a remote user's connection, as user,
// in the link's deduplication scope, whatever OnConnect set (serve).
func (l *link) local(user apron.User) (*Local, error) {
	conn, err := l.s.Local(LocalOptions{User: user})
	if err == nil {
		conn.Conn().SetDedupScope(linkScope(l.mirror))
	}
	return conn, err
}

// linkScope is the deduplication scope (§1.2) of the link of mirror: its
// resend on any of its connections is a duplicate.
func linkScope(mirror string) string { return "link\x00" + mirror }

// end ends the link, if member is still its member: its connections and
// its remote users' end, and the users leave with it.
func (l *link) end(member *Local) {
	l.mu.Lock()
	if l.member != member {
		l.mu.Unlock()
		return
	}
	conns, users := l.conns, l.users
	l.member, l.conns, l.users = nil, nil, map[string]*remoteUser{}
	l.s.linkHosts.CompareAndDelete(apron.IDHost(l.mirror), l.mirror)
	l.mu.Unlock()
	for _, c := range conns {
		// After what is queued, such as the reply to the link's own
		// room_leave.
		c.CloseWithError(apron.Denied("This link is no longer in the room"))
	}
	for _, u := range users {
		u.conn.Close()
	}
}

// detach forgets a connection of the link that ended.
func (l *link) detach(c *Conn) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if i := slices.Index(l.conns, c); i >= 0 {
		l.setConns(slices.Delete(slices.Clone(l.conns), i, i+1))
	}
}

// setConns replaces the link's connections, with l.mu held.
func (l *link) setConns(conns []*Conn) {
	l.conns = conns
	if l.member != nil {
		l.member.Conn().tee.Store(&conns)
	}
}

// serve answers a request of the link: as the remote user that its
// ext.remote.user_id names, on that user's connection, or as the link, on
// its member, for the methods it sends as itself (asLink). Either
// connection serves it as it serves any request of its own (Local.relay),
// deduplicated by the link's id for it (§1.2), in the scope of the link's
// own that both connections have (linkScope).
func (l *link) serve(ctx context.Context, r *Request) {
	params, origin, err := takeRemote(r.params)
	if err != nil {
		r.fail(apron.InvalidParams(err.Error()))
		return
	}
	l.mu.Lock()
	on := l.member
	l.mu.Unlock()
	if on == nil {
		// The member ended, which ends this connection too.
		r.fail(apron.Denied("This link is no longer in the room"))
		return
	}
	var me apron.MeParams
	if r.Method == "me" {
		_ = json.Unmarshal(params, &me)
	}
	switch {
	case origin.UserID == "":
		if !asLink[r.Method] || me.Name.Set {
			r.fail(apron.Denied("A link sends this only as a remote user (ext.remote.user_id)"))
			return
		}
	case !actsAs[r.Method]:
		r.fail(apron.InvalidParams("ext.remote.user_id acts as a remote user only in message, reactions, me, room_join, room_leave, and room_set"))
		return
	case origin.Server != "" && origin.Server != l.mirror:
		r.fail(apron.Unsupported("This server takes no users that a link relays from another server"))
		return
	default:
		if _, err := remote.DeriveUserID(origin.UserID, l.mirror); err != nil {
			r.fail(apron.InvalidParams(err.Error()))
			return
		}
	}
	if r.Method == "room_leave" && l.s.config.OnlyRoom != "" {
		l.leaveOnly(r, params, on, origin.UserID)
		return
	}
	if origin.UserID != "" {
		if on, err = l.actAs(ctx, origin, me.Name); err != nil {
			r.fail(l.s.protocolError(ctx, r.Method, err))
			return
		}
	}
	result, err := on.relay(ctx, r.ID, r.Method, params)
	if err != nil {
		r.fail(l.s.protocolError(ctx, r.Method, err))
		return
	}
	r.reply(result)
}

// leaveOnly answers a room_leave of the link's on a server of one room
// (OnlyRoom): leaving it is leaving. As a remote user, its connection
// ends, and opens again with the user's next request; as the link, such
// as a mirror that revokes, the member ends, and the link with it. No
// handler serves it, so it is not deduplicated: a resend leaves again.
func (l *link) leaveOnly(r *Request, params jsontext.Value, member *Local, user string) {
	var leave apron.RoomLeaveParams
	if err := json.Unmarshal(params, &leave); err != nil || checkOnlyRoom(l.s.config.OnlyRoom, leave.RoomID) != nil {
		r.fail(apron.InvalidParams("No such room"))
		return
	}
	r.reply(nil)
	if user == "" {
		member.Close()
	} else {
		l.leave(user)
	}
}

// actAs returns the connection of the remote user that a request of the
// link's acts as, ext.remote, renamed first, with me, when the request
// carries a name that it did not have the user take last: the user's
// name on the mirror, ext.remote.name, unless the request is a me that
// names it, named, which wins.
func (l *link) actAs(ctx context.Context, remote apron.Remote, named apron.Change[string]) (*Local, error) {
	name := remote.Name
	if named.Set {
		name = named.Value
	}
	on, stale, err := l.user(remote.UserID, name)
	if err != nil {
		return nil, err
	}
	if stale && !named.Set {
		// Renamed as me renames, which the backend announces as usual; a
		// name it refuses leaves the request to go on all the same.
		if _, err := on.Call(ctx, "me", apron.MeParams{Name: apron.To(name)}); err != nil {
			l.s.logger().Info("apron: a remote user's name from its link was not applied", "user", remote.UserID, "error", err)
		}
	}
	return on, nil
}

// found returns the open connection of the mirror's user id, if any, and
// whether it is to take name (user).
func (l *link) found(id, name string) (conn *Local, stale, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	u := l.users[id]
	if u == nil || u.conn.Err() != nil {
		return nil, false, false
	}
	stale = name != "" && name != u.name
	if stale {
		u.name = name
	}
	return u.conn, stale, true
}

// user returns the connection of the mirror's user id, which it opens as
// the remote user whose user_id derives from id (remote.DeriveUserID),
// named name, or id, unless it is open; and
// whether the open one is to take name, which is not "" and not the name
// its link last had it take, which it notes as taken. A new user past
// maxRemoteUsers is refused, as is one while the link ends.
func (l *link) user(id, name string) (conn *Local, stale bool, err error) {
	if conn, stale, ok := l.found(id, name); ok {
		return conn, stale, nil
	}
	l.opening.Lock()
	defer l.opening.Unlock()
	if conn, stale, ok := l.found(id, name); ok {
		return conn, stale, nil
	}
	userID, err := remote.DeriveUserID(id, l.mirror)
	if err != nil {
		return nil, false, apron.InvalidParams(err.Error())
	}
	l.mu.Lock()
	if _, known := l.users[id]; !known && len(l.users) >= maxRemoteUsers {
		maps.DeleteFunc(l.users, func(_ string, u *remoteUser) bool { return u.conn.Err() != nil })
		if len(l.users) >= maxRemoteUsers {
			l.mu.Unlock()
			return nil, false, apron.Denied(fmt.Sprintf("This link has %d remote users, as many as it may", maxRemoteUsers))
		}
	}
	l.mu.Unlock()
	openAs := func(name string) (*Local, error) {
		return l.local(apron.User{
			UserID: userID,
			Name:   cmp.Or(name, id),
			Ext:    apron.Ext{}.With(apron.RemoteExt, apron.Remote{Server: l.mirror, UserID: id}),
		})
	}
	conn, err = openAs(name)
	if err != nil && name != "" {
		// A name never fails the request: the user opens without it.
		conn, err = openAs("")
	}
	if err != nil {
		return nil, false, err
	}
	// What the room sends the user goes nowhere: the member is sent it
	// too. Replies to its calls are its own.
	conn.Conn().tee.Store(&[]*Conn{})
	l.mu.Lock()
	if l.member == nil || l.member.Err() != nil {
		// The link ended as the user opened: the user goes with it.
		l.mu.Unlock()
		conn.Close()
		return nil, false, apron.Denied("This link is no longer in the room")
	}
	l.users[id] = &remoteUser{conn: conn, name: name}
	l.mu.Unlock()
	return conn, false, nil
}

// leave ends the connection of the mirror's user id, if open, and forgets
// its name.
func (l *link) leave(id string) {
	l.mu.Lock()
	u := l.users[id]
	delete(l.users, id)
	l.mu.Unlock()
	if u != nil {
		u.conn.Close()
	}
}

// takeRemote returns params without ext.remote, which acts as a user on
// this server alone, and the ext.remote it had.
func takeRemote(params jsontext.Value) (jsontext.Value, apron.Remote, error) {
	if len(params) == 0 {
		return params, apron.Remote{}, nil
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(params, &fields); err != nil {
		return nil, apron.Remote{}, err
	}
	var ext apron.Ext
	if raw, ok := fields["ext"]; ok {
		if err := json.Unmarshal(raw, &ext); err != nil {
			return nil, apron.Remote{}, err
		}
	}
	raw, ok := ext[apron.RemoteExt]
	if !ok {
		return params, apron.Remote{}, nil
	}
	var remote apron.Remote
	if err := json.Unmarshal(raw, &remote); err != nil {
		return nil, apron.Remote{}, err
	}
	delete(ext, apron.RemoteExt)
	if len(ext) == 0 {
		delete(fields, "ext")
	} else {
		fields["ext"], _ = json.Marshal(ext)
	}
	out, err := json.Marshal(fields)
	return out, remote, err
}
