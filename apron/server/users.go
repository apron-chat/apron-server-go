package server

import (
	"bytes"
	"iter"
	"slices"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/apron/internal/core"
)

// ApplyMe returns old with what a me request changes (§3.3.2), merged as
// the protocol merges it: a name or avatar the request carries replaces
// old's, and "" clears it; its ext merges into old's (MergeExt). Status is
// left as it was: the chosen status is capability status's (§4.5.1),
// which others see as the shown status, so a backend with it applies it
// itself, and publishes the two views with PublishUser. The backend
// checks the result against its own policy, such as a name's length, or
// normalizes it, before it makes it the user's. The result shares nothing
// with old.
func ApplyMe(old apron.User, p apron.MeParams) apron.User {
	u := old.Clone()
	p.Name.Apply(&u.Name)
	p.Avatar.Apply(&u.Avatar)
	if p.Ext != nil {
		u.Ext = core.CloneExt(apron.MergeExt(old.Ext, p.Ext))
	}
	return u
}

// Audience is who PublishUserTo tells of a change: Own, the user's own
// connections, which are sent the user's view of it, and Others, everyone
// else it concerns, sent theirs, each by the backend's own lists.
type Audience struct {
	Own, Others iter.Seq[*Conn]
}

// UserChange is a change of a user (§3.3.3), which PublishUser announces,
// as its two audiences see it: the user's own connections, which are sent
// you, and everyone else, who are sent new. The two see different objects
// when the user's own see what the user chose, and others what the server
// shows of it, such as the chosen status and the shown one (§4.5.2); most
// changes set Before and After alone. (On the wire, the user's own are sent
// After as you, and others the shown one as new, with old for a user_id
// change.)
type UserChange struct {
	// Before and After are the user before and after the change as its own
	// connections see it: what the backend last made their identity and
	// told their clients, and what it makes them now.
	Before, After apron.User
	// ShownBefore and ShownAfter are the user before and after the change
	// as everyone else sees it, when ShownAfter has a user_id; without one,
	// others see Before and After. Their user_ids are Before's and After's,
	// whatever they hold. A change may be others' alone, such as a shown status
	// that follows the user's connections while the chosen one stays.
	ShownBefore, ShownAfter apron.User
	// Except, if set, is one of the user's own connections that is told
	// of the change otherwise, and is sent nothing, nor given an identity:
	// the one whose me or auth result carries the user, complete (§3.3.2),
	// and makes it the connection's as it is sent (see ProfileHandler).
	Except *Conn
}

// PublishUser announces a change of a user (§3.3.3), and reports whether
// there was one: whether either view of it changed anything, as User.Patch
// tells. Each audience is sent the patch of its own view, and only when
// that view changed:
//
//   - the user's own connections, those signed in as After's user_id or
//     Before's, but Except, get After as their identity (Conn.SetIdentity),
//     and are sent {"you": After.Patch(Before)};
//   - the other signed-in connections for which shares returns true, or
//     every one when shares is nil, are sent
//     {"new": ShownAfter.Patch(ShownBefore)}, or After's patch when
//     ShownAfter is unset, with the old user as old when the user_id
//     changed, as when a guest becomes an account.
//
// A patch of a remote user carries its ext.remote, changed or not, as each
// of its user objects does (ext:remote).
//
// A backend tells others only of users who share a room with them
// (§3.3.3): shares says who does. A change of the user's own profile, as
// a rename, is the simplest:
//
//	srv.PublishUser(server.UserChange{Before: old, After: renamed}, nil)
//
// When nothing changed, PublishUser does nothing at all: it neither walks
// the connections nor calls SetIdentity, so a backend may call it on every
// change it might have made, and learn from the result whether it did.
// Patch covers every field of User, so nothing changed means After is
// Before; Before is what the backend last made the user's connections' identity and
// told their clients, and a connection whose identity is something else,
// such as one the backend set itself with Conn.SetIdentity, is the backend's
// to bring up to date. When only others' view changed, the user's own
// connections are neither sent anything nor given an identity.
//
// Like Broadcast, it never blocks, and is meant to be called while the
// backend holds the lock of the change, so that every connection gets a
// user's changes in the order they were made; shares is called in the
// caller's goroutine, so it may read what that lock guards.
//
// PublishUser walks every open connection, and calls shares on each: a
// change of a user in a room of few, among many connections, costs every
// connection. A backend that keeps each room's members, and each user's
// connections, tells the change to them with PublishUserTo, which walks
// only those.
func (s *Server) PublishUser(change UserChange, shares func(*Conn) bool) bool {
	p, changed := s.publication(change)
	if !changed {
		return false
	}
	var w waker
	defer w.wake()
	for _, c := range s.openConns() {
		switch {
		case c.UserID() == "", c == change.Except, c.link.Load() != nil:
		case p.own(c):
			p.sendOwn(c, &w)
		case p.others != nil && (shares == nil || shares(c)):
			p.sendOthers(c, &w)
		}
	}
	return true
}

// PublishUserTo announces a change of a user as PublishUser does, to the
// connections the backend names rather than to those a filter picks of
// every open connection: own, the user's own connections, and others,
// those that share a room with the user, such as from the backend's own
// lists of each room's members. A backend that keeps them so tells each
// change to those it concerns, without walking every connection, as
// BroadcastTo sends a frame.
//
// Of to.Own, the connections signed in as After's user_id or Before's, but
// Except, get After as their identity and are sent the patch of their view;
// of to.Others, the signed-in connections that are not the user's own,
// but Except, are sent the patch of theirs. Either may be nil, for none. A
// connection named twice is sent the patch twice: others are once each,
// such as from a set. Like PublishUser, it does nothing at all when
// nothing changed, never blocks, and is meant to be called while the
// backend holds the lock of the change.
func (s *Server) PublishUserTo(change UserChange, to Audience) bool {
	own, others := to.Own, to.Others
	p, changed := s.publication(change)
	if !changed {
		return false
	}
	var w waker
	defer w.wake()
	if own != nil {
		for c := range own {
			if p.own(c) {
				p.sendOwn(c, &w)
			}
		}
	}
	if others != nil {
		for c := range others {
			if !p.own(c) {
				p.sendOthers(c, &w)
			}
		}
	}
	return true
}

// publication is a change of a user as its audiences are sent it: you,
// for the user's own connections, when their view changed, and others,
// for everyone else's, when theirs did, each nil when it did not, or
// could not be encoded.
type publication struct {
	change      UserChange
	you, others apron.Frame
	youChanged  bool
}

// publication encodes a change of a user for its audiences, and reports
// whether either view of it changed.
func (s *Server) publication(change UserChange) (publication, bool) {
	old, cur := change.Before, change.After
	if change.ShownAfter.UserID == "" && sameUser(old, cur) {
		// Patch allocates even to find nothing: the common case, as for a
		// backend that publishes every member's user to tell which changed.
		return publication{}, false
	}
	oldShown, curShown := old, cur
	if change.ShownAfter.UserID != "" {
		oldShown, curShown = change.ShownBefore, change.ShownAfter
		oldShown.UserID, curShown.UserID = old.UserID, cur.UserID
	}
	yours, youChanged := cur.Patch(old)
	theirs, othersChanged := curShown.Patch(oldShown)
	if !youChanged && !othersChanged {
		return publication{}, false
	}
	keepRemote(&yours, cur)
	keepRemote(&theirs, curShown)
	p := publication{change: change, youChanged: youChanged}
	var err error
	if youChanged {
		p.you, err = apron.Encode(userFrame{You: &yours})
	}
	if othersChanged && err == nil {
		update := userFrame{New: &theirs}
		if old.UserID != "" && old.UserID != cur.UserID {
			old := oldShown.Clone()
			update.Old = &old
		}
		p.others, err = apron.Encode(update)
	}
	if err != nil {
		s.logger().Error("apron: encoding a user notification", "user_id", cur.UserID, "error", err)
		p.you, p.others = nil, nil
	}
	return p, true
}

// keepRemote adds u's ext.remote to patch, a patch of u, when it lacks it:
// every user object of a remote user carries its remote, a patch too, as
// of a change of its name alone (ext:remote).
func keepRemote(patch *apron.CurrentUser, u apron.User) {
	value, ok := u.Ext[remote.Key]
	if !ok || patch.Ext[remote.Key] != nil {
		return
	}
	if patch.Ext == nil {
		patch.Ext = make(apron.Ext, 1)
	}
	patch.Ext[remote.Key] = value
}

// userFrame is a user notification as an apron.UserUpdate encodes it, of
// the objects it carries rather than copies of them: what the Server
// encodes of every user change.
type userFrame struct {
	You *apron.CurrentUser `json:"you,omitzero"`
	New *apron.CurrentUser `json:"new,omitzero"`
	Old *apron.User        `json:"old,omitzero"`
}

// Method makes a userFrame a Notification.
func (userFrame) Method() string { return "user" }

// own reports whether c is one of the user's own connections: signed in
// as After's user_id or Before's, and not Except, which is sent nothing.
func (p *publication) own(c *Conn) bool {
	id := c.UserID()
	return id != "" && c != p.change.Except && (id == p.change.After.UserID || id == p.change.Before.UserID)
}

// sendOwn gives one of the user's own connections its identity, and
// sends it its view's patch, when that view changed.
func (p *publication) sendOwn(c *Conn, w *waker) {
	if p.youChanged {
		c.SetIdentity(p.change.After)
		if p.you != nil {
			c.sendDeferred(p.you, w)
		}
	}
}

// sendOthers sends a connection that is not the user's own the patch of
// others' view, when it changed, and the connection is signed in, and not
// Except.
func (p *publication) sendOthers(c *Conn, w *waker) {
	if p.others != nil && c != p.change.Except && c.UserID() != "" {
		c.sendDeferred(p.others, w)
	}
}

// sameUser reports whether a and b are the same user object, which Patch
// finds no change in, without allocating.
func sameUser(a, b apron.User) bool {
	if a.UserID != b.UserID || a.Name != b.Name || a.Avatar != b.Avatar || a.Status != b.Status || a.Seen != b.Seen ||
		!slices.Equal(a.Roles, b.Roles) || !bytes.Equal(a.Unknown, b.Unknown) || len(a.Ext) != len(b.Ext) {
		return false
	}
	for key, value := range a.Ext {
		if kept, ok := b.Ext[key]; !ok || !bytes.Equal(kept, value) {
			return false
		}
	}
	return true
}
