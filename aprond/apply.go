package aprond

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/aprond/internal/rooms"
)

// Applying a remote server's records as the people here. In a room a
// link mirrors (LinkRoom.Hosted), as trusted federation's mirror room is,
// the remote server, the owner, is the authority: what the people here
// write there goes to it (Registrar.TakeOver), and comes back as its
// records, which the extension writes here as them. The link may do that
// much as a person, a guest, or a bot here, and no more, so that an owner
// cannot write as the mirror's users (recipes/trusted_federation.md,
// Users):
//
//   - it completes a write the server took over in such a room, once: a
//     new message, a save of a message, or a reactions set, which the
//     server grants the link as it hands the write to the extension, and
//     keeps, across restarts too, until the link completes it, or for
//     grantLifetime; a write the extension leaves to the server, or
//     refuses, grants nothing (takeOver);
//   - it deletes a message of the user's that is a copy indexed to the
//     link (Link.Find), as the owner's moderator does: any other save of
//     the copy, an edit, a restore, a move, or a change of its format or
//     mentions, is one the user sent through the link, and needs the
//     grant of it.
//
// Link.ApplyAs is the Actor that does so (grantHosted); the server checks
// each of its requests against these rules (appliedLocked), and refuses
// the rest with denied (errNotApplied).

// grantPrefix starts the KV keys of the grants of the links of an
// extension, which the server keeps in the extension's store
// (reservedKeyPrefix): + the grant's ID (grantKey).
const grantPrefix = reservedKeyPrefix + "grant/"

// grantKey is the KV key of the grant id.
func grantKey(id string) string { return grantPrefix + id }

// grantID is the id of the grant of a write that the link at address
// relays for the user, by the request's id, which a resend repeats.
func grantID(address, user, requestID string) string {
	sum := sha256.Sum256([]byte(address + "\x00" + user + "\x00" + requestID))
	return base64.RawURLEncoding.EncodeToString(sum[:18])
}

// grantLifetime is how long a grant waits for the remote server's record
// of its write; maxUserGrants bounds a user's grants of one link, the
// oldest going first.
const (
	grantLifetime = 7 * 24 * time.Hour
	maxUserGrants = 64
)

// hostedGrant lets a link complete a write of User's, taken over in a room
// the link mirrors: a new message in Room, or a save (method message) or
// a reactions set of Message, here.
type hostedGrant struct {
	ID      string    `json:"-"`
	Link    string    `json:"link"`
	User    string    `json:"user"`
	Method  string    `json:"method"`
	Room    string    `json:"room,omitempty"`
	Message string    `json:"message,omitempty"`
	Created time.Time `json:"created"`
}

// matches reports whether g lets a write of method in room, or on message,
// as its user, which has not expired.
func (g *hostedGrant) matches(method, room, message string, now time.Time) bool {
	return g.Method == method && g.Room == room && g.Message == message && now.Sub(g.Created) < grantLifetime
}

// grantSet is a link's grants, by user, each user's oldest first.
type grantSet map[string][]*hostedGrant

// errNotApplied is the error of what a link's ApplyAs Actor may not do.
func errNotApplied() *Error {
	return Denied("The link applies as this user only the writes the user sent through it, and deletions of the copies of the user's messages")
}

// loadGrantsLocked reads the grants of the link l from its extension's
// store, as it is bound first at a start, and forgets those expired.
func (s *Server) loadGrantsLocked(l *Link) {
	kind := extKind(l.host.name)
	now := time.Now()
	set := make(grantSet)
	for _, key := range s.extData.Keys(kind, grantPrefix) {
		raw, _ := s.extData.Get(kind, key)
		var g hostedGrant
		if json.Unmarshal(raw, &g) != nil || now.Sub(g.Created) >= grantLifetime {
			s.extData.Delete(kind, key)
			continue
		}
		if g.Link != l.address {
			continue
		}
		g.ID = key[len(grantPrefix):]
		set[g.User] = append(set[g.User], &g)
	}
	for _, grants := range set {
		slices.SortStableFunc(grants, func(a, b *hostedGrant) int { return a.Created.Compare(b.Created) })
	}
	if s.grants == nil {
		s.grants = make(map[string]grantSet)
	}
	s.grants[l.address] = set
}

// grantFor is the grant of a write w of u's, which the extension of h
// takes over: a new message, a save of a message but for a deletion, or
// reactions, in a room a link of h's mirrors, made and stored, nil for any
// other. A resend of a request, with its request id, is granted what it
// was, once.
func (s *Server) grantFor(ctx context.Context, h *Host, u *userState, w *Write) *hostedGrant {
	if len(w.Rooms) == 0 {
		return nil
	}
	g := &hostedGrant{User: u.id, Method: w.Method, Created: time.Now()}
	switch {
	case w.Method == "message" && w.Message.MessageID == 0:
		g.Room = w.Rooms[0]
	case w.Method == "message" && !w.Message.Deleted:
		g.Message = w.Message.MessageID.String()
	case w.Method == "reactions":
		g.Message = w.Reactions.MessageID.String()
	default:
		return nil
	}
	s.mu.Lock()
	remote, hosted := s.hostedRooms[w.Rooms[0]]
	l := s.links[remote.Server]
	if !hosted || l == nil || l.host != h || s.closed {
		s.unlock()
		return nil
	}
	g.Link = l.address
	if w.RequestID != "" {
		g.ID = grantID(l.address, u.id, w.RequestID)
	} else {
		g.ID = rand.Text()
	}
	set := s.grants[l.address]
	grants := slices.DeleteFunc(set[u.id], func(other *hostedGrant) bool {
		if other.ID == g.ID || time.Since(other.Created) >= grantLifetime {
			s.dropGrantLocked(l, other)
			return true
		}
		return false
	})
	for len(grants) >= maxUserGrants {
		s.dropGrantLocked(l, grants[0])
		grants = grants[1:]
	}
	set[u.id] = append(grants, g)
	raw, err := json.Marshal(g)
	if err == nil {
		s.extData.Put(extKind(l.host.name), grantKey(g.ID), raw)
	}
	f := s.newFenceLocked()
	s.unlock()
	// The grant is stored before the write goes to the remote server,
	// whose record of it may come back at once, or after a restart.
	_ = f.Wait(ctx)
	return g
}

// revokeGrant forgets g, of a write the extension did not complete: one
// it left to the server, or refused.
func (s *Server) revokeGrant(g *hostedGrant) {
	if g == nil {
		return
	}
	s.mu.Lock()
	defer s.unlock()
	l := s.links[g.Link]
	if l == nil {
		return
	}
	set := s.grants[l.address]
	set[g.User] = slices.DeleteFunc(set[g.User], func(other *hostedGrant) bool { return other == g })
	s.dropGrantLocked(l, g)
}

// dropGrantLocked deletes g from the store.
func (s *Server) dropGrantLocked(l *Link, g *hostedGrant) {
	s.extData.Delete(extKind(l.host.name), grantKey(g.ID))
	if len(s.grants[l.address][g.User]) == 0 {
		delete(s.grants[l.address], g.User)
	}
}

// grantOfLocked is the oldest grant of the link at address that lets u's
// write of method in room, or of message, nil for none.
func (s *Server) grantOfLocked(address string, u *userState, method, room, message string) *hostedGrant {
	now := time.Now()
	for _, g := range s.grants[address][u.id] {
		if g.matches(method, room, message, now) {
			return g
		}
	}
	return nil
}

// ApplyAs returns an Actor of the user userID here, a person, a guest, or
// a bot, that applies what the link's server, the authority of the rooms
// the link mirrors (LinkRoom.Hosted), records of the user's writes there,
// and does nothing else: it completes, once, a write of the user's that
// the server took over in one of those rooms (Registrar.TakeOver), a new
// message in its room, a save of its message, or a reactions set on its
// message, which the server granted the link as it handed the write to
// the extension; and it deletes the user's messages that are copies
// indexed to the link (Find), as the remote server's moderator does. A
// new message as the user completes the user's oldest write of one in its
// room, a save the oldest of its message, and a reactions set the oldest
// of one on its message; any save of a copy but a deletion, such as an
// edit, a restore, or a move, needs such a write. Each request is
// checked so, and what these do not allow is denied: so a remote server
// cannot write as the people here through its records.
// For a remote user of the link's own, ApplyAs is Actor: the link writes
// as it anyway. It is refused, with an error that is ErrMayNotAct, for a
// link that mirrors no room, and for a user who is no person, guest, or
// bot here, such as another link's remote user. The Actor opens no
// Session, and its user's profile is not its to change.
func (l *Link) ApplyAs(ctx context.Context, userID string) (*Actor, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := l.host.s
	s.mu.RLock()
	d, err := s.applyAsLocked(l.acting.principal, s.users.Get(userID))
	s.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	if d.grant != grantHosted {
		return l.acting.actor(userID), nil
	}
	return &Actor{s: s, pool: l.acting, userID: userID, applies: true}, nil
}

// applyAsLocked is the delegation that p, a link's principal, applies the
// remote server's records as u by (Link.ApplyAs): as it acts as u, when u
// is a remote user of its own, or the extension's bot; and else, for a
// person, a guest, or a bot here, the hosted one, whose requests
// appliedLocked checks. A person's grant to the link (/delegate) does not
// widen what it applies.
func (s *Server) applyAsLocked(p principal, u *userState) (delegation, error) {
	d, err := s.mayActAsLocked(p, u)
	if err == nil && d.grant != grantDelegated {
		return d, nil
	}
	switch {
	case u == nil || u.retired:
		return delegation{}, fmt.Errorf("%w: no such user", ErrMayNotAct)
	case p.server == "":
		return delegation{}, fmt.Errorf("%w: an extension applies records only through a link", ErrMayNotAct)
	case u.IsRemote() || u.Link != "":
		return delegation{}, fmt.Errorf("%w: %s is %s's", ErrMayNotAct, u.id, u.Owner)
	case !s.hostsLocked(p.server):
		return delegation{}, fmt.Errorf("%w: the link mirrors no room (LinkRoom.Hosted)", ErrMayNotAct)
	}
	return delegation{principal: p, grant: grantHosted}, nil
}

// applyKey is the context key of a request of a link's ApplyAs Actor,
// which actingClient serves by applyAsLocked's delegation.
type applyKey struct{}

// applying reports whether the request whose context ctx is is an ApplyAs
// Actor's.
func applying(ctx context.Context) bool {
	return ctx != nil && ctx.Value(applyKey{}) != nil
}

// appliedLocked refuses a request of method with fields of a link's act
// by the hosted grant as u (Link.ApplyAs) that it may not make: a new
// message in a room, or a reactions set on a message, that the link was
// not granted (grantFor), a save of a message that is not u's, or not
// indexed to the link, one but a deletion that the link was not granted,
// and anything else. A deletion of u's copy needs no grant.
func (s *Server) appliedLocked(d delegation, u *userState, method string, fields server.Fields) *Error {
	address := d.link()
	messageID, err := parseString(fields, "message_id", optional)
	if err != nil {
		return err
	}
	switch method {
	case "message":
		if messageID == "" {
			room, err := parseString(fields, "room_id", optional)
			if err != nil {
				return err
			}
			if room == "" {
				room = s.defaultRoomLocked(u).ID()
			}
			if s.grantOfLocked(address, u, "message", room, "") == nil {
				return errNotApplied()
			}
			return nil
		}
		m := s.rooms.Message(messageID)
		if m == nil || m.Owner() != u.id || !slices.ContainsFunc(m.Remotes(), func(r rooms.Remote) bool { return r.Link == address }) {
			return errNotApplied()
		}
		dec := fields.Decoder()
		deleted := dec.Bool("deleted", optional)
		if err := paramError(dec.Err()); err != nil {
			return err
		}
		if !deleted && s.grantOfLocked(address, u, "message", "", messageID) == nil {
			return errNotApplied()
		}
		return nil
	case "reactions":
		if messageID == "" || s.grantOfLocked(address, u, "reactions", "", messageID) == nil {
			return errNotApplied()
		}
		return nil
	}
	return errNotApplied()
}

// completeLocked forgets the grant that a request of method with fields
// of a link's act by the hosted grant as u completed, once the server
// carried it out: the oldest of a new message in its room, of a save, but
// a deletion, of its message, or of a reactions set on its message.
func (s *Server) completeLocked(d delegation, u *userState, method string, fields server.Fields) {
	messageID, _ := parseString(fields, "message_id", optional)
	var g *hostedGrant
	switch {
	case method == "message" && messageID == "":
		room, _ := parseString(fields, "room_id", optional)
		if room == "" {
			room = s.defaultRoomLocked(u).ID()
		}
		g = s.grantOfLocked(d.link(), u, "message", room, "")
	case method == "message":
		if !fields.Decoder().Bool("deleted", optional) {
			g = s.grantOfLocked(d.link(), u, "message", "", messageID)
		}
	case method == "reactions":
		g = s.grantOfLocked(d.link(), u, "reactions", "", messageID)
	}
	l := s.links[d.link()]
	if g == nil || l == nil {
		return
	}
	set := s.grants[l.address]
	set[u.id] = slices.DeleteFunc(set[u.id], func(other *hostedGrant) bool { return other == g })
	s.dropGrantLocked(l, g)
}

// grantRefused reports whether err, a takeover's, refuses its write, which
// then grants nothing: not the errors of a write that may yet be carried
// out, such as retry_after, which a write that reached the remote server,
// or may have, is answered with.
func grantRefused(err error) bool {
	if errors.Is(err, ErrNotTaken) {
		return true
	}
	var e *Error
	if !errors.As(err, &e) {
		return false
	}
	return e.Code != CodeRetryAfter && e.Code != CodeInternalError
}
