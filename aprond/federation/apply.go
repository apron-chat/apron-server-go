package federation

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/client"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/bridge"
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
// link applies as this server's user only a message, a save with new
// words, or a reactions set the user sent through it (Link.ApplyAs, whose
// grants outlive a restart here), and changes a copy only as its author,
// so that the owner's record of this server's user that the user did not
// send, or of another's copy, is left out, logged, and not taken as seen;
// the owner's moderator's delete, restore, or move of the user's copy,
// without new words, applies.

// record is one record of the owner's log, of a history page or live.
type record struct {
	logID      apron.LogID
	message    *apron.Message
	reactions  *apron.Reactions
	room       *apron.Room
	membership *apron.Membership
}

// applyPage applies a history page's records in log_id order across its
// arrays, so that a thread exists before its messages, and a message
// before its reactions.
func (m *mirror) applyPage(ctx context.Context, page apron.HistoryResult, live bool) error {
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
		if err := m.apply(ctx, r, live); err != nil {
			return err
		}
	}
	return nil
}

// applyFrame applies a frame the owner sent live, past the mirror's place
// but for room records, which keep their log_ids.
func (m *mirror) applyFrame(ctx context.Context, conn *client.Conn, frame apron.Frame) error {
	head, err := frame.Head()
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
			m.stop(ctx, left.RoomID, m.stoppedBy())
		}
		for i := range update.Joined {
			if err := m.joinedRoom(ctx, update.Joined[i], users); err != nil {
				return err
			}
		}
		for i := range update.Updated {
			if err := m.apply(ctx, record{logID: update.Updated[i].LogID, room: &update.Updated[i].Room}, true); err != nil {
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
			m.rename(ctx, update.New.User)
		}
	}
	return nil
}

// applyAndAdvance applies a live record, and moves the mirror's place.
func (m *mirror) applyAndAdvance(ctx context.Context, r record) error {
	if err := m.apply(ctx, r, true); err != nil {
		return err
	}
	return m.advance(r.logID)
}

// joinedRoom follows the link joining a room: a thread of a mirror room,
// or of a mirror thread, gets its mirror thread, with the members the
// room_update lists, which carry its creator, who joined before the link.
func (m *mirror) joinedRoom(ctx context.Context, view apron.RoomView, users map[string]apron.User) error {
	if !view.IsThread() || view.Private {
		return nil
	}
	parent, ok := m.share(view.ParentRoomID)
	if !ok {
		return nil
	}
	_, err := m.makeThread(ctx, view.Room, &parent, 0, view.Members, users)
	return m.skipRefusal(err, "a thread of the owner's")
}

// apply applies one record of the owner's. A write this server refuses,
// such as a copy in a mirror room the link no longer acts in, is logged
// and skipped; any other error ends the session, which reads the record
// again.
func (m *mirror) apply(ctx context.Context, r record, live bool) error {
	var err error
	switch {
	case r.message != nil:
		err = m.applyMessage(ctx, *r.message, live)
	case r.reactions != nil:
		err = m.applyReactions(ctx, *r.reactions)
	case r.room != nil:
		err = m.applyRoom(ctx, *r.room)
	case r.membership != nil:
		err = m.applyMembership(ctx, *r.membership)
	}
	return m.skipRefusal(err, "a record of the owner's")
}

// skipRefusal logs and drops an error this server answered a write of the
// mirror's with, which it would answer again, and returns any other.
func (m *mirror) skipRefusal(err error, what string) error {
	if err == nil {
		return nil
	}
	if e, ok := errors.AsType[*apron.Error](err); ok && e.Code != apron.CodeRetryAfter && e.Code != apron.CodeInternalError || errors.Is(err, aprond.ErrMayNotAct) {
		m.f.host.Logger().Warn("the mirror skips "+what+" this server refused", "owner", m.p.address, "error", err)
		return nil
	}
	return err
}

// ---- Users ----

// ownUser reports whether the owner's user u is this server's own, which
// the owner writes as its remote user, and which user here it is: by
// ext.remote, or, for a user object without it, by the form of its
// user_id.
func (m *mirror) ownUser(u apron.User) (string, bool) {
	if remote, _ := u.Ext.Remote(); remote.Server != "" {
		if remote.Server == m.f.self && remote.Via == "" && remote.UserID != "" {
			return remote.UserID, true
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
	remote, _ := u.Ext.Remote()
	return remote.Server != "" && remote.UserID == ""
}

// remoteUser is the Actor here of the owner's user u, and its user_id
// here: a remote user of the owner's user, or of a user it relays from
// another server, made with its name if new. It returns nil for a user it
// does not write as: a link, a system identity, one of this server's own,
// and one whose server the owner does not name, or that another link
// here owns, such as a user of a network this server links to itself.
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
	actor, err := m.p.link.User(ctx, key, options)
	if errors.Is(err, aprond.ErrMayNotAct) || err != nil && ctx.Err() == nil && !errors.Is(err, aprond.ErrServerClosed) {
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
	if remote, _ := u.Ext.Remote(); remote.Server != "" && remote.UserID != "" {
		key.ID = remote.UserID
		if remote.Server != m.p.address {
			key.Server = remote.Server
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
		m.noteOwn(id, u.UserID)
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

// ---- Messages ----

// seenKey keeps the log_id of the latest snapshot applied of an owner's
// message, and reactionsKey of its latest reactions record.
func (m *mirror) seenKey(ownerMessage apron.LogID) string {
	return m.key("seen", ownerMessage.String())
}

func (m *mirror) reactionsKey(ownerMessage apron.LogID) string {
	return m.key("reactions", ownerMessage.String())
}

// hideKey keeps a copy here that an admin or a moderator hid.
func hideKey(id apron.LogID) string { return "hide " + id.String() }

// hidden reports whether a copy here is hidden.
func (f *Federation) hidden(id apron.LogID) bool {
	found, _ := f.host.Store().Get(hideKey(id), new(bool))
	return found
}

// copyKey keeps a copied, of the copy of an owner's message.
func (m *mirror) copyKey(ownerMessage apron.LogID) string {
	return m.key("copy", ownerMessage.String())
}

// copied is what the mirror keeps of a copy: the owner's room that the
// copy is indexed by (Link.Find), the room the message was in when it was
// copied, so that a reply finds it in whatever room; and the copy here,
// whose hide goes with it (retained).
type copied struct {
	Room string      `json:"room"`
	Copy apron.LogID `json:"copy"`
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
// nothing of a copy here that an admin hid.
func (m *mirror) applyMessage(ctx context.Context, msg apron.Message, live bool) error {
	dest, shared := m.share(msg.RoomID)
	if shared && msg.LogID <= dest.Start && (msg.PrevRoomID == "" || msg.PrevRoomID == msg.RoomID) {
		return nil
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
	linked, found := m.findCopy(msg.MessageID, msg.RoomID, msg.PrevRoomID)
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
		err = m.postCopy(ctx, dest, msg, live)
	}
	if errors.Is(err, errLeftOut) {
		// Not seen: a snapshot left out moves no later one aside.
		return nil
	}
	if err != nil {
		return err
	}
	return kv.Put(seenKey, msg.LogID)
}

// errLeftOut is a snapshot of the owner's the mirror leaves out
// (mirror.leftOut).
var errLeftOut = errors.New("left out")

// postCopy posts the copy of a new message of the owner's, as its author
// here.
func (m *mirror) postCopy(ctx context.Context, s share, msg apron.Message, live bool) error {
	actor, own, err := m.actorOf(ctx, msg.From)
	if err != nil {
		return err
	}
	if actor == nil {
		return errLeftOut
	}
	text, mentions := m.localBody(msg.Body)
	options := []aprond.PostOption{aprond.WithRemote(apron.Remote{RoomID: msg.RoomID, MessageID: msg.MessageID.String(), At: msg.MessageID})}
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
	id, err := actor.Post(ctx, s.MirrorRoom, text, options...)
	if err != nil {
		if own && notApplied(err) {
			m.leftOut(actor.UserID(), "a new message "+msg.MessageID.String(), err)
			return errLeftOut
		}
		return err
	}
	return m.f.host.Store().Put(m.copyKey(msg.MessageID), copied{Room: msg.RoomID, Copy: id})
}

// changeCopy applies a new snapshot of a message copied already, as the
// copy's author here, which is the snapshot's: a snapshot of another's
// changes nothing, nor does one of this server's own user with new words
// that the mirror did not send (Link.ApplyAs).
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
	text, mentions := m.localBody(msg.Body)
	body := map[string]any{"text": text}
	if msg.Body.Format != "" {
		body["format"] = msg.Body.Format
	}
	if len(mentions) > 0 {
		body["mentions"] = mentions
	}
	params := map[string]any{
		"message_id": linked.MessageID, "room_id": dest.MirrorRoom, "body": body,
		"ext": map[string]any{apron.RemoteExt: apron.Remote{RoomID: msg.RoomID, MessageID: msg.MessageID.String(), At: msg.MessageID}},
	}
	if !msg.ReplyTo.IsZero() {
		if replied, ok := m.findCopy(msg.ReplyTo.MessageID, msg.RoomID); ok && replied.MessageID != linked.MessageID {
			params["reply_to"] = map[string]any{"message_id": replied.MessageID}
		}
	}
	if _, err = actor.Call(ctx, "message", params); err != nil {
		if _, own := m.ownUser(msg.From); own && notApplied(err) {
			// A save with new words that this server did not send.
			m.leftOut(linked.Author, "a save of "+msg.MessageID.String(), err)
			return errLeftOut
		}
	}
	return err
}

// localBody is the text and the mentions of a copy of the owner's body:
// the owner's users' IDs as this server's, and the links that name no
// server naming the owner's; and a line for each embed, which is not
// copied, with its link, if it has one.
func (m *mirror) localBody(body apron.Body) (string, []string) {
	text, mentions := mapText(body, m.localID, m.p.address)
	for _, raw := range body.Embeds {
		text = strings.TrimRight(text, "\n") + "\n" + embedLine(raw)
	}
	text = strings.TrimLeft(text, "\n")
	return text, mentions
}

// mapText is the text and the mentions of body on the other server: the
// users it mentions by their IDs there, mapID's, in its mentions and its
// text (outside code in Markdown), and server, the address of the server
// that wrote it, added to its links of Appendix A.4 that name none.
func mapText(body apron.Body, mapID func(id string) string, server string) (string, []string) {
	markdown := body.Format == apron.Markdown
	mapped := make(map[string]string, len(body.Mentions))
	var mentions []string
	for _, id := range body.Mentions {
		if _, ok := mapped[id]; ok {
			continue
		}
		mapped[id] = mapID(id)
		mentions = append(mentions, mapped[id])
	}
	text := bridge.MapMentions(body.Text, markdown, func(id string) bool { _, ok := mapped[id]; return ok }, func(id string) string { return mapped[id] })
	return bridge.WithServer(text, markdown, server), mentions
}

// embedLine names an embed that is not copied (§4.8): its title or kind,
// with its link when it has an https or http one.
func embedLine(raw []byte) string {
	var embed struct {
		Kind  string `json:"kind"`
		Title string `json:"title"`
		URL   string `json:"url"`
		OG    struct {
			Title string `json:"title"`
			URL   string `json:"url"`
		} `json:"og"`
	}
	_ = json.Unmarshal(raw, &embed)
	title := cmp.Or(embed.Title, embed.OG.Title, embed.Kind, "attachment")
	link := cmp.Or(embed.OG.URL, embed.URL)
	if strings.HasPrefix(link, "https://") || strings.HasPrefix(link, "http://") {
		return fmt.Sprintf("[%s: %s]", title, link)
	}
	return fmt.Sprintf("[%s, not mirrored]", title)
}

// ---- Reactions ----

// applyReactions applies the owner's reactions record to the copy: the
// set of each user it carries replaces that user's here. A set with a key
// this server refuses, such as a custom emoji it does not have, leaves
// out only that key.
func (m *mirror) applyReactions(ctx context.Context, r apron.Reactions) error {
	if _, ok := m.share(r.RoomID); !ok {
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

// applyRoom applies a room record of the owner's: one of a mirror room's
// thread sets its mirror thread's title and description, which a thread
// it has not mirrored yet gets; the mirror room keeps its own, and stops
// when it is public and the owner's room became private.
func (m *mirror) applyRoom(ctx context.Context, room apron.Room) error {
	s, ok := m.share(room.RoomID)
	switch {
	case ok && s.Parent == "":
		m.checkPrivate(ctx, s, room.Private)
		return nil
	case ok:
		return m.p.link.UpdateRoom(ctx, s.MirrorRoom, apron.To(room.Title), apron.To(room.Description))
	case room.IsThread() && !room.Private:
		parent, ok := m.share(room.ParentRoomID)
		if !ok {
			return nil
		}
		_, err := m.makeThread(ctx, room, &parent, 0, nil, nil)
		return err
	}
	return nil
}

// applyMembership copies a membership record of the owner's: the joins
// and leaves of the owner's users, as their remote users here; not those
// of links, nor of this server's own users, whose memberships here are
// this server's, so that the owner's removal of one of them is not copied.
// The link's own leave stops the mirror room.
func (m *mirror) applyMembership(ctx context.Context, record apron.Membership) error {
	s, ok := m.share(record.RoomID)
	if !ok || record.LogID <= s.Start {
		return nil
	}
	for _, member := range record.Members {
		if isLink(member.User) {
			if remote, _ := member.User.Ext.Remote(); !member.Joined && remote.Server == m.f.self {
				m.stop(ctx, record.RoomID, m.stoppedBy())
				return nil
			}
			continue
		}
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
