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
	// reactions selects on any message: a change of a user's reaction set
	// that adds one of them, or removes one. The server keeps them fully
	// qualified (§4.7), as it keeps reaction sets.
	Emojis []string
	// EmojisOnMine, unless nil, are the emoji whose changes the trigger
	// reactions selects on the user's own messages, as Emojis does on
	// any. With both, a change that either one selects matches.
	EmojisOnMine []string
	// AllPublicRooms has the trigger reactions match in the public rooms
	// the user has not joined too.
	AllPublicRooms bool
}

// IsZero reports whether f filters nothing.
func (f Filters) IsZero() bool {
	return f.Emojis == nil && f.EmojisOnMine == nil && !f.AllPublicRooms
}

// FiltersEmojis reports whether f selects reactions by emoji, with
// Emojis, EmojisOnMine, or both.
func (f Filters) FiltersEmojis() bool { return f.Emojis != nil || f.EmojisOnMine != nil }

// ReactionChange reports whether a change of a user's reaction set, from
// before to after, on a message that is the registration's user's own
// when mine, passes the filters emojis and emojis_on_mine: it adds or
// removes one of Emojis, or, on the user's own message, one of
// EmojisOnMine, compared without U+FE0F (§4.7). Every change passes
// without either filter.
func (f Filters) ReactionChange(before, after []string, mine bool) bool {
	if !f.FiltersEmojis() {
		return true
	}
	return changesAny(f.Emojis, before, after) || mine && changesAny(f.EmojisOnMine, before, after)
}

// changesAny reports whether a change of a reaction set, from before to
// after, adds or removes one of emojis.
func changesAny(emojis, before, after []string) bool {
	for _, emoji := range emojis {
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
func withoutVS16(emoji string) string { return strings.ReplaceAll(emoji, "\uFE0F", "") }

// wireFilters are Filters as push_register's params.ext.push_filters has
// them, and as the store keeps them.
type wireFilters struct {
	Reactions *wireReactionFilters `json:"reactions,omitzero"`
}

type wireReactionFilters struct {
	AllPublicRooms bool     `json:"all_public_rooms,omitzero"`
	Emojis         []string `json:"emojis,omitzero"`
	EmojisOnMine   []string `json:"emojis_on_mine,omitzero"`
}

// Encode is f as params.ext.push_filters has it, nil for no filter.
func (f Filters) Encode() jsontext.Value {
	if f.IsZero() {
		return nil
	}
	value, _ := apron.Marshal(wireFilters{Reactions: &wireReactionFilters{AllPublicRooms: f.AllPublicRooms, Emojis: f.Emojis, EmojisOnMine: f.EmojisOnMine}})
	return value
}

// ParseFilters reads push_register's params.ext.push_filters: an object
// keyed by trigger, of which this server has filters only of reactions,
// emojis, emojis_on_mine, and all_public_rooms. Anything else is a filter that this server
// does not apply, and a type that is not the filter's makes it malformed:
// either is the problem returned, which fails the registration with
// invalid_params (ext:push_filters). The emojis are as given, at least
// one; the caller normalizes them. keyed is the set of triggers that raw
// has a key of, even one with no filter in it, such as {"reactions":{}}:
// the registration must have each (ext:push_filters).
func ParseFilters(raw jsontext.Value) (f Filters, keyed Triggers, problem string) {
	const name = "ext." + FiltersExt
	triggers, problem := members(raw, name)
	if problem != "" {
		return f, 0, problem
	}
	for _, trigger := range slices.Sorted(func(yield func(string) bool) {
		for key := range triggers {
			if !yield(key) {
				return
			}
		}
	}) {
		if trigger != "reactions" {
			return f, 0, fmt.Sprintf("%s has filters of %q, which this server does not apply; it has filters only of reactions", name, trigger)
		}
	}
	reactions, has := triggers["reactions"]
	if !has {
		return f, 0, ""
	}
	filters, problem := members(reactions, name+".reactions")
	if problem != "" {
		return f, 0, problem
	}
	for key, value := range filters {
		switch key {
		case "emojis", "emojis_on_mine":
			target := &f.Emojis
			if key == "emojis_on_mine" {
				target = &f.EmojisOnMine
			}
			if value.Kind() != '[' || json.Unmarshal(value, target) != nil {
				return Filters{}, 0, name + ".reactions." + key + " must be an array of emoji"
			}
			if len(*target) == 0 {
				return Filters{}, 0, name + ".reactions." + key + " needs at least one emoji"
			}
		case "all_public_rooms":
			if json.Unmarshal(value, &f.AllPublicRooms) != nil || value.Kind() != 't' && value.Kind() != 'f' {
				return Filters{}, 0, name + ".reactions.all_public_rooms must be true or false"
			}
		default:
			return Filters{}, 0, fmt.Sprintf("%s.reactions has the filter %q, which this server does not apply; it applies emojis, emojis_on_mine, and all_public_rooms", name, key)
		}
	}
	return f, Reactions, ""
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
