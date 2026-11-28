package apron

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"

	"github.com/apron-chat/apron-server-go/apron/internal/core"
)

// Room is a room record (§4.2): its server and client fields, as it is
// logged, and as a history result carries it (§4.3.3).
type Room struct {
	RoomID       string `json:"room_id"`
	LogID        LogID  `json:"log_id,omitzero"`
	PrevLogID    LogID  `json:"prev_log_id,omitzero"`
	ParentRoomID string `json:"parent_room_id,omitempty"`
	Private      bool   `json:"private,omitzero"`
	Title        string `json:"title,omitempty"`
	Description  string `json:"description,omitempty"`
	Ext          Ext    `json:"ext,omitempty"`
	// Unknown holds the members this package has no field for, as they
	// arrived, and is sent after the others.
	Unknown jsontext.Value `json:",embed"`
}

// IsThread reports whether the room is a thread: one with a parent room
// (§4.2).
func (r Room) IsThread() bool { return r.ParentRoomID != "" }

// RoomView is a room record as one client sees it, with its delivery fields
// (§4.2), as room_list and room_update carry it. With capability history,
// LatestLogID and HistoryLogID are set (§4.3.3).
type RoomView struct {
	Room
	LatestLogID LogID `json:"latest_log_id,omitzero"`
	// HistoryLogID is the inclusive lower bound of the room's history,
	// set with capability history: At(0) sends null, for no history
	// (§4.3.3), and a null decodes so; one not set is left out.
	HistoryLogID Bound `json:"history_log_id,omitzero"`
	// Members are current user objects (§4.2.1), each with the fields it
	// carries empty, such as a status of "" (§4.5.2), in its Cleared. With
	// members, every room has them, empty too (§4.2.1): nil leaves the
	// field out, and an empty slice sends [].
	Members     []CurrentUser `json:"members,omitzero"`
	MemberCount int           `json:"member_count,omitzero"`
	// Raw, if set, is Room encoded, as Marshal encodes a Room, which is
	// sent in its place, as it is, once checked to be valid JSON, before
	// the delivery fields: for a server that keeps its room records
	// encoded, which then sends them as they are rather than decode each
	// to have it encoded again. A RoomView decoded has none.
	Raw jsontext.Value `json:"-"`
	// MembersRaw, if not nil, are Members encoded, each as Marshal encodes
	// a CurrentUser, which are sent in their place, empty too, each as it
	// is, once checked: for a server that keeps its members' objects
	// encoded. A RoomView decoded has none.
	MembersRaw []jsontext.Value `json:"-"`
}

// roomViewJSON is a RoomView as encoding/json encodes one, without its
// MarshalJSONTo.
type roomViewJSON RoomView

// MarshalJSONTo writes the view: its Room, or Raw in its place, then its
// delivery fields. A struct that embeds a RoomView takes this method for
// its own, and so leaves out its other fields, unless it has one of its
// own, as archive.Listing does.
func (v *RoomView) MarshalJSONTo(enc *jsontext.Encoder) error {
	if v.Raw == nil && v.MembersRaw == nil {
		return json.MarshalEncode(enc, (*roomViewJSON)(v))
	}
	if v.Raw == nil {
		// The room typed, and its members raw.
		raw, err := json.Marshal(&v.Room, enc.Options())
		if err != nil {
			return err
		}
		view := *v
		view.Raw = raw
		return view.MarshalJSONTo(enc)
	}
	if v.Raw.Kind() != '{' {
		return errors.New("apron: a RoomView's Raw is not a JSON object")
	}
	if err := enc.WriteToken(jsontext.BeginObject); err != nil {
		return err
	}
	// The room's fields go first, and the members a Room has no field
	// for last, after the delivery fields, as a RoomView encodes its
	// Room's Unknown.
	var unknown []core.Field
	var err error
	ok := core.DecodeInPlace(v.Raw, func(dec *jsontext.Decoder) bool {
		if _, err = dec.ReadToken(); err != nil {
			return false
		}
		for dec.PeekKind() != '}' {
			var name, value jsontext.Value
			if name, err = dec.ReadValue(); err != nil {
				return false
			}
			if value, err = dec.ReadValue(); err != nil {
				return false
			}
			value = core.Part(dec, v.Raw, value)
			if !isRoomField(name) {
				var unquoted string
				if err = json.Unmarshal(name, &unquoted); err != nil {
					return false
				}
				unknown = append(unknown, core.Field{Name: unquoted, Value: value})
				continue
			}
			if err = enc.WriteValue(name); err != nil {
				return false
			}
			if err = enc.WriteValue(value); err != nil {
				return false
			}
		}
		return true
	})
	if !ok {
		if err == nil {
			err = errors.New("apron: a RoomView's Raw is not a JSON object")
		}
		return err
	}
	if v.LatestLogID != 0 {
		if err := enc.WriteToken(jsontext.String("latest_log_id")); err != nil {
			return err
		}
		if err := v.LatestLogID.MarshalJSONTo(enc); err != nil {
			return err
		}
	}
	if v.HistoryLogID.Set {
		if err := enc.WriteToken(jsontext.String("history_log_id")); err != nil {
			return err
		}
		if err := v.HistoryLogID.MarshalJSONTo(enc); err != nil {
			return err
		}
	}
	if v.MembersRaw != nil {
		if err := writeRawArray(enc, "members", v.MembersRaw); err != nil {
			return err
		}
	} else if v.Members != nil {
		if err := enc.WriteToken(jsontext.String("members")); err != nil {
			return err
		}
		if err := enc.WriteToken(jsontext.BeginArray); err != nil {
			return err
		}
		for i := range v.Members {
			if err := v.Members[i].MarshalJSONTo(enc); err != nil {
				return err
			}
		}
		if err := enc.WriteToken(jsontext.EndArray); err != nil {
			return err
		}
	}
	if v.MemberCount != 0 {
		if err := enc.WriteToken(jsontext.String("member_count")); err != nil {
			return err
		}
		if err := enc.WriteToken(jsontext.Int(int64(v.MemberCount))); err != nil {
			return err
		}
	}
	for _, m := range unknown {
		if err := enc.WriteToken(jsontext.String(m.Name)); err != nil {
			return err
		}
		if err := enc.WriteValue(m.Value); err != nil {
			return err
		}
	}
	return enc.WriteToken(jsontext.EndObject)
}

// isRoomField reports whether a member's name, quoted as it arrived, is
// one of a Room's fields; a name with escapes counts as another member's.
func isRoomField(quoted jsontext.Value) bool {
	switch string(quoted) {
	case `"room_id"`, `"log_id"`, `"prev_log_id"`, `"parent_room_id"`, `"private"`, `"title"`, `"description"`, `"ext"`:
		return true
	}
	return false
}

// RoomRef names a room, as in room_update's left.
type RoomRef struct {
	RoomID string `json:"room_id"`
}

// Member is one user's membership in a membership record.
type Member struct {
	User   User `json:"user"`
	Joined bool `json:"joined"`
}

// Membership is a membership record (§4.2.2).
type Membership struct {
	LogID   LogID    `json:"log_id"`
	RoomID  string   `json:"room_id"`
	Members []Member `json:"members"`
}

// RoomUpdate is a room_update notification (§4.2.3).
type RoomUpdate struct {
	Joined      []RoomView   `json:"joined,omitempty"`
	Left        []RoomRef    `json:"left,omitempty"`
	Memberships []Membership `json:"memberships,omitempty"`
	Updated     []RoomView   `json:"updated,omitempty"`
	// Users are complete current objects (§3.3.1).
	Users []CurrentUser `json:"users,omitempty"`
}

// Method makes a RoomUpdate a Notification.
func (RoomUpdate) Method() string { return "room_update" }

// RoomFilter is a room_list filter (§4.2.1): which rooms it lists.
type RoomFilter string

// The room_list filters.
const (
	// RoomsAll lists both joined and not_joined, the default.
	RoomsAll RoomFilter = "all"
	// RoomsJoined lists only joined: the rooms the user joined.
	RoomsJoined RoomFilter = "joined"
	// RoomsNotJoined lists only not_joined: the visible rooms the user did
	// not join.
	RoomsNotJoined RoomFilter = "not_joined"
)

// RoomListParams are the params of room_list (§4.2.1). Filter is RoomsAll
// when the client sent none; an empty ID was not sent. They encode as a
// client sends them, an empty Filter left out, which is RoomsAll.
type RoomListParams struct {
	Filter       RoomFilter `json:"filter,omitempty"`
	ParentRoomID string     `json:"parent_room_id,omitempty"`
	RoomID       string     `json:"room_id,omitempty"`
	Members      bool       `json:"members,omitzero"`
	UserID       string     `json:"user_id,omitempty"`
	// LatestLogID, if set, lists only the rooms that changed after it, 0
	// too.
	LatestLogID Bound `json:"latest_log_id,omitzero"`
}

// roomListParamsJSON is RoomListParams as encoding/json encodes them,
// without their MarshalJSONTo.
type roomListParamsJSON RoomListParams

// MarshalJSONTo writes the params as a client sends them, latest_log_id a
// decimal string, "0" too.
func (p *RoomListParams) MarshalJSONTo(enc *jsontext.Encoder) error {
	return json.MarshalEncode(enc, &struct {
		*roomListParamsJSON
		LatestLogID *string `json:"latest_log_id,omitzero"`
	}{(*roomListParamsJSON)(p), p.LatestLogID.param()})
}

// RoomListResult is the result of room_list. A server.Server sends the
// arrays the filter asks for, empty or not, and omits the others; Left
// only with a latest_log_id the backend applied.
type RoomListResult struct {
	Joined    []RoomView `json:"joined,omitzero"`
	NotJoined []RoomView `json:"not_joined,omitzero"`
	Left      []RoomRef  `json:"left,omitzero"`
	// Since reports that the result lists only what changed after the
	// params' latest_log_id, which the backend applied: it then has left,
	// empty too (§4.2.1). A result decoded has none; its Left is not nil
	// when it has left.
	Since bool `json:"-"`
	// Users are the members' complete current objects (§3.3.1), each with
	// the fields it carries empty, such as a status of "" (§4.5.2), in its
	// Cleared; an empty slice sends [].
	Users []CurrentUser `json:"users,omitzero"`
	// UsersRaw, if not nil, are Users encoded, each as Marshal encodes a
	// CurrentUser, which are sent in their place, empty too, each as it
	// is, once checked: for a server that keeps its users' objects
	// encoded. A result decoded has none.
	UsersRaw []jsontext.Value `json:"-"`
}

// roomListResultJSON is a RoomListResult as encoding/json encodes one,
// without its MarshalJSONTo.
type roomListResultJSON RoomListResult

// MarshalJSONTo writes the result, with UsersRaw in place of Users when
// it has them. A struct that embeds a RoomListResult takes this method for
// its own, as for RoomView.
func (r *RoomListResult) MarshalJSONTo(enc *jsontext.Encoder) error {
	if r.UsersRaw == nil {
		return json.MarshalEncode(enc, (*roomListResultJSON)(r))
	}
	return json.MarshalEncode(enc, &struct {
		Joined    []RoomView       `json:"joined,omitzero"`
		NotJoined []RoomView       `json:"not_joined,omitzero"`
		Left      []RoomRef        `json:"left,omitzero"`
		Users     []jsontext.Value `json:"users"`
	}{r.Joined, r.NotJoined, r.Left, r.UsersRaw})
}

// writeRawArray writes a member whose value is an array of values raw.
func writeRawArray(enc *jsontext.Encoder, name string, values []jsontext.Value) error {
	if err := enc.WriteToken(jsontext.String(name)); err != nil {
		return err
	}
	if err := enc.WriteToken(jsontext.BeginArray); err != nil {
		return err
	}
	for _, value := range values {
		if err := enc.WriteValue(value); err != nil {
			return err
		}
	}
	return enc.WriteToken(jsontext.EndArray)
}

// RoomSetParams are the params of room_set (§4.2.4): a new room without
// RoomID, else an edit that merges into that room's client fields, where an
// omitted field keeps its value and "" clears it, but for Private, which is
// fixed at creation, and Ext, which merges one level into its keys.
type RoomSetParams struct {
	RoomID       string
	ParentRoomID string
	// Title and Description are not Set when the request leaves them out.
	Title       Change
	Description Change
	// Private is PrivacyDefault when the request leaves it out.
	Private Privacy
	// Ext is nil when the request leaves it out.
	Ext Ext
}

// Privacy is room_set's private (§4.2.4). The zero PrivacyDefault is a
// request without it: a new room is public, and a new thread takes its
// parent's.
type Privacy int8

// The privacies a room is made with.
const (
	PrivacyDefault Privacy = iota
	// Public is private: false.
	Public
	// Private is private: true, a room only its members see.
	Private
)

// RoomSetResult is the result of room_set: the room made or edited.
type RoomSetResult struct {
	RoomID string `json:"room_id"`
}

// RoomJoinParams are the params of room_join (§4.2.2): the room, a valid
// ID, and the user to add, or "" for the sender. They encode as a client
// sends them.
type RoomJoinParams struct {
	RoomID string `json:"room_id"`
	UserID string `json:"user_id,omitempty"`
}

// RoomLeaveParams are the params of room_leave (§4.2.2): the room, a valid
// ID, and the user to remove, or "" for the sender. They encode as a client
// sends them.
type RoomLeaveParams struct {
	RoomID string `json:"room_id"`
	UserID string `json:"user_id,omitempty"`
}
