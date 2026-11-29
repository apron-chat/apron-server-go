package embeds

import (
	"encoding/json/jsontext"
	"encoding/json/v2"

	"github.com/apron-chat/apron-server-go/apron"
)

// Object is an embed object (§4.8) as the server edits one: its members
// as they arrived, raw, so that what the server does not read, numbers
// too, is kept exactly as sent rather than decoded and written again. It
// encodes with its members sorted by name (apron.Marshal), as the maps the
// server kept embeds in did.
type Object map[string]jsontext.Value

// DecodeObject reads an embed object, nil for a value that is no object.
func DecodeObject(raw jsontext.Value) Object {
	var o Object
	if json.Unmarshal(raw, &o) != nil {
		return nil
	}
	return o
}

// Str is the member name when it is a string, and reports whether it is.
func (o Object) Str(name string) (string, bool) {
	raw, ok := o[name]
	if !ok || raw.Kind() != '"' {
		return "", false
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

// Text is the member name when it is a string, "" when it is not.
func (o Object) Text(name string) string {
	value, _ := o.Str(name)
	return value
}

// Object is the member name when it is an object, nil when it is not.
func (o Object) Object(name string) Object {
	if raw, ok := o[name]; ok && raw.Kind() == '{' {
		return DecodeObject(raw)
	}
	return nil
}

// Set sets the member name to value, encoded (apron.Marshal); a value that
// does not encode leaves the member as it was.
func (o Object) Set(name string, value any) {
	if raw, err := apron.Marshal(value); err == nil {
		o[name] = raw
	}
}

// Encode is the object encoded, as a body holds it.
func (o Object) Encode() jsontext.Value {
	raw, _ := apron.Marshal(o)
	return raw
}
