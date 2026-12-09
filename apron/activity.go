package apron

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"time"
)

// ReactionsParams are the params of reactions (§4.7): the sender's whole set
// of emoji on a message, which replaces the last; empty clears it.
type ReactionsParams struct {
	MessageID LogID
	// Emojis are non-empty strings, in the order sent; duplicates are the
	// backend's to collapse, as it compares emoji (§4.7).
	Emojis []string
	// Ext is the request's ext (§4.13), which a reactions record keeps
	// none of: an extension reads it, such as one that tells whom a
	// request acts as.
	Ext Ext
}

// MarshalJSONTo writes the params as a client sends them: emojis [] when
// there are none, and ext only when it has members.
func (p *ReactionsParams) MarshalJSONTo(enc *jsontext.Encoder) error {
	emojis := p.Emojis
	if emojis == nil {
		emojis = []string{}
	}
	return json.MarshalEncode(enc, &struct {
		MessageID LogID    `json:"message_id"`
		Emojis    []string `json:"emojis"`
		Ext       Ext      `json:"ext,omitempty"`
	}{p.MessageID, emojis, p.Ext})
}

// Reactions is a reactions record (§4.7): a reactions notification, and a
// history result's reactions (§4.3). Each element replaces its user's set
// of emoji on the message.
type Reactions struct {
	LogID     LogID      `json:"log_id"`
	MessageID LogID      `json:"message_id"`
	RoomID    string     `json:"room_id"`
	Reactions []Reaction `json:"reactions"`
}

// Method makes a reactions record a Notification.
func (Reactions) Method() string { return "reactions" }

// Reaction is one user's set of emoji in a reactions record: From is a
// recorded user object (§3.3.1), and Emojis are empty when the user took
// theirs away.
type Reaction struct {
	From   User     `json:"from"`
	Emojis []string `json:"emojis"`
}

// ActivityParams are an activity notification's (§4.6): typing, and how far
// the user has read. A Typing not Set, and a zero ReadMessageID, were left
// out.
type ActivityParams struct {
	// RoomID is the room, or "" for the default room.
	RoomID string
	// Typing is how long to show the user as typing, 0 to stop.
	Typing Typing
	// ReadMessageID is the message the user has read up to, 0 when the
	// notification has none, as no message's message_id is 0.
	ReadMessageID LogID
}

// MarshalJSONTo writes the params as a client sends them, leaving out
// what they leave out.
func (p *ActivityParams) MarshalJSONTo(enc *jsontext.Encoder) error {
	return json.MarshalEncode(enc, &struct {
		RoomID        string `json:"room_id,omitempty"`
		Typing        Typing `json:"typing,omitzero"`
		ReadMessageID LogID  `json:"read_message_id,omitzero"`
	}{p.RoomID, p.Typing, p.ReadMessageID})
}

// Activity is an activity notification a server sends (§4.6): a change
// to the transient state of From in a room, such as relayed to the room's
// members, or to the user's own connections. A field left out (a nil
// Typing not Set, a zero ReadMessageID) does not change its state. Its members
// encode in the order of their names.
type Activity struct {
	// From is a recorded user object (§3.3.1).
	From User `json:"from"`
	// ReadMessageID is the message From has read up to, in the room.
	ReadMessageID LogID  `json:"read_message_id,omitzero"`
	RoomID        string `json:"room_id"`
	// Typing is how long to show From as typing, 0 to stop.
	Typing Typing `json:"typing,omitzero"`
	// Unknown holds the members this package has no field for, as they
	// arrived, and is sent after the others.
	Unknown jsontext.Value `json:",embed"`
}

// Method makes an Activity a Notification.
func (Activity) Method() string { return "activity" }

// Typing is an activity's typing (§4.6): Set reports whether the activity
// has it; Seconds is then how long to show the user typing, 0 to stop.
type Typing struct {
	Seconds int
	Set     bool
}

// TypingFor is the typing that shows the user typing for d, rounded up to
// whole seconds; a d of 0 or less stops it.
func TypingFor(d time.Duration) Typing {
	return Typing{Seconds: max(0, int((d+time.Second-1)/time.Second)), Set: true}
}

// Duration is how long to show the user typing, 0 to stop.
func (t Typing) Duration() time.Duration { return time.Duration(t.Seconds) * time.Second }

// IsZero reports whether t is left out.
func (t *Typing) IsZero() bool { return t == nil || !t.Set }

// MarshalJSONTo writes the typing's seconds.
func (t *Typing) MarshalJSONTo(enc *jsontext.Encoder) error {
	return enc.WriteToken(jsontext.Int(int64(t.Seconds)))
}

// UnmarshalJSONFrom reads a typing, a whole number of seconds.
func (t *Typing) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	var seconds int
	if err := json.UnmarshalDecode(dec, &seconds); err != nil {
		return err
	}
	*t = Typing{Seconds: seconds, Set: true}
	return nil
}
