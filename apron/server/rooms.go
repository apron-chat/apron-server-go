package server

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"slices"

	"github.com/apron-chat/apron-server-go/apron"
)

// RoomHandler handles room_list, room_join, room_leave, and room_set, and
// adds capability rooms (§4.2). A backend sends room_update itself. A
// join's or leave's UserID is empty unless the client names another user
// to add or remove; a backend that does not support that returns an
// Unsupported error. A backend that lists rooms but takes no other room
// request embeds ReadOnlyRooms.
type RoomHandler interface {
	// RoomList answers with the rooms, which Send makes what the filter
	// asks for (RoomListResult): a backend may list every room the user
	// sees, joined or not, with their members and users, and leave the
	// filter to Send, which drops the users of the rooms it drops but those
	// a room it lists has among its members too (§4.2.1). Other filters
	// are the backend's, and so are the users of the rooms it leaves out
	// for them, but for a result that lists no room, which has no users.
	RoomList(ctx context.Context, c *Conn, p apron.RoomListParams, reply Reply[apron.RoomListResult]) error
	RoomJoin(ctx context.Context, c *Conn, p apron.RoomJoinParams, reply Reply[apron.OK]) error
	RoomLeave(ctx context.Context, c *Conn, p apron.RoomLeaveParams, reply Reply[apron.OK]) error
	RoomSet(ctx context.Context, c *Conn, p apron.RoomSetParams, reply Reply[apron.RoomSetResult]) error
}

// ReadOnlyRooms refuses room_join, room_leave, and room_set as
// error/unsupported, for a RoomHandler that embeds it and implements only
// RoomList, such as a gateway to a chat system whose rooms its users
// cannot change. With Config.OnlyRoom, a request that names another room
// is invalid_params before it gets here, as for a room that does not
// exist.
type ReadOnlyRooms struct{}

// RoomJoin refuses a join.
func (ReadOnlyRooms) RoomJoin(context.Context, *Conn, apron.RoomJoinParams, Reply[apron.OK]) error {
	return apron.Unsupported("This server does not join rooms on request")
}

// RoomLeave refuses a leave.
func (ReadOnlyRooms) RoomLeave(context.Context, *Conn, apron.RoomLeaveParams, Reply[apron.OK]) error {
	return apron.Unsupported("This server does not leave rooms on request")
}

// RoomSet refuses to make or edit a room.
func (ReadOnlyRooms) RoomSet(context.Context, *Conn, apron.RoomSetParams, Reply[apron.RoomSetResult]) error {
	return apron.Unsupported("This server does not make or edit rooms on request")
}

// normalizeRoomList makes a room_list result what its params ask for: the
// arrays the filter asks for are present even when empty (§4.2.1), and the
// others absent, and without members, no room has its members, nor the
// result users. With members, users are those of the rooms listed (§4.2.1):
// those of rooms the filter dropped that no room left has among its
// members are dropped with them, so that a backend may list every room
// with its members and users, and leave the filter to Send; and a result
// that lists no room has no users. members are the result's members
// encoded (SendRoomList), whose users are returned as the result's are, or
// the zero RoomListMembers.
func normalizeRoomList(p apron.RoomListParams, result apron.RoomListResult, members RoomListMembers) (apron.RoomListResult, []EncodedUser) {
	if p.Filter != apron.RoomsNotJoined && result.Joined == nil {
		result.Joined = []apron.RoomView{}
	}
	if p.Filter != apron.RoomsJoined && result.NotJoined == nil {
		result.NotJoined = []apron.RoomView{}
	}
	// dropped is set when the filter drops rooms the backend listed, whose
	// users may be no other room's.
	dropped := false
	if p.Filter == apron.RoomsJoined {
		dropped = len(result.NotJoined) > 0
		result.NotJoined = nil
	}
	if p.Filter == apron.RoomsNotJoined {
		dropped = len(result.Joined) > 0
		result.Joined = nil
	}
	switch {
	case result.Since && result.Left == nil && result.Joined != nil:
		result.Left = []apron.RoomRef{}
	case !result.Since:
		result.Left = nil
	}
	if p.Members {
		// With members, every room has them, empty too.
		for _, list := range []*[]apron.RoomView{&result.Joined, &result.NotJoined} {
			if slices.ContainsFunc(*list, func(v apron.RoomView) bool { return v.Members == nil }) {
				*list = slices.Clone(*list)
				for i := range *list {
					if (*list)[i].Members == nil {
						(*list)[i].Members = []apron.CurrentUser{}
					}
				}
			}
		}
	}
	if !p.Members {
		result.Users = nil
		// Copies, so that the backend's own slices stay as they are.
		for _, list := range []*[]apron.RoomView{&result.Joined, &result.NotJoined} {
			if *list == nil {
				continue
			}
			*list = slices.Clone(*list)
			for i := range *list {
				(*list)[i].Members, (*list)[i].MemberCount = nil, 0
			}
		}
		return result, nil
	}
	// Users are checked against the members of the rooms listed only when
	// some may be no listed room's, which costs a set of every member: when
	// the filter dropped rooms, and when no room is left, as with a
	// backend that lists users whatever rooms it lists. A backend that
	// lists only users of rooms it lists, itself, has them as they are.
	encoded := members.Users
	if (dropped || len(result.Joined)+len(result.NotJoined) == 0) && (len(result.Users) > 0 || len(encoded) > 0) {
		listed := listedMembers(result, members)
		result.Users = keepListed(result.Users, listed, func(u *apron.CurrentUser) string { return u.UserID })
		encoded = keepListed(encoded, listed, func(u *EncodedUser) string { return u.userID() })
	}
	return result, encoded
}

// listedMembers returns the user_ids of the members of the rooms result
// lists, each room's encoded ones (members) in place of its own.
func listedMembers(result apron.RoomListResult, members RoomListMembers) map[string]struct{} {
	listed := map[string]struct{}{}
	for _, list := range []struct {
		views   []apron.RoomView
		encoded [][]EncodedUser
	}{{result.Joined, members.Joined}, {result.NotJoined, members.NotJoined}} {
		for i, v := range list.views {
			if list.encoded != nil && list.encoded[i] != nil {
				for _, u := range list.encoded[i] {
					listed[u.userID()] = struct{}{}
				}
				continue
			}
			for _, u := range v.Members {
				listed[u.UserID] = struct{}{}
			}
		}
	}
	return listed
}

// keepListed returns users less those whose user_id is not listed: users
// itself when it keeps them all, and else a copy, so that the backend's
// own slice stays as it is.
func keepListed[U any](users []U, listed map[string]struct{}, userID func(*U) string) []U {
	for i := range users {
		if _, ok := listed[userID(&users[i])]; ok {
			continue
		}
		kept := slices.Clone(users[:i])
		for j := i + 1; j < len(users); j++ {
			if _, ok := listed[userID(&users[j])]; ok {
				kept = append(kept, users[j])
			}
		}
		return kept
	}
	return users
}

// EncodedUser is a current user object encoded already (EncodeUser), for a
// server that keeps its users' objects encoded and lists them as they are
// (SendRoomList), rather than encode each again for each listing. It
// encodes as the object; its zero value is no object, and encodes as null.
type EncodedUser struct{ raw jsontext.Value }

// EncodeUser encodes u, as a listing sends it.
func EncodeUser(u apron.CurrentUser) (EncodedUser, error) {
	raw, err := apron.Marshal(u)
	if err != nil {
		return EncodedUser{}, err
	}
	return EncodedUser{raw}, nil
}

// userID returns the object's user_id, by which a listing keeps only the
// users of the rooms it lists (normalizeRoomList). It is read from the
// object, rather than kept beside it, as a listing keeps many objects and
// seldom needs their user_ids: Marshal writes user_id first, which is read
// in place unless it has escapes.
func (u EncodedUser) userID() string {
	const prefix = `{"user_id":"`
	if rest, ok := bytes.CutPrefix(u.raw, []byte(prefix)); ok {
		if end := bytes.IndexAny(rest, `"\`); end >= 0 && rest[end] == '"' {
			return string(rest[:end])
		}
	}
	var user struct {
		UserID string `json:"user_id"`
	}
	_ = json.Unmarshal(u.raw, &user)
	return user.UserID
}

// User decodes the object, such as for a test.
func (u EncodedUser) User() (apron.CurrentUser, error) {
	var user apron.CurrentUser
	err := json.Unmarshal(u.raw, &user)
	return user, err
}

// MarshalJSONTo writes the object as it was encoded.
func (u *EncodedUser) MarshalJSONTo(enc *jsontext.Encoder) error {
	if u.raw == nil {
		return enc.WriteToken(jsontext.Null)
	}
	return enc.WriteValue(u.raw)
}

// RoomListMembers are a room_list result's members encoded (SendRoomList).
type RoomListMembers struct {
	// Joined and NotJoined are the members of the result's rooms, each in
	// place of the Members of the RoomView at its index, which is nil: an
	// empty slice lists none, and nil leaves the room's Members as they
	// are. Either is nil, or as long as its rooms.
	Joined, NotJoined [][]EncodedUser
	// Users are the result's users, in place of its Users, which is nil.
	Users []EncodedUser
}

// SendRoomList answers room_list with result, as reply.Send does, but with
// members' objects encoded already: each room's members that members has
// in place of its Members, and members.Users in place of its Users, which
// are nil. The result is made what the params ask for as Send makes it,
// encoded members too: without members, none is sent, and with them, the
// users, typed or encoded, of the rooms the filter drops are dropped too,
// but those a room listed has among its members, typed or encoded. A room
// or a result with both, or members for rooms the result does not have, is
// refused, as a result its method may not have.
func SendRoomList(reply Reply[apron.RoomListResult], result apron.RoomListResult, members RoomListMembers, then ...apron.Frame) error {
	if reply.r == nil {
		return errors.New("apron: Send on a zero Reply")
	}
	value := func() (any, error) {
		if result.Users != nil && members.Users != nil {
			return nil, errors.New("apron: a room_list result with both Users and RoomListMembers.Users")
		}
		for _, list := range []struct {
			views   []apron.RoomView
			members [][]EncodedUser
		}{{result.Joined, members.Joined}, {result.NotJoined, members.NotJoined}} {
			if list.members == nil {
				continue
			}
			if len(list.members) != len(list.views) {
				return nil, errors.New("apron: RoomListMembers for another number of rooms than the room_list result has")
			}
			for i, v := range list.views {
				if list.members[i] != nil && v.Members != nil {
					return nil, errors.New("apron: a room_list room with both Members and RoomListMembers: " + v.RoomID)
				}
			}
		}
		normalized := result
		if reply.roomList != nil {
			normalized, members.Users = normalizeRoomList(*reply.roomList, result, members)
		}
		return encodedRoomList(normalized, members, reply.roomList == nil || reply.roomList.Members), nil
	}
	return reply.r.send(func() any { return result }, value, nil, then)
}

// roomListWire is a room_list result with its members encoded.
type roomListWire struct {
	Joined    []roomViewWire  `json:"joined,omitzero"`
	NotJoined []roomViewWire  `json:"not_joined,omitzero"`
	Left      []apron.RoomRef `json:"left,omitzero"`
	Users     wireUsers       `json:"users,omitzero"`
}

// roomViewWire is a RoomView whose members are typed or encoded: it hides
// the RoomView's own.
type roomViewWire struct {
	*apron.RoomView
	Members wireUsers `json:"members,omitzero"`
}

// wireUsers are user objects typed or encoded, left out when it has
// neither.
type wireUsers struct {
	typed   []apron.CurrentUser
	encoded []EncodedUser
}

// IsZero reports whether u has no users, nor an empty slice of them.
func (u *wireUsers) IsZero() bool { return u.typed == nil && u.encoded == nil }

// MarshalJSONTo writes the users as an array.
func (u *wireUsers) MarshalJSONTo(enc *jsontext.Encoder) error {
	if u.encoded == nil {
		return json.MarshalEncode(enc, u.typed)
	}
	// Each written as it is, without a call to the encoder for each.
	if err := enc.WriteToken(jsontext.BeginArray); err != nil {
		return err
	}
	for i := range u.encoded {
		if err := u.encoded[i].MarshalJSONTo(enc); err != nil {
			return err
		}
	}
	return enc.WriteToken(jsontext.EndArray)
}

func encodedRoomList(r apron.RoomListResult, members RoomListMembers, withMembers bool) *roomListWire {
	views := func(list []apron.RoomView, encoded [][]EncodedUser) []roomViewWire {
		if list == nil {
			return nil
		}
		wire := make([]roomViewWire, len(list))
		for i := range list {
			wire[i].RoomView = &list[i]
			switch {
			case withMembers && encoded != nil && encoded[i] != nil:
				wire[i].Members.encoded = encoded[i]
			default:
				wire[i].Members.typed = list[i].Members
			}
		}
		return wire
	}
	wire := &roomListWire{Joined: views(r.Joined, members.Joined), NotJoined: views(r.NotJoined, members.NotJoined), Left: r.Left}
	if withMembers && members.Users != nil {
		wire.Users.encoded = members.Users
	} else {
		wire.Users.typed = r.Users
	}
	return wire
}
