package push

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"

	"github.com/apron-chat/apron-server-go/apron"
)

// FiltersExt is the name of the extension that filters a registration's
// triggers (apron's extensions/ext_push_filters.md), its capability
// ext:push_filters, and its key in push_register's params.ext.
const FiltersExt = "push_filters"

// Filters are a registration's filters of its triggers (ext:push_filters):
// each narrows or widens what one trigger selects, and applies only while
// the registration has that trigger. A registration depends on each of
// its filters: one that this server does not apply fails the
// registration (ParseFilters), and is never ignored.
type Filters struct {
	// Emojis, unless nil, are the emoji whose changes the trigger
	// reactions selects: a change of a user's reaction set that adds one
	// of them, or removes one. The server keeps them fully qualified
	// (§4.7), as it keeps reaction sets.
	Emojis []string
	// AllPublicRooms has the trigger reactions match in the public rooms
	// the user has not joined too.
	AllPublicRooms bool
}

// IsZero reports whether f filters nothing.
func (f Filters) IsZero() bool { return f.Emojis == nil && !f.AllPublicRooms }

// Triggers is the set of triggers that f has filters of.
func (f Filters) Triggers() Triggers {
	if f.IsZero() {
		return 0
	}
	return Reactions
}

// ReactionChange reports whether a change of a user's reaction set, from
// before to after, passes the filter emojis: it adds or removes one of
// Emojis, compared without U+FE0F (§4.7). Every change passes without
// the filter.
func (f Filters) ReactionChange(before, after []string) bool {
	if f.Emojis == nil {
		return true
	}
	for _, emoji := range f.Emojis {
		bare := withoutVS16(emoji)
		holds := func(set []string) bool {
			return slices.ContainsFunc(set, func(entry string) bool { return withoutVS16(entry) == bare })
		}
		if holds(before) != holds(after) {
			return true
		}
	}
	return false
}

// withoutVS16 is an emoji without U+FE0F, as §4.7 compares them.
func withoutVS16(emoji string) string { return strings.ReplaceAll(emoji, "️", "") }

// wireFilters are Filters as push_register's params.ext.push_filters has
// them, and as the store keeps them.
type wireFilters struct {
	Reactions *wireReactionFilters `json:"reactions,omitzero"`
}

type wireReactionFilters struct {
	AllPublicRooms bool     `json:"all_public_rooms,omitzero"`
	Emojis         []string `json:"emojis,omitzero"`
}

// Encode is f as params.ext.push_filters has it, nil for no filter.
func (f Filters) Encode() jsontext.Value {
	if f.IsZero() {
		return nil
	}
	value, _ := apron.Marshal(wireFilters{Reactions: &wireReactionFilters{AllPublicRooms: f.AllPublicRooms, Emojis: f.Emojis}})
	return value
}

// ParseFilters reads push_register's params.ext.push_filters: an object
// keyed by trigger, of which this server has filters only of reactions,
// emojis and all_public_rooms. Anything else is a filter that this server
// does not apply, and a type that is not the filter's makes it malformed:
// either is the problem returned, which fails the registration with
// invalid_params (ext:push_filters). The emojis are as given, at least
// one; the caller normalizes them.
func ParseFilters(raw jsontext.Value) (Filters, string) {
	const name = "ext." + FiltersExt
	var f Filters
	triggers, problem := members(raw, name)
	if problem != "" {
		return f, problem
	}
	for _, trigger := range slices.Sorted(func(yield func(string) bool) {
		for key := range triggers {
			if !yield(key) {
				return
			}
		}
	}) {
		if trigger != "reactions" {
			return f, fmt.Sprintf("%s has filters of %q, which this server does not apply; it has filters only of reactions", name, trigger)
		}
	}
	reactions, has := triggers["reactions"]
	if !has {
		return f, ""
	}
	filters, problem := members(reactions, name+".reactions")
	if problem != "" {
		return f, problem
	}
	for key, value := range filters {
		switch key {
		case "emojis":
			if value.Kind() != '[' || json.Unmarshal(value, &f.Emojis) != nil {
				return Filters{}, name + ".reactions.emojis must be an array of emoji"
			}
			if len(f.Emojis) == 0 {
				return Filters{}, name + ".reactions.emojis needs at least one emoji"
			}
		case "all_public_rooms":
			if json.Unmarshal(value, &f.AllPublicRooms) != nil || value.Kind() != 't' && value.Kind() != 'f' {
				return Filters{}, name + ".reactions.all_public_rooms must be true or false"
			}
		default:
			return Filters{}, fmt.Sprintf("%s.reactions has the filter %q, which this server does not apply; it applies emojis and all_public_rooms", name, key)
		}
	}
	return f, ""
}

// members decodes a JSON object's members, or says that the value named
// name is not an object.
func members(raw jsontext.Value, name string) (map[string]jsontext.Value, string) {
	var object map[string]jsontext.Value
	if raw.Kind() != '{' || json.Unmarshal(raw, &object) != nil {
		return nil, name + " must be an object"
	}
	return object, ""
}
