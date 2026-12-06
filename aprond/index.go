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
// with it, and by Link.Record, for a message sent to the network, or one
// posted from several of the network's; a message may have several, such
// as one sent in parts, each entry saying which part, or what else of the
// message its ID is of (RemoteMessage). Entries are kept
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
func (s *Server) indexRemoteLocked(m *messageState, id rooms.Remote) {
	s.mustHoldLock()
	if s.remoteIndex == nil {
		s.remoteIndex = make(map[rooms.RemoteID]*messageState)
	}
	s.rooms.AddRemote(m.Message, id)
	s.remoteIndex[id.RemoteID] = m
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
			if other := s.remoteIndex[id.RemoteID]; other == nil || logIDOf(other.ID()) < logIDOf(m.ID()) {
				s.remoteIndex[id.RemoteID] = m
			}
		}
	}
}

// unindexLocked forgets the index entries of a message that history
// retention let go of.
func (s *Server) unindexLocked(m *messageState) {
	for _, id := range m.Remotes() {
		if s.remoteIndex[id.RemoteID] == m {
			delete(s.remoteIndex, id.RemoteID)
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
	// Part and Kind are the entry's (RemoteMessage): which part of the
	// message the remote message is, or what else of it.
	Part int
	Kind RemoteKind
}

// RemoteMessage is an entry of a link's message index: a message's ID on
// the link's remote network (Link.Remotes, Link.Record), the remote
// room's and the remote message's, and what of the message it is the ID
// of. The remote room and message are the entry's key (Link.Find), so a
// remote message is one message here.
type RemoteMessage struct {
	// Room and Message are the remote room and the remote message, such
	// as an IRC channel and an IRCv3 msgid, or a Slack channel and ts.
	Room, Message string
	// Part is the place, from 0, of the part the remote message is of a
	// message sent in parts, such as text cut to the network's limit, or
	// of one posted here from several of the network's; 0 for a message
	// of one part. A bridge tells a message sent in parts by a Part
	// above 0.
	Part int
	// Kind is what of the message the remote message is the ID of: "",
	// the message itself, or a part of it, or another RemoteKind.
	Kind RemoteKind
}

// RemoteKind is what of a message a remote message is the ID of
// (RemoteMessage.Kind), beside the message itself, "".
type RemoteKind string

const (
	// RemoteEdit is the ID that an edit of the message got on the
	// network, which gives each edit one, such as an edit posted as a
	// message of its own: a save with WithRemote naming a remote message
	// that is not the message's indexes it so.
	RemoteEdit RemoteKind = "edit"
	// RemoteFile is the ID of an attachment of the message, on a network
	// that gives files IDs of their own, such as Slack's.
	RemoteFile RemoteKind = "file"
)

// maxRemoteParts bounds RemoteMessage.Part, so that a part's place is
// never more than a message's parts could be.
const maxRemoteParts = 1 << 16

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
	key := rooms.RemoteID{Link: l.address, Room: remoteRoom, Message: remoteMessage}
	m := s.remoteMessageLocked(key)
	if m == nil {
		return Linked{}, false
	}
	// The snapshot itself, not m.info(), which caches it: Find holds the
	// read lock, which other readers hold at once.
	linked := Linked{MessageID: logIDOf(m.ID()), RoomID: m.RoomID(), Author: m.Owner(), Deleted: m.Current().Deleted}
	for _, entry := range m.Remotes() {
		if entry.RemoteID == key {
			linked.Part, linked.Kind = entry.Part, RemoteKind(entry.Kind)
		}
	}
	return linked, true
}

// Remotes returns the IDs on the link's remote network of the message id
// here, in the order they were indexed: what the message was posted from,
// or sent as, such as each part of one sent in parts, with its part, and
// what else of it the network gave an ID, such as an attachment
// (RemoteMessage.Kind). A bridge edits or deletes the message's copies on
// its network with them. It returns none for a message the link has not
// indexed. Entries a server before store format 3 indexed have no kind,
// and a part only when they followed another entry of the same remote
// room, as a message sent in parts recorded them, the IDs of edits too,
// which format 2 did not tell apart (upgradeRemotes).
func (l *Link) Remotes(id apron.LogID) []RemoteMessage {
	s := l.host.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	m := s.rooms.Message(id.String())
	if m == nil {
		return nil
	}
	var remotes []RemoteMessage
	for _, remote := range m.Remotes() {
		if remote.Link == l.address {
			remotes = append(remotes, RemoteMessage{Room: remote.Room, Message: remote.Message, Part: remote.Part, Kind: RemoteKind(remote.Kind)})
		}
	}
	return remotes
}

// Message returns the current snapshot of the message id here, in a room
// the link sends out (LinkOptions.Rooms, LinkOut), or mirrors
// (LinkRoom.Hosted), and reports whether there is one: such as the
// message a message the bridge sends replies to, which the network has no
// copy of (Remotes), and which the bridge quotes instead, or whose own
// reply_to leads to the thread's first message there; or a copy a mirror
// wrote, with the embed_ids the server gave its embeds. A deleted one is
// its tombstone.
func (l *Link) Message(id apron.LogID) (apron.Message, bool) {
	s := l.host.s
	s.mu.RLock()
	defer s.mu.RUnlock()
	m := s.rooms.Message(id.String())
	if m == nil || len(m.Records()) == 0 {
		return apron.Message{}, false
	}
	if room, ok := l.roomLocked(s.rooms.Get(m.RoomID())); !ok || !room.Direction.covers(LinkOut) && !room.Hosted {
		return apron.Message{}, false
	}
	records := m.Records()
	return decodeMessageRecord(records[len(records)-1].Raw)
}

// Record indexes the message id here as the remote message
// remote.Message of the remote room remote.Room, the part remote.Part of
// it, or what remote.Kind says, and returns once that is stored: such as
// a copy the bridge sent to its network, which answered with its ID
// there, each part of one it sent in parts, or each of several of the
// network's messages that the bridge posted here as one. It records the
// ID before it handles anything the network may send about it, such as
// its own message echoed back, which Find then knows. Record is refused
// for a message that is in none of the link's rooms (LinkOptions.Rooms),
// of either direction, one it does not know, a remote message without an
// ID, a part below 0 or of 65,536 or more, a kind it does not know, and a
// remote message indexed as another message already; recording one again
// does nothing.
func (l *Link) Record(ctx context.Context, id apron.LogID, remote RemoteMessage) error {
	switch {
	case remote.Message == "":
		return fmt.Errorf("apron: a remote message to record needs its ID")
	case remote.Part < 0 || remote.Part >= maxRemoteParts:
		return fmt.Errorf("apron: a remote message's part is 0 to %d", maxRemoteParts-1)
	case remote.Kind != "" && remote.Kind != RemoteEdit && remote.Kind != RemoteFile:
		return fmt.Errorf("apron: %q is no kind of remote message", remote.Kind)
	}
	key := rooms.RemoteID{Link: l.address, Room: remote.Room, Message: remote.Message}
	s := l.host.s
	s.mu.Lock()
	m := s.rooms.Message(id.String())
	linked := false
	if m != nil {
		_, linked = l.roomLocked(s.rooms.Get(m.RoomID()))
	}
	switch other := s.remoteMessageLocked(key); {
	case m == nil:
		s.unlock()
		return fmt.Errorf("apron: no message %s", id)
	case !linked:
		s.unlock()
		return fmt.Errorf("apron: room %q is none of the link's (LinkOptions.Rooms)", m.RoomID())
	case other == m:
		s.unlock()
		return ctx.Err()
	case other != nil:
		s.unlock()
		return fmt.Errorf("apron: the remote message %s of %s is message %s here already", remote.Message, remote.Room, other.ID())
	}
	s.indexRemoteLocked(m, rooms.Remote{RemoteID: key, Part: remote.Part, Kind: string(remote.Kind)})
	f := s.newFenceLocked()
	s.unlock()
	return f.Wait(ctx)
}
