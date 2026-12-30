package apron

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"reflect"

	"github.com/apron-chat/apron-server-go/apron/internal/core"
)

// Ext is an ext object (§4.13), keyed by extension name, each value kept
// as the JSON it arrived as, so that a merge or a store keeps it byte for
// byte. Every ext in this package is one: the params' and the frames'.
type Ext map[string]jsontext.Value

// With returns a copy of e with key set to v encoded as JSON; e is not
// modified, and may be nil, as in Ext{}.With("irc", ...) built in one
// expression. A jsontext.Value is kept as it is, compacted. It panics if v
// cannot be encoded, as a value the program builds itself, such as a map
// of strings, always can.
func (e Ext) With(key string, v any) Ext {
	raw, err := marshal(v)
	if err != nil {
		panic(fmt.Sprintf("apron: ext %q: %v", key, err))
	}
	ext := make(Ext, len(e)+1)
	maps.Copy(ext, e)
	ext[key] = raw
	return ext
}

// Get decodes the value under key into v, a non-nil pointer, as
// json.Unmarshal does, and reports whether there is one that decodes: it is
// the counterpart of With. v is zeroed first, so that it holds the decoded
// value alone, and is zero when Get reports false, for a key e lacks, or a
// value that is not v's type, such as a string for a struct. A null is a
// value: Get reports true, and v is what json.Unmarshal makes of it, zero
// for most types. It panics if v is not a non-nil pointer, as a program
// always passes one.
func (e Ext) Get(key string, v any) bool {
	target := reflect.ValueOf(v)
	if target.Kind() != reflect.Pointer || target.IsNil() {
		panic(fmt.Sprintf("apron: ext %q: Get of %T, not a non-nil pointer", key, v))
	}
	target.Elem().SetZero()
	raw, ok := e[key]
	if !ok {
		return false
	}
	if json.Unmarshal(raw, v) != nil {
		target.Elem().SetZero()
		return false
	}
	return true
}

// clone returns a copy of e that shares nothing with it, or nil.
func (e Ext) clone() Ext { return core.CloneExt(e) }

// MergeExt merges a write's ext into a kept one, one level deep (§4.13):
// each key the write carries replaces the kept value, a key whose value is
// empty ("", [], {}) is removed, and keys the write leaves out stay. null
// is an ordinary value. The result is a new object, or nil when no key is
// left; kept is not modified.
func MergeExt(kept, write Ext) Ext {
	merged := make(Ext, len(kept)+len(write))
	maps.Copy(merged, kept)
	for key, value := range write {
		if emptyJSON(value) {
			delete(merged, key)
		} else {
			merged[key] = value
		}
	}
	if len(merged) == 0 {
		return nil
	}
	return merged
}

// emptyJSON reports whether a compact JSON value is an empty value, which
// clears what it is merged into (§3.3.1).
func emptyJSON(value jsontext.Value) bool {
	switch string(value) {
	case `""`, `[]`, `{}`:
		return true
	}
	return false
}
