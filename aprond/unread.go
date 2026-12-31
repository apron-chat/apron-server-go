package aprond

import (
	"maps"
	"math/rand/v2"
	"net/http"
	"slices"
	"time"

	"github.com/apron-chat/apron-server-go/aprond/internal/push"
	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/aprond/internal/webpush"
)

// Unread counts (§4.9.3): one count per user, the same in every push to any
// of their webpush registrations. A message counts toward a user's unread when it
// arrived in a room after the user's read position there, is by someone
// else, is not deleted, mentions the user or is not in a room the user
// muted (their own mute of it or of a room it is a thread of, §4.5), and
//
//   - mentions the user, or
//   - is in a joined room, or
//   - in a room they have not joined, replies to them.
//
// The read position in a joined room is the latest of the user's read
// cursor (§4.6), where the message it names arrived in the room, their
// join, and their latest message there. A room the
// user has not joined counts only once a message there mentioned or replied
// to them (users.User.Pings), from that message. The unscoped mute and a dnd
// status silence pushes but not the count (§4.9.3).
//
// Counts are kept per user and room for users with push registrations
// (userState.unread): a new message adds to the rooms whose count is
// known, and anything else that may change one, such as reading, posting,
// joining, leaving, a deletion, a move, or a room mute, forgets the counts
// it touches, which are counted again from the log when next needed. A
// recount looks at most at a room's newest maxUnreadScan records, so it
// stays cheap for a user who never reads a busy room, and the total stops
// at maxUnread.
const (
	maxUnread     = 999
	maxUnreadScan = 5000
)

// readPositionLocked is the log_id after which messages in r are unread for
// u, and false when r does not count for u.
func (s *Server) readPositionLocked(u *userState, r *roomState) (int64, bool) {
	cursor, _ := r.Read(u.id)
	since := cursor.ID
	// A cursor names a message by its message_id; one moved into r arrived
	// later, at its move.
	if m := s.rooms.Message(cursor.MessageID); m != nil && m.RoomID() == r.ID() {
		since = max(since, m.Arrival(r.ID()))
	}
	if u.joined[r.ID()] != nil {
		return max(since, r.Active(u.id)), true
	}
	if ping, ok := u.Pings[r.ID()]; ok {
		return max(since, ping-1), true
	}
	return 0, false
}

// countsLocked reports whether m, in room r, counts toward u's unread once
// it is past the read position.
func (s *Server) countsLocked(u *userState, r *roomState, m *messageState, now time.Time) bool {
	if m.Owner() == u.id {
		return false
	}
	info := m.info()
	switch {
	case info.deleted:
		return false
	case slices.Contains(info.mentions, u.id):
		// A mention gets through a room mute.
		return true
	case u.roomMuted(r, now):
		return false
	case u.joined[r.ID()] != nil:
		return true
	}
	target := s.rooms.Message(info.replyTo)
	return target != nil && target.Owner() == u.id
}

// recountLocked counts u's unread messages in r from the log, reporting
// false when the store failed, for a count not to keep.
func (s *Server) recountLocked(u *userState, r *roomState, now time.Time) (int, bool) {
	since, counted := s.readPositionLocked(u, r)
	if !counted || !r.VisibleTo(u) {
		return 0, true
	}
	count := 0
	seen := make(map[*messageState]bool)
	records, err := r.Log().Since(s.log, since, maxUnreadScan)
	if err != nil {
		return 0, false
	}
	ids := make([]string, 0, len(records))
	for _, record := range records {
		if record.Kind == roomlog.KindMessage {
			ids = append(ids, record.Message)
		}
	}
	s.rooms.Preload(ids)
	for _, record := range records {
		if record.Kind != roomlog.KindMessage {
			continue
		}
		m := s.rooms.Message(record.Message)
		if m == nil || m.RoomID() != r.ID() || seen[m] {
			continue
		}
		seen[m] = true
		if m.Arrival(r.ID()) > since && s.countsLocked(u, r, m, now) {
			count++
		}
	}
	return count, true
}

// unreadLocked returns u's unread count, counting again the rooms whose
// count is not known.
func (s *Server) unreadLocked(u *userState, now time.Time) int {
	// A room mute that ran out, its timer not yet run, changes what counts
	// in the room and its threads: it ends, and the counts are forgotten.
	for _, id := range slices.Sorted(maps.Keys(u.RoomMutes)) {
		if !u.RoomMutes[id].Active(now) {
			s.endRoomMuteLocked(u, id)
			u.unread = nil
		}
	}
	if u.unread == nil {
		u.unread = make(map[string]int)
	}
	rooms := maps.Clone(u.joined)
	for id := range u.Pings {
		if r := s.rooms.Get(id); r != nil {
			rooms[id] = r
		}
	}
	total := 0
	for _, id := range slices.Sorted(maps.Keys(rooms)) {
		count, known := u.unread[id]
		if !known {
			var ok bool
			if count, ok = s.recountLocked(u, rooms[id], now); ok {
				u.unread[id] = count
			}
		}
		if total += count; total >= maxUnread {
			return maxUnread
		}
	}
	return total
}

// unreadChangedLocked forgets u's count for a room, or every room when
// roomID is empty, after something that may change it.
func (s *Server) unreadChangedLocked(u *userState, roomID string) {
	s.mustHoldLock()
	if roomID == "" {
		u.unread = nil
	} else {
		delete(u.unread, roomID)
	}
	s.unreadMayChangeLocked(u)
}

// messageUnreadLocked keeps the counts of the users a new or saved message
// concerns. previous is the snapshot the save replaced, nil for a new
// message, and from the room it was in before, for a move.
func (s *Server) messageUnreadLocked(m *messageState, previous *roomlog.Message, from *roomState) {
	if s.pushes.Len() == 0 {
		return
	}
	r := s.rooms.Get(m.RoomID())
	concerned := make(map[string]*userState)
	add := func(u *userState) {
		if u != nil && s.pushes.Count(u.id) > 0 && u.id != m.Owner() {
			concerned[u.id] = u
		}
	}
	for _, room := range []*roomState{r, from} {
		if room == nil {
			continue
		}
		for u := range s.pushedMembersLocked(room) {
			add(u)
		}
	}
	for _, snapshot := range []*roomlog.Message{m.Current(), previous} {
		if snapshot == nil {
			continue
		}
		for _, id := range snapshot.Mentions() {
			add(s.users.Get(id))
		}
		if target := s.rooms.Message(snapshot.ReplyID()); target != nil {
			add(s.users.Get(target.Owner()))
		}
	}
	now := time.Now()
	messageID := m.Records()[0].ID
	for _, id := range slices.Sorted(maps.Keys(concerned)) {
		u := concerned[id]
		if !r.VisibleTo(u) {
			continue
		}
		info := m.info()
		if u.joined[r.ID()] == nil && (slices.Contains(info.mentions, u.id) || s.rooms.Message(info.replyTo) != nil && s.rooms.Message(info.replyTo).Owner() == u.id) {
			// A room the user has not joined counts from the first message
			// there that mentioned or replied to them.
			if since, ok := u.Pings[r.ID()]; !ok || since > messageID {
				u.Pings[r.ID()] = messageID
				s.users.Touch(u.id)
				s.unreadChangedLocked(u, r.ID())
				continue
			}
		}
		count, known := u.unread[r.ID()]
		switch {
		case previous != nil || from != nil:
			// An edit, deletion, or move counted again when it touches a
			// message past the read position.
			since, counted := s.readPositionLocked(u, r)
			if from != nil {
				s.unreadChangedLocked(u, from.ID())
				s.unreadChangedLocked(u, r.ID())
			} else if counted && m.Arrival(r.ID()) > since {
				s.unreadChangedLocked(u, r.ID())
			}
		case !s.countsLocked(u, r, m, now):
			// A new message that does not count changes nothing.
		case !known:
			s.unreadMayChangeLocked(u)
		default:
			u.unread[r.ID()] = count + 1
			s.unreadMayChangeLocked(u)
		}
	}
}

// Pushes of the unread count (§4.9.2, §4.9.3): a webpush registration
// with the trigger unread is pushed the user's count when it changes, and
// each read cursor of the user's that moves (§4.6), in payloads without a
// message, with Urgency normal. They go whether or not the user attends a
// connection, and whatever their mutes and dnd status: a read on another
// device comes from a user who is there, and a count shows no notification.
//
// Changes are coalesced per user. Anything that may change the count, as
// unreadChangedLocked and messageUnreadLocked see it, or that moves a read
// cursor, holds a look at the count for unreadPushDelay, and at least
// unreadPushInterval after the user's latest look, so that the changes of
// a burst go together, a message's own push, which carries the count, goes
// first, and the count is taken again at most that often. The look pushes each registration with the
// trigger the count, unless it already has it from a push before, and the
// read cursors moved since, each in a push of its own, oldest room first.
// No room's change is skipped (§4.9.2), but of a room whose cursor moved
// more than once only the latest goes, which closes the notifications the
// ones before it would (§4.9.3). A look pushes the cursors of at most
// unreadPushesPerLook rooms in all, or of one for each registration when
// there are more; the rooms left wait for the next look. A user who
// reads, or is written to, without end gets the pushes of one look at most
// every unreadPushInterval, with only the latest count, and none once
// their pushes today reach maxUnreadPushesPerUserDay, which leaves the
// rest of maxPushesPerUserDay for the pushes of messages: the cursors left
// then wait for the next UTC day, and up to unreadPushJitter more.
//
// A registration has the count once a push of it is accepted, so a push
// that fails leaves the count to the next change, and one dropped before
// it reached the endpoint, for a bound on the deliveries waiting, to the
// next look. A cursor whose push the endpoint did not accept waits for the
// next look again, unless a later one of the room's goes in its stead
// (readSettledLocked): always when dropped, and until it failed
// maxUnreadReadFailures times at the endpoint.
const (
	unreadPushDelay           = time.Second
	unreadPushInterval        = 10 * time.Second
	unreadPushesPerLook       = 6
	maxUnreadPushesPerUserDay = maxPushesPerUserDay / 2
	maxUnreadReadFailures     = 3
	unreadPushJitter          = 5 * time.Minute
)

// unreadPushState is what the pushes of a user's unread count wait on:
// reads, the read cursors moved since they were pushed, the latest of each
// room by room_id; rooms, those rooms in the order they first moved; and
// looked, when the latest look at the count was.
type unreadPushState struct {
	reads  map[string]pendingRead
	rooms  []string
	looked time.Time
}

// pendingRead is a read cursor waiting to be pushed: its read_message_id,
// and how many of its pushes failed at the endpoint.
type pendingRead struct {
	messageID string
	failures  int
}

// pushesUnread reports whether p is a webpush registration with the
// trigger unread.
func pushesUnread(p *pushRegistration) bool {
	return p.Kind == push.WebPush && p.Triggers&push.Unread != 0
}

// unreadMayChangeLocked holds a look at u's unread count, to push it to u's
// registrations with the trigger unread, if u has any and none is held.
func (s *Server) unreadMayChangeLocked(u *userState) {
	if s.config.DisablePush || s.closed || !s.pushes.Any(u.id, pushesUnread) {
		return
	}
	s.users.ScheduleUnread(u, max(unreadPushDelay, time.Until(u.unreadPush.looked.Add(unreadPushInterval))))
}

// readMovedLocked notes that u's read cursor in room roomID moved to
// messageID (§4.6), to push it to u's registrations with the trigger
// unread (§4.9.3), and holds a look at u's count.
func (s *Server) readMovedLocked(u *userState, roomID, messageID string) {
	if s.config.DisablePush || !s.pushes.Any(u.id, pushesUnread) {
		return
	}
	u.unreadPush.add(roomID, pendingRead{messageID: messageID})
	s.unreadMayChangeLocked(u)
}

// add makes read the room's pending cursor, after the rooms pending
// before it.
func (state *unreadPushState) add(roomID string, read pendingRead) {
	if state.reads == nil {
		state.reads = make(map[string]pendingRead)
	}
	if _, pending := state.reads[roomID]; !pending {
		state.rooms = append(state.rooms, roomID)
	}
	state.reads[roomID] = read
}

// readSettledLocked follows a push of u's read cursor in a room, read,
// once its delivery settled with status (deliverPushLocked). One the
// endpoint did not accept waits for the next look again, unless the room
// has a cursor pending or the user's cursor there moved since, which goes
// in its stead, or the registration is gone (404 or 410), or the
// endpoint failed it maxUnreadReadFailures times: a push dropped before it
// reached the endpoint, for a bound on the deliveries waiting, always
// waits again.
func (s *Server) readSettledLocked(u *userState, read pendingRead, roomID string, status int) {
	if pushAccepted(status) || status == http.StatusNotFound || status == http.StatusGone || s.users.Get(u.id) != u {
		return
	}
	if status != webpush.Dropped {
		if read.failures++; read.failures >= maxUnreadReadFailures {
			return
		}
	}
	r := s.rooms.Get(roomID)
	if r == nil {
		return
	}
	if cursor, _ := r.Read(u.id); cursor.MessageID != read.messageID {
		return
	}
	if _, pending := u.unreadPush.reads[roomID]; pending {
		return
	}
	u.unreadPush.add(roomID, read)
	s.unreadMayChangeLocked(u)
}

// unreadDue pushes u's unread count when its look comes (users.Timers),
// unless it was canceled since.
func (s *Server) unreadDue(u *userState) {
	s.mu.Lock()
	defer s.unlock()
	if s.closed || !s.users.ReleaseUnread(u) {
		return
	}
	s.pushUnreadLocked(u, time.Now())
}

// pushUnreadLocked pushes u's unread count, and the read cursors that
// moved, to u's live registrations with the trigger unread, as the
// constants above say.
func (s *Server) pushUnreadLocked(u *userState, now time.Time) {
	s.expirePushesLocked(u, now)
	var targets []*pushRegistration
	for _, p := range s.pushes.Of(u.id) {
		if pushesUnread(p) {
			targets = append(targets, p)
		}
	}
	state := &u.unreadPush
	if len(targets) == 0 || s.config.DisablePush {
		*state = unreadPushState{looked: state.looked}
		return
	}
	state.looked = now
	if u.pushDay.Count(now) >= maxUnreadPushesPerUserDay {
		if len(state.rooms) > 0 {
			// Spread over unreadPushJitter, so that the users held back do
			// not all push at midnight.
			tomorrow := now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
			s.users.ScheduleUnread(u, tomorrow.Sub(now)+rand.N(unreadPushJitter))
		}
		return
	}
	count := s.unreadLocked(u, now)
	// Each registration gets the same reads: their pushes in all stay
	// within unreadPushesPerLook, but for one read each.
	n := min(len(state.rooms), max(1, unreadPushesPerLook/len(targets)))
	rooms := slices.Clone(state.rooms[:n])
	reads := make([]pendingRead, n)
	for i, roomID := range rooms {
		reads[i] = state.reads[roomID]
		delete(state.reads, roomID)
	}
	state.rooms = slices.Delete(state.rooms, 0, n)
	for _, p := range targets {
		if len(reads) == 0 && p.UnreadSent && p.Unread == count {
			continue
		}
		// A registration has the count once a push of it is accepted; one
		// dropped before it reached the endpoint is looked at again.
		settled := func(status int) {
			switch {
			case pushAccepted(status):
				p.Unread, p.UnreadSent = count, true
			case status == webpush.Dropped && s.pushes.Get(p.User, p.URL) == p:
				s.unreadMayChangeLocked(u)
			}
		}
		if len(reads) == 0 {
			s.deliverPushLocked(p, unreadPayload(p.PushID, count, nil), "normal", settled)
		}
		for i, read := range reads {
			payload := unreadPayload(p.PushID, count, &pushRead{RoomID: rooms[i], ReadMessageID: read.messageID})
			s.deliverPushLocked(p, payload, "normal", func(status int) {
				settled(status)
				s.readSettledLocked(u, read, rooms[i], status)
			})
		}
	}
	if len(state.rooms) > 0 {
		s.users.ScheduleUnread(u, unreadPushInterval)
	}
}
