package aprond

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"iter"
	"maps"
	"slices"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/aprond/internal/rooms"
)

// maxListedRooms caps `not_joined` in a room_list result; `joined` is never
// truncated (§4.2.1).
const maxListedRooms = 200

// roomState is a room: its current record, its log, and its members, with
// the rules of who may see it (rooms.Room). The rooms module keeps them;
// this file serves the rooms requests and delivers what their changes
// return.
type roomState = rooms.Room[*userState]

// MemberID is u's user_id, as rooms know it (rooms.Member).
func (u *userState) MemberID() string { return u.id }

// MemberScope is the rooms u is limited to, nil for none (rooms.Member):
// its view, its own scope (viewChangedLocked).
func (u *userState) MemberScope() *rooms.Scope { return u.view }

// MemberFrom is u as records carry it (rooms.Member).
func (u *userState) MemberFrom() roomlog.Author { return u.from() }

// privateRooms counts the top-level private rooms u is in, which
// Config.MaxPrivateRooms bounds. Their threads are not counted: only their
// members can be added to those.
func (u *userState) privateRooms() int {
	n := 0
	for _, r := range u.joined {
		if r.Private() && r.Parent() == nil {
			n++
		}
	}
	return n
}

// privateRoomsFullLocked reports whether u is in as many top-level private
// rooms as Config.MaxPrivateRooms allows, so may not be in another.
func (s *Server) privateRoomsFullLocked(u *userState) bool {
	return s.config.MaxPrivateRooms > 0 && u.privateRooms() >= s.config.MaxPrivateRooms
}

// visibleRoomLocked returns the room named id if u may see it, or nil.
func (s *Server) visibleRoomLocked(u *userState, id string) *roomState {
	return s.rooms.Visible(id, u)
}

// visibleMessageLocked returns the message named id if u may see the room
// it is in, or nil.
func (s *Server) visibleMessageLocked(u *userState, id string) *messageState {
	return s.rooms.VisibleMessage(id, u)
}

// mayRemoveLocked reports whether u may remove others from r, with /kick
// or room_leave's user_id (§4.2.2, §4.1): the room's creator, or a user
// whose tier or roles let it (CapRemoveMembers), by default one with the
// admin or moderator role.
func (s *Server) mayRemoveLocked(r *roomState, u *userState) bool {
	return r.Creator() == u.id || s.permitsLocked(u, CapRemoveMembers)
}

// editCapabilityLocked is the capability that editing r's record takes: edit_room,
// or manage_rooms for a room newcomers may see (confinedLocked).
func (s *Server) editCapabilityLocked(r *roomState) Capability {
	if s.confinedLocked(r) {
		return CapManageRooms
	}
	return CapEditRoom
}

// mayEditRoomLocked refuses u an edit of r's record that its tier and roles
// do not let it make (editCapabilityLocked).
func (s *Server) mayEditRoomLocked(u *userState, r *roomState) *Error {
	switch need := s.editCapabilityLocked(r); {
	case s.permitsLocked(u, need):
		return nil
	case need == CapManageRooms:
		return s.refusedLocked(u, Denied(fmt.Sprintf("Only an admin or moderator can edit %s", r.Title())))
	}
	return s.refusedLocked(u, Denied(fmt.Sprintf("You may not edit %s", r.Title())))
}

// cursorFramesLocked renders the read cursors kept for a room that the
// server sends after listing it (§4.6): every member's cursor for a room u
// has joined, which delivers read receipts, and otherwise only u's own.
func (s *Server) cursorFramesLocked(u *userState, r *roomState) []apron.Frame {
	var frames []apron.Frame
	for userID, cursor := range r.Reads() {
		if u.joined[r.ID()] == nil && userID != u.id {
			continue
		}
		frames = append(frames, apron.Frame(encodeNotification(apron.Activity{
			RoomID: r.ID(), From: cursor.From.User(), ReadMessageID: apron.LogID(cursor.ID),
		})))
	}
	return frames
}

// roomViewOfLocked is a room's current record with its delivery fields
// (§4.2): its log head, and the inclusive lower bound of retained history.
// The Go server retains every record, so history always starts at the
// room's creation record. The record is the room's as an apron.Room, kept
// while it is the same (rooms.Room.CachedRecord), with its links' ext.remote
// while they are (CachedShared); it is never changed, so the view may be
// encoded after s.mu is released.
func (s *Server) roomViewOfLocked(r *roomState) apron.RoomView {
	created := apron.LogID(r.Log().HistoryID())
	room := r.CachedRecord(roomOf)
	if remote := s.roomRemoteLocked(r.ID()); !remote.Equal(apron.Remote{}) {
		// With copies the cached record's ext, which is shared, once for
		// the record and the links' bindings.
		room = r.CachedShared(s.sharedVersion, roomOf, func(room apron.Room) apron.Room {
			room.Ext = room.Ext.With(apron.RemoteExt, remote)
			return room
		})
	}
	return apron.RoomView{Room: room, LatestLogID: apron.LogID(r.Log().Latest()), HistoryLogID: apron.At(created)}
}

// roomOf is a room record as an apron.Room, which keeps any member it has
// no field for (Unknown), so that it encodes as the record.
func roomOf(record roomlog.RoomRecord) apron.Room {
	return decodeRecord[apron.Room](encodeJSON(record))
}

// decodeRecord decodes a logged record, which the server encoded, as the
// package apron type of its kind, which keeps any member it has no field for
// (Unknown), so that it encodes as the record. A record that is not one is
// the zero value, as none is.
func decodeRecord[T any](raw jsontext.Value) T {
	var record T
	_ = json.Unmarshal(raw, &record)
	return record
}

// deliverLocked sends a frame to every connection of every member of the
// given rooms, once per connection. The frame is encoded once for all of them.
func (s *Server) deliverLocked(frame any, rooms ...*roomState) {
	s.srv.BroadcastTo(apron.Frame(render(frame)), membersConns(rooms, nil))
}

// membersConns yields the connections of the members of rooms but except,
// each member's once: those of one room are each one member, and only
// several rooms' are told apart.
func membersConns(rooms []*roomState, except *userState) iter.Seq[*server.Conn] {
	return func(yield func(*server.Conn) bool) {
		var seen map[string]bool
		if len(rooms) > 1 {
			seen = make(map[string]bool)
		}
		for _, r := range rooms {
			for id, member := range r.Members() {
				if member == except {
					continue
				}
				if seen != nil {
					if seen[id] {
						continue
					}
					seen[id] = true
				}
				for c := range member.clients {
					if !yield(c.conn) {
						return
					}
				}
			}
		}
	}
}

// render encodes a frame once for sending to many connections.
func render(frame any) jsontext.Value {
	if payload, rendered := frame.(jsontext.Value); rendered {
		return payload
	}
	return encodeJSON(frame)
}

// encodeNotification renders a typed notification once, such as a
// room_update (§4.2.3) or an activity (§4.6), for sending to many
// connections.
func encodeNotification[N apron.Notification](n N) jsontext.Value {
	frame, err := apron.Encode(n)
	if err != nil {
		return nil
	}
	return jsontext.Value(frame)
}

// deliverMembershipLocked sends a membership record to the room's members
// but u, as room_update memberships (§4.2.3); u's connections receive it
// with the room_update that tells them of the change.
func (s *Server) deliverMembershipLocked(membership apron.Membership, r *roomState, u *userState) {
	frame := apron.Frame(encodeNotification(apron.RoomUpdate{Memberships: []apron.Membership{membership}}))
	s.srv.BroadcastTo(frame, membersConns([]*roomState{r}, u))
}

// joinedLocked makes u a member of r and logs the membership
// (rooms.Table.Join), which it returns for delivery in a room_update's
// memberships (§4.2.3). It reports false, and changes nothing, if u was a
// member already or r is outside u's scope.
func (s *Server) joinedLocked(u *userState, r *roomState) (apron.Membership, bool) {
	record, added := s.rooms.Join(r, u, u.from())
	if !added {
		return apron.Membership{}, false
	}
	u.joined[r.ID()] = r
	delete(u.LeftAt, r.ID())
	s.users.Touch(u.id)
	// Its membership record always calls u's webhooks (§4.9.4).
	s.webhookJoinedLocked(u, r, record)
	return decodeRecord[apron.Membership](record.Raw), true
}

// linkJoinedLocked follows u joining r: a link's account shares r, and
// its threads, from now on (linkAccountJoinedLocked).
func (s *Server) linkJoinedLocked(u *userState, r *roomState) {
	if u.Link != "" {
		s.linkAccountJoinedLocked(u, r)
	}
}

// addMemberLocked joins u to r (joinedLocked) and delivers the membership
// to the room's other members (§4.2.2); u's status goes to those who did
// not share a room with u, and u's unread counts r.
func (s *Server) addMemberLocked(u *userState, r *roomState) (apron.Membership, bool) {
	membership, added := s.joinedLocked(u, r)
	if !added {
		return apron.Membership{}, false
	}
	s.deliverMembershipLocked(membership, r, u)
	s.announceJoinStatusLocked(u, r)
	s.unreadChangedLocked(u, r.ID())
	return membership, true
}

// joinDefaultRoomLocked joins a new identity to its default room, general
// unless its tier names another (defaultRoomLocked), so its room list is
// not empty; none for a tier that sees joined rooms alone (JoinedRooms), whose
// users the server or others add to rooms. Like any join, its connections receive
// room_update joined with the membership (§4.2.3), after the auth result
// (§3.2).
func (s *Server) joinDefaultRoomLocked(u *userState) {
	if s.tierOfLocked(u).joined {
		return
	}
	if r := s.defaultRoomLocked(u); r != nil {
		s.joinLocked(u, r)
	}
}

// joinLocked joins u to r: the room's other members receive the membership,
// and u's connections one room_update with the room, its members, and the
// membership (§4.2.2). It reports whether u was not a member before.
func (s *Server) joinLocked(u *userState, r *roomState) bool {
	membership, added := s.addMemberLocked(u, r)
	if !added {
		return false
	}
	// The room_update lists the room's members: one with no connection to
	// send it to, such as an account an invitation makes, is not rendered.
	if len(u.clients) > 0 {
		u.send(s.joinedUpdateLocked(r, membership))
	}
	s.linkJoinedLocked(u, r)
	return true
}

// joinedUpdateLocked renders room_update joined for r: its record with its
// members, as bare user objects with their status, their complete objects
// in `users`, and the memberships that joined the user, if any (§4.2.3).
func (s *Server) joinedUpdateLocked(r *roomState, memberships ...apron.Membership) jsontext.Value {
	view := s.roomViewOfLocked(r)
	members, listed := s.membersLocked(&view, r)
	return encodeNotification(joinedUpdate{
		Joined: []encodedRoomView{{RoomView: view, Members: members}}, Users: profiles(listed), Memberships: memberships,
	})
}

// joinedUpdate is a room_update whose joined room's members are encoded,
// each kept while the user is the same (userState.shownEncoded).
type joinedUpdate struct {
	Joined      []encodedRoomView   `json:"joined"`
	Memberships []apron.Membership  `json:"memberships,omitempty"`
	Users       []apron.CurrentUser `json:"users,omitempty"`
}

// Method makes a joinedUpdate a Notification.
func (joinedUpdate) Method() string { return "room_update" }

// encodedRoomView is a RoomView with its members encoded, in place of its
// own Members.
type encodedRoomView struct {
	apron.RoomView
	Members []server.EncodedUser `json:"members"`
}

// membersLocked returns a room's members as bare user objects encoded,
// ordered by user_id, for its view, and the members. Each carries the shown
// status, offline and "" included, and seen with offline, as every current
// user object a listing carries does (§4.5.2); their complete objects go
// in `users`. A room with more than Config.MaxListedMembers lists only its
// most recently active members and adds member_count, the total (§4.2.1).
func (s *Server) membersLocked(view *apron.RoomView, r *roomState) ([]server.EncodedUser, map[string]*userState) {
	ids, truncated := r.ListedMemberIDs(s.config.MaxListedMembers)
	if truncated {
		view.MemberCount = r.MemberCount()
	}
	listed := make(map[string]*userState, len(ids))
	members := make([]server.EncodedUser, len(ids))
	for i, id := range ids {
		member := r.Member(id)
		listed[id] = member
		members[i] = member.shownEncoded()
	}
	return members, listed
}

// leaveLocked removes u from r (§4.2.2): the room's other members receive
// the logged membership, and u's connections one room_update with left and
// the membership. It reports whether u was a member.
func (s *Server) leaveLocked(u *userState, r *roomState) bool {
	record, left := s.rooms.Leave(r, u, u.from())
	if !left {
		return false
	}
	membership := decodeRecord[apron.Membership](record.Raw)
	s.deliverMembershipLocked(membership, r, u)
	delete(u.joined, r.ID())
	u.LeftAt[r.ID()] = record.ID
	s.users.Touch(u.id)
	u.send(encodeNotification(apron.RoomUpdate{Left: []apron.RoomRef{{RoomID: r.ID()}}, Memberships: []apron.Membership{membership}}))
	// So does a leave's (§4.9.4).
	s.webhookLeftLocked(u, r.ID(), record)
	// The room no longer counts toward the user's unread (§4.9), and
	// neither do the threads of a private room, joined or not, which the
	// user can no longer see: their counts are all taken again.
	if r.Private() {
		s.hideThreadsLocked(u, r)
		s.unreadChangedLocked(u, "")
		// Writes into what u can no longer see end.
		s.endRefusedWritesLocked(u)
	} else {
		s.unreadChangedLocked(u, r.ID())
	}
	if u.Link != "" {
		s.linkAccountLeftLocked(u, r)
	}
	return true
}

// hideThreadsLocked follows u leaving the private room r: u can no longer see
// the threads it could see there, at any depth, so u leaves those it joined,
// which stops their deliveries, and u's connections receive room_update left
// for the others, which they may know from room_update updated (§4.2.3). A
// private thread u was not in was never visible to u, so it and its threads
// are passed over, and one u was in is left, which hides its own threads.
func (s *Server) hideThreadsLocked(u *userState, r *roomState) {
	var hidden []apron.RoomRef
	var walk func(*roomState)
	walk = func(room *roomState) {
		for _, thread := range room.Children() {
			switch {
			case thread.Private() && thread.Member(u.id) == nil:
			case thread.Private():
				s.leaveLocked(u, thread)
			default:
				if !s.leaveLocked(u, thread) {
					hidden = append(hidden, apron.RoomRef{RoomID: thread.ID()})
				}
				walk(thread)
			}
		}
	}
	walk(r)
	if len(hidden) > 0 {
		u.send(encodeNotification(apron.RoomUpdate{Left: hidden}))
		for _, ref := range hidden {
			s.webhookLeftLocked(u, ref.RoomID, nil)
		}
	}
}

// announceRoomLocked sends a room's current record as room_update updated to
// its members, the parent's members for a thread that is not private, the
// members of also, the room a thread moved out of (§4.2.3), and editor, if
// any.
func (s *Server) announceRoomLocked(r *roomState, editor *userState, also ...*roomState) {
	audience := maps.Collect(r.Members())
	if r.Parent() != nil && !r.Private() {
		maps.Insert(audience, r.Parent().Members())
	}
	for _, room := range also {
		maps.Insert(audience, room.Members())
	}
	if editor != nil {
		audience[editor.id] = editor
	}
	frame := encodeNotification(apron.RoomUpdate{Updated: []apron.RoomView{s.roomViewOfLocked(r)}})
	for _, member := range audience {
		// A thread's record goes to its parent's members who may see it.
		if r.VisibleTo(member) {
			member.send(frame)
		}
	}
}

// setRoom creates a room (no room_id) or merges into an existing room's
// client fields (§4.2.4). private is fixed at creation and ignored on
// updates, so an omitted private is kept; a thread created without private
// takes its parent's. Any authenticated user may create rooms and threads and
// update any room they can see, as the access policy lets them
// (CapCreateRoom, CapCreateThread, CapEditRoom, CapManageRooms). An update
// with another parent_room_id moves a thread (moveTargetLocked says who
// may, and where to), and one with the same, or none, keeps it where it is.
//
// A new room joins only its creator, logging the creator's membership: the
// creator's connections receive room_update joined, then the membership,
// then the result. A new thread that is not private goes to the parent's
// other members as room_update updated, without joining them. An edit goes
// as updated to the room's members, to the parent's members for a thread
// that is not private, and to the editor; a move to the previous parent's
// members too (moveRoomLocked).
func (s *Server) setRoom(c *client, p apron.RoomSetParams, reply server.Reply[apron.RoomSetResult]) *Error {
	updating := p.RoomID != ""
	roomID, parentID := p.RoomID, p.ParentRoomID
	title, description := p.Title.Value, p.Description.Value
	if len(title) > maxTitleBytes {
		return &Error{Code: CodeTooLarge, Message: fmt.Sprintf("title is at most %d bytes", maxTitleBytes)}
	}
	if len(description) > maxDescriptionBytes {
		return &Error{Code: CodeTooLarge, Message: fmt.Sprintf("description is at most %d bytes", maxDescriptionBytes)}
	}
	extWrite := clientExt(p.Ext)
	private := p.Private == apron.Private

	s.lockAs(c)
	defer s.unlock()
	u := c.user
	var parent *roomState
	var keptExt extObject
	moving := false
	if updating {
		existing := s.visibleRoomLocked(u, roomID)
		if existing == nil {
			return invalidParams("Unknown room %q", roomID)
		}
		if err := s.mayEditRoomLocked(u, existing); err != nil {
			return err
		}
		parent = existing.Parent()
		if parentID != "" && (parent == nil || parentID != parent.ID()) {
			to, err := s.moveTargetLocked(u, existing, parentID)
			if err != nil {
				return err
			}
			parent, moving = to, true
		}
		keptExt = existing.Record().Ext
		// An edit merges into the room's client fields (§4.2.4): a field it
		// leaves out keeps its value, and "" clears it.
		title = p.Title.Or(existing.Record().Title)
		description = p.Description.Or(existing.Record().Description)
	} else if parentID != "" {
		if parent = s.visibleRoomLocked(u, parentID); parent == nil {
			return invalidParams("Unknown parent room %q", parentID)
		}
	} else if private && s.privateRoomsFullLocked(u) {
		return &Error{Code: CodeDenied, Message: fmt.Sprintf("You are in %d private rooms, the most at once; leave one to start another", s.config.MaxPrivateRooms)}
	}
	if !updating {
		if err := s.mayCreateRoomLocked(u, parent); err != nil {
			return err
		}
	}
	// ext merges into the room's (§4.12), and the limit applies to the
	// result; so do the other client fields, one level deep (§4.2.4).
	ext := mergeExt(keptExt, extWrite)
	if encodedSize(ext) > maxRoomExtBytes {
		return &Error{Code: CodeTooLarge, Message: fmt.Sprintf("The room's ext would be over %d bytes", maxRoomExtBytes)}
	}
	if err := s.admitPostLocked(u); err != nil {
		return err
	}
	if title == "" && parent != nil {
		// Servers title threads so clients unaware of parent_room_id render them.
		title = rooms.ThreadTitle(description)
	}
	// Empty client fields are left out of the record.
	fields := roomlog.RoomRecord{Title: title, Description: description}
	if len(ext) > 0 {
		fields.Ext = ext
	}
	if p.Private == apron.PrivacyDefault && !updating && parent != nil {
		// A thread created without private takes its parent's (§4.2.4).
		private = parent.Private()
	}
	// The server description may be general's, or, for some, that of the
	// default room the access policy gives them (frameView.defaultRoom).
	serverDescription, _ := s.profileValueLocked("description")
	// Room updates precede the result, so the room is known when it arrives.
	if updating {
		r := s.rooms.Get(roomID)
		roomDescription := r.Record().Description
		if moving {
			s.moveRoomLocked(u, r, parent, fields)
		} else {
			s.rooms.Update(r, fields)
			s.announceRoomLocked(r, u)
		}
		description, _ := s.profileValueLocked("description")
		if description != serverDescription || r.Record().Description != roomDescription && s.isDefaultRoomLocked(r) {
			s.announceServerLocked()
		}
		_ = reply.Send(apron.RoomSetResult{RoomID: r.ID()})
		return nil
	}
	// The room record and the membership are both logged before the
	// room_update, whose latest_log_id is then the membership's.
	r := s.rooms.Create("", parent, private, u.id, fields)
	membership, _ := s.joinedLocked(u, r)
	u.send(s.joinedUpdateLocked(r, membership))
	s.threadMadeLocked(r)
	// A private thread's record goes only to its own members.
	if parent != nil && !r.Private() {
		frame := encodeNotification(apron.RoomUpdate{Updated: []apron.RoomView{s.roomViewOfLocked(r)}})
		for id, member := range parent.Members() {
			if id != u.id && r.VisibleTo(member) {
				member.send(frame)
			}
		}
	}
	_ = reply.Send(apron.RoomSetResult{RoomID: r.ID()})
	return nil
}

// mayMoveRooms reports whether u may move threads into other rooms
// (§4.2.4): a user with the admin or moderator role, the users who may
// remove others from any room by default (CapRemoveMembers).
func mayMoveRooms(u *userState) bool {
	return u.hasRole(RoleAdmin) || u.hasRole(RoleModerator)
}

// moveTargetLocked returns the room parentID, into which u moves the thread
// r (§4.2.4), or refuses the move. A save may not make a top-level room a
// thread, and a thread may not move into a room u cannot see, nor into
// itself or one of its threads, which would make a cycle (invalid_params).
// Only users who may move threads move them (mayMoveRooms), and only a
// thread that everyone sees, into a room that everyone sees, so that the
// move changes who sees the thread for nobody: a private thread or a
// thread of a private room does not move, and nothing moves into one; nor
// does a thread move between rooms that the access policy's tiers see
// differently (tierRevealsLocked, either way), such as into or out of
// lobby mode's Lobby, as no message does, since the move would show the
// thread, its threads, and the room it was in, to a tier's users who could
// not see them. Nor does a thread move into or out of a room that is shared with another
// server or a bridge, on either side (sharedLocked), as a federation's
// mirror keeps each thread under the room where it started
// (recipes/trusted_federation.md) and a bridge's remote room would keep it
// too (denied).
func (s *Server) moveTargetLocked(u *userState, r *roomState, parentID string) (*roomState, *Error) {
	if r.Parent() == nil {
		return nil, invalidParams("Room %q is a top-level room, and a save cannot make it a thread", r.ID())
	}
	parent := s.visibleRoomLocked(u, parentID)
	if parent == nil {
		return nil, invalidParams("Unknown parent room %q", parentID)
	}
	if parent.Within(r) {
		return nil, invalidParams("A thread cannot move into itself or one of its threads")
	}
	if !mayMoveRooms(u) {
		return nil, Denied("Only an admin or a moderator can move threads")
	}
	if everyone, _ := r.Audience(); !everyone {
		return nil, Denied("A private thread, or a thread of a private room, cannot move")
	}
	if everyone, _ := parent.Audience(); !everyone {
		return nil, Denied("A thread cannot move into a private room or one of its threads")
	}
	if from := r.Parent(); s.tierRevealsLocked(from, parent) || s.tierRevealsLocked(parent, from) {
		return nil, Denied("A thread cannot move between rooms that different people can see")
	}
	if s.sharedLocked(r) || s.sharedLocked(parent) {
		return nil, Denied("A thread cannot move into or out of a shared room")
	}
	return parent, nil
}

// moveRoomLocked moves the thread r into parent for u, with the client
// fields of fields (§4.2.4), as moveTargetLocked allowed: its room record
// is logged in its own log and in the logs of the room it was a thread of
// and of parent (§4.3.1), and goes as room_update updated to the members of
// all three and to u (§4.2.3). Nobody's audience changes, as both rooms are
// public, but what a scoped user sees may (scope.go, movedViewLocked).
// Counts of unread may change with the mutes of the rooms above r
// (userState.roomMuted), so each is taken again.
func (s *Server) moveRoomLocked(u *userState, r, parent *roomState, fields roomlog.RoomRecord) {
	moved := subtree(r)
	views := s.scopedViewsLocked(moved)
	from := s.rooms.Move(r, parent, fields)
	s.announceRoomLocked(r, u, from)
	for _, view := range views {
		s.movedViewLocked(view, moved)
	}
	if s.pushes == nil {
		return
	}
	for id := range s.pushes.UserIDs() {
		if u := s.users.Get(id); u != nil {
			s.unreadChangedLocked(u, "")
		}
	}
}

// subtree lists r and its threads at any depth, deepest first, as a user
// leaves threads before the rooms above.
func subtree(r *roomState) []*roomState {
	var list []*roomState
	for _, thread := range r.Children() {
		list = append(list, subtree(thread)...)
	}
	return append(list, r)
}

// scopedView is what a scoped user saw of a thread and its threads before
// a move (scopedViewsLocked): those it saw, and of them the ones whose
// record it knew of without being in them, as a member of the room above.
type scopedView struct {
	u         *userState
	saw, knew map[*roomState]bool
}

// scopedViewsLocked returns what each user whose view is limited (scope.go)
// sees of the rooms of a thread that is to move, in the rooms or not: one
// may write in a room it did not join. They are in user_id order.
func (s *Server) scopedViewsLocked(moving []*roomState) []scopedView {
	var views []scopedView
	for id, u := range s.users.All() {
		if u.view == nil {
			continue
		}
		view := scopedView{u: u, saw: make(map[*roomState]bool), knew: make(map[*roomState]bool)}
		for _, room := range moving {
			if room.VisibleTo(u) {
				view.saw[room] = true
				view.knew[room] = room.Member(id) == nil && room.Parent().Member(id) != nil
			}
		}
		views = append(views, view)
	}
	slices.SortFunc(views, func(a, b scopedView) int { return cmp.Compare(a.u.id, b.u.id) })
	return views
}

// movedViewLocked follows a move after which a scoped user sees other rooms
// of the moved thread than it did, as viewChangedLocked follows a change of
// its view: it leaves those it no longer sees, threads first, which ends
// its writes into them, and its connections receive room_update left for
// the others whose record they had; its mentions there no longer count, and
// its unread count is taken again. Whether it lost rooms or sees more,
// room_list lists in full for a latest_log_id up to the move.
func (s *Server) movedViewLocked(view scopedView, moved []*roomState) {
	u := view.u
	var hidden []apron.RoomRef
	changed := false
	for _, room := range moved {
		sees := room.VisibleTo(u)
		if sees == view.saw[room] {
			continue
		}
		changed = true
		if sees {
			continue
		}
		delete(u.Pings, room.ID())
		if !s.leaveLocked(u, room) && view.knew[room] {
			hidden = append(hidden, apron.RoomRef{RoomID: room.ID()})
		}
	}
	if !changed {
		return
	}
	if len(hidden) > 0 {
		u.send(encodeNotification(apron.RoomUpdate{Left: hidden}))
		for _, ref := range hidden {
			s.webhookLeftLocked(u, ref.RoomID, nil)
		}
	}
	u.ViewChanged = s.log.LastIssued()
	s.users.Touch(u.id)
	s.unreadChangedLocked(u, "")
	s.endRefusedWritesLocked(u)
}

const (
	// maxTitleBytes bounds a room's title, maxDescriptionBytes its
	// description, and maxRoomExtBytes its merged ext, which every room
	// record carries.
	maxTitleBytes       = 1 << 10
	maxDescriptionBytes = 16 << 10
	maxRoomExtBytes     = 16 << 10
)

// listRooms answers room_list (§4.2.1): the rooms matching its filters,
// joined ones in `joined` (never truncated) and visible unjoined ones in
// `not_joined` (the most recently active maxListedRooms), each most recently
// active first. `filter` leaves either array out; one it asks for is present
// even when empty. With `members: true` every room carries its complete
// members as bare user objects, whose complete objects are in `users`;
// `user_id` then lists only that user, if they are a member.
//
// With `latest_log_id`, only rooms whose latest_log_id is greater are
// listed, and a result with `joined` carries `left`: the rooms among the
// candidates the user left after that position. The server logs every
// membership, so a left room's latest_log_id is at least its leave; a left
// room that is top-level, or a thread listed with parent_room_id or
// room_id, is in `not_joined` too when the filter asks for it.
//
// A latest_log_id up to the latest change to what the user sees
// (users.User.ViewChanged) is ignored, as §4.2.1 lets a server: the
// rooms the user sees since, or no longer sees, may be older, so the
// result is a full listing, without `left`.
//
// The result is followed by the read cursors kept for the listed rooms
// (§4.6).
func (s *Server) listRooms(c *client, p apron.RoomListParams, reply server.Reply[apron.RoomListResult]) *Error {
	wantJoined, wantOthers := p.Filter != apron.RoomsNotJoined, p.Filter != apron.RoomsJoined
	withMembers := p.Members
	parentID, hasParent := p.ParentRoomID, p.ParentRoomID != ""
	roomID, hasRoom := p.RoomID, p.RoomID != ""
	onlyUser, hasUser := p.UserID, p.UserID != ""
	since, hasSince := int64(p.LatestLogID.ID), p.LatestLogID.Set

	s.mu.RLock()
	locked := true
	defer func() {
		if locked {
			s.mu.RUnlock()
		}
	}()
	u := c.user
	if hasSince && u.ViewChanged > 0 && since <= u.ViewChanged {
		hasSince = false
	}
	var candidates []*roomState
	switch {
	case hasRoom:
		r := s.visibleRoomLocked(u, roomID)
		if r == nil {
			return invalidParams("Unknown room %q", roomID)
		}
		candidates = []*roomState{r}
	case hasParent:
		parent := s.visibleRoomLocked(u, parentID)
		if parent == nil {
			return invalidParams("Unknown parent room %q", parentID)
		}
		candidates = parent.Children()
	default:
		candidates = s.rooms.All()
	}
	joined, others, left := rooms.List(u, candidates, rooms.Listing{
		Joined: wantJoined, NotJoined: wantOthers, Since: since, HasSince: hasSince,
		Threads: hasRoom || hasParent, Limit: maxListedRooms,
	}, func(id string) int64 { return u.LeftAt[id] })

	users := make(map[string]*userState)
	var members server.RoomListMembers
	views := func(rooms []*roomState, listed *[][]server.EncodedUser) []apron.RoomView {
		views := make([]apron.RoomView, len(rooms))
		if withMembers {
			*listed = make([][]server.EncodedUser, len(rooms))
		}
		for i, r := range rooms {
			view := s.roomViewOfLocked(r)
			switch {
			case withMembers && hasUser:
				(*listed)[i] = []server.EncodedUser{}
				if m := r.Member(onlyUser); m != nil {
					(*listed)[i] = append((*listed)[i], m.shownEncoded())
					users[onlyUser] = m
				}
			case withMembers:
				var ofRoom map[string]*userState
				(*listed)[i], ofRoom = s.membersLocked(&view, r)
				maps.Copy(users, ofRoom)
			}
			views[i] = view
		}
		return views
	}
	// srv sends the arrays the filter asks for, empty too, and no others.
	result := apron.RoomListResult{Joined: views(joined, &members.Joined), NotJoined: views(others, &members.NotJoined)}
	if hasSince && wantJoined {
		result.Since = true
		result.Left = make([]apron.RoomRef, len(left))
		for i, r := range left {
			result.Left[i] = apron.RoomRef{RoomID: r.ID()}
		}
	}
	if withMembers {
		members.Users = profilesEncoded(users)
	}
	var cursors []apron.Frame
	for _, r := range slices.Concat(joined, others) {
		cursors = append(cursors, s.cursorFramesLocked(u, r)...)
	}
	// The result shares nothing with the server's state: its place among
	// the connection's frames is fixed now, and it is encoded, which a
	// listing with members spends most of its time on, without the lock.
	_ = reply.Reserve()
	s.mu.RUnlock()
	locked = false
	_ = server.SendRoomList(reply, result, members, cursors...)
	return nil
}

// profiles lists users' complete objects ordered by user_id, for a result's
// `users` (§3.3).
func profiles(users map[string]*userState) []apron.CurrentUser {
	list := make([]apron.CurrentUser, 0, len(users))
	for _, id := range slices.Sorted(maps.Keys(users)) {
		list = append(list, users[id].profile())
	}
	return list
}

// profilesEncoded is profiles encoded, each kept while the user is the
// same (userState.profileEncoded), for a room_list's users
// (server.RoomListMembers).
func profilesEncoded(users map[string]*userState) []server.EncodedUser {
	list := make([]server.EncodedUser, 0, len(users))
	for _, id := range slices.Sorted(maps.Keys(users)) {
		list = append(list, users[id].profileEncoded())
	}
	return list
}

// joinRoom joins a visible room (§4.2.2): the logged membership goes to the
// room's members, the joining user's connections included, then room_update
// joined to the joining user's connections, then the result. Joining a room
// already joined logs nothing and re-sends room_update joined to the calling
// connection only.
//
// With the user_id of another user, a member of the room adds that user,
// which is how people are brought into a private room; adding a member
// changes nothing.
func (s *Server) joinRoom(c *client, p apron.RoomJoinParams, reply server.Reply[apron.OK]) *Error {
	roomID, targetID := p.RoomID, p.UserID
	hasTarget := targetID != ""
	s.lockAs(c)
	defer s.unlock()
	u := c.user
	if c.delegation.grant == grantOwner && u.IsRemote() && (!hasTarget || targetID == u.id) {
		// A link's remote user joins one of the link's rooms, private ones
		// too, as its first write there does, unless another user removed
		// it (ext:remote).
		if err := s.autoJoinLocked(c, roomID); err != nil {
			return err
		}
		// The link is told of the join by its membership record, not by
		// the remote user's room_update.
		if r := s.rooms.Get(roomID); r != nil && r.Member(u.id) != nil {
			_ = reply.Send(apron.OK{})
			return nil
		}
	}
	r := s.visibleRoomLocked(u, roomID)
	if r == nil {
		return invalidParams("Unknown room %q", roomID)
	}
	target := u
	if hasTarget && targetID != u.id {
		if r.Member(u.id) == nil {
			return &Error{Code: CodeDenied, Message: fmt.Sprintf("Join %s before adding others to it", r.Title())}
		}
		if !s.permitsLocked(u, CapAddMembers) {
			return s.refusedLocked(u, Denied(fmt.Sprintf("You may not add others to %s", r.Title())))
		}
		if target = s.users.Get(targetID); target == nil {
			return invalidParams("Unknown user %q", targetID)
		}
		// Adding someone to a thread of a private room takes adding them to
		// that room first.
		if r.Parent() != nil && !r.Parent().AddableFor(target) {
			return &Error{Code: CodeDenied, Message: fmt.Sprintf("Add %s to the private room %s is in first", targetID, r.Title())}
		}
		if !r.InScope(target.MemberScope()) {
			return s.outsideRefusalLocked(target, r)
		}
		if r.Private() && r.Parent() == nil && r.Member(target.id) == nil && s.privateRoomsFullLocked(target) {
			return &Error{Code: CodeDenied, Message: fmt.Sprintf("%s is in as many private rooms as anyone may be, so cannot be added to another", targetID)}
		}
	}
	if _, removed := target.Removed[r.ID()]; removed && target == u {
		// A remote user another removed joins again only when someone
		// adds it (ext:remote).
		return removedError(r.ID())
	}
	if r.Member(target.id) == nil {
		if err := admitActionLocked(u); err != nil {
			return err
		}
	}
	if _, removed := target.Removed[r.ID()]; removed {
		delete(target.Removed, r.ID())
		s.users.Touch(target.id)
	}
	if !s.joinLocked(target, r) && target == u {
		c.enqueue(s.joinedUpdateLocked(r))
	}
	_ = reply.Send(apron.OK{})
	return nil
}

// leaveRoom leaves a room (§4.2.2): the logged membership goes to the room's
// members, the leaving user's connections included, then room_update left to
// the leaving user's connections, then the result. The room stays visible in
// room_list unless it is private. Leaving a room not joined changes nothing.
//
// With the user_id of another user, it removes that user, which the room's
// creator and users with the admin or moderator role may do.
func (s *Server) leaveRoom(c *client, p apron.RoomLeaveParams, reply server.Reply[apron.OK]) *Error {
	roomID, targetID := p.RoomID, p.UserID
	hasTarget := targetID != ""
	s.lockAs(c)
	defer s.unlock()
	u := c.user
	r := s.visibleRoomLocked(u, roomID)
	if r == nil {
		return invalidParams("Unknown room %q", roomID)
	}
	target := u
	if hasTarget && targetID != u.id {
		if !s.mayRemoveLocked(r, u) {
			return &Error{Code: CodeDenied, Message: fmt.Sprintf("Only the creator of %s or a moderator can remove people from it", r.Title())}
		}
		if target = s.users.Get(targetID); target == nil {
			return invalidParams("Unknown user %q", targetID)
		}
	}
	if r.Member(target.id) != nil {
		if err := admitActionLocked(u); err != nil {
			return err
		}
	}
	if s.leaveLocked(target, r) && target != u && target.IsRemote() {
		// A remote user removed is not joined again by its next write
		// there (ext:remote).
		if target.Removed == nil {
			target.Removed = make(map[string]int64)
		}
		target.Removed[r.ID()] = target.LeftAt[r.ID()]
		s.users.Touch(target.id)
	}
	_ = reply.Send(apron.OK{})
	return nil
}

// history returns a window of the log (§4.3): with room_id, that room's
// log, which needs no membership, only a room the user can see; without it,
// the log of every room the user joined, whose deliveries their connections
// receive, as one log, so a client catches up on all its rooms with one
// request. limit counts records of every kind; the slice is partitioned into
// rooms, messages, reactions, and membership, each omitted when empty. The
// server does not compact; it retains every record unless history
// retention discards the start of rooms' logs (retention.go).
//
// A move snapshot is in both rooms' logs and names the source room in
// prev_room_id, so a window bounded to one log_id (after == before) in the
// room a snapshot names walks prev_log_id back through a message's edits
// (§4.3.1). Across rooms, it comes once.
func (s *Server) history(c *client, p apron.HistoryParams, reply server.Reply[apron.HistoryResult]) *Error {
	roomID, hasRoom := p.RoomID, p.RoomID != ""
	after, hasAfter := int64(p.After.ID), p.After.Set
	before, hasBefore := int64(p.Before.ID), p.Before.Set
	limit := s.config.HistoryPageSize
	if p.Limit > 0 {
		limit = min(p.Limit, maxHistoryPageSize)
	}

	s.mu.RLock()
	locked := true
	defer func() {
		if locked {
			s.mu.RUnlock()
		}
	}()
	var rooms []*roomState
	if hasRoom {
		r := s.visibleRoomLocked(c.user, roomID)
		if r == nil {
			return invalidParams("Unknown room %q", roomID)
		}
		rooms = []*roomState{r}
	} else {
		for _, r := range c.user.joined {
			if r.VisibleTo(c.user) {
				rooms = append(rooms, r)
			}
		}
	}
	logs := make([]*roomlog.Timeline, len(rooms))
	var latest int64
	for i, r := range rooms {
		logs[i] = r.Log()
		latest = max(latest, r.Log().Latest())
	}
	// With room_id, the room's log starts at its history_log_id: its
	// creation, or past what retention discarded of it. Without it, the
	// log of the joined rooms starts where the server's does, whoever is in
	// which room, so the lower bound never moves back (§4.3.3): at the
	// default room's creation, or past what retention discarded of any room,
	// and the records of rooms that kept more are left out; for a user in
	// no rooms it is empty, ending just before.
	created := max(s.rooms.Get(defaultRoomID).Log().Created(), s.logFloor)
	var floor int64
	if hasRoom {
		created = rooms[0].Log().HistoryID()
	} else if s.logFloor > 0 {
		floor = created
	}
	matching, more := roomlog.Page(logs, roomlog.Query{
		After: after, HasAfter: hasAfter, Before: before, HasBefore: hasBefore,
		Limit: limit, MaxBytes: maxHistoryReplyBytes, Floor: floor,
	})
	if len(rooms) == 0 {
		latest = created - 1
	}
	// The log of no rooms has no history: its history_log_id is null.
	result := server.RawHistory{More: more, LatestLogID: apron.LogID(latest)}
	if len(rooms) > 0 {
		result.HistoryLogID = apron.LogID(created)
	}
	if len(matching) > 0 {
		result.FirstLogID, result.LastLogID = apron.LogID(matching[0].ID), apron.LogID(matching[len(matching)-1].ID)
	}
	// The records go as the log keeps them, as their broadcasts did, without
	// decoding them for the result's typed arrays to encode again: their
	// members are in the order of their names, as every frame of a record
	// carries them, which a typed record's encoding is not (JSON equal).
	for _, record := range matching {
		switch record.Kind {
		case roomlog.KindRoom:
			raw := record.Raw
			if len(record.Rooms) > 0 {
				// The room's links of now, not of when it was logged.
				raw = s.withRoomLinksLocked(record.Rooms[0], raw)
			}
			result.Rooms = append(result.Rooms, raw)
		case roomlog.KindMessage:
			result.Messages = append(result.Messages, record.Raw)
		case roomlog.KindReactions:
			result.Reactions = append(result.Reactions, record.Raw)
		case roomlog.KindMembership:
			result.Memberships = append(result.Memberships, record.Raw)
		}
	}
	// A record's Raw is replaced, never modified (roomlog): the page's
	// bytes stay as they are, and are encoded without the lock, in the
	// place its result has among the connection's frames now.
	_ = reply.Reserve()
	s.mu.RUnlock()
	locked = false
	_ = server.SendRawHistory(reply, result)
	return nil
}

// activity applies a connection's activity (§4.6). typing and a read cursor
// in a room are relayed to the room's members; a read cursor must name a
// message in the room and only advances, and the server keeps the latest per
// user and sends it after the room is listed. A frame whose fields change
// nothing relays nothing, and typing past the user's limit on actions
// (admitActionLocked) is dropped.
func (s *Server) activity(c *client, p apron.ActivityParams) *Error {
	roomID := s.roomFor(c, p.RoomID)
	typing := p.Typing
	readID, hasRead := "", p.ReadMessageID != 0
	if hasRead {
		readID = p.ReadMessageID.String()
	}
	s.lockAs(c)
	defer s.unlock()
	inRoom := typing.Set || hasRead
	if inRoom && c.delegation.link() != "" {
		if err := s.inScopeLocked(c.delegation, c.user, roomID, LinkIn); err != nil {
			return err
		}
	}
	r := s.visibleRoomLocked(c.user, roomID)
	if inRoom && r == nil {
		return invalidParams("Unknown room %q", roomID)
	}
	// A cursor reads the room up to a message in it (§4.6): one naming a
	// message elsewhere would be relayed to the room's members as a receipt,
	// and its log_id would stand for the room's read position.
	if m := s.visibleMessageLocked(c.user, readID); hasRead && (m == nil || m.RoomID() != roomID) {
		return invalidParams("Unknown read_message_id %q in room %q", readID, roomID)
	}
	// The relays this request causes are queued before package apron/server sends
	// its result (§1).
	if !inRoom {
		return nil
	}
	u := c.user
	if typing.Set && admitActionLocked(u) != nil {
		// Typing beyond the user's limit is dropped: a notification has no
		// reply to carry retry_after.
		typing = apron.Typing{}
	}
	relay := apron.Activity{RoomID: roomID, From: u.from().User(), Typing: typing}
	if hasRead {
		id := int64(p.ReadMessageID)
		if s.rooms.Read(r, u.id, rooms.Cursor{From: u.from(), MessageID: readID, ID: id}) {
			if u.joined[r.ID()] == nil {
				// A cursor for a room the user has not joined still syncs
				// across their own connections.
				u.send(encodeNotification(apron.Activity{RoomID: roomID, From: u.from().User(), ReadMessageID: p.ReadMessageID}))
				if id >= r.Log().Latest() {
					// Read to the end: no earlier mention there counts.
					delete(u.Pings, r.ID())
					s.users.Touch(u.id)
				}
			}
			relay.ReadMessageID = p.ReadMessageID
			// The user's registrations with the trigger unread are pushed
			// the cursor (§4.9.3).
			s.readMovedLocked(u, r.ID(), readID)
		}
	}
	read := relay.ReadMessageID != 0
	if typing.Set || read {
		s.deliverLocked(encodeNotification(relay), r)
	}
	if typing.Set {
		s.relayTypingLocked(c.delegation, u, r, typing)
	}
	if read {
		// Reading lowers the unread count the user's other devices show.
		s.unreadChangedLocked(u, r.ID())
	}
	return nil
}
