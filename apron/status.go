package apron

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"time"
)

// Status is a user's status (§4.5.1): one of the values below, which
// every server with capability status accepts, or the presences it
// derives, or another a server offers (ServerInfo.Status); "" is none.
type Status string

// The status values every server with capability status accepts (§4.5.1),
// and the presences it derives.
const (
	StatusOnline    Status = "online"
	StatusIdle      Status = "idle"
	StatusOffline   Status = "offline"
	StatusDND       Status = "dnd"
	StatusInvisible Status = "invisible"
)

// IsOnline reports whether a user with the status is connected: online,
// or idle.
func (s Status) IsOnline() bool { return s == StatusOnline || s == StatusIdle }

// StatusParams are the params of a status request (§4.5.3). A field left
// at its zero is left as it is.
type StatusParams struct {
	// RoomID limits Mute to one room and its threads.
	RoomID string
	// Idle reports whether somebody attends the sending connection.
	Idle IdleReport
	// Mute silences the user's notifications, or ends their silence.
	Mute Mute
}

// Attention is what a status request's idle reports (§4.5.3). The zero
// AttentionUnchanged is a request without idle.
type Attention int8

// The attentions a request reports.
const (
	AttentionUnchanged Attention = iota
	// Attended is idle: false, somebody attends the connection again.
	Attended
	// Unattended is idle: a number, the seconds nobody has attended it.
	Unattended
)

// IdleReport is a status request's idle (§4.5.3): Attended, or Unattended
// for Seconds. It is not a status: the presence idle (StatusIdle) is what
// a server derives from it.
type IdleReport struct {
	Attention Attention
	Seconds   int64
}

// IsZero reports whether r is no report, as a status request without
// idle has (AttentionUnchanged).
func (r *IdleReport) IsZero() bool { return r == nil || *r == IdleReport{} }

// Duration is how long nobody has attended the connection, 0 unless it
// is Unattended.
func (r IdleReport) Duration() time.Duration { return time.Duration(r.Seconds) * time.Second }

// MuteState is what a mute does (§4.5.3). The zero MuteUnchanged is a
// request without mute.
type MuteState int8

// The states a mute sets.
const (
	MuteUnchanged MuteState = iota
	// Unmuted is mute: false, which ends a mute.
	Unmuted
	// Muted is mute: true, until unmuted, or for Seconds.
	Muted
)

// Mute is a mute (§4.5.3): Unmuted, or Muted until unmuted or for Seconds,
// as a status request sets it and a status notification says it is.
type Mute struct {
	State   MuteState
	Seconds int64
}

// IsZero reports whether m is no mute, as a status request without mute
// has (MuteUnchanged).
func (m *Mute) IsZero() bool { return m == nil || *m == Mute{} }

// MuteFor is a mute for d, rounded up to whole seconds, at least one; a d
// of 0 or less mutes until unmuted.
func MuteFor(d time.Duration) Mute {
	if d <= 0 {
		return Mute{State: Muted}
	}
	return Mute{State: Muted, Seconds: int64((d + time.Second - 1) / time.Second)}
}

// Duration is how long the mute lasts, 0 for one until unmuted, and for
// one that is not a mute.
func (m Mute) Duration() time.Duration { return time.Duration(m.Seconds) * time.Second }

// MarshalJSONTo writes a mute as the protocol does: false, true, or
// seconds.
func (m *Mute) MarshalJSONTo(enc *jsontext.Encoder) error {
	switch {
	case m.State == Unmuted:
		return enc.WriteToken(jsontext.False)
	case m.State != Muted:
		return errors.New("apron: a mute that is neither Muted nor Unmuted")
	case m.Seconds > 0:
		return enc.WriteToken(jsontext.Int(m.Seconds))
	}
	return enc.WriteToken(jsontext.True)
}

// UnmarshalJSONFrom reads a mute as the protocol writes it: false, true,
// or a positive whole number of seconds.
func (m *Mute) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	raw, err := dec.ReadValue()
	if err != nil {
		return err
	}
	var seconds int64
	switch {
	case string(raw) == "true":
		*m = Mute{State: Muted}
	case string(raw) == "false":
		*m = Mute{State: Unmuted}
	case raw.Kind() == '0' && json.Unmarshal(raw, &seconds) == nil && seconds > 0:
		*m = Mute{State: Muted, Seconds: seconds}
	default:
		return errors.New("apron: mute must be true, false, or a positive whole number of seconds")
	}
	return nil
}

// StatusUpdate is a status notification (§4.5.3): one of the user's
// mutes in effect, sent to the user's own connections, such as after a
// status request, or a sign-in. RoomID is the room the mute is for, or ""
// for the user's mute of everything.
type StatusUpdate struct {
	RoomID string `json:"room_id,omitempty"`
	Mute   Mute   `json:"mute"`
}

// Method makes a StatusUpdate a Notification.
func (StatusUpdate) Method() string { return "status" }
