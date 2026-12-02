package aprond

import (
	"context"
	"fmt"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/aprond/internal/rooms"
)

// Rooms a link makes. A link that mirrors rooms its remote server hosts,
// as trusted federation's mirror does, makes a room here for each
// (Link.CreateRoom), which it then lists as a hosted room of its own
// (LinkRoom.Hosted), and follows the remote room's title and description
// in its threads (Link.UpdateRoom).

// LinkRoomOptions describe a room a link makes (Link.CreateRoom).
type LinkRoomOptions struct {
	// Parent is the room here that the new room is a thread of, "" for a
	// top-level room.
	Parent string
	// Title and Description are its client fields (§4.2.4). A thread
	// without a title is titled from its description, as any is.
	Title, Description string
	// Private makes it private: only its members see it.
	Private bool
	// Members are the users here who join it, people, guests, or bots, in
	// order: the first is its creator, who may remove others from it.
	// Each joins as they would themself, not as the link's act
	// (Event.Link), and a remote user the link writes as joins with its
	// Actor instead.
	Members []string
}

// CreateRoom makes a room here, and returns its room_id once it is
// stored: its record names the link (Event.Link), and its members join
// it. A thread that every member of its room sees is announced to them,
// as a client's is, and joins the links' accounts of its room
// (Link.Account). It is refused for a parent that does not exist, a
// member who does not, and a title or a description over the bounds of
// room_set.
func (l *Link) CreateRoom(ctx context.Context, options LinkRoomOptions) (string, error) {
	if len(options.Title) > maxTitleBytes || len(options.Description) > maxDescriptionBytes {
		return "", fmt.Errorf("apron: a room's title is at most %d bytes, and its description %d", maxTitleBytes, maxDescriptionBytes)
	}
	s := l.host.s
	s.mu.Lock()
	if s.closed {
		s.unlock()
		return "", ErrServerClosed
	}
	var parent *roomState
	if options.Parent != "" {
		if parent = s.rooms.Get(options.Parent); parent == nil {
			s.unlock()
			return "", fmt.Errorf("apron: no room %q", options.Parent)
		}
	}
	members := make([]*userState, 0, len(options.Members))
	for _, id := range options.Members {
		u := s.users.Get(id)
		if u == nil || u.retired {
			s.unlock()
			return "", fmt.Errorf("apron: no user %q", id)
		}
		members = append(members, u)
	}
	creator := ""
	if len(members) > 0 {
		creator = members[0].id
	}
	title := options.Title
	if title == "" && parent != nil {
		title = rooms.ThreadTitle(options.Description)
	}
	var r *roomState
	s.writingAsLocked(l.address, func() {
		r = s.rooms.Create("", parent, options.Private, creator, roomlog.RoomRecord{Title: title, Description: options.Description})
	})
	for _, u := range members {
		s.joinLocked(u, r)
	}
	if parent != nil && !r.Private() {
		frame := encodeNotification(apron.RoomUpdate{Updated: []apron.RoomView{s.roomViewOfLocked(r)}})
		for _, member := range parent.Members() {
			if r.Member(member.id) == nil && r.VisibleTo(member) {
				member.send(frame)
			}
		}
	}
	s.threadMadeLocked(r)
	id := r.ID()
	f := s.newFenceLocked()
	s.unlock()
	return id, f.Wait(ctx)
}

// UpdateRoom sets the title and the description of the room roomID, one
// of the link's (LinkOptions.Rooms) that it brings in (LinkIn), such as a
// mirror thread whose remote thread was renamed, and returns once that is
// stored: a Change that is not Set leaves its field as it is. Its record names the link
// (Event.Link), and goes to those who see the room as a client's
// room_set does. A thread without a title is titled from its
// description.
func (l *Link) UpdateRoom(ctx context.Context, roomID string, title, description apron.Change[string]) error {
	if len(title.Value) > maxTitleBytes || len(description.Value) > maxDescriptionBytes {
		return fmt.Errorf("apron: a room's title is at most %d bytes, and its description %d", maxTitleBytes, maxDescriptionBytes)
	}
	s := l.host.s
	s.mu.Lock()
	r := s.rooms.Get(roomID)
	switch {
	case s.closed:
		s.unlock()
		return ErrServerClosed
	case r == nil || !l.mayActLocked(roomID, LinkIn):
		s.unlock()
		return fmt.Errorf("apron: the link brings in no room %q", roomID)
	}
	fields := r.Record()
	changed := false
	if title.Set && title.Value != fields.Title {
		fields.Title, changed = title.Value, true
	}
	if description.Set && description.Value != fields.Description {
		fields.Description, changed = description.Value, true
	}
	if fields.Title == "" && r.Parent() != nil {
		fields.Title = rooms.ThreadTitle(fields.Description)
		changed = changed || fields.Title != r.Record().Title
	}
	if changed {
		s.writingAsLocked(l.address, func() {
			s.rooms.Update(r, roomlog.RoomRecord{Title: fields.Title, Description: fields.Description, Ext: fields.Ext})
		})
		s.announceRoomLocked(r, nil)
	}
	f := s.newFenceLocked()
	s.unlock()
	return f.Wait(ctx)
}
