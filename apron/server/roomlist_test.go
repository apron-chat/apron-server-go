package server_test

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/aprontest"
	"github.com/apron-chat/apron-server-go/apron/server"
)

// A room_list result with its members encoded is the result with them
// typed, made what its params ask for; one with both is refused.
func TestSendRoomList(t *testing.T) {
	h := apron.LogID(1700000000000)
	members := []apron.CurrentUser{{User: apron.User{UserID: "a", Status: "online"}}, {User: apron.User{UserID: "b"}, Cleared: []string{"status"}}}
	users := []apron.CurrentUser{{User: apron.User{UserID: "a", Name: "Ada", Roles: []string{"op"}, Status: "online"}}, {User: apron.User{UserID: "b", Name: "B"}, Cleared: []string{"status", "roles"}}}
	encode := func(us []apron.CurrentUser) []server.EncodedUser {
		encoded := make([]server.EncodedUser, len(us))
		for i, u := range us {
			encoded[i], _ = server.EncodeUser(u)
		}
		return encoded
	}
	room := apron.Room{RoomID: "general", LogID: 5, Title: "General"}
	send := func(p apron.RoomListParams, result apron.RoomListResult, m server.RoomListMembers) (*aprontest.Recorded[apron.RoomListResult], error) {
		reply, rec := aprontest.NewReply[apron.RoomListResult](aprontest.NewRequest("room_list", p))
		return rec, server.SendRoomList(reply, result, m)
	}
	withMembers := apron.RoomListParams{Filter: apron.RoomsAll, Members: true}
	for _, typed := range []apron.RoomListResult{
		{Joined: []apron.RoomView{{Room: room, LatestLogID: 9, HistoryLogID: apron.At(h), Members: members, MemberCount: 2}}, NotJoined: []apron.RoomView{}, Users: users},
		{Joined: []apron.RoomView{{Room: room, Members: []apron.CurrentUser{}}}, NotJoined: []apron.RoomView{}, Users: []apron.CurrentUser{}},
	} {
		want, _ := apron.Marshal(typed)
		encoded := typed
		encoded.Joined = []apron.RoomView{typed.Joined[0]}
		encoded.Joined[0].Members = nil
		encoded.Users = nil
		rec, err := send(withMembers, encoded, server.RoomListMembers{
			Joined: [][]server.EncodedUser{encode(typed.Joined[0].Members)},
			Users:  encode(typed.Users),
		})
		if got := rec.Raw(); err != nil || !jsonEqual(got, want) {
			t.Errorf("encoded:\n got %s, %v\nwant %s", got, err, want)
		}
	}

	// Without members, none is sent, encoded ones neither.
	rec, err := send(apron.RoomListParams{Filter: apron.RoomsJoined}, apron.RoomListResult{Joined: []apron.RoomView{{Room: room, MemberCount: 2}}},
		server.RoomListMembers{Joined: [][]server.EncodedUser{encode(members)}, Users: encode(users)})
	if got := string(rec.Raw()); err != nil || strings.Contains(got, "members") || strings.Contains(got, "users") || strings.Contains(got, "member_count") {
		t.Errorf("without members: %s, %v", got, err)
	}

	// Members both typed and encoded are a result the method may not have.
	_, err = send(withMembers, apron.RoomListResult{Joined: []apron.RoomView{{Room: room, Members: members}}},
		server.RoomListMembers{Joined: [][]server.EncodedUser{encode(members)}})
	if !errors.Is(err, apron.ErrInternalError) {
		t.Errorf("both: %v", err)
	}
}

// oneRoomList lists one room, general, which everyone has joined, as a
// backend that leaves the filter to Send: the room unless the request asks
// for threads, of which it has none, and, with members, its members as
// the result's users, whatever the room's fate, typed, or encoded with
// SendRoomList when encoded is set.
type oneRoomList struct {
	backend
	server.ReadOnlyRooms
	encoded bool
}

func (b *oneRoomList) RoomList(_ context.Context, _ *server.Conn, p apron.RoomListParams, reply server.Reply[apron.RoomListResult]) error {
	members := []apron.CurrentUser{{User: apron.User{UserID: "ada", Name: "Ada"}}, {User: apron.User{UserID: "bob", Name: "Bob"}}}
	var result apron.RoomListResult
	room := apron.RoomView{Room: apron.Room{RoomID: "general"}}
	if p.RoomID != "" || p.ParentRoomID == "" {
		result.Joined = []apron.RoomView{room}
	}
	if !p.Members {
		return reply.Send(result)
	}
	if !b.encoded {
		if result.Joined != nil {
			result.Joined[0].Members = members
		}
		result.Users = members
		return reply.Send(result)
	}
	var encoded server.RoomListMembers
	for _, u := range members {
		e, err := server.EncodeUser(u)
		if err != nil {
			return err
		}
		encoded.Users = append(encoded.Users, e)
	}
	if result.Joined != nil {
		encoded.Joined = [][]server.EncodedUser{encoded.Users}
	}
	return server.SendRoomList(reply, result, encoded)
}

// room_list's users are those of the rooms it lists (§4.2.1): a backend
// that lists users whatever rooms the filter leaves has those of the rooms
// dropped dropped too, typed or encoded, as ssh-chat's gateway did before
// it filtered them itself.
func TestRoomListUsersOfTheRoomsListed(t *testing.T) {
	for _, encoded := range []bool{false, true} {
		b := &oneRoomList{encoded: encoded}
		l, err := wired(b, server.Config{}).Local(server.LocalOptions{User: apron.User{UserID: "ada"}})
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		list := func(params string) apron.RoomListResult {
			t.Helper()
			raw, err := l.Call(wait(t), "room_list", jsontext.Value(params))
			if err != nil {
				t.Fatalf("encoded %v, %s: %v", encoded, params, err)
			}
			var result apron.RoomListResult
			if err := json.Unmarshal(raw, &result); err != nil {
				t.Fatal(err)
			}
			if result.Users == nil {
				t.Errorf("encoded %v, %s: %s, without users", encoded, params, raw)
			}
			return result
		}
		for _, params := range []string{
			`{"parent_room_id":"general","members":true}`,
			`{"filter":"not_joined","members":true}`,
			`{"room_id":"general","filter":"not_joined","members":true}`,
		} {
			if r := list(params); len(r.Joined) != 0 || len(r.NotJoined) != 0 || len(r.Users) != 0 {
				t.Errorf("encoded %v, %s: %+v", encoded, params, r)
			}
		}
		if r := list(`{"members":true}`); len(r.Joined) != 1 || len(r.Joined[0].Members) != 2 || len(r.Users) != 2 {
			t.Errorf("encoded %v, the room with its members: %+v", encoded, r)
		}
	}
}

// Users that no room listed has are dropped, and those that one has are
// kept, in their order, without changing the backend's slice.
func TestRoomListKeepsListedUsers(t *testing.T) {
	users := []apron.CurrentUser{{User: apron.User{UserID: "a"}}, {User: apron.User{UserID: "b"}}, {User: apron.User{UserID: "c"}}, {User: apron.User{UserID: "d"}}}
	result := apron.RoomListResult{
		Joined:    []apron.RoomView{{Room: apron.Room{RoomID: "r1"}, Members: users[1:2]}},
		NotJoined: []apron.RoomView{{Room: apron.Room{RoomID: "r2"}, Members: []apron.CurrentUser{users[3], users[1]}}, {Room: apron.Room{RoomID: "r3"}, Members: users[0:1]}},
		Users:     users,
	}
	reply, rec := aprontest.NewReply[apron.RoomListResult](aprontest.NewRequest("room_list", apron.RoomListParams{Filter: apron.RoomsNotJoined, Members: true}))
	if err := reply.Send(result); err != nil {
		t.Fatal(err)
	}
	var sent apron.RoomListResult
	if err := json.Unmarshal(rec.Raw(), &sent); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, u := range sent.Users {
		got = append(got, u.UserID)
	}
	if want := []string{"a", "b", "d"}; !slices.Equal(got, want) {
		t.Errorf("users %v, want %v", got, want)
	}
	if result.Users[0].UserID != "a" || result.Users[2].UserID != "c" || len(result.Users) != 4 {
		t.Errorf("the backend's users changed: %+v", result.Users)
	}
}
