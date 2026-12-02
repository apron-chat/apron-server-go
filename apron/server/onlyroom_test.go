package server_test

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"sync"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/server"
)

// everyRoom is a backend with a handler for every request that names a
// room, each of which notes that it was reached, and answers.
type everyRoom struct {
	backend
	mu      sync.Mutex
	reached []string
}

func (b *everyRoom) reach(method string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reached = append(b.reached, method)
}

// took returns the methods reached since it was last called.
func (b *everyRoom) took() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	reached := b.reached
	b.reached = nil
	return reached
}

func (b *everyRoom) Message(_ context.Context, _ *server.Conn, _ apron.MessageParams, reply server.Reply[apron.MessageResult]) error {
	b.reach("message")
	return reply.Send(apron.MessageResult{MessageID: 1})
}

func (b *everyRoom) Edit(_ context.Context, _ *server.Conn, p apron.EditParams, reply server.Reply[apron.MessageResult]) error {
	b.reach("edit")
	return reply.Send(apron.MessageResult{MessageID: p.MessageID})
}

func (b *everyRoom) Command(_ context.Context, _ *server.Conn, _ apron.CommandParams, reply server.Reply[apron.CommandResult]) error {
	b.reach("command")
	return reply.Send(apron.CommandResult{})
}

func (b *everyRoom) RoomList(_ context.Context, _ *server.Conn, _ apron.RoomListParams, reply server.Reply[apron.RoomListResult]) error {
	b.reach("room_list")
	return reply.Send(apron.RoomListResult{})
}

func (b *everyRoom) RoomJoin(context.Context, *server.Conn, apron.RoomJoinParams, server.Reply[apron.OK]) error {
	b.reach("room_join")
	return nil
}

func (b *everyRoom) RoomLeave(context.Context, *server.Conn, apron.RoomLeaveParams, server.Reply[apron.OK]) error {
	b.reach("room_leave")
	return nil
}

func (b *everyRoom) RoomSet(_ context.Context, _ *server.Conn, _ apron.RoomSetParams, reply server.Reply[apron.RoomSetResult]) error {
	b.reach("room_set")
	return reply.Send(apron.RoomSetResult{RoomID: "general"})
}

func (b *everyRoom) History(_ context.Context, _ *server.Conn, _ apron.HistoryParams, reply server.Reply[apron.HistoryResult]) error {
	b.reach("history")
	return reply.Send(apron.HistoryResult{})
}

func (b *everyRoom) Status(context.Context, *server.Conn, apron.StatusParams, server.Reply[apron.OK]) error {
	b.reach("status")
	return nil
}

func (b *everyRoom) Reactions(context.Context, *server.Conn, apron.ReactionsParams, server.Reply[apron.OK]) error {
	b.reach("reactions")
	return nil
}

func (b *everyRoom) Activity(context.Context, *server.Conn, apron.ActivityParams) {
	b.reach("activity")
}

// local opens a Local connection to a Server for b, with its every
// handler, and config's OnlyRoom.
func (b *everyRoom) local(t *testing.T, only string) *server.Local {
	t.Helper()
	s := wired(b, server.Config{OnlyRoom: only, History: b, Status: b, Reactions: b, Activity: b})
	l, err := s.Local(server.LocalOptions{User: apron.User{UserID: "ada"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

// onlyRoomCases are requests that name a room, other than general, or
// general, or none, and the handler each reaches when it is let through.
var onlyRoomCases = []struct {
	method, params, reaches string
	// other is set when params name another room than general.
	other bool
}{
	{"message", `{"room_id":"other","body":{"text":"x"}}`, "message", true},
	{"message", `{"room_id":"general","body":{"text":"x"}}`, "message", false},
	{"message", `{"body":{"text":"x"}}`, "message", false},
	{"message", `{"message_id":"7","room_id":"other","body":{"text":"x"}}`, "edit", true},
	{"message", `{"message_id":"7","room_id":"general","body":{"text":"x"}}`, "edit", false},
	{"message", `{"message_id":"7","deleted":true}`, "edit", false},
	{"command", `{"room_id":"other","body":{"text":"/x"}}`, "command", true},
	{"command", `{"body":{"text":"/x"}}`, "command", false},
	{"history", `{"room_id":"other"}`, "history", true},
	{"history", `{"room_id":"general"}`, "history", false},
	{"status", `{"room_id":"other","mute":true}`, "status", true},
	{"status", `{"room_id":"general","mute":true}`, "status", false},
	{"room_list", `{"room_id":"other"}`, "room_list", true},
	{"room_list", `{"parent_room_id":"other"}`, "room_list", true},
	// room_id overrides parent_room_id (§4.2.1).
	{"room_list", `{"room_id":"general","parent_room_id":"other"}`, "room_list", false},
	{"room_list", `{"filter":"joined"}`, "room_list", false},
	{"room_join", `{"room_id":"other"}`, "room_join", true},
	{"room_join", `{"room_id":"general"}`, "room_join", false},
	{"room_leave", `{"room_id":"other"}`, "room_leave", true},
	{"room_leave", `{"room_id":"general"}`, "room_leave", false},
	{"room_set", `{"room_id":"other","title":"t"}`, "room_set", true},
	{"room_set", `{"parent_room_id":"other","title":"t"}`, "room_set", true},
	{"room_set", `{"room_id":"general","title":"t"}`, "room_set", false},
	{"room_set", `{"parent_room_id":"general","title":"t"}`, "room_set", false},
	// A top-level room names no room: the backend decides.
	{"room_set", `{"title":"t"}`, "room_set", false},
	// A message names no room: the backend checks it.
	{"reactions", `{"message_id":"7","emojis":["+1"]}`, "reactions", false},
}

// With OnlyRoom, a request that names another room is invalid_params
// before its handler sees it, and one that names the room, or none, the
// default room, reaches it.
func TestOnlyRoom(t *testing.T) {
	b := &everyRoom{}
	l := b.local(t, "general")
	for _, tc := range onlyRoomCases {
		_, err := l.Call(wait(t), tc.method, jsontext.Value(tc.params))
		reached := b.took()
		switch {
		case tc.other && (!errors.Is(err, apron.ErrInvalidParams) || len(reached) != 0):
			t.Errorf("%s %s: %v, reached %v; want invalid_params, before the backend", tc.method, tc.params, err, reached)
		case !tc.other && (err != nil || len(reached) != 1 || reached[0] != tc.reaches):
			t.Errorf("%s %s: %v, reached %v; want %s", tc.method, tc.params, err, reached, tc.reaches)
		}
	}
	// An activity notification about another room is ignored, as
	// notifications are never answered.
	for room, want := range map[string]int{"other": 0, "general": 1, "": 1} {
		params := map[string]any{"typing": 5}
		if room != "" {
			params["room_id"] = room
		}
		if err := l.Notify(wait(t), "activity", params); err != nil {
			t.Fatal(err)
		}
		if reached := b.took(); len(reached) != want {
			t.Errorf("activity in %q: reached %v", room, reached)
		}
	}
}

// Without OnlyRoom, every request reaches its handler, whatever room it
// names.
func TestOnlyRoomUnset(t *testing.T) {
	b := &everyRoom{}
	l := b.local(t, "")
	for _, tc := range onlyRoomCases {
		_, err := l.Call(wait(t), tc.method, jsontext.Value(tc.params))
		if reached := b.took(); err != nil || len(reached) != 1 || reached[0] != tc.reaches {
			t.Errorf("%s %s: %v, reached %v; want %s", tc.method, tc.params, err, reached, tc.reaches)
		}
	}
}

// readOnlyRoom lists one room, and changes none.
type readOnlyRoom struct {
	backend
	server.ReadOnlyRooms
}

func (*readOnlyRoom) RoomList(_ context.Context, _ *server.Conn, _ apron.RoomListParams, reply server.Reply[apron.RoomListResult]) error {
	return reply.Send(apron.RoomListResult{Joined: []apron.RoomView{{Room: apron.Room{RoomID: "general"}}}})
}

// With ReadOnlyRooms, a join, leave, or edit of the one room is
// unsupported, and of another room invalid_params, as one that does not
// exist.
func TestOnlyRoomReadOnlyRooms(t *testing.T) {
	l, err := wired(&readOnlyRoom{}, server.Config{OnlyRoom: "general"}).Local(server.LocalOptions{User: apron.User{UserID: "ada"}})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for _, method := range []string{"room_join", "room_leave", "room_set"} {
		if _, err := l.Call(wait(t), method, map[string]any{"room_id": "general"}); !errors.Is(err, apron.ErrUnsupported) {
			t.Errorf("%s of the room: %v, want unsupported", method, err)
		}
		if _, err := l.Call(wait(t), method, map[string]any{"room_id": "other"}); !errors.Is(err, apron.ErrInvalidParams) {
			t.Errorf("%s of another room: %v, want invalid_params", method, err)
		}
	}
}

// OnlyRoom must be a valid room_id.
func TestOnlyRoomInvalid(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("New took an OnlyRoom that is no room_id")
		}
	}()
	server.New(&backend{}, server.Config{OnlyRoom: "two words"})
}
