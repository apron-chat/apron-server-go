package server_test

import (
	"errors"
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
