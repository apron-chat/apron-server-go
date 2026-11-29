package apron

import (
	"encoding/json/jsontext"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// User's fields, as the code that handles each of them knows them: a
// field added to User, removed, or of another type fails to compile here.
// Before changing this to match, handle the field in User.Clone (which
// copies each reference: a slice, a map, a raw value), User.Patch,
// CurrentUser's encoding and decoding (currentUserJSON, currentUserIn,
// and userFields), the client's merge (apron/client), and
// package sharecheck's User print.
var _ = User(struct {
	UserID  string         `json:"user_id"`
	Name    string         `json:"name,omitempty"`
	Avatar  string         `json:"avatar,omitempty"`
	Roles   []string       `json:"roles,omitempty"`
	Status  Status         `json:"status,omitempty"`
	Seen    LogID          `json:"seen,omitzero"`
	Ext     Ext            `json:"ext,omitempty"`
	Unknown jsontext.Value `json:",embed"`
}{})

// CurrentUser's fields, as its encoding knows them.
var _ = CurrentUser(struct {
	User
	Cleared []string
}{})

// Each of User's fields but user_id and Unknown is one a current object
// may clear, and its encoding and decoding have a member of it.
func TestCurrentUserFields(t *testing.T) {
	jsonNames := func(v any) []string {
		var names []string
		typ := reflect.TypeOf(v)
		for i := range typ.NumField() {
			name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
			if typ.Field(i).IsExported() && name != "" && name != "user_id" {
				names = append(names, name)
			}
		}
		return names
	}
	fields := jsonNames(User{})
	if !slices.Equal(fields, userFields) {
		t.Errorf("User's clearable fields are %q, userFields %q", fields, userFields)
	}
	for _, shadow := range []any{currentUserJSON{}, currentUserIn{}} {
		if got := jsonNames(shadow); !slices.Equal(got, fields) {
			t.Errorf("%T has members %q, User %q", shadow, got, fields)
		}
	}
}
