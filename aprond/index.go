package aprond

import (
	"context"
	"fmt"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond/internal/rooms"
)

// The message index. Each link keeps which message here each message of
// its remote network is, by the remote room and the remote message
// together (rooms.RemoteID), never by the remote message alone, as a
// network's IDs may be unique only in their channel, such as Slack's ts.
// An entry is made by a link's Actor posting with WithRemote, or saving
// with it, and by Link.Record, for a message sent to the network; a
// message may have several, such as one sent in parts. Entries are kept
// with their message (rooms.Message.Remotes), in its store entry, so
// they survive restarts and deletions as the message does: a tombstone
// keeps them, so that a delete or a post that the network sends again
// finds the message, and history retention lets go of them with the
// message. The server keeps the other direction in memory, built at
// start (restoreIndexLocked).
//
// The index is what makes a link's writes safe to send again: a post
// whose remote message is indexed returns the message posted before
// rather than posting it again (Slack's Events API resends an event it
// thinks was lost, as a bridge does after a crash: matterbridge #2144;
// and a network may hand a bridge its history again when it reconnects,
// which matterbridge's WhatsApp bridge posted twice until #1059 reset
// its start time on a reconnect), and an edit, a deletion, or a reaction
// of a remote message that it does not know is dropped, never posted as a
// new message (matterbridge #1816), nor applied by anyone but its author
// (matterbridge #1396).

// indexRemoteLocked gives m the ID id on its link's remote network.
func (s *Server) indexRemoteLocked(m *messageState, id rooms.RemoteID) {
	s.mustHoldLock()
	if s.remoteIndex == nil {
		s.remoteIndex = make(map[rooms.RemoteID]*messageState)
	}
	s.rooms.AddRemote(m.Message, id)
	s.remoteIndex[id] = m
}

// remoteMessageLocked is the message the link's index maps id to, nil for
// none: one it never had, or one history retention let go of.
func (s *Server) remoteMessageLocked(id rooms.RemoteID) *messageState {
	m := s.remoteIndex[id]
	if m != nil && s.rooms.Message(m.ID()) != m {
		return nil
	}
	return m
}

// restoreIndexLocked builds the index from the messages restored. A
// remote message indexed as two messages here, copied into two rooms
// (replayLocked), maps to the later one, as it did when it was indexed.
func (s *Server) restoreIndexLocked() {
	for _, m := range s.rooms.Messages() {
		for _, id := range m.Remotes() {
			if s.remoteIndex == nil {
				s.remoteIndex = make(map[rooms.RemoteID]*messageState)
			}
			if other := s.remoteIndex[id]; other == nil || logIDOf(other.ID()) < logIDOf(m.ID()) {
				s.remoteIndex[id] = m
			}
		}
	}
}

// unindexLocked forgets the index entries of a message that history
// retention let go of.
func (s *Server) unindexLocked(m *messageState) {
	for _, id := range m.Remotes() {
		if s.remoteIndex[id] == m {
			delete(s.remoteIndex, id)
		}
	}
}

// Linked is the message here that a link's index maps a remote message
// to (Link.Find).
type Linked struct {
	// MessageID and RoomID are the message's here, and the room it is in
	// now.
	MessageID apron.LogID
	RoomID    string
	// Author is the user_id of who wrote it here: the remote user, or the
	// person, whose Actor posted it, or the author of a message sent to
	// the network (Link.Record). Only the author's Actor may edit or
	// delete it.
	Author string
	// Deleted is set once the message was deleted: its entry stays, so
	// that a post or a delete the network sends again finds it.
	Deleted bool
}

// Find returns the message here that the link's index maps the message
// remoteMessage of the remote room remoteRoom to, as posted or saved with
// WithRemote, or recorded with Record, and reports whether there is one.
// A bridge finds the message of an edit, a deletion, or a reaction on its
// network with it, and drops one it does not find, rather than posting it
// as new: it is of a message from before the bridge, or of one the
// server's history retention let go of. An entry is kept across restarts,
// and after the message is deleted (Linked.Deleted).
func (l *Link) Find(remoteRoom, remoteMessage string) (Linked, bool) {
	s := l.host.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	m := s.remoteMessageLocked(rooms.RemoteID{Link: l.address, Room: remoteRoom, Message: remoteMessage})
	if m == nil {
		return Linked{}, false
	}
	// The snapshot itself, not m.info(), which caches it: Find holds the
	// read lock, which other readers hold at once.
	return Linked{MessageID: logIDOf(m.ID()), RoomID: m.RoomID(), Author: m.Owner(), Deleted: m.Current().Deleted}, true
}

// Remotes returns the IDs on the link's remote network of the message id
// here, in the order they were indexed, each with the link's server: what
// the message was posted from, or sent as, such as each part of one sent
// in parts. A bridge edits or deletes the message's copies on its network
// with them. It returns none for a message the link has not indexed.
func (l *Link) Remotes(id apron.LogID) []apron.Remote {
	s := l.host.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	m := s.rooms.Message(id.String())
	if m == nil {
		return nil
	}
	var remotes []apron.Remote
	for _, remote := range m.Remotes() {
		if remote.Link == l.address {
			remotes = append(remotes, apron.Remote{Server: l.address, RoomID: remote.Room, MessageID: remote.Message})
		}
	}
	return remotes
}

// Message returns the current snapshot of the message id here, in a room
// the link sends out (LinkOptions.Rooms, LinkOut), and reports whether
// there is one: such as the message a message the bridge sends replies
// to, which the network has no copy of (Remotes), and which the bridge
// quotes instead, or whose own reply_to leads to the thread's first
// message there. A deleted one is its tombstone.
func (l *Link) Message(id apron.LogID) (apron.Message, bool) {
	s := l.host.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	m := s.rooms.Message(id.String())
	if m == nil || len(m.Records()) == 0 || !l.mayActLocked(m.RoomID(), LinkOut) {
		return apron.Message{}, false
	}
	records := m.Records()
	return decodeMessageRecord(records[len(records)-1].Raw)
}

// Record indexes the message id here as the message remote.MessageID of
// the remote room remote.RoomID, such as a copy the bridge sent to its
// network, which answered with its ID there, and returns once that is
// stored. A bridge records each part of a message it sends in parts. It
// records the ID before it handles anything the network may send about
// it, such as its own message echoed back, which Find then knows. Record
// is refused for a message the link may not send out (LinkOptions.Rooms),
// one it does not know, a remote message without an ID, and one indexed
// as another message already; recording one again does nothing.
// remote.Server, UserID, and At are ignored.
func (l *Link) Record(ctx context.Context, id apron.LogID, remote apron.Remote) error {
	if remote.MessageID == "" {
		return fmt.Errorf("apron: a remote message to record needs its ID")
	}
	key := rooms.RemoteID{Link: l.address, Room: remote.RoomID, Message: remote.MessageID}
	s := l.host.s
	s.mu.Lock()
	m := s.rooms.Message(id.String())
	switch other := s.remoteMessageLocked(key); {
	case m == nil:
		s.unlock()
		return fmt.Errorf("apron: no message %s", id)
	case !l.mayActLocked(m.RoomID(), LinkOut):
		s.unlock()
		return fmt.Errorf("apron: the link does not send room %q out (LinkOptions.Rooms)", m.RoomID())
	case other == m:
		s.unlock()
		return ctx.Err()
	case other != nil:
		s.unlock()
		return fmt.Errorf("apron: the remote message %s of %s is message %s here already", remote.MessageID, remote.RoomID, other.ID())
	}
	s.indexRemoteLocked(m, key)
	f := s.newFenceLocked()
	s.unlock()
	return f.Wait(ctx)
}
