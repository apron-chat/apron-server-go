// Package commandlist is the extension ext:command_list (apron's
// extensions/ext_command_list.md): the request [Method], which answers a
// [Result], the commands (§4.1) the user can use, as data, so that a
// client offers them while the user types one. A client calls it on a
// server that lists the capability, and decodes the result:
//
//	if info.Has(commandlist.Method) {
//		raw, err := conn.Call(ctx, commandlist.Method, nil)
//		var list commandlist.Result
//		err = json.Unmarshal(raw, &list)
//	}
//
// A backend of apron/server lists its commands with apron/server/commands'
// Router.ListHandler. The extension has no data under its key, so it has
// no Ext and no Of.
//
// It imports nothing of apron/server, so that a client imports it.
package commandlist

// Key is the extension's name: its capability, and its request's method,
// are "ext:" + Key ([Method]).
const Key = "command_list"

// Method is the request ext:command_list, and its capability, which a
// server that answers it lists in its server frame. It takes no params,
// {}, and answers a Result.
const Method = "ext:" + Key

// Result is the result of Method (the spec's CommandList): a Command for
// each command the user can use on the connection, in at least one room,
// in the server's order; [] for none.
type Result struct {
	Commands []Command `json:"commands"`
}

// Command is a command in a Result (the spec's Command). Its fields are in
// the order of their JSON names, as apron.Marshal encodes an object's
// keys.
type Command struct {
	// Description is what the command does, in plain text.
	Description string `json:"description,omitempty"`
	// Group says who may use the command, for display only: one of the
	// Group constants, or another value a server sends (the spec's
	// Groups).
	Group string `json:"group,omitempty"`
	// Hint is, in plain text, the text after the name, such as
	// "@user [<reason>]", which a client shows as written; "" when the
	// command takes none (the spec's Hints).
	Hint string `json:"hint,omitempty"`
	// Name is the words the user types after "/", one space between each,
	// such as "kick" or "emoji add": case-sensitive, and once in a
	// Result (the spec's Names).
	Name string `json:"name"`
	// Requires are those of Uses that the command fails without.
	Requires []string `json:"requires,omitempty"`
	// Uses are the fields of the command request besides body.text that
	// change what the command does: the Field constants (the spec's
	// Uses).
	Uses []string `json:"uses,omitempty"`
}

// The fields of a command request (§4.1), besides body.text, that a
// command uses or requires (Command.Uses): room_id, when it acts on the
// room it is sent in, and the arguments. A client sends a command that
// requires FieldRoom with the room the user sends it from.
const (
	FieldRoom     = "room_id"
	FieldReplyTo  = "reply_to"
	FieldMentions = "body.mentions"
	FieldEmbeds   = "body.embeds"
)

// The groups a client expects (Command.Group), from the widest to the
// narrowest.
const (
	// GroupAll is every user.
	GroupAll = "all"
	// GroupGuest is the users who signed in with the guest scheme (§3.2).
	GroupGuest = "guest"
	// GroupMember is the users who signed in another way, such as with a
	// passkey.
	GroupMember = "member"
	// GroupRoom is the users with a part in running a room, such as its
	// creator.
	GroupRoom = "room"
	// GroupRole is the users who hold a role (§3.3.4), such as a
	// moderator.
	GroupRole = "role"
	// GroupAdmin is the server's admins.
	GroupAdmin = "admin"
)
