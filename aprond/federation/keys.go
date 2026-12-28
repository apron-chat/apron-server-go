package federation

import (
	"fmt"
	"strings"

	"github.com/apron-chat/apron-server-go/apron"
)

// Store keys, each kind of one constructor, which takes every field the
// key is told apart by, so that no caller leaves one out, as a key that
// left out the room would overwrite each room's entry with the next.
// Their formats are what earlier versions stored (TestKeyFormats): a
// kind, the owner's address for a mirror's own, and the fields, joined by
// spaces. Addresses, user_ids, and room_ids hold no space.

// The kinds of a mirror's keys (mirror.prefix).
const (
	kindCursor    = "cursor"    // the place the mirror read the owner to
	kindLook      = "look"      // the place a thread may have been shared since
	kindOwnerUser = "user"      // + the owner's user_id: the user here
	kindLocalUser = "local"     // + a user_id here: the owner's user_id
	kindDirty     = "dirty"     // + a user_id here: a name to send
	kindPending   = "pending"   // + log_id, user, room: a membership to send
	kindRemoved   = "removed"   // + user, room: the owner removed the user
	kindSeen      = "seen"      // + the owner's message: its latest snapshot
	kindReactions = "reactions" // + the owner's message: its latest reactions
	kindCopy      = "copy"      // + the owner's message: its copy here
	kindOwn       = "own"       // + a user: a name sent once, of a version before
)

// Keys that are no mirror's own.
const (
	keyLink   = "link "   // + address: the owner role's link to a mirror
	keyMirror = "mirror " // + address: the mirror role's state for an owner
)

// linkKey is the key of the owner role's link to the mirror at address.
func linkKey(address string) string { return keyLink + address }

// mirrorKey is the key of the mirror role's state for the owner at address.
func mirrorKey(address string) string { return keyMirror + address }

// hideKey keeps a copy here that an admin or a moderator hid.
func hideKey(copy apron.LogID) string { return "hide " + copy.String() }

// prefix begins every key of the mirror's of kind, which a scan of the
// kind lists.
func (m *mirror) prefix(kind string) string { return kind + " " + m.p.address + " " }

// cursorKey keeps the place the mirror read the owner's log to.
func (m *mirror) cursorKey() string { return kindCursor + " " + m.p.address }

// lookKey keeps the place that a thread the owner's list shows may have
// been shared since (setLookLocked).
func (m *mirror) lookKey() string { return kindLook + " " + m.p.address }

// ownerUserKey keeps which user here the owner's user ownerID is, and
// localUserKey which of the owner's users the user here localID is
// (noteUser).
func (m *mirror) ownerUserKey(ownerID string) string { return m.prefix(kindOwnerUser) + ownerID }
func (m *mirror) localUserKey(localID string) string { return m.prefix(kindLocalUser) + localID }

// dirtyKey marks the name of this server's user localID to go to the
// owner (renamed).
func (m *mirror) dirtyKey(localID string) string { return m.prefix(kindDirty) + localID }

// removedKey keeps that the owner removed this server's user from its
// room (sendMemberships).
func (m *mirror) removedKey(user, room string) string {
	return m.prefix(kindRemoved) + user + " " + room
}

// pendingKey keeps a membership to send to the owner, in the order of its
// log_id, one of each user and room at a log_id (queueMembership).
func (m *mirror) pendingKey(p pending) string {
	return m.prefix(kindPending) + fmt.Sprintf("%020d", p.LogID) + " " + p.User + " " + p.Room
}

// pendingUser is the user of a pendingKey of the mirror's.
func (m *mirror) pendingUser(key string) string {
	_, rest, _ := strings.Cut(strings.TrimPrefix(key, m.prefix(kindPending)), " ")
	user, _, _ := strings.Cut(rest, " ")
	return user
}

// requestID is the id the mirror sends the membership with, of its user's
// on the owner, which a resend repeats: one of each user, room, and log_id,
// as its key is.
func (p pending) requestID() string {
	return requestID(p.User, p.method()+":"+p.Room+":"+p.LogID.String())
}

// method is the request that sends the membership.
func (p pending) method() string {
	if p.Joined {
		return "room_join"
	}
	return "room_leave"
}

// seenKey keeps the log_id of the latest snapshot applied of an owner's
// message, reactionsKey of its latest reactions record, and copyKey a
// copied, of its copy here.
func (m *mirror) seenKey(ownerMessage apron.LogID) string {
	return m.prefix(kindSeen) + ownerMessage.String()
}

func (m *mirror) reactionsKey(ownerMessage apron.LogID) string {
	return m.prefix(kindReactions) + ownerMessage.String()
}

func (m *mirror) copyKey(ownerMessage apron.LogID) string {
	return m.prefix(kindCopy) + ownerMessage.String()
}
