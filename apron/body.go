package apron

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"sync"

	"github.com/apron-chat/apron-server-go/apron/internal/core"
)

// Body is a message's content (§3.5).
//
// A Body encodes as it was decoded: a field the JSON left out stays out,
// and one it carried empty, such as "mentions": [], is sent empty again,
// so that a backend that keeps a Body it decoded sends what the client
// sent. A field that is not empty is always sent, so a decoded Body that a
// backend changes, such as by adding mentions, sends the change. A Body
// built in Go sends text, "" too, and the other fields only when they are
// not empty. A null is read as the field's empty value.
type Body struct {
	// Text defaults to "" (§3.5.1).
	Text string `json:"text"`
	// Format is Plain, Markdown, or "", which is Plain.
	Format Format `json:"format"`
	// Mentions are the user_ids the message mentions (§3.5.5).
	Mentions []string `json:"mentions"`
	// Embeds are the message's embeds (§4.8), as their objects.
	Embeds []jsontext.Value `json:"embeds"`
	// Unknown holds the members this package has no field for, as they
	// arrived, such as a newer protocol's, and is sent after the others:
	// a backend that keeps a Body keeps them.
	Unknown jsontext.Value `json:",embed"`

	// sent records the fields a decoded Body carried, and that it was
	// decoded; it is zero for a Body built in Go.
	sent bodyFields
}

// bodyFields is a set of a Body's fields.
type bodyFields uint8

const (
	bodyText bodyFields = 1 << iota
	bodyFormat
	bodyMentions
	bodyEmbeds
	// bodyDecoded marks a Body that was decoded, whose text is sent only
	// when it carried one, or has one now.
	bodyDecoded
)

// HasContent reports whether a body has text or embeds: a new message
// whose body has neither is invalid_params (§3.5.1). It is not whether the
// message has a body at all, which IsZero reports.
func (b *Body) HasContent() bool { return b != nil && (b.Text != "" || len(b.Embeds) > 0) }

// IsZero reports whether b is the zero Body, or nil: no body at all. A
// message without one, such as a tombstone (§4.4), has the zero Body, and
// is sent without one. A body decoded, even {}, is not zero.
func (b *Body) IsZero() bool {
	return b == nil || b.Text == "" && b.Format == "" && b.Mentions == nil && b.Embeds == nil && b.Unknown == nil && b.sent == 0
}

// The names of a Body's members, as Has, Omit, and Include take them.
const (
	BodyText     = "text"
	BodyFormat   = "format"
	BodyMentions = "mentions"
	BodyEmbeds   = "embeds"
)

// bodyField is the field of a member's name, 0 for a name Body has no
// field for.
func bodyField(name string) bodyFields {
	switch name {
	case BodyText:
		return bodyText
	case BodyFormat:
		return bodyFormat
	case BodyMentions:
		return bodyMentions
	case BodyEmbeds:
		return bodyEmbeds
	}
	return 0
}

// Has reports whether b encodes the member name (BodyText, BodyFormat,
// BodyMentions, or BodyEmbeds): one it was decoded with, one not empty,
// or text, which a Body built in Go always sends.
func (b *Body) Has(name string) bool {
	switch bodyField(name) {
	case bodyText:
		return b.Text != "" || b.sent&bodyText != 0 || b.sent&bodyDecoded == 0
	case bodyFormat:
		return b.Format != "" || b.sent&bodyFormat != 0
	case bodyMentions:
		return len(b.Mentions) > 0 || b.sent&bodyMentions != 0
	case bodyEmbeds:
		return len(b.Embeds) > 0 || b.sent&bodyEmbeds != 0
	}
	return false
}

// Omit leaves the members names out of b, as a body decoded without them:
// each field is set to its zero, and is not sent.
func (b *Body) Omit(names ...string) {
	b.sent |= bodyDecoded
	for _, name := range names {
		switch f := bodyField(name); f {
		case bodyText:
			b.Text = ""
		case bodyFormat:
			b.Format = ""
		case bodyMentions:
			b.Mentions = nil
		case bodyEmbeds:
			b.Embeds = nil
		default:
			continue
		}
		b.sent &^= bodyField(name)
	}
}

// Include sends the members names of b, empty too, as a body decoded with
// them.
func (b *Body) Include(names ...string) {
	for _, name := range names {
		b.sent |= bodyField(name)
	}
}

// Format is a body's format (§3.5.2): Plain, Markdown, or "", which is
// Plain.
type Format string

// Formats of a Body.
const (
	Plain    Format = "plain"
	Markdown Format = "markdown"
)

// IsMarkdown reports whether text in the format is Markdown.
func (f Format) IsMarkdown() bool { return f == Markdown }

// bodyJSON is a Body as JSON: a field that is nil is left out.
type bodyJSON struct {
	Text     *string           `json:"text,omitzero"`
	Format   *Format           `json:"format,omitzero"`
	Mentions *[]string         `json:"mentions,omitzero"`
	Embeds   *[]jsontext.Value `json:"embeds,omitzero"`
	Unknown  jsontext.Value    `json:",embed"`
}

// MarshalJSONTo writes the body: each field that is not empty, or that
// the decoded body carried, and text for a body built in Go, then the
// members it has no field for.
func (b *Body) MarshalJSONTo(enc *jsontext.Encoder) error {
	// From a pool, as every message has a body: encoding/json/v2 keeps what
	// it is given (an any), so one made here would be allocated each time.
	out := bodyJSONs.Get().(*bodyJSON)
	defer func() {
		*out = bodyJSON{}
		bodyJSONs.Put(out)
	}()
	out.Unknown = b.Unknown
	if b.Has(BodyText) {
		out.Text = &b.Text
	}
	if b.Has(BodyFormat) {
		out.Format = &b.Format
	}
	if b.Has(BodyMentions) {
		out.Mentions = &b.Mentions
	}
	if b.Has(BodyEmbeds) {
		out.Embeds = &b.Embeds
	}
	return json.MarshalEncode(enc, out)
}

var bodyJSONs = sync.Pool{New: func() any { return new(bodyJSON) }}

// UnmarshalJSONFrom reads a body, and notes which of its fields it
// carried, so that it encodes as it arrived. A member it knows is carried
// even when null, which is read as its field's empty value.
func (b *Body) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if dec.PeekKind() == 'n' {
		// A body of null is none, as one left out is.
		_, err := dec.ReadToken()
		*b = Body{}
		return err
	}
	in := bodyMembersPool.Get().(*bodyMembers)
	defer in.release()
	if err := json.UnmarshalDecode(dec, in); err != nil {
		return err
	}
	return in.body(false, b)
}

// bodyMembers are a body's members as they arrived: those this package
// knows raw, each present when not nil, null too, and the others.
type bodyMembers struct {
	Text     jsontext.Value `json:"text,omitzero"`
	Format   jsontext.Value `json:"format,omitzero"`
	Mentions jsontext.Value `json:"mentions,omitzero"`
	Embeds   jsontext.Value `json:"embeds,omitzero"`
	Unknown  jsontext.Value `json:",embed"`
}

// bodyMembersPool keeps bodyMembers for reuse: encoding/json/v2 keeps what
// it decodes into (an any), so one made for each body would be allocated.
var bodyMembersPool = sync.Pool{New: func() any { return new(bodyMembers) }}

// release puts in back in its pool, sharing nothing with what it decoded.
func (in *bodyMembers) release() {
	*in = bodyMembers{}
	bodyMembersPool.Put(in)
}

// body sets *b to the Body of the members, each it knows decoded into its
// field and noted as carried. strict checks them as a client's request is
// checked (ParseBody), and returns an *Error.
func (in *bodyMembers) body(strict bool, b *Body) error {
	*b = Body{Unknown: in.Unknown, sent: bodyDecoded}
	for _, m := range [...]struct {
		raw  jsontext.Value
		into any
		bit  bodyFields
		want string
	}{
		{in.Text, &b.Text, bodyText, "body.text must be a string"},
		{in.Format, &b.Format, bodyFormat, "body.format must be plain or markdown"},
		{in.Mentions, &b.Mentions, bodyMentions, "body.mentions must be an array of user_id strings"},
		{in.Embeds, &b.Embeds, bodyEmbeds, "body.embeds must be an array"},
	} {
		if m.raw == nil {
			continue
		}
		b.sent |= m.bit
		if err := json.Unmarshal(m.raw, m.into); err != nil || strict && core.IsNull(m.raw) {
			if strict {
				return InvalidParams(m.want)
			}
			return err
		}
	}
	if !strict {
		return nil
	}
	if in.Format != nil && b.Format != Plain && b.Format != Markdown {
		return InvalidParams("body.format must be plain or markdown")
	}
	if slices.ContainsFunc(b.Mentions, func(id string) bool { return !ValidID(id) }) {
		return InvalidParams("body.mentions must be an array of user_id strings")
	}
	for i, embed := range b.Embeds {
		var object struct {
			Kind jsontext.Value `json:"kind"`
		}
		var kind string
		if embed.Kind() != '{' || json.Unmarshal(embed, &object) != nil {
			return InvalidParams(fmt.Sprintf("body.embeds[%d] must be an object", i))
		}
		if object.Kind.Kind() != '"' || json.Unmarshal(object.Kind, &kind) != nil || kind == "" {
			return InvalidParams(fmt.Sprintf("body.embeds[%d].kind must be a non-empty string", i))
		}
	}
	return nil
}

// ParseBody reads a message body (§3.5) as the message requests' parsers
// read one, such as parseMessage: text a string, format plain or
// markdown, mentions user_ids, and embeds objects with a kind, with the
// members this package does not know kept in Unknown. A backend checks
// with it a body that came from elsewhere, such as one its filter
// rewrote, as apron/server checks a client's. Its error is always an *Error,
// error/invalid_params.
func ParseBody(raw jsontext.Value) (Body, error) {
	in := bodyMembersPool.Get().(*bodyMembers)
	defer in.release()
	if raw.Kind() != '{' || json.Unmarshal(raw, in) != nil {
		return Body{}, InvalidParams("body must be an object")
	}
	var b Body
	if err := in.body(true, &b); err != nil {
		return Body{}, err
	}
	return b, nil
}
