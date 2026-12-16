package apron

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"slices"
	"sync"

	"github.com/apron-chat/apron-server-go/apron/internal/core"
)

// CurrentUser is a current user object (§3.3.1), as a user notification,
// or a me result, carries it: User, and the fields it clears. Each field
// Cleared names is sent as its empty value ("" for a string, [] for roles,
// {} for ext), in place of User's, so that a client that merges the object
// into the one it keeps clears it; a decoded CurrentUser lists in Cleared
// the fields of User it carried empty. A complete object, an auth or me
// result's you, also names in Cleared the fields the server publishes that
// User has empty, as User.CompleteWith makes it (see AuthResult).
//
// A cleared ext key is not a cleared field: it is a key of Ext with an
// empty value (§4.13), as Patch makes it. An empty ext clears nothing.
type CurrentUser struct {
	User
	// Cleared names fields of User, by their JSON names, such as "avatar"
	// and "roles".
	Cleared []string
}

// userFields are the JSON names of User's fields that a current object may
// clear, in User's order.
var userFields = []string{"name", "avatar", "roles", "status", "seen", "ext"}

// currentUserJSON is a CurrentUser as JSON: User's members, each clearable
// one sent when it is not empty, or as its empty value when cleared.
type currentUserJSON struct {
	UserID  string         `json:"user_id"`
	Name    *string        `json:"name,omitzero"`
	Avatar  *string        `json:"avatar,omitzero"`
	Roles   *[]string      `json:"roles,omitzero"`
	Status  *Status        `json:"status,omitzero"`
	Seen    *seenJSON      `json:"seen,omitzero"`
	Ext     *Ext           `json:"ext,omitzero"`
	Unknown jsontext.Value `json:",embed"`
	// seen holds what Seen points to.
	seen seenJSON
}

// MarshalJSONTo writes u as one object: User's fields, each cleared one as
// its empty value.
func (u *CurrentUser) MarshalJSONTo(enc *jsontext.Encoder) error {
	if slices.Contains(u.Cleared, "user_id") {
		return errors.New("apron: a current user object cannot clear user_id")
	}
	// From a pool, as a room's members are hundreds of these, and
	// encoding/json/v2 keeps what it is given (an any).
	out := currentUserJSONs.Get().(*currentUserJSON)
	defer func() {
		*out = currentUserJSON{}
		currentUserJSONs.Put(out)
	}()
	*out = currentUserJSON{UserID: u.UserID, Unknown: u.Unknown}
	out.Name, out.Avatar = u.member(&u.Name, "name"), u.member(&u.Avatar, "avatar")
	switch {
	case slices.Contains(u.Cleared, "status"):
		out.Status = &cleared.status
	case u.Status != "":
		out.Status = &u.Status
	}
	switch {
	case slices.Contains(u.Cleared, "seen"):
		out.seen = seenJSON{}
		out.Seen = &out.seen
	case u.Seen != 0:
		out.seen = seenJSON{u.Seen}
		out.Seen = &out.seen
	}
	switch {
	case slices.Contains(u.Cleared, "roles"):
		out.Roles = &cleared.roles
	case len(u.Roles) > 0:
		out.Roles = &u.Roles
	}
	switch {
	case slices.Contains(u.Cleared, "ext"):
		out.Ext = &cleared.ext
	case len(u.Ext) > 0:
		out.Ext = &u.Ext
	}
	return json.MarshalEncode(enc, out)
}

// cleared are the empty values a cleared field is sent as, shared, as
// encoding only reads them.
var cleared = struct {
	str    string
	status Status
	roles  []string
	ext    Ext
}{roles: []string{}, ext: Ext{}}

var currentUserJSONs = sync.Pool{New: func() any { return new(currentUserJSON) }}

// member is what u sends of its string field value, named name: "" when
// it is cleared, the value when it is not empty, and nothing otherwise.
func (u *CurrentUser) member(value *string, name string) *string {
	switch {
	case slices.Contains(u.Cleared, name):
		return &cleared.str
	case *value != "":
		return value
	}
	return nil
}

// seenJSON is a current user's seen as it is sent: the log_id, or "" for
// one cleared, its 0.
type seenJSON struct{ id LogID }

// MarshalJSONTo writes seen: its log_id, or "" when cleared.
func (s *seenJSON) MarshalJSONTo(enc *jsontext.Encoder) error {
	if s.id == 0 {
		return enc.WriteToken(jsontext.String(""))
	}
	return s.id.MarshalJSONTo(enc)
}

// currentUserIn is a CurrentUser as it decodes: its clearable members raw,
// to tell one carried empty from one left out.
type currentUserIn struct {
	UserID  string         `json:"user_id"`
	Name    jsontext.Value `json:"name"`
	Avatar  jsontext.Value `json:"avatar"`
	Roles   jsontext.Value `json:"roles"`
	Status  jsontext.Value `json:"status"`
	Seen    jsontext.Value `json:"seen"`
	Ext     jsontext.Value `json:"ext"`
	Unknown jsontext.Value `json:",embed"`
}

// UnmarshalJSONFrom reads a current user object, noting in Cleared each of
// User's fields it carries as an empty value.
func (u *CurrentUser) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	var in currentUserIn
	if err := json.UnmarshalDecode(dec, &in); err != nil {
		return err
	}
	*u = CurrentUser{User: User{UserID: in.UserID, Unknown: in.Unknown}}
	for _, f := range [...]struct {
		name string
		raw  jsontext.Value
		into any
	}{
		{"name", in.Name, &u.Name}, {"avatar", in.Avatar, &u.Avatar}, {"roles", in.Roles, &u.Roles},
		{"status", in.Status, &u.Status}, {"seen", in.Seen, &u.Seen}, {"ext", in.Ext, &u.Ext},
	} {
		if f.raw == nil {
			continue
		}
		if f.name == "seen" && string(f.raw) == `""` {
			// A seen cleared is "", not a log_id.
			u.Cleared = append(u.Cleared, f.name)
			continue
		}
		if err := json.Unmarshal(f.raw, f.into, dec.Options()); err != nil {
			return err
		}
		if f.raw.Compact() == nil && emptyJSON(f.raw) {
			u.Cleared = append(u.Cleared, f.name)
		}
	}
	return nil
}

// patchField puts in patch a field of the user's, named name, that changed
// from old to cur: cur, or name in Cleared when cur is empty.
func patchField[T comparable](name string, cur, old T, patch *CurrentUser, to *T, changed *bool) {
	var zero T
	switch {
	case cur == old:
		return
	case cur == zero:
		patch.Cleared = append(patch.Cleared, name)
	default:
		*to = cur
	}
	*changed = true
}

// Patch returns the current object that brings a client that keeps old up
// to date with u (§3.3.1): user_id and the fields that changed, a cleared
// one as its empty value, such as roles taken away as "roles": [], and in
// ext each key that changed, a removed one as its empty value (§4.13).
// Unknown is carried whole when it changed. It reports false when nothing
// did.
//
// When old is another user, or none (a zero User), the patch is all of u:
// a client keeps nothing of the user yet.
func (u User) Patch(old User) (CurrentUser, bool) {
	if old.UserID != u.UserID {
		return CurrentUser{User: u.Clone()}, true
	}
	patch := CurrentUser{UserID: u.UserID}
	changed := false
	patchField("name", u.Name, old.Name, &patch, &patch.Name, &changed)
	patchField("avatar", u.Avatar, old.Avatar, &patch, &patch.Avatar, &changed)
	patchField("status", u.Status, old.Status, &patch, &patch.Status, &changed)
	patchField("seen", u.Seen, old.Seen, &patch, &patch.Seen, &changed)
	switch {
	case slices.Equal(u.Roles, old.Roles):
	case len(u.Roles) == 0:
		patch.Cleared, changed = append(patch.Cleared, "roles"), true
	default:
		patch.Roles, changed = slices.Clone(u.Roles), true
	}
	setExt := func(key string, value jsontext.Value) {
		if patch.Ext == nil {
			patch.Ext = make(Ext)
		}
		patch.Ext[key], changed = core.CloneRaw(value), true
	}
	for key, value := range u.Ext {
		if kept, ok := old.Ext[key]; !ok || !bytes.Equal(kept, value) {
			setExt(key, value)
		}
	}
	for key, kept := range old.Ext {
		if _, ok := u.Ext[key]; !ok {
			setExt(key, emptyOf(kept))
		}
	}
	if !bytes.Equal(u.Unknown, old.Unknown) {
		patch.Unknown, changed = core.CloneRaw(u.Unknown), true
	}
	// Cleared in User's order, whatever the order above.
	slices.SortFunc(patch.Cleared, func(a, b string) int { return fieldIndex(a) - fieldIndex(b) })
	return patch, changed
}

// Complete returns u as a complete current object (§3.3.1) for a client
// that keeps old, as a me result carries it (§3.3.2): all of u, with
// Cleared naming each field old had and u has not, which it carries as its
// empty value, as u.Patch(old) does. A field the server publishes that
// neither has, such as a status of "" with capability status (§4.5.2), a
// complete object carries too, which CompleteWith adds. For a client that
// keeps nothing of the user, as one signing in, old is the zero User (see
// AuthResult).
func (u User) Complete(old User) CurrentUser {
	patch, _ := u.Patch(old)
	return CurrentUser{User: u, Cleared: patch.Cleared}
}

// CompleteWith is Complete for a server that publishes the profile fields
// published, by their JSON names (ProfileFields): it names in Cleared too
// each of them that u has empty, which the object then carries as its
// empty value, such as "roles": [] for a user without roles, and "status":
// "" for one without a status, so that it is complete (§3.3.1) whatever
// old was. A server that publishes every field, as aprond does, passes
// ProfileFields()..., and one that publishes name and roles alone, "name",
// "roles". seen is never added, as an object carries it only with a shown
// offline (§4.5.2), nor a name that is no field of User's.
func (u User) CompleteWith(old User, published ...string) CurrentUser {
	complete := u.Complete(old)
	added := false
	for _, name := range published {
		if u.hasField(name) || slices.Contains(complete.Cleared, name) {
			continue
		}
		complete.Cleared, added = append(complete.Cleared, name), true
	}
	if added {
		// In User's order, as Patch names them.
		slices.SortFunc(complete.Cleared, func(a, b string) int { return fieldIndex(a) - fieldIndex(b) })
	}
	return complete
}

// hasField reports whether u has the profile field name, by its JSON name,
// not empty: true for seen, and for a name that is no profile field, which
// a complete object does not carry empty (CompleteWith).
func (u User) hasField(name string) bool {
	switch name {
	case "name":
		return u.Name != ""
	case "avatar":
		return u.Avatar != ""
	case "roles":
		return len(u.Roles) > 0
	case "status":
		return u.Status != ""
	case "ext":
		return len(u.Ext) > 0
	}
	return true
}

// ProfileFields returns the JSON names of the profile fields of a user
// object (§3.3.1), in User's order: name, avatar, roles, status, and ext,
// the fields a server that publishes them all completes its objects with
// (User.CompleteWith). seen is not one: an object carries it only with a
// shown offline (§4.5.2). Each call returns a new slice.
func ProfileFields() []string { return []string{"name", "avatar", "roles", "status", "ext"} }

// fieldIndex is the place of a field among userFields.
func fieldIndex(name string) int {
	return slices.Index(userFields, name)
}

// emptyOf is the empty value of a kept ext value's kind, which clears it:
// [] for an array, {} for an object, and "" for anything else.
func emptyOf(kept jsontext.Value) jsontext.Value {
	switch kept.Kind() {
	case '[':
		return jsontext.Value(`[]`)
	case '{':
		return jsontext.Value(`{}`)
	}
	return jsontext.Value(`""`)
}

// UserUpdate is a user notification (§3.3.3): You to the user's own
// connections, New to others who share a room with the user, and Old with
// New when the account's user_id changed, the object the user had. Each
// is the zero value, which is left out, when the notification does not
// carry it: one with a user_id is one that does.
type UserUpdate struct {
	You CurrentUser `json:"you,omitzero"`
	New CurrentUser `json:"new,omitzero"`
	Old User        `json:"old,omitzero"`
}

// Method makes a UserUpdate a Notification.
func (UserUpdate) Method() string { return "user" }
