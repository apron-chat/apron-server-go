package aprond

import (
	"context"
	"errors"

	"github.com/apron-chat/apron-server-go/apron"
)

// Taking over writes. An extension may answer people's writes itself
// (Registrar.TakeOver), rather than the server saving them: trusted
// federation's mirror sends a write in a mirror room to the room's owner,
// and answers it with the copy it writes once the owner's record arrives,
// or with the owner's error (recipes/trusted_federation.md). A write
// taken over saves nothing here by itself: the extension writes what it
// writes as the user through a link's ApplyAs Actor (LinkRoom.Hosted),
// whose writes are never taken over, and the request's reply is what it
// says.

// Write is a write of a person's, a guest's, or a bot's that an extension
// may take over (Registrar.TakeOver): a message saved (new, an edit, a
// move, or a deletion), reactions set, or a room or thread made or saved.
type Write struct {
	// Method is "message", "reactions", or "room_set".
	Method string
	// UserID is who writes; RequestID the request's id (§1.2), unique
	// for that user, which a resend repeats, or "" for an Actor's
	// request, which has none.
	UserID, RequestID string
	// Rooms are the rooms the write is in, which the writer sees: a
	// message's room_id and, for a save of a message in another room,
	// the message's room now (a move); the room of the message that
	// reactions are of; and the room room_set saves, or makes a thread
	// of.
	Rooms []string
	// Author is the user_id of the author of the message a save or
	// reactions are of, "" for a new message and for room_set.
	Author string
	// Message, Reactions, and Room are the request's params, for its
	// method, and zero for the others.
	Message   apron.EditParams
	Reactions apron.ReactionsParams
	Room      apron.RoomSetParams
}

// WriteResult is the answer to a write taken over: the message_id of a
// message, or the room_id of room_set; reactions have none.
type WriteResult struct {
	MessageID apron.LogID
	RoomID    string
}

// ErrNotTaken is what a TakeOver function returns for a write it leaves
// to the server, which saves it as it would without the function.
var ErrNotTaken = errors.New("apron: the extension leaves the write to the server")

// takeover is an extension's TakeOver function.
type takeover struct {
	host *Host
	fn   func(ctx context.Context, w *Write) (WriteResult, error)
}

// TakeOver has fn answer each message, reactions, and room_set request
// of a person, a guest, or a bot (an extension's Actor) that is about
// rooms the writer sees, before the server saves it: fn returns the
// request's result, or its error, an *Error as it is, such as one another
// server answered with, and any other as an internal error; or
// ErrNotTaken, for a write the server then saves as usual, which fn may
// note first, such as which messages a moderator hid. The writes of a
// link's Actor, its remote users' and those it makes as people, are never
// taken over, so that an extension writes what it took over with one.
// Functions run in the order they were added, the first that takes a
// write answering it, on the request's path: the writer waits for them,
// and so do the writer's later requests on the same connection, as for
// any request. A write the server would refuse as it reads its params,
// such as one without a body, is refused before. A new message, or a
// reactions set, in a room a link of the extension's mirrors
// (LinkRoom.Hosted) is granted to the link, to complete as the writer
// once (Link.ApplyAs), when the remote server's record of it arrives,
// unless fn leaves it to the server, or refuses it with an error other
// than retry_after or internal_error.
func (r *Registrar) TakeOver(fn func(ctx context.Context, w *Write) (WriteResult, error)) {
	r.register("a takeover", func() error {
		if fn == nil {
			return errors.New("TakeOver needs a function")
		}
		r.s.takeovers = append(r.s.takeovers, takeover{r.Host, fn})
		return nil
	})
}

// takeOver runs the takeovers on the write w of c's, and reports whether
// one took it, with its result or error. A link's act, and a write of
// rooms the writer does not see, or that its tier and roles do not let it
// make (writeCapabilityLocked), which the server refuses, are not taken.
func (s *Server) takeOver(c *client, requestID string, w *Write, messageID apron.LogID) (WriteResult, bool, *Error) {
	if len(s.takeovers) == 0 || c.delegation.link() != "" || c.user == nil {
		return WriteResult{}, false, nil
	}
	s.mu.RLock()
	u := c.user
	takeovers := s.takeovers
	visible := true
	for _, id := range w.Rooms {
		visible = visible && s.visibleRoomLocked(u, id) != nil
	}
	if messageID != 0 {
		m := s.visibleMessageLocked(u, messageID.String())
		if m == nil {
			visible = false
		} else {
			w.Author = m.Owner()
			if room := m.RoomID(); len(w.Rooms) == 0 || w.Rooms[0] != room {
				w.Rooms = append(w.Rooms, room)
			}
		}
	}
	// A write that u's tier and roles do not let it make is the server's
	// to refuse, as it does without a takeover.
	permitted := s.permitsLocked(u, s.writeCapabilityLocked(w))
	s.mu.RUnlock()
	if !visible || !permitted || len(w.Rooms) == 0 {
		return WriteResult{}, false, nil
	}
	w.UserID, w.RequestID = u.id, requestID
	ctx := s.requestContext(c)
	for _, t := range takeovers {
		// A new message or reactions in a room a link of the extension's
		// mirrors: the link may complete it as u, once (Link.ApplyAs),
		// unless the extension leaves it, or refuses it.
		g := s.grantFor(ctx, t.host, u, w)
		result, err := t.fn(ctx, w)
		if err != nil && grantRefused(err) {
			s.revokeGrant(g)
		}
		switch {
		case errors.Is(err, ErrNotTaken):
			continue
		case err != nil:
			return WriteResult{}, true, t.host.protocolError(err)
		}
		return result, true, nil
	}
	return WriteResult{}, false, nil
}

// writeCapabilityLocked is the capability a write needs (Capability):
// for room_set, the one editing a room that exists takes
// (editCapabilityLocked), else create_thread or create_room; and write
// for a message or reactions.
func (s *Server) writeCapabilityLocked(w *Write) Capability {
	if w.Method != "room_set" {
		return CapWrite
	}
	r := s.rooms.Get(w.Room.RoomID)
	switch {
	case w.Room.RoomID != "" && r != nil:
		return s.editCapabilityLocked(r)
	case w.Room.ParentRoomID != "":
		return CapCreateThread
	}
	return CapCreateRoom
}

// OnProfile calls fn with the user_id of each user whose profile may have
// changed, such as their name, avatar, or roles, after the change, on a
// goroutine of its own, with no order between calls: fn reads the
// profile as it is then (Host.User). Trusted federation's mirror sends
// its users' names to the owners of the rooms they write in. A change
// while the server was down is not told: fn compares with what it kept.
func (r *Registrar) OnProfile(fn func(ctx context.Context, userID string)) {
	r.register("a profile hook", func() error {
		if fn == nil {
			return errors.New("OnProfile needs a function")
		}
		r.s.profileHooks = append(r.s.profileHooks, fn)
		return nil
	})
}
