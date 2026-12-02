package aprond

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond/internal/rooms"
)

// Room scopes. An account with a scope, such as a bot that should reach
// only the rooms it is assigned, sees only the rooms its scope lists, and
// their threads if it says so. Seeing is the server's one check of who may
// read and write a room (visibleLocked): history, room_list, joins,
// posts, reactions, threads and their records, unread counts, push, live
// text, and Host.Visible all go through it, for a client's connection, a
// bot's in-process one, and one signed in with a service token alike. A
// scoped account makes no top-level room, and a thread only when its scope
// takes threads in.
//
// What a user sees as scopes go is its view (userState.view): its own
// scope. The view is kept, and only viewChangedLocked computes it again and
// applies what changed, so that every check above reads the same one. The
// access policy (access.go) hides more beside it, and the server checks
// both (visibleLocked).

// RoomScope limits an account to some rooms.
type RoomScope struct {
	// Rooms are the rooms the account may see, by room_id. A room made
	// later is outside it until it is added.
	Rooms []string
	// Threads takes in the threads of those rooms, at any depth, and lets
	// the account start one there. Otherwise a thread is outside the scope
	// unless it is listed itself.
	Threads bool
}

// roomScope is a RoomScope as the server checks it (rooms.Room.InScope).
// Guarded by s.mu.
type roomScope = rooms.Scope

func newRoomScope(scope *RoomScope) *roomScope {
	if scope == nil {
		return nil
	}
	return rooms.NewScope(scope.Rooms, scope.Threads)
}

// SetScope limits an account to the rooms scope lists, and returns once
// that is stored. The account leaves the rooms and threads it is in that
// the scope leaves out, and its writes into them end. It does not join the
// rooms the scope lists; a bot joins them with Bot.Join. The zero
// RoomScope lists no room; ClearScope lifts the limit.
func (s *Server) SetScope(ctx context.Context, userID string, scope RoomScope) error {
	return s.storeScope(ctx, userID, rooms.NewScope(scope.Rooms, scope.Threads))
}

// ClearScope lifts an account's limit to some rooms, and returns once that
// is stored.
func (s *Server) ClearScope(ctx context.Context, userID string) error {
	return s.storeScope(ctx, userID, nil)
}

func (s *Server) storeScope(ctx context.Context, userID string, scope *roomScope) error {
	s.mu.Lock()
	u := s.users.Get(userID)
	if u == nil {
		s.unlock()
		return errors.New("apron: no such user")
	}
	s.setScopeLocked(u, scope)
	f := s.newFenceLocked()
	s.unlock()
	return f.Wait(ctx)
}

// SetScope limits an account to some rooms; see Server.SetScope.
func (h *Host) SetScope(ctx context.Context, userID string, scope RoomScope) error {
	return h.s.SetScope(ctx, userID, scope)
}

// ClearScope lifts an account's limit; see Server.ClearScope.
func (h *Host) ClearScope(ctx context.Context, userID string) error {
	return h.s.ClearScope(ctx, userID)
}

// Scope returns the rooms an account is limited to, and whether it is
// limited: false for an account with no scope, or no such account.
func (s *Server) Scope(userID string) (RoomScope, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if u := s.users.Get(userID); u != nil && u.Scope != nil {
		return RoomScope{Rooms: u.Scope.Rooms(), Threads: u.Scope.Threads()}, true
	}
	return RoomScope{}, false
}

// Scope returns the rooms an account is limited to; see Server.Scope.
func (h *Host) Scope(userID string) (RoomScope, bool) { return h.s.Scope(userID) }

// setScopeLocked sets u's own scope, nil for none, and applies what u sees
// now (viewChangedLocked).
func (s *Server) setScopeLocked(u *userState, scope *roomScope) {
	u.Scope = scope
	s.users.Touch(u.id)
	s.viewChangedLocked(u)
}

// viewOfLocked is what u may see as scopes go: its own scope. The access
// policy hides more beside it, room by room (visibleLocked).
func (s *Server) viewOfLocked(u *userState) *roomScope {
	return u.Scope
}

// viewChangedLocked computes u's view again (viewOfLocked), after a change
// to its scope, and applies a change (seeAgainLocked), announcing the
// threads of its rooms that its view did not take in before. It does
// nothing when the view is the same.
func (s *Server) viewChangedLocked(u *userState) {
	before, view := u.view, s.viewOfLocked(u)
	if view.Equal(before) {
		return
	}
	u.view = view
	s.users.Touch(u.id)
	s.seeAgainLocked(u, func(thread *roomState) bool { return !thread.InScope(before) })
}

// seeAgainLocked applies a change of what u sees (viewChangedLocked,
// accessChangedLocked): u leaves the rooms and threads it no longer sees,
// threads first, which ends its writes into them; room_list lists in full
// for a latest_log_id up to the change, which u's ViewChanged keeps
// (listRooms); u's connections receive the threads of its rooms that it
// sees now and that shown reports new to it (showThreadsLocked); its
// mentions in what it no longer sees no longer count, and its unread count
// is taken again (§4.9); and its connections get a new server frame if
// their view of it changed (refreshFrameLocked).
func (s *Server) seeAgainLocked(u *userState, shown func(thread *roomState) bool) {
	// Threads go before the rooms they are threads of.
	joined := slices.SortedFunc(maps.Values(u.joined), func(a, b *roomState) int {
		return b.Depth() - a.Depth()
	})
	for _, r := range joined {
		if !s.visibleLocked(u, r) {
			s.leaveLocked(u, r)
		}
	}
	// After the leaves, which a client may take its latest_log_id from.
	u.ViewChanged = s.log.LastIssued()
	s.showThreadsLocked(u, shown)
	for id := range u.Pings {
		if r := s.rooms.Get(id); r == nil || !s.visibleLocked(u, r) {
			delete(u.Pings, id)
		}
	}
	s.unreadChangedLocked(u, "")
	s.endRefusedWritesLocked(u)
	for c := range u.clients {
		s.refreshFrameLocked(c, u)
	}
}

// showThreadsLocked sends u's connections one room_update with the threads
// of the rooms u is in that it sees now and that shown reports new to it,
// in updated: new to u, as a new thread is to the members of its room
// (§4.2.3). A top-level room that u sees now is not announced, as no new
// one is to those who did not make it: room_list lists it, the next time
// in full (listRooms).
func (s *Server) showThreadsLocked(u *userState, shown func(thread *roomState) bool) {
	var threads []apron.RoomView
	joined := slices.SortedFunc(maps.Values(u.joined), func(a, b *roomState) int {
		return cmp.Compare(a.Log().Created(), b.Log().Created())
	})
	for _, r := range joined {
		for _, thread := range r.Children() {
			if shown(thread) && s.visibleLocked(u, thread) {
				threads = append(threads, s.roomViewOfLocked(thread))
			}
		}
	}
	if len(threads) > 0 {
		u.send(encodeNotification(apron.RoomUpdate{Updated: threads}))
	}
}

// mayCreateRoomLocked refuses a user whose view is limited a top-level
// room, and a thread its view does not take in; and a top-level room, or a
// thread of parent, that the access policy does not let u make
// (CapCreateRoom, CapCreateThread).
func (s *Server) mayCreateRoomLocked(u *userState, parent *roomState) *Error {
	if u.view != nil && (parent == nil || !u.view.Threads()) {
		return &Error{Code: CodeDenied, Message: "This account is limited to some rooms, and may not start one"}
	}
	switch {
	case parent == nil && !s.permitsLocked(u, CapCreateRoom, nil):
		return s.refusedLocked(u, CapCreateRoom, nil, Denied("You may not start a room on this server"))
	case parent != nil && !s.permitsLocked(u, CapCreateThread, parent):
		return s.refusedLocked(u, CapCreateThread, parent, Denied(fmt.Sprintf("You may not start a thread in %s", parent.Title())))
	}
	return nil
}
