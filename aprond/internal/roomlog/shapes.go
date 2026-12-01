package roomlog

import (
	"encoding/json/jsontext"
	"encoding/json/v2"

	"github.com/apron-chat/apron-server-go/apron"
)

// The shapes of the records. Each declares its members in the order of
// their names, as the server's maps encoded them (keys sorted), and leaves
// out what the maps left out, so that a record encodes byte for byte as it
// did; the store holds those bytes. Unknown keeps members a shape has no
// field for, such as those of a stored value written by another version,
// which then encode after the others. A message's Body sorts its members
// itself, since a client's body may have any.

// Author is a recorded user object (§3.3.1), carried in logged records: a
// message's or reaction's from, a membership's user, a read cursor's from.
// Avatars travel only in current objects (§3.3, §4.8.6), and so does ext,
// but a remote user's remote, which ext:remote sets on every user object
// of a remote user, recorded ones too.
type Author struct {
	Ext     apron.Ext      `json:"ext,omitzero"`
	Name    string         `json:"name,omitzero"`
	UserID  string         `json:"user_id"`
	Unknown jsontext.Value `json:",embed"`
}

// User is the author as package apron's recorded user object, such as an
// activity notification's from (§4.6), with the members it has no field
// for.
func (a Author) User() apron.User {
	return apron.User{UserID: a.UserID, Name: a.Name, Ext: a.Ext, Unknown: a.Unknown}
}

// Membership is a membership record (§4.2.2).
type Membership struct {
	LogID   string   `json:"log_id"`
	Members []Member `json:"members"`
	RoomID  string   `json:"room_id"`
}

// Member is one user's join or leave in a membership record.
type Member struct {
	Joined bool   `json:"joined"`
	User   Author `json:"user"`
}

// NewMembership is the record of user joining or leaving room.
// NewMembers is the membership record of every current member of room,
// each joined (§4.3.3), which goes before a part of its log that holds
// memberships is discarded.
func NewMembers(id int64, room string, users []Author) *Record {
	members := make([]Member, len(users))
	for i, user := range users {
		members[i] = Member{User: user, Joined: true}
	}
	return New(id, KindMembership, Membership{LogID: FormatID(id), RoomID: room, Members: members})
}

func NewMembership(id int64, room string, user Author, joined bool) *Record {
	return New(id, KindMembership, Membership{
		LogID: FormatID(id), RoomID: room, Members: []Member{{User: user, Joined: joined}},
	})
}

// Reactions is a reactions record (§4.7); reaction sets carry no
// prev_log_id (§4.3.1).
type Reactions struct {
	LogID     string     `json:"log_id"`
	MessageID string     `json:"message_id"`
	Reactions []Reaction `json:"reactions"`
	RoomID    string     `json:"room_id"`
}

// Reaction is one user's set of emoji, empty when they took theirs away.
type Reaction struct {
	Emojis []string `json:"emojis"`
	From   Author   `json:"from"`
}

// NewReactions is the record of reactions to a message in room.
func NewReactions(id int64, message, room string, reactions []Reaction) *Record {
	return New(id, KindReactions, Reactions{LogID: FormatID(id), MessageID: message, Reactions: reactions, RoomID: room})
}

// RoomRecord is a room record (§4.2.4): the server's fields, and the client
// fields, title, description, and ext, which are left out when empty.
type RoomRecord struct {
	Description  string         `json:"description,omitzero"`
	Ext          apron.Ext      `json:"ext,omitempty"`
	LogID        string         `json:"log_id"`
	ParentRoomID string         `json:"parent_room_id,omitzero"`
	PrevLogID    string         `json:"prev_log_id,omitzero"`
	Private      bool           `json:"private,omitzero"`
	RoomID       string         `json:"room_id"`
	Title        string         `json:"title,omitzero"`
	Unknown      jsontext.Value `json:",embed"`
}

// Message is a message snapshot (§3.5), as the server logs it and sends it
// in `message` notifications and history. Its client fields, body,
// reply_to, and ext, are what the sender saved; the others are the
// server's.
type Message struct {
	Body       *Body          `json:"body,omitzero"`
	Deleted    bool           `json:"deleted,omitzero"`
	Ext        apron.Ext      `json:"ext,omitempty"`
	From       Author         `json:"from"`
	LogID      string         `json:"log_id"`
	MessageID  string         `json:"message_id"`
	PrevLogID  string         `json:"prev_log_id,omitzero"`
	PrevRoomID string         `json:"prev_room_id,omitzero"`
	ReplyTo    *Ref           `json:"reply_to,omitzero"`
	RoomID     string         `json:"room_id"`
	Unknown    jsontext.Value `json:",embed"`
}

// Ref names a message, as a snapshot's reply_to.
type Ref struct {
	MessageID string `json:"message_id"`
}

// NewMessage is the record of a message snapshot, logged at the log_id id.
func NewMessage(id int64, snapshot *Message) *Record {
	record := New(id, KindMessage, snapshot)
	record.Message = snapshot.MessageID
	return record
}

// DecodeMessage decodes a message snapshot, as its record holds it, or
// returns nil when raw is not one.
func DecodeMessage(raw jsontext.Value) *Message {
	var m Message
	if json.Unmarshal(raw, &m) != nil || m.MessageID == "" {
		return nil
	}
	return &m
}

// ReplyID is the message_id the snapshot replies to, "" for none.
func (m *Message) ReplyID() string {
	if m.ReplyTo == nil {
		return ""
	}
	return m.ReplyTo.MessageID
}

// Mentions are the user_ids the snapshot's body mentions (§3.5.5).
func (m *Message) Mentions() []string {
	if m.Body == nil {
		return nil
	}
	return m.Body.Mentions
}

// Body is a message body (§3.5) as a snapshot holds it: a apron.Body, which
// keeps a member the sender left out out, one it sent empty empty, and
// those it has no field for (Unknown), with its embeds as they were sent.
// It encodes canonically: its members sorted by name, an embed's and an
// unknown member's too at any depth, as the maps the server kept bodies in
// did, but with every number as it was sent, never read as a float64.
type Body struct{ apron.Body }

// canonical are the options a body is canonicalized with: RFC 8785, but
// for numbers, which keep their digits.
var canonical = []jsontext.Options{jsontext.CanonicalizeRawInts(false), jsontext.CanonicalizeRawFloats(false)}

// MarshalJSONTo writes the body's members, sorted by name at every depth.
func (b *Body) MarshalJSONTo(enc *jsontext.Encoder) error {
	raw, err := json.Marshal(&b.Body)
	if err != nil {
		return err
	}
	value := jsontext.Value(raw)
	if err := value.Canonicalize(canonical...); err != nil {
		return err
	}
	return enc.WriteValue(value)
}
