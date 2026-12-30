package federation

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/aprond"
)

// Applying the owner's records. Records flow one way, from the owner to
// the mirror: each is written into the mirror room through the mirror's
// link to the owner, as the owner's users' remote users here, and as this
// server's own users for what they wrote, which the owner's records of
// their remote users there are, each a copy that names the owner's room
// and message (ext.remote), which the link's index keys it by (Link.Find).
// A record read again, after a close or a crash, changes nothing: a copy
// is posted once, and a snapshot or a reactions record older than the
// one applied is skipped.
//
// The owner is trusted with its own users, not with this server's: the
// link applies as this server's user only a message, a save, or a
// reactions set the user sent through it (Link.ApplyAs, whose grants
// outlive a restart here), and changes a copy only as its author, so that
// the owner's record of this server's user that the user did not send, or
// of another's copy, is left out, logged, and not taken as seen; the
// owner's moderator's deletion of the user's copy applies.

// record is one record of the owner's log, of a history page or live.
type record struct {
	logID      apron.LogID
	message    *apron.Message
	reactions  *apron.Reactions
	room       *apron.Room
	membership *apron.Membership
}

// source is where a record came from, which says which shares take it
// (mirror.takes), and whether its copy sends pushes.
type source int

const (
	// live is a record that arrived as the owner logged it.
	live source = iota
	// missed is one from the history since the mirror's last connection.
	missed
	// again is one from history that the mirror passed already.
	again
)

// applyPage applies a history page's records in log_id order across its
// arrays, so that a thread exists before its messages, and a message
// before its reactions.
func (m *mirror) applyPage(ctx context.Context, page apron.HistoryResult, from source) error {
	var records []record
	for i := range page.Rooms {
		records = append(records, record{logID: page.Rooms[i].LogID, room: &page.Rooms[i]})
	}
	for i := range page.Messages {
		records = append(records, record{logID: page.Messages[i].LogID, message: &page.Messages[i]})
	}
	for i := range page.Reactions {
		records = append(records, record{logID: page.Reactions[i].LogID, reactions: &page.Reactions[i]})
	}
	for i := range page.Memberships {
		records = append(records, record{logID: page.Memberships[i].LogID, membership: &page.Memberships[i]})
	}
	slices.SortStableFunc(records, func(a, b record) int { return cmp.Compare(a.logID, b.logID) })
	for _, r := range records {
		if err := m.apply(ctx, r, from); err != nil {
			return err
		}
	}
	return nil
}

// applyFrame applies a frame the owner sent live, past the mirror's place.
// later are those that arrived after it.
func (m *mirror) applyFrame(ctx context.Context, q *frameQueue, next queued, later []queued) error {
	head, err := next.frame.Head()
	if err != nil || head.Method == "" {
		return nil
	}
	through := m.position()
	switch head.Method {
	case "message":
		var msg apron.Message
		if json.Unmarshal(head.Params, &msg) != nil || msg.MessageID == 0 || msg.LogID <= through {
			return nil
		}
		return m.applyAndAdvance(ctx, record{logID: msg.LogID, message: &msg})
	case "reactions":
		var r apron.Reactions
		if json.Unmarshal(head.Params, &r) != nil || r.LogID <= through {
			return nil
		}
		return m.applyAndAdvance(ctx, record{logID: r.LogID, reactions: &r})
	case "room_update":
		var update apron.RoomUpdate
		if json.Unmarshal(head.Params, &update) != nil {
			return nil
		}
		users := usersByID(update.Users)
		for _, left := range update.Left {
			back := joinsAgain(left.RoomID, later)
			q.moved[left.RoomID] = moved{seq: next.seq, joined: back}
			s, ok := m.share(left.RoomID)
			switch {
			case !ok:
			case back:
				if err := m.lacks(s); err != nil {
					return err
				}
			case m.revoked():
				// The link's own leave, as /remote revoke here forgot the
				// token (forgetToken): the share stays, for a new /remote
				// connect, whose invite has the link join the room again.
			default:
				m.stop(s, m.stoppedBy())
			}
		}
		for i := range update.Joined {
			q.moved[update.Joined[i].RoomID] = moved{seq: next.seq, joined: true}
			if err := m.joinedRoom(ctx, update.Joined[i], users); err != nil {
				return err
			}
		}
		for i := range update.Updated {
			// One that waited while the mirror read the log, which has a later
			// one, would undo that.
			if update.Updated[i].LogID <= through {
				continue
			}
			if err := m.applyAndAdvance(ctx, record{logID: update.Updated[i].LogID, room: &update.Updated[i].Room}); err != nil {
				return err
			}
		}
		for i := range update.Memberships {
			if update.Memberships[i].LogID <= through {
				continue
			}
			if err := m.applyAndAdvance(ctx, record{logID: update.Memberships[i].LogID, membership: &update.Memberships[i]}); err != nil {
				return err
			}
		}
	case "user":
		var update apron.UserUpdate
		if json.Unmarshal(head.Params, &update) == nil && update.New.UserID != "" {
			q.renamed[update.New.UserID] = renamed{next.seq, update.New.User}
			m.rename(ctx, update.New.User)
		}
	}
	return nil
}

// joinsAgain reports whether the link, which left the owner's room, joined
// it again by one of the frames that arrived later: its mirror room then
// goes on, as when both were before the mirror connected.
func joinsAgain(room string, later []queued) bool {
	for _, next := range later {
		if next.list != nil {
			continue
		}
		head, err := next.frame.Head()
		var update struct {
			Joined []apron.RoomRef `json:"joined"`
		}
		if err == nil && head.Method == "room_update" && json.Unmarshal(head.Params, &update) == nil && slices.Contains(update.Joined, apron.RoomRef{RoomID: room}) {
			return true
		}
	}
	return false
}

// applyAndAdvance applies a live record, and moves the mirror's place.
func (m *mirror) applyAndAdvance(ctx context.Context, r record) error {
	if err := m.apply(ctx, r, live); err != nil {
		return err
	}
	return m.advance(r.logID)
}

// joinedRoom follows the link joining a room: a thread of a mirror room,
// or of a mirror thread, gets its mirror thread, with the members the
// room_update lists, which carry its creator, who joined before the link;
// and one that is mirrored already, as the link was out of it for a moment,
// goes on, with what it missed.
func (m *mirror) joinedRoom(ctx context.Context, view apron.RoomView, users map[string]apron.User) error {
	if s, ok := m.share(view.RoomID); ok {
		if s.State == shareListing {
			// The list fills it.
			m.wakeUp()
			return nil
		}
		if _, err := m.seed(ctx, s, view.Members, users, time.Time{}); err != nil {
			return err
		}
		return m.lacks(s)
	}
	parent, ok := m.share(view.ParentRoomID)
	if !ok || view.Private {
		return nil
	}
	// From its joining on, which the mirror's place may be past by now, as it
	// read the log while the frame waited. What the mirror copied before, if the
	// link was in it then, is in the mirror thread that stopped.
	start := view.LatestLogID
	m.f.mu.Lock()
	look := m.look
	if look == 0 || start == 0 {
		start = max(start, m.sinceLocked())
	}
	m.f.mu.Unlock()
	if look != 0 && start < parent.Start {
		// Its room was connected since, and comes up from later on than this
		// record, which may lack what changed in the thread before that. The
		// list to come has it as it is then.
		return nil
	}
	return m.makeThread(ctx, view, parent, start, users)
}

// apply applies one record of the owner's. A write this server refuses,
// such as a copy in a mirror room the link no longer acts in, is logged
// and skipped (skipRefusal).
func (m *mirror) apply(ctx context.Context, r record, from source) error {
	var err error
	switch {
	case r.message != nil:
		err = m.applyMessage(ctx, *r.message, from)
	case r.reactions != nil:
		err = m.applyReactions(ctx, *r.reactions, from)
	case r.room != nil:
		err = m.applyRoom(ctx, *r.room, from)
	case r.membership != nil:
		err = m.applyMembership(ctx, *r.membership, from)
	}
	return m.skipRefusal(err, "a record of the owner's")
}

// skipRefusal logs and drops an error of a write of the mirror's here that
// it would get again, and returns one that may pass, or the server's end,
// which ends the session: the next one applies the record again. So a record
// that this server can never take, such as a thread with a title longer than
// it allows, does not hold back every record after it.
func (m *mirror) skipRefusal(err error, what string) error {
	e, isError := errors.AsType[*apron.Error](err)
	switch {
	case err == nil:
		return nil
	case isError && (e.Code == apron.CodeRetryAfter || e.Code == apron.CodeInternalError),
		errors.Is(err, aprond.ErrServerClosed), errors.Is(err, aprond.ErrStoreFailed), errors.Is(err, apron.ErrClosed),
		errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	}
	m.f.host.Logger().Warn("the mirror skips "+what+" this server refused", "owner", m.p.address, "error", err)
	return nil
}

// ---- Users ----

// ownUser reports whether the owner's user u is this server's own, which
// the owner writes as its remote user, and which user here it is: by
// ext.remote, or, for a user object without it, by the form of its
// user_id.
func (m *mirror) ownUser(u apron.User) (string, bool) {
	if origin, _ := remote.Of(u.Ext); origin.Server != "" {
		if origin.Server == m.f.self && origin.Via == "" && origin.UserID != "" {
			return origin.UserID, true
		}
		return "", false
	}
	if id, ok := strings.CutSuffix(u.UserID, "@"+m.f.selfHost); ok && id != "" && !strings.Contains(id, "@") {
		return id, true
	}
	return "", false
}

// isLink reports whether a user object of the owner's is a link's
// account, whose ext.remote names a server alone.
func isLink(u apron.User) bool {
	origin, _ := remote.Of(u.Ext)
	return origin.Server != "" && origin.UserID == ""
}

// remoteUser is the Actor here of the owner's user u, and its user_id
// here: a remote user of the owner's user, or of a user it relays from
// another server, made with its name if new. It returns nil for a user it does not write as: a link,
// a system identity, one of this server's own, one whose server the owner
// does not name, or that another link here owns, such as a user of a
// network this server links to itself, and a new one past the link's cap
// on its users.
func (m *mirror) remoteUser(ctx context.Context, u apron.User) (*aprond.Actor, string, error) {
	if strings.HasPrefix(u.UserID, "~") || isLink(u) {
		return nil, "", nil
	}
	if _, own := m.ownUser(u); own {
		return nil, "", nil
	}
	key, ok := m.userKey(u)
	if !ok {
		return nil, "", nil
	}
	options := aprond.RemoteUserOptions{Name: u.Name, Bot: slices.Contains(u.Roles, aprond.RoleBot)}
	// The owner, which this server chose to mirror, is not held to the
	// link's limit on new users, which is its account's (Settings.RemoteUsers);
	// only to its cap.
	actor, err := m.p.link.User(ctx, key, options)
	if errors.Is(err, aprond.ErrMayNotAct) || err != nil && ctx.Err() == nil && !errors.Is(err, aprond.ErrServerClosed) {
		// Such as one past the link's cap on its users
		// (aprond.ErrRemoteUserLimit): what the owner says of it is left
		// out, and the rest applied.
		m.f.host.Logger().Warn("the mirror does not write as a user of the owner's", "owner", m.p.address, "user", u.UserID, "error", err)
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	m.noteUser(u.UserID, actor.UserID())
	if here, ok := m.f.host.User(actor.UserID()); ok && u.Name != "" && here.Name != u.Name {
		if err := actor.SetProfile(ctx, apron.MeParams{Name: apron.To(u.Name)}); err != nil {
			m.f.host.Logger().Warn("renaming a remote user", "user", actor.UserID(), "error", err)
		}
	}
	return actor, actor.UserID(), nil
}

// userKey is the key of the link's remote user of the owner's user u:
// its ID on its server, which the owner names, unless that is the owner.
// It is false for a user of another host whose server the owner does not
// name.
func (m *mirror) userKey(u apron.User) (aprond.RemoteUserKey, bool) {
	key := aprond.RemoteUserKey{ID: u.UserID}
	if origin, _ := remote.Of(u.Ext); origin.Server != "" && origin.UserID != "" {
		key.ID = origin.UserID
		if origin.Server != m.p.address {
			key.Server = origin.Server
		}
	} else if strings.Contains(u.UserID, "@") {
		return aprond.RemoteUserKey{}, false
	}
	return key, true
}

// localAuthor is the user here that the owner's user u is, if there is
// one: this server's own user, or the remote user of the owner's user.
func (m *mirror) localAuthor(u apron.User) (string, bool) {
	if id, own := m.ownUser(u); own {
		return id, true
	}
	if key, ok := m.userKey(u); ok {
		return m.p.link.UserID(key)
	}
	return "", false
}

// actorOf is the Actor of the user here that wrote, or reacted as, the
// owner's user u, and whether it is this server's own user: the owner's
// user's remote user; or this server's own, which applies only what the
// mirror sent for the user (Link.ApplyAs), so that the owner does not
// write as this server's users.
func (m *mirror) actorOf(ctx context.Context, u apron.User) (*aprond.Actor, bool, error) {
	if id, own := m.ownUser(u); own {
		if _, ok := m.f.host.User(id); !ok {
			return nil, true, nil
		}
		m.noteUser(u.UserID, id)
		actor, err := m.p.link.ApplyAs(ctx, id)
		if errors.Is(err, aprond.ErrMayNotAct) {
			m.leftOut(id, "a record of a user it cannot apply", err)
			return nil, true, nil
		}
		return actor, true, err
	}
	actor, _, err := m.remoteUser(ctx, u)
	return actor, false, err
}

// leftOut logs a record of this server's own user that the mirror leaves
// out of the mirror room: one it did not send, or of a message of
// another's.
func (m *mirror) leftOut(userID, what string, err error) {
	m.f.host.Logger().Info("the mirror leaves out "+what+": the owner's record of this server's user, which it did not send", "owner", m.p.address, "user", userID, "error", err)
}

// notApplied reports whether err is the server's refusal of what an
// ApplyAs Actor may not apply (Link.ApplyAs).
func notApplied(err error) bool {
	e, ok := errors.AsType[*apron.Error](err)
	return ok && e.Code == apron.CodeDenied
}

// rename follows a user notification of the owner's: a remote user here
// takes the owner's user's new name.
func (m *mirror) rename(ctx context.Context, u apron.User) {
	if u.Name == "" {
		return
	}
	if _, ok := m.localOf(u.UserID); ok {
		if _, _, err := m.remoteUser(ctx, u); err != nil {
			m.f.host.Logger().Warn("renaming a remote user", "user", u.UserID, "error", err)
		}
	}
}

// renameListed follows the owner's list of the link's rooms (applyList),
// whose users are as the owner has them now: a remote user here whose
// name differs takes the owner's, as the user notification of a rename
// said, which the mirror missed when its connection was closed, as while
// it slept: the owner's webhook wakes it for records alone, and a rename
// is none.
func (m *mirror) renameListed(ctx context.Context, users map[string]apron.User) {
	for _, u := range users {
		if u.Name == "" || strings.HasPrefix(u.UserID, "~") || isLink(u) {
			continue
		}
		if _, own := m.ownUser(u); own {
			continue
		}
		key, ok := m.userKey(u)
		if !ok {
			continue
		}
		id, ours := m.p.link.UserID(key)
		if !ours {
			continue
		}
		if here, ok := m.f.host.User(id); !ok || here.Name == u.Name {
			continue
		}
		if _, _, err := m.remoteUser(ctx, u); err != nil {
			m.f.host.Logger().Warn("renaming a remote user", "user", u.UserID, "error", err)
		}
	}
}

// ---- Messages ----

// hidden reports whether a copy here is hidden.
func (f *Federation) hidden(id apron.LogID) bool {
	found, _ := f.host.Store().Get(hideKey(id), new(bool))
	return found
}

// copied is what the mirror keeps of a copy: the owner's room that the
// copy is indexed by (Link.Find), the room the message was in when it was
// copied, so that a reply finds it in whatever room; the copy here, whose
// hide goes with it (retained); and the embed_id here of each of the
// owner's embeds it carries, by the owner's, so that a save keeps,
// adds, and removes the same embeds (§4.8.2).
type copied struct {
	Room   string            `json:"room"`
	Copy   apron.LogID       `json:"copy"`
	Embeds map[string]string `json:"embeds,omitempty"`
}

// findCopy is the copy here of the owner's message, by the room it was
// copied in, its room there, or the room it was in, if any.
func (m *mirror) findCopy(id apron.LogID, rooms ...string) (aprond.Linked, bool) {
	var copied copied
	if found, _ := m.f.host.Store().Get(m.copyKey(id), &copied); found {
		rooms = append([]string{copied.Room}, rooms...)
	}
	for _, room := range rooms {
		if room == "" {
			continue
		}
		if linked, ok := m.p.link.Find(room, id.String()); ok {
			return linked, true
		}
	}
	return aprond.Linked{}, false
}

// applyMessage writes a snapshot of the owner's into its mirror room: a
// new message as a copy; a new snapshot of a message copied as a new
// snapshot of the copy, which a move between shared rooms moves, a move
// out of them deletes, and a restore of a deleted message restores; and
// nothing of a copy here that an admin hid. The room it is in takes it; or
// else the room its copy is in, for the copy to go: the owner may not say
// which room it moved out of, as when that one is private (§4.3.1).
func (m *mirror) applyMessage(ctx context.Context, msg apron.Message, from source) error {
	linked, found := m.findCopy(msg.MessageID, msg.RoomID, msg.PrevRoomID)
	dest, shared := m.takes(msg.RoomID, msg.LogID, from)
	if !shared {
		// None is of a room of no copy, or of one that stopped.
		of, _ := m.f.shareOf(linked.RoomID)
		if _, left := m.takes(of.OwnerRoom, msg.LogID, from); !left {
			return nil
		}
	}
	kv := m.f.host.Store()
	seenKey := m.seenKey(msg.MessageID)
	var seen apron.LogID
	if _, err := kv.Get(seenKey, &seen); err != nil {
		return err
	}
	if msg.LogID <= seen {
		return nil
	}
	var err error
	switch {
	case found && m.f.hidden(linked.MessageID):
	case found:
		err = m.changeCopy(ctx, linked, msg, dest, shared)
	case !shared || msg.Deleted:
		// No copy, and none to make: nothing to keep of it, so that the
		// keys the mirror keeps are those of its copies, which go as
		// history retention lets go of them (retained).
		return nil
	default:
		err = m.postCopy(ctx, dest, msg, from == live)
	}
	if errors.Is(err, errLeftOut) {
		// Not seen: a snapshot left out moves no later one aside.
		return nil
	}
	if err != nil {
		return err
	}
	if !shared && !msg.Deleted {
		// Not seen: the room it moved to may be one that is to read this
		// snapshot again (shareReading), and moves the copy there.
		return nil
	}
	return kv.Put(seenKey, msg.LogID)
}

// errLeftOut is a snapshot of the owner's the mirror leaves out
// (mirror.leftOut).
var errLeftOut = errors.New("left out")

// postCopy posts the copy of a new message of the owner's, as its author
// here: its text as its author wrote it, and its embeds as embeds
// (copyEmbeds), which the server keeps as given in a mirror room
// (aprond.WithEmbed). One with nothing complete yet, only live text or a
// pending upload, waits for the snapshot that completes it.
func (m *mirror) postCopy(ctx context.Context, s share, msg apron.Message, live bool) error {
	actor, own, err := m.actorOf(ctx, msg.From)
	if err != nil {
		return err
	}
	if actor == nil {
		return errLeftOut
	}
	mentions := m.localMentions(msg.Body)
	embeds, owners := copyEmbeds(msg.Body, nil, nil)
	if msg.Body.Text == "" && len(embeds) == 0 {
		// Only live text or a pending upload yet: the copy waits for the
		// snapshot that completes it.
		return errLeftOut
	}
	options := []aprond.PostOption{aprond.WithRemote(remote.Ext{RoomID: msg.RoomID, MessageID: msg.MessageID.String(), At: msg.MessageID})}
	for _, embed := range embeds {
		options = append(options, aprond.WithEmbed(embed))
	}
	if msg.Body.Format == apron.Markdown {
		options = append(options, aprond.Markdown())
	}
	if len(mentions) > 0 {
		options = append(options, aprond.Mention(mentions...))
	}
	if !msg.ReplyTo.IsZero() {
		if replied, ok := m.findCopy(msg.ReplyTo.MessageID, msg.RoomID); ok {
			options = append(options, aprond.ReplyTo(replied.MessageID))
		}
	}
	if !live {
		options = append(options, aprond.WithoutPush())
	}
	id, err := actor.Post(ctx, s.MirrorRoom, msg.Body.Text, options...)
	if err != nil {
		if own && notApplied(err) {
			m.leftOut(actor.UserID(), "a new message "+msg.MessageID.String(), err)
			return errLeftOut
		}
		return err
	}
	return m.f.host.Store().Put(m.copyKey(msg.MessageID), copied{Room: msg.RoomID, Copy: id, Embeds: m.embedIDs(id, owners)})
}

// changeCopy applies a new snapshot of a message copied already, as the
// copy's author here, which is the snapshot's: a snapshot of another's
// changes nothing, nor does one of this server's own user, but a
// deletion, that the mirror did not send (Link.ApplyAs).
func (m *mirror) changeCopy(ctx context.Context, linked aprond.Linked, msg apron.Message, dest share, shared bool) error {
	if author, ok := m.localAuthor(msg.From); !ok || author != linked.Author {
		m.f.host.Logger().Info("the mirror leaves out a snapshot of the owner's whose author is not its copy's", "owner", m.p.address, "message", msg.MessageID.String(), "from", msg.From.UserID, "copy_author", linked.Author)
		return errLeftOut
	}
	actor, err := m.p.link.ApplyAs(ctx, linked.Author)
	if err != nil {
		return err
	}
	switch {
	case msg.Deleted || !shared:
		// A move out of the shared rooms deletes the copy.
		if linked.Deleted {
			return nil
		}
		return actor.Delete(ctx, linked.MessageID)
	}
	// The embeds the copy has keep their embed_ids here; the others are
	// new, and those the owner's snapshot has no more go.
	kv := m.f.host.Store()
	var record copied
	if _, err := kv.Get(m.copyKey(msg.MessageID), &record); err != nil {
		return err
	}
	has := make(map[string]bool)
	if current, ok := m.p.link.Message(linked.MessageID); ok {
		for _, raw := range current.Body.Embeds {
			has[embedID(raw)] = true
		}
	}
	embeds, owners := copyEmbeds(msg.Body, record.Embeds, has)
	body := map[string]any{"text": msg.Body.Text}
	if msg.Body.Format != "" {
		body["format"] = msg.Body.Format
	}
	if mentions := m.localMentions(msg.Body); len(mentions) > 0 {
		body["mentions"] = mentions
	}
	if len(embeds) > 0 {
		body["embeds"] = embeds
	}
	params := map[string]any{
		"message_id": linked.MessageID, "room_id": dest.MirrorRoom, "body": body,
		"ext": map[string]any{remote.Key: remote.Ext{RoomID: msg.RoomID, MessageID: msg.MessageID.String(), At: msg.MessageID}},
	}
	if !msg.ReplyTo.IsZero() {
		if replied, ok := m.findCopy(msg.ReplyTo.MessageID, msg.RoomID); ok && replied.MessageID != linked.MessageID {
			params["reply_to"] = map[string]any{"message_id": replied.MessageID}
		}
	}
	if _, err = actor.Call(ctx, "message", params); err != nil {
		if _, own := m.ownUser(msg.From); own && notApplied(err) {
			// A save that this server did not send.
			m.leftOut(linked.Author, "a save of "+msg.MessageID.String(), err)
			return errLeftOut
		}
		return err
	}
	if m.f.hidden(linked.MessageID) {
		// Hidden since applyMessage looked: the save may have restored what
		// the admin or the moderator deleted, and no later one would.
		return actor.Delete(ctx, linked.MessageID)
	}
	if ids := m.embedIDs(linked.MessageID, owners); record.Copy != 0 || len(ids) > 0 {
		record.Embeds = ids
		if record.Copy == 0 {
			// A copy from before the mirror kept its record.
			record.Room, record.Copy = msg.RoomID, linked.MessageID
		}
		return kv.Put(m.copyKey(msg.MessageID), record)
	}
	return nil
}

// localMentions are the users a copy of the owner's body mentions, by
// their IDs here. Its text is as its author wrote it, which clients read
// relative to the author's server.
func (m *mirror) localMentions(body apron.Body) []string {
	return mapMentions(body.Mentions, m.localID)
}

// copyEmbeds are the embeds of a copy of the owner's body: each of its
// embeds as the owner sent it, og and an upload's url, the owner's,
// included, but for its embed_id, which is the copy's here of the same
// embed where ids, the copy's embed_ids by the owner's, has one that the
// copy has, and none for a new one; and owners is the owner's embed_id of
// each. An embed whose content is still to come, a pending upload or live
// text (§4.8.3), waits for the snapshot that completes it: the copy
// carries live text once it ends, in body.text or a terminal's output.
func copyEmbeds(body apron.Body, ids map[string]string, has map[string]bool) (embeds []jsontext.Value, owners []string) {
	for _, raw := range body.Embeds {
		var embed map[string]jsontext.Value
		if !complete(raw) || json.Unmarshal(raw, &embed) != nil {
			continue
		}
		owner := embedID(raw)
		delete(embed, "embed_id")
		delete(embed, "write_url")
		if id := ids[owner]; id != "" && has[id] {
			embed["embed_id"], _ = json.Marshal(id)
		}
		encoded, err := json.Marshal(embed, json.Deterministic(true))
		if err != nil {
			continue
		}
		embeds = append(embeds, encoded)
		owners = append(owners, owner)
	}
	return embeds, owners
}

// complete reports whether an embed's content is all there: no upload
// without url, no append, whose text goes into body.text once it ends
// (§4.8.5), and no terminal without output (§4.8.6).
func complete(raw jsontext.Value) bool {
	var embed struct {
		Kind   string  `json:"kind"`
		URL    *string `json:"url"`
		Output *string `json:"output"`
	}
	if json.Unmarshal(raw, &embed) != nil {
		return false
	}
	switch embed.Kind {
	case "upload":
		return embed.URL != nil
	case "append":
		return false
	case "terminal":
		return embed.Output != nil
	}
	return true
}

// embedID is an embed's embed_id, "" for none.
func embedID(raw jsontext.Value) string {
	var embed struct {
		ID string `json:"embed_id"`
	}
	_ = json.Unmarshal(raw, &embed)
	return embed.ID
}

// embedIDs are the copy's embed_ids by the owner's, of the embeds of the
// copy id here, in the order of owners, the owner's embed_id of each.
func (m *mirror) embedIDs(id apron.LogID, owners []string) map[string]string {
	current, ok := m.p.link.Message(id)
	if !ok {
		return nil
	}
	var ids map[string]string
	for i, raw := range current.Body.Embeds {
		if i < len(owners) && owners[i] != "" {
			if ids == nil {
				ids = make(map[string]string)
			}
			ids[owners[i]] = embedID(raw)
		}
	}
	return ids
}

// mapMentions is the IDs of mentions on the other server, mapID's, each
// once. Text is not changed: the IDs in it are the author's server's.
func mapMentions(mentions []string, mapID func(id string) string) []string {
	var mapped []string
	for _, id := range mentions {
		if id = mapID(id); !slices.Contains(mapped, id) {
			mapped = append(mapped, id)
		}
	}
	return mapped
}

// ---- Reactions ----

// applyReactions applies the owner's reactions record to the copy: the
// set of each user it carries replaces that user's here. A set with a key
// this server refuses, such as a custom emoji it does not have, leaves
// out only that key.
func (m *mirror) applyReactions(ctx context.Context, r apron.Reactions, from source) error {
	if _, ok := m.takes(r.RoomID, r.LogID, from); !ok {
		return nil
	}
	kv := m.f.host.Store()
	seenKey := m.reactionsKey(r.MessageID)
	var seen apron.LogID
	if _, err := kv.Get(seenKey, &seen); err != nil || r.LogID <= seen {
		return err
	}
	linked, found := m.findCopy(r.MessageID, r.RoomID)
	if !found || linked.Deleted || m.f.hidden(linked.MessageID) {
		return nil
	}
	for _, reaction := range r.Reactions {
		actor, own, err := m.actorOf(ctx, reaction.From)
		if err != nil {
			return err
		}
		if actor == nil {
			continue
		}
		if err := setReactions(ctx, actor, linked.MessageID, reaction.Emojis); err != nil {
			if own && notApplied(err) {
				// Only the sets this server sent for its user.
				m.leftOut(actor.UserID(), "a reactions set on "+r.MessageID.String(), err)
				continue
			}
			if err := m.skipRefusal(err, "a reaction set of the owner's"); err != nil {
				return err
			}
		}
	}
	return kv.Put(seenKey, r.LogID)
}

// setReactions sets the actor's reactions to the message to emojis, or, if
// the server refuses the set as invalid, to as many of them as it takes,
// tried one at a time.
func setReactions(ctx context.Context, actor *aprond.Actor, id apron.LogID, emojis []string) error {
	set := func(emojis []string) error {
		_, err := actor.Call(ctx, "reactions", map[string]any{"message_id": id, "emojis": append([]string{}, emojis...)})
		return err
	}
	err := set(emojis)
	if e, ok := errors.AsType[*apron.Error](err); !ok || e.Code != apron.CodeInvalidParams || len(emojis) == 0 {
		return err
	}
	var kept []string
	for _, emoji := range emojis {
		err := set(append(slices.Clone(kept), emoji))
		if err != nil && !refusal(err) {
			return err
		}
		if err == nil {
			kept = append(kept, emoji)
		}
	}
	return set(kept)
}

// ---- Rooms and memberships ----

// applyRoom applies a room record of the owner's: one of a mirror thread's
// sets its title and description; the mirror room keeps its own, and stops
// when it is public and the owner's room became private. One of a thread
// without a mirror thread changes nothing: the link's joining it, or the
// owner's list, says whether it is shared, and with whom. A share takes
// those that arrive whatever its state; and a thread's those read again, one
// of which may be from between the list and its making.
func (m *mirror) applyRoom(ctx context.Context, room apron.Room, from source) error {
	s, ok := m.share(room.RoomID)
	if from == again {
		s, ok = m.takes(room.RoomID, room.LogID, from)
		ok = ok && s.Parent != ""
	}
	if !ok {
		return nil
	}
	if s.Parent == "" {
		m.checkPrivate(s, room.Private)
		return nil
	}
	return m.p.link.UpdateRoom(ctx, s.MirrorRoom, apron.To(room.Title), apron.To(room.Description))
}

// applyMembership copies a membership record of the owner's: the joins
// and leaves of the owner's users, as their remote users here; not those
// of links, nor of this server's own users, whose memberships here are
// this server's, so that the owner's removal of one of them is not copied.
func (m *mirror) applyMembership(ctx context.Context, record apron.Membership, from source) error {
	s, ok := m.takes(record.RoomID, record.LogID, from)
	if !ok {
		return nil
	}
	for _, member := range record.Members {
		actor, _, err := m.remoteUser(ctx, member.User)
		if err != nil {
			return err
		}
		if actor == nil {
			continue
		}
		if member.Joined {
			err = actor.Join(ctx, s.MirrorRoom)
		} else {
			_, err = actor.Call(ctx, "room_leave", apron.RoomLeaveParams{RoomID: s.MirrorRoom})
		}
		if err := m.skipRefusal(err, "a membership of the owner's"); err != nil {
			return err
		}
	}
	return nil
}
