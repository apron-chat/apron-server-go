package aprond

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"regexp"
	"strings"

	"github.com/apron-chat/apron-server-go/apron"
)

// Bridges. An extension that bridges another chat network acts as more
// users than its own bot (Actor): ghosts, which it makes to stand for the
// people on the other network (Host.Ghost), and double puppets, the
// accounts of people here who let it post for them (Host.DoublePuppet).
// A ghost's user_id is the extension's name, a colon, and the ghost's id
// on the other network, such as irc-bridge:alice: the suggested convention
// keeps `@` and `:` out of the IDs that users choose (PROTOCOL.md Appendix
// A.3, §5.3), so that no user can pose as a ghost, `@` is the federated
// user's (carol@b.example), and the extension's name namespaces its
// ghosts, as a Matrix appservice's namespace does.

// ghostIDPattern is the shape of a ghost's id on its network, lowercased
// (Host.Ghost): letters, digits, _, ., and -, starting and ending with a
// letter, a digit, or _, so that a mention of the ghost's user_id ends
// where it does (Appendix A.3). Unlike a requested user_id it may start
// with a digit, as many networks' IDs do: the extension's name before it
// starts the user_id with a letter.
var ghostIDPattern = regexp.MustCompile(`^[a-z0-9_](?:[a-z0-9_.-]{0,62}[a-z0-9_])?$`)

// ghostSeparator joins an extension's name and a ghost's id in the ghost's
// user_id.
const ghostSeparator = ":"

// GhostOptions describe a ghost when it is made.
type GhostOptions struct {
	// Name and Avatar are the ghost's display name and avatar when it is
	// made: an https: URL or a small data:image URL (§4.8.6), or "" for
	// none. Later changes go through its Actor's SetProfile.
	Name, Avatar string
}

// Ghost returns the Actor of the extension's ghost with this id: a user
// that stands for someone on the network the extension bridges, such as
// an IRC nick, so that what they say there is posted here as theirs. The
// first call with an id makes the ghost, with options, and returns once
// it is stored; later calls, at this start or a later one, return the
// same user, and ignore options.
//
// Its user_id is the extension's name, a colon, and id lowercased, such
// as irc-bridge:alice for Alice: user_ids are told apart ignoring case,
// so Alice and alice are one ghost. id is 1 to 64 letters, digits, _, .,
// and -, starting and ending with a letter, a digit, or _; a bridge maps
// the other network's IDs to that, such as an IRC nick's [ or | to _.
//
// A ghost is the extension's alone: no other extension gets its Actor.
// It is an ordinary member otherwise, which joins rooms, posts, and
// reacts under the same rules and limits as anyone, but it is no bot,
// holds no role but those Config.Roles grants its user_id, and is no
// guest: it is never retired, and stays until the store is deleted. No
// credential proves it and nobody signs in as it, by any scheme or token.
// Its user objects carry {"ghost": true} under the extension's name in
// ext (§4.13), and what it posts carries {"via": "<extension>"} there
// unless the extension writes that key itself. It joins no room until
// it joins one.
func (h *Host) Ghost(ctx context.Context, id string, options GhostOptions) (*Actor, error) {
	userID, err := h.ghostUserID(id)
	if err != nil {
		return nil, err
	}
	if options.Avatar != "" && !validAvatar(options.Avatar) {
		return nil, fmt.Errorf("apron: a ghost's avatar is an https: URL or a data:image URL of at most %d bytes", maxAvatarDataURLBytes)
	}
	s := h.s
	s.mu.Lock()
	if s.closed {
		s.unlock()
		return nil, ErrServerClosed
	}
	u := s.users.Get(userID)
	switch {
	case u != nil && u.Ghost == h.name:
		s.unlock()
		return h.actor(userID, actorGhost), nil
	case u != nil:
		s.unlock()
		return nil, fmt.Errorf("apron: user_id %q belongs to someone who is not extension %s's ghost", userID, h.name)
	case !s.ids.ClaimGranted(userID, s.roomNamedLocked):
		s.unlock()
		return nil, fmt.Errorf("apron: user_id %q was used by someone else", userID)
	}
	u = s.newAccountLocked(newAccount{userID: userID, name: options.Name, ghost: h.name})
	u.Avatar = options.Avatar
	u.Ext = ghostExt(u.Ext, h.name)
	s.ghosts++
	f := s.newFenceLocked()
	s.unlock()
	if err := f.Wait(ctx); err != nil {
		return nil, err
	}
	return h.actor(userID, actorGhost), nil
}

// ghostUserID is the user_id of the extension's ghost with id, or the
// error of an id no ghost has.
func (h *Host) ghostUserID(id string) (string, error) {
	local := strings.ToLower(id)
	if !ghostIDPattern.MatchString(local) {
		return "", fmt.Errorf("apron: %q is no ghost's id: 1 to 64 letters, digits, _, ., and -, starting and ending with a letter, a digit, or _", id)
	}
	return h.name + ghostSeparator + local, nil
}

// ghostMark is what a ghost's ext carries under its extension's name.
const ghostMark = "ghost"

// ghostExt is ext with the ghost's mark under the extension's name: the
// member ghost true, beside the others of the extension's object there,
// if it is one, or in its place.
func ghostExt(ext extObject, extension string) extObject {
	var fields map[string]jsontext.Value
	if raw, ok := ext[extension]; ok && json.Unmarshal(raw, &fields) == nil && string(fields[ghostMark]) == "true" {
		return ext
	}
	if fields == nil {
		fields = make(map[string]jsontext.Value, 1)
	}
	fields[ghostMark] = jsontext.Value("true")
	encoded, err := apron.Marshal(fields)
	if err != nil {
		// Each member was read as JSON.
		panic(err)
	}
	marked := maps.Clone(ext)
	if marked == nil {
		marked = make(extObject, 1)
	}
	marked[extension] = encoded
	return marked
}

// actsAsLocked refuses a Session of a that may not sign in as u, the user
// a acts as: the extension's own bot, or its ghost.
func (s *Server) actsAsLocked(a *Actor, u *userState) error {
	switch a.kind {
	case actorBot:
		if u == nil || u.Bot != a.host.name {
			return fmt.Errorf("apron: %s is not extension %s's bot", a.userID, a.host.name)
		}
		return nil
	case actorGhost:
		if u == nil || u.Ghost != a.host.name {
			return fmt.Errorf("apron: %s is not extension %s's ghost", a.userID, a.host.name)
		}
		return nil
	}
	return fmt.Errorf("apron: extension %s may not act as %s", a.host.name, a.userID)
}

// acting reports whether the connection is a Session an extension acts as
// someone through who is not its own bot: a ghost, or a double puppet.
// Such a session posts, joins, and reads as its user, but may not manage
// the account (actingRefusal): no account.* method, /invite-device, or
// push registration, which would outlive what lets the extension act.
func (c *client) acting() bool {
	return c.session != nil && c.session.actor.kind != actorBot
}

// actingRefusal refuses what an acting session (client.acting) may not do.
func actingRefusal() *Error {
	return &Error{Code: CodeDenied, Message: "An extension acting as this account may not manage it"}
}
