package apron

import (
	"encoding/json/jsontext"
	"strconv"
)

// Change is a field a request may change (§3.3.2, §4.2.4), such as me's
// name or room_set's title: Set reports whether the request has it, and
// Value is then its new value, "" to clear it. The zero Change leaves the
// field as it is.
type Change struct {
	Value string
	Set   bool
}

// To is the Change that sets a field to value, "" clearing it.
func To(value string) Change { return Change{Value: value, Set: true} }

// Or returns the new value, or old when the request leaves the field out.
func (c Change) Or(old string) string {
	if c.Set {
		return c.Value
	}
	return old
}

// Apply sets *field to the new value, when the request has one, and
// reports whether it did.
func (c Change) Apply(field *string) bool {
	if c.Set {
		*field = c.Value
	}
	return c.Set
}

// Bound is a log_id that a frame may leave out (§2.1): a history bound,
// room_list's latest_log_id, or a room's history_log_id. Set reports
// whether the frame has it, and ID is then it, 0 too. The zero Bound is
// left out; one set encodes as its LogID does, 0 as null, and null decodes
// as a Bound set to 0: a room's history_log_id of null, no history
// (§4.3.3).
type Bound struct {
	ID  LogID
	Set bool
}

// At is the Bound of id.
func At(id LogID) Bound { return Bound{ID: id, Set: true} }

// Or returns the bound's ID, or def when it is left out.
func (b Bound) Or(def LogID) LogID {
	if b.Set {
		return b.ID
	}
	return def
}

// IsZero reports whether b is left out. Its pointer receiver spares
// encoding a copy of b to call it.
func (b *Bound) IsZero() bool { return b == nil || !b.Set }

// MarshalJSONTo writes the bound as its LogID, 0 as null.
func (b *Bound) MarshalJSONTo(enc *jsontext.Encoder) error { return b.ID.MarshalJSONTo(enc) }

// UnmarshalJSONFrom reads a bound, null as one set to 0.
func (b *Bound) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if err := b.ID.UnmarshalJSONFrom(dec); err != nil {
		return err
	}
	b.Set = true
	return nil
}

// param is the bound as a request param, a decimal string, "0" too, or nil
// when it is left out.
func (b Bound) param() *string {
	if !b.Set {
		return nil
	}
	s := strconv.FormatInt(int64(b.ID), 10)
	return &s
}

// IsZero reports whether c leaves its field as it is. Its pointer
// receiver spares encoding a copy of c to call it.
func (c *Change) IsZero() bool { return c == nil || !c.Set }

// MarshalJSONTo writes the change's value, a string.
func (c *Change) MarshalJSONTo(enc *jsontext.Encoder) error {
	return enc.WriteToken(jsontext.String(c.Value))
}

// UnmarshalJSONFrom reads a change, a string.
func (c *Change) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	tok, err := dec.ReadToken()
	if err != nil {
		return err
	}
	if tok.Kind() != '"' {
		return InvalidParams("A changed field is a string")
	}
	*c = To(tok.String())
	return nil
}
