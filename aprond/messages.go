package aprond

import (
	"encoding/json/jsontext"
	"fmt"
	"maps"
	"slices"
	"time"

	"golang.org/x/time/rate"

	"github.com/apron-chat/apron-server-go/apron"
	emojiext "github.com/apron-chat/apron-server-go/apron/ext/emoji"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/aprond/internal/messages"
	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/aprond/internal/rooms"
)

// messageState is a message as the rooms module keeps it (rooms.Message):
// its room, sender, snapshots, and reaction sets; with what the server
// keeps of it beyond them. It is the rooms.MessageHolder of the server's
// rooms.Table, which keeps it by message_id.
type messageState struct {
	*rooms.Message
	// cached is what push counting reads of the current snapshot, decoded
	// once; nil until read, and after a new snapshot.
	cached *messageInfo
	// pushHeld is set while the push of a new message waits for its live
	// append text to end (§4.8.5).
	pushHeld bool
}

// holdMessage is the state the server keeps of a new or restored message.
func holdMessage(m *rooms.Message) *messageState { return &messageState{Message: m} }

// messageInfo is what unread counts (§4.9) read of a message's current
// snapshot.
type messageInfo struct {
	deleted  bool
	mentions []string
	replyTo  string
}

// info returns what unread counts read of the current snapshot, which it
// caches: it is called with s.mu held for writing.
func (m *messageState) info() *messageInfo {
	if m.cached == nil {
		snapshot := m.Current()
		m.cached = &messageInfo{deleted: snapshot.Deleted, mentions: snapshot.Mentions(), replyTo: snapshot.ReplyID()}
	}
	return m.cached
}

// saveMessage creates a message (no message_id) or saves an existing one
// (§4.4): every client field is replaced by the submitted state. Without
// room_id the message goes to the default room (§3.5). A save naming a
// different room_id moves the message; the snapshot is logged in and
// broadcast to both rooms, followed by a reactions record in the destination
// when the message has reactions. The broadcasts precede the result (§1),
// so a sender who has joined receives a new upload's pending snapshot before
// the result carrying its write URL. Posting does not join the room
// (§4.2.2): a poster who has not joined gets only the result. A new message
// with no text and no embeds is invalid_params (§3.5.1). A new message is a
// save with no message_id, as backend.Message makes it.
//
// The extensions decide on an edit (Editor, Registrar.FilterMessage)
// outside s.mu, on the message's snapshot as they found it, and the save
// goes only onto that snapshot: if it changed meanwhile, they decide again
// on the new one, up to saveAttempts times in all, and then the save is
// refused, to try again.
func (s *Server) saveMessage(c *client, p apron.EditParams, reply server.Reply[apron.MessageResult]) *Error {
	for attempt := 1; ; attempt++ {
		if stale, err := s.saveOnto(c, p, reply, attempt == saveAttempts); !stale {
			return err
		}
	}
}

// saveAttempts bounds how often a save is made on a message that changes
// while the extensions decide on it: concurrent saves of one message, such
// as a sender's from two connections, each of which merges into the
// snapshot it lands on (§4.4), need a few. The bound stops a filter that
// changes the message it filters from saving without end.
const saveAttempts = 16

// saveOnto is saveMessage once: stale when the snapshot the extensions
// decided on is no longer the message's, which it then leaves as it is,
// unless last, when it refuses the save.
func (s *Server) saveOnto(c *client, p apron.EditParams, reply server.Reply[apron.MessageResult], last bool) (stale bool, err *Error) {
	roomID := s.roomFor(c, p.RoomID)
	messageID, replacing := "", p.MessageID != 0
	if replacing {
		messageID = p.MessageID.String()
	}
	replyID, hasReply := "", !p.ReplyTo.IsZero()
	if hasReply {
		replyID = p.ReplyTo.MessageID.String()
	}
	// package apron/server refuses a deletion without message_id.
	deleted := p.Deleted
	// body is the request's own, kept as typed values throughout, so that
	// what the server does not read, numbers too, is saved as it was sent;
	// nil for a deletion.
	var body *apron.Body
	if !deleted {
		if p.Body.IsZero() {
			return false, apron.Missing("body")
		}
		if err := messages.CheckBody(&p.Body); err != nil {
			return false, err
		}
		body = &p.Body
	}
	extWrite := clientExt(p.Ext)
	// A link's act names the remote message it writes (WithRemote), which
	// the link's index maps to the message here (index.go): key, when the
	// remote message has an ID.
	named, key := namedRemote(c, p.Ext)
	// The save acts as the connection's user, or the user a principal
	// acts as (actingClient), throughout. The extensions see what is saved,
	// outside s.mu: the Editor decides whether a user who is not the
	// message's sender may save its text, and the filters may change the
	// save or refuse it (Registrar.FilterMessage).
	var draft *Draft
	var filters []extensionFilter
	other := false
	s.mu.RLock()
	u := c.user
	// A post of a remote message the index has is a resend: it is answered
	// with the message posted before, without running filters again.
	if replayed, err := s.replayLocked(u, roomID, key, replacing); replayed != 0 || err != nil {
		s.mu.RUnlock()
		if err != nil {
			return false, err
		}
		_ = reply.Send(apron.MessageResult{MessageID: replayed})
		return false, nil
	}
	if !deleted {
		// The draft's own body, which the filters may change in place, and
		// which runFilters compares with the request's; and, for an edit,
		// which may be made again from the request, its own ext.
		draft = &Draft{RoomID: roomID, MessageID: p.MessageID, ReplyTo: p.ReplyTo.MessageID, Body: cloneBody(*body), ext: extWrite}
		if replacing {
			draft.ext = maps.Clone(extWrite)
		}
		filters, other = s.draftLocked(u, draft)
	}
	s.mu.RUnlock()
	// decided is set when the extensions decided on the snapshot that the
	// draft replaces, and edits when the Editor let the user save another's
	// text.
	decided, edits := draft != nil && draft.record != nil && (other || len(filters) > 0), false
	if draft != nil {
		request := body
		if other {
			request, filters = nil, nil
			if m, ok := decodeMessageRecord(draft.current); ok && !m.Deleted {
				// The message's room, reply, and body, with the request's
				// text alone, and no ext write.
				draft.ReplyTo, draft.ext = m.ReplyTo.MessageID, nil
				draft.Body = withText(cloneBody(m.Body), draft.Body)
				if s.editor.CanEdit(s.requestContext(c), draft.By, m) {
					edits, filters = true, s.filters
				}
			}
		}
		if err := s.runFilters(c, filters, draft, request); err != nil {
			return false, err
		}
		body, extWrite = &draft.Body, draft.ext
	}

	s.lockAs(c)
	defer s.unlock()
	if c.conn.Closing() {
		return false, connectionClosing()
	}
	if replayed, err := s.replayLocked(u, roomID, key, replacing); replayed != 0 || err != nil {
		if err != nil {
			return false, err
		}
		_ = reply.Send(apron.MessageResult{MessageID: replayed})
		return false, nil
	}
	if !replacing {
		// A post that its limits refuse joins nothing: they are taken
		// below, once the post passes the rest.
		if err := s.postRefusalLocked(c); err != nil {
			return false, err
		}
		if err := s.autoJoinLocked(c, roomID); err != nil {
			return false, err
		}
	}
	destination := s.visibleRoomLocked(u, roomID)
	if destination == nil {
		return false, invalidParams("Unknown room %q", roomID)
	}
	if !s.permitsLocked(u, CapWrite) {
		return false, s.refusedLocked(u, writeRefusal(destination))
	}
	from := u.from()
	var current *messageState
	// textOnly is set for a save of another's text, which the Editor lets
	// the user make, and which changes only body.text.
	textOnly := false
	if replacing {
		current = s.visibleMessageLocked(u, messageID)
		if current == nil {
			return false, invalidParams("Unknown message %q", messageID)
		}
		// The extensions decided on the message as it was: it changed
		// since.
		if records := current.Records(); decided && records[len(records)-1] != draft.record {
			if !last {
				return true, nil
			}
			return false, &Error{Code: CodeDenied, Message: "The message changed while it was saved; try again"}
		}
		// An admin or moderator deletes any message it sees, as it removes
		// people from rooms (CapDeleteMessages); edits and moves stay the
		// author's.
		moderating := deleted && s.permitsLocked(u, CapDeleteMessages)
		if current.Owner() != u.id && !moderating {
			if !edits {
				return false, &Error{Code: CodeDenied, Message: "Only the author may edit, move, or delete this message"}
			}
			// Live text is still writing into body.text (§4.8.5).
			if hasLiveAppend(current.Current()) {
				return false, &Error{Code: CodeDenied, Message: "The message's text is still being written"}
			}
			// The save keeps every other field, so it neither moves the
			// message nor changes what it replies to.
			textOnly = true
			destination = s.rooms.Get(current.RoomID())
			roomID = destination.ID()
			hasReply = false
		}
		// A move snapshot is logged in both rooms and names both, so a
		// message may not move to a room that some who see its room cannot
		// see, such as a private room: the move would show them its room_id
		// and the message. Nor may it move across the edge of the rooms a
		// tier's users see, either way (tierRevealsLocked), as into or out
		// of lobby mode's Lobby.
		switch source := s.rooms.Get(current.RoomID()); {
		case source == destination:
		case s.revealsLocked(source, destination):
			return false, &Error{Code: CodeDenied, Message: "A message cannot move to a room that fewer people can see"}
		case s.tierRevealsLocked(destination, source):
			return false, &Error{Code: CodeDenied, Message: "A message cannot move to a room that people who cannot see its room see"}
		}
		from = current.From()
		// An edit that names a remote ID alone keeps the remote room the
		// message has.
		if key != (rooms.RemoteID{}) && named.RoomID == "" {
			if stored, _ := remote.Of(current.Current().Ext); stored.Server != "" {
				key.Room = stored.RoomID
			}
		}
		if other := s.remoteMessageLocked(key); other != nil && other != current {
			return false, invalidParams("The remote message %s of %s is message %s here", named.MessageID, named.RoomID, other.ID())
		}
	}
	if hasReply {
		target := s.visibleMessageLocked(u, replyID)
		if target == nil || (replacing && replyID == messageID) {
			return false, invalidParams("reply_to must name another existing message")
		}
		// A reply names its target's message_id to everyone who sees the
		// reply, so it may not name a message some of them cannot see.
		if s.revealsLocked(destination, s.rooms.Get(target.RoomID())) {
			return false, &Error{Code: CodeDenied, Message: "A reply cannot quote a message that fewer people can see"}
		}
	}
	// previous is the snapshot the save replaces.
	var previous *roomlog.Message
	if current != nil {
		previous = current.Current()
	}
	if textOnly {
		shared := sharedTextBody(previous, *body)
		body = &shared
		// The rest of the body is the sender's: the whole stays a body that
		// its sender can send back in one frame (ReadLimit).
		if encodedSize(body) > int(s.config.ReadLimit) {
			return false, &Error{Code: CodeTooLarge, Message: "The message would be too large to send back"}
		}
		replyID = previous.ReplyID()
		hasReply = replyID != ""
	}
	// ext merges into the current snapshot's, and the limit applies to the
	// result: one over it is too_large and changes nothing (§4.12). A
	// creation, and a save onto a tombstone, merges into an empty ext, and a
	// save with deleted: true drops it (§4.12).
	var ext extObject
	// A tombstone has no ext, remote (ext:remote) included: the message
	// index keeps where the message came from (Link.Find).
	if !deleted {
		var kept extObject
		if previous != nil && !previous.Deleted {
			kept = previous.Ext
		}
		// A save of another's text writes only what the filters set
		// (Draft.SetExt).
		ext = mergeExt(kept, extWrite)
		// ext:remote: what a link saves of its own, as a remote user or as
		// a person who granted it, carries the remote it is from, which
		// the server sets (remoteOf); its save of another's shared text
		// leaves the author's remote as it was.
		if !textOnly {
			if origin, ok := remoteOf(c, u, previous, named); ok {
				ext = stampRemote(ext, origin)
			}
		}
		if err := messages.CheckExt(ext); err != nil {
			return false, err
		}
	}
	if !replacing {
		if !body.HasContent() {
			return false, invalidParams("A new message needs text or embeds")
		}
		if err := s.admitPostLocked(u); err != nil {
			return false, err
		}
		if err := s.admitLinkPostLocked(c); err != nil {
			return false, err
		}
	}

	logID := s.log.NextID()
	if !replacing {
		messageID = formatID(logID)
	}
	// Embeds are resolved last: a new upload, terminal, or append embed
	// reserves a write.
	var written []apron.EmbedWrite
	// A save of another's text keeps the embeds as they are stored: it
	// starts no upload or live text, and releases none.
	if body != nil && !textOnly {
		var embeds []jsontext.Value
		var err *Error
		copying := c.delegation.link() != "" && s.mirrorsLocked(c.delegation.link(), destination)
		embeds, written, err = s.resolveEmbedsLocked(c, u, messageID, previous, body, copying)
		if err != nil {
			return false, err
		}
		// body was decoded for this request, so it is the snapshot's own.
		if body.Embeds = embeds; len(embeds) == 0 {
			body.Omit(apron.BodyEmbeds)
		}
		if c.delegation.link() != "" && !s.federatedLocked(c.delegation.link(), destination) {
			s.linkMentionsLocked(body, destination)
		}
	}
	s.releaseEmbedsLocked(previous, body)

	snapshot := &roomlog.Message{MessageID: messageID, LogID: formatID(logID), RoomID: roomID, From: from, Deleted: deleted, Ext: ext}
	if !deleted {
		snapshot.Body = &roomlog.Body{Body: *body}
	}
	if hasReply {
		snapshot.ReplyTo = &roomlog.Ref{MessageID: replyID}
	}

	if current == nil {
		current = s.rooms.NewMessage(messageID, from, u.id)
	}
	source := current.RoomID()
	moved := s.commitSnapshotLocked(current, snapshot, logID)
	if deleted {
		s.rooms.Redact(current.Message)
	}
	if reactions := current.Reactions(); moved && len(reactions) > 0 {
		// The reactions follow the message into its room.
		record, r := s.rooms.LogReactions(current.Message, reactions)
		s.deliverLocked(rawNotification("reactions", record.Raw), r)
	}
	var movedFrom *roomState
	if moved {
		movedFrom = s.rooms.Get(source)
	}
	s.messageUnreadLocked(current, previous, movedFrom)
	if !replacing {
		// The author's own message moves their read position (§4.9).
		s.unreadChangedLocked(u, destination.ID())
	}
	if key != (rooms.RemoteID{}) && s.remoteMessageLocked(key) != current {
		// A remote message an edit names, which is not the message's, is
		// the ID the edit got on the network (RemoteEdit).
		entry := rooms.Remote{RemoteID: key}
		if replacing && previous != nil && !previous.Deleted {
			entry.Kind = string(RemoteEdit)
		}
		s.indexRemoteLocked(current, entry)
	}
	saved := current.Current()
	switch {
	case !replacing && withoutPush(c.request):
		// A post that the extension backfills, such as history the
		// network kept while the bridge was down, pushes nothing.
	case !replacing:
		s.wakeNewLocked(current, saved)
	case current.pushHeld:
		// A save that ends the live append text sends the held push.
		if deleted || !hasLiveAppend(saved) {
			s.releasePushLocked(current)
		}
	default:
		s.wakeLocked(current, saved, previous)
	}
	result := apron.MessageResult{MessageID: apron.LogID(logID)}
	if replacing {
		result.MessageID = p.MessageID
	}
	result.Embeds = written
	_ = reply.Send(result)
	return false, nil
}

// commitSnapshotLocked logs a message snapshot (rooms.Table.Snapshot) and
// delivers it to the rooms whose logs hold it: the message's, and for a
// move the previous one too. It reports whether the snapshot moved the
// message.
func (s *Server) commitSnapshotLocked(m *messageState, snapshot *roomlog.Message, logID int64) bool {
	s.mustHoldLock()
	record, rooms, moved := s.rooms.Snapshot(m.Message, snapshot, logID)
	m.cached = nil
	s.deliverLocked(rawNotification("message", record.Raw), rooms...)
	return moved
}

// republishLocked publishes a server-made snapshot of a message, such as a
// finished upload or live text (§4.8.3): edit rewrites a copy of the
// current body, and nothing is published when it reports no change.
func (s *Server) republishLocked(m *messageState, edit func(body *roomlog.Body) bool) {
	snapshot := m.Current()
	if snapshot.Body == nil || snapshot.Deleted {
		return
	}
	if !edit(snapshot.Body) {
		return
	}
	logID := s.log.NextID()
	snapshot.LogID = formatID(logID)
	// It names the link whose act wrote the message, if any, as the
	// message's own snapshots do (Event.Link).
	records := m.Records()
	s.writingAsLocked(records[len(records)-1].Link, func() { s.commitSnapshotLocked(m, snapshot, logID) })
}

// admitPostLocked applies MessagesPerMinute to new messages, room_set,
// /avatar, and /emoji add: each user may send a burst of
// MessagesPerMinute, refilled evenly over a minute.
func (s *Server) admitPostLocked(u *userState) *Error {
	limit := s.config.MessagesPerMinute
	if limit <= 0 {
		return nil
	}
	if u.posts == nil {
		u.posts = rate.NewLimiter(rate.Every(time.Minute/time.Duration(limit)), limit)
	}
	now := time.Now()
	reservation := u.posts.ReserveN(now, 1)
	if delay := reservation.DelayFrom(now); delay > 0 {
		reservation.CancelAt(now)
		return RetryAfter("Too many messages; slow down", delay)
	}
	return nil
}

const (
	// Each user may make actionBurst changes at once that are logged or
	// sent to others but are not posts: reaction sets, joins and leaves,
	// profile edits, and typing. They refill one every actionRefill.
	actionBurst  = 120
	actionRefill = 500 * time.Millisecond
)

// admitActionLocked applies the user's limit on such changes, across all of
// their connections, so that toggling a reaction or a membership in a loop
// cannot grow every room's log and broadcast to its members without end.
// Beyond it the request is retry_after and changes nothing.
func admitActionLocked(u *userState) *Error {
	if u.actions == nil {
		u.actions = rate.NewLimiter(rate.Every(actionRefill), actionBurst)
	}
	now := time.Now()
	reservation := u.actions.ReserveN(now, 1)
	if delay := reservation.DelayFrom(now); delay > 0 {
		reservation.CancelAt(now)
		return RetryAfter("Too many changes; slow down", delay)
	}
	return nil
}

// react replaces the caller's complete reaction set on one message
// (§4.7). Entries are kept fully qualified, and duplicates collapse; an
// unchanged set logs nothing. The broadcast precedes the result (§1).
func (s *Server) react(c *client, p apron.ReactionsParams, reply server.Reply[apron.OK]) *Error {
	messageID := p.MessageID.String()
	emojis, err := messages.Emojis(p.Emojis)
	if err != nil {
		return err
	}
	s.lockAs(c)
	defer s.unlock()
	u := c.user
	if m := s.rooms.Message(messageID); m != nil {
		if err := s.autoJoinLocked(c, m.RoomID()); err != nil {
			return err
		}
	}
	m := s.visibleMessageLocked(u, messageID)
	if m == nil {
		return invalidParams("Unknown message %q", messageID)
	}
	if r := s.rooms.Get(m.RoomID()); !s.permitsLocked(u, CapWrite) {
		return s.refusedLocked(u, writeRefusal(r))
	}
	if on, ok := reactDelta(c.request); ok && len(emojis) == 1 {
		// Actor.React's change of one emoji, to the set stored now.
		emoji, current := emojis[0], m.Emojis(u.id)
		switch has := slices.Contains(current, emoji); {
		case on && !has:
			emojis = append(slices.Clone(current), emoji)
		case !on && has:
			emojis = slices.DeleteFunc(slices.Clone(current), func(e string) bool { return e == emoji })
		default:
			emojis = slices.Clone(current)
		}
		if len(emojis) > messages.MaxDistinctEmoji {
			return Denied(fmt.Sprintf("At most %d distinct emoji per message", messages.MaxDistinctEmoji))
		}
	}
	// A key must be a custom emoji (ext:emoji), unless the set has it
	// already, so that a removed one does not keep the user from changing
	// the rest of their set.
	for _, emoji := range emojis {
		if emojiext.ValidKey(emoji) && s.emoji.Get(emoji) == nil && !slices.Contains(m.Emojis(u.id), emoji) {
			return invalidParams("Unknown custom emoji %s", emoji)
		}
	}
	if !m.SameEmojis(u.id, emojis) {
		if err := admitActionLocked(u); err != nil {
			return err
		}
		// The set before the change, which the filter emojis of the
		// trigger reactions reads (ext:push_filters).
		before := slices.Clone(m.Emojis(u.id))
		record, r := s.rooms.React(m.Message, u.from(), emojis)
		s.deliverLocked(rawNotification("reactions", record.Raw), r)
		s.webhookReactionLocked(u, m, before, emojis, record)
	}
	_ = reply.Send(apron.OK{})
	return nil
}
