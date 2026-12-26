package federation

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/client"
	"github.com/apron-chat/apron-server-go/aprond"
)

// Forwarding. A write of this server's user in a mirror room goes to the
// owner as a request of the link's, with ext.remote.user_id, and is
// answered with the copy that the owner's record of it becomes here, or
// with the owner's error, as it is; the mirror commits nothing first. A
// delete of another's copy by an admin or a moderator here is a hide: it
// is not sent, and the owner's later snapshots leave the copy hidden. Joins,
// leaves, and names go to the owner in the background, and again on the
// next connection when the owner did not answer.

// takeOver is the mirror's TakeOver function: it takes the writes in
// mirror rooms, and leaves the others to the server.
func (f *Federation) takeOver(ctx context.Context, w *aprond.Write) (aprond.WriteResult, error) {
	shares := make([]share, len(w.Rooms))
	mirrored := 0
	for i, room := range w.Rooms {
		var ok bool
		if shares[i], ok = f.shareOf(room); ok {
			mirrored++
		}
	}
	switch {
	case mirrored == 0:
		return aprond.WriteResult{}, aprond.ErrNotTaken
	case w.Method == "room_set" && w.Room.RoomID != "" && shares[0].Parent == "":
		// A mirror room's title and description are its own.
		return aprond.WriteResult{}, aprond.ErrNotTaken
	}
	m := shares[0].m
	for _, s := range shares {
		switch {
		case s.m != m:
			return aprond.WriteResult{}, aprond.Denied("A message moves only between rooms that one server hosts")
		case s.stopped():
			return aprond.WriteResult{}, aprond.Denied(fmt.Sprintf("This room no longer mirrors %s, and takes no more writes", m.p.host))
		}
	}
	if w.Method == "room_set" && w.Room.RoomID != "" && w.Room.ParentRoomID != "" {
		// A move of a mirror thread, which the server refuses.
		if room, ok := f.host.Room(w.Room.RoomID); ok && room.ParentID != w.Room.ParentRoomID {
			return aprond.WriteResult{}, aprond.ErrNotTaken
		}
	}
	if w.Method == "message" && w.Message.Deleted && w.Author != w.UserID {
		// An admin or a moderator hides a copy here, which the server
		// deletes, and the owner's later snapshots leave deleted.
		if u, ok := f.host.User(w.UserID); ok && (u.HasRole(aprond.RoleAdmin) || u.HasRole(aprond.RoleModerator)) {
			if err := f.host.Store().Put(hideKey(w.Message.MessageID), true); err != nil {
				return aprond.WriteResult{}, err
			}
		}
		return aprond.WriteResult{}, aprond.ErrNotTaken
	}
	return m.forward(ctx, w, shares)
}

// forward sends a write of this server's user to the owner, and answers
// it with the copy here, once the owner's record of it arrives.
func (m *mirror) forward(ctx context.Context, w *aprond.Write, shares []share) (aprond.WriteResult, error) {
	params, err := m.ownerParams(w, shares)
	if err != nil {
		return aprond.WriteResult{}, err
	}
	id := w.RequestID
	if id == "" {
		id = rand.Text()
	}
	conn, raw, mark, err := m.send(ctx, w.UserID, requestID(w.UserID, id), w.Method, params)
	if err != nil {
		if !refusal(err) {
			m.f.host.Logger().Info("a write could not reach the owner", "owner", m.p.address, "error", err)
			return aprond.WriteResult{}, unreachable(m.p.host)
		}
		// Of a message that exists, it may be about another room, which the
		// message is in by now: what the owner says of the link's rooms decides.
		if newIn := w.Method == "room_set" || w.Method == "message" && w.Message.MessageID == 0; newIn && remoteReason(err) == "not_joined" {
			m.stop(shares[0], m.stoppedBy())
		}
		return aprond.WriteResult{}, err
	}
	wait, cancel := context.WithTimeout(ctx, m.f.within)
	defer cancel()
	m.waitApplied(wait, conn, mark)
	var result struct {
		MessageID apron.LogID `json:"message_id"`
		RoomID    string      `json:"room_id"`
	}
	_ = json.Unmarshal(raw, &result)
	switch {
	case w.Method == "message" && w.Message.MessageID == 0:
		linked, ok := await(wait, func() (aprond.Linked, bool) { return m.findCopy(result.MessageID, shares[0].OwnerRoom) })
		if !ok {
			return aprond.WriteResult{}, aprond.RetryAfter(m.p.host+" has it; its copy here is on its way", 5*time.Second)
		}
		return aprond.WriteResult{MessageID: linked.MessageID}, nil
	case w.Method == "message":
		return aprond.WriteResult{MessageID: w.Message.MessageID}, nil
	case w.Method == "room_set" && w.Room.RoomID == "":
		s, ok := await(wait, func() (share, bool) { return m.share(result.RoomID) })
		if !ok {
			return aprond.WriteResult{}, aprond.RetryAfter(m.p.host+" made the thread; its mirror thread is on its way", 5*time.Second)
		}
		return aprond.WriteResult{RoomID: s.MirrorRoom}, nil
	case w.Method == "room_set":
		return aprond.WriteResult{RoomID: w.Room.RoomID}, nil
	}
	return aprond.WriteResult{}, nil
}

// send sends a write of the user userID's to the owner, as the request
// id, on the connection, which it returns with the owner's result: it
// waits for the result for m.f.within at most, past which the connection
// may be one whose frames are lost, and, when the connection ends first,
// sends it once more on the next, which is safe, as the owner takes a
// resend of the id as a duplicate (§1.2).
func (m *mirror) send(ctx context.Context, userID, id, method string, params any) (*client.Conn, []byte, uint64, error) {
	var ended *client.Conn
	for {
		conn, err := m.freshConnection(ctx, ended)
		if err != nil {
			return nil, nil, 0, err
		}
		// A name that the owner does not take now does not keep the user from
		// writing, as the user there with the name before.
		if err := m.sendProfile(ctx, conn, userID); errors.Is(err, apron.ErrClosed) && ended == nil {
			ended = conn
			continue
		} else if err != nil {
			if err := m.renamed(userID); err != nil {
				return nil, nil, 0, err
			}
		}
		call, cancel := context.WithTimeout(ctx, m.f.within)
		raw, mark, err := m.call(call, conn, id, method, params, true)
		cancel()
		if err != nil && ended == nil && !refusal(err) && errors.Is(err, apron.ErrClosed) {
			ended = conn
			continue
		}
		return conn, raw, mark, err
	}
}

// freshConnection is the connection to the owner (connection), once it is
// another than ended, one that ended, if not nil, which the mirror's
// session may not have let go of yet.
func (m *mirror) freshConnection(ctx context.Context, ended *client.Conn) (*client.Conn, error) {
	if ended == nil {
		return m.connection(ctx)
	}
	ctx, cancel := context.WithTimeout(ctx, m.f.waitConn)
	defer cancel()
	for {
		conn, err := m.connection(ctx)
		if err != nil || conn != ended {
			return conn, err
		}
		select {
		case <-ctx.Done():
			return nil, errNotConnected
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// await waits until find finds what the owner's record of a write becomes
// here, or ctx is done: the frame of the record came before the result, but
// a resend's result comes on a connection after it, which reads it in the
// owner's log first.
func await[T any](ctx context.Context, find func() (T, bool)) (T, bool) {
	for {
		if found, ok := find(); ok || ctx.Err() != nil {
			return found, ok
		}
		select {
		case <-ctx.Done():
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// asUser is the ext of a request of the link's on the owner that acts
// as this server's user userID there: ext.remote.user_id.
func asUser(userID string) apron.Ext {
	return apron.Ext{}.With(apron.RemoteExt, apron.Remote{UserID: userID})
}

// ownerParams are the params of a write of this server's user on the
// owner: its rooms', messages', and users' IDs there, as the user's
// remote user there (ext.remote.user_id).
func (m *mirror) ownerParams(w *aprond.Write, shares []share) (map[string]any, error) {
	params := map[string]any{"ext": asUser(w.UserID)}
	ownerMessage := func(id apron.LogID) (string, error) {
		if owner := m.ownerMessage(id); owner != "" {
			return owner, nil
		}
		return "", aprond.InvalidParams(fmt.Sprintf("Message %s is not on %s", id, m.p.host))
	}
	switch w.Method {
	case "message":
		p := w.Message
		params["room_id"] = shares[0].OwnerRoom
		if p.MessageID != 0 {
			id, err := ownerMessage(p.MessageID)
			if err != nil {
				return nil, err
			}
			params["message_id"] = id
		}
		if p.Deleted {
			params["deleted"] = true
			return params, nil
		}
		body, err := m.ownerBody(p.Body)
		if err != nil {
			return nil, err
		}
		params["body"] = body
		if !p.ReplyTo.IsZero() {
			if id := m.ownerMessage(p.ReplyTo.MessageID); id != "" {
				params["reply_to"] = map[string]any{"message_id": id}
			}
		}
	case "reactions":
		id, err := ownerMessage(w.Reactions.MessageID)
		if err != nil {
			return nil, err
		}
		params["message_id"] = id
		params["emojis"] = append([]string{}, w.Reactions.Emojis...)
	case "room_set":
		p := w.Room
		if p.RoomID != "" {
			params["room_id"] = shares[0].OwnerRoom
		} else {
			params["parent_room_id"] = shares[0].OwnerRoom
		}
		if p.Title.Set {
			params["title"] = p.Title.Value
		}
		if p.Description.Set {
			params["description"] = p.Description.Value
		}
	}
	return params, nil
}

// ownerBody is a body of this server's user's as the owner takes it: its
// text as the user wrote it, and the users it mentions by their IDs
// there. Uploads and live text are not sent.
func (m *mirror) ownerBody(body apron.Body) (map[string]any, error) {
	for _, raw := range body.Embeds {
		var embed struct {
			Kind string `json:"kind"`
		}
		if json.Unmarshal(raw, &embed) == nil && embed.Kind != "" && embed.Kind != "og" {
			return nil, aprond.InvalidParams(fmt.Sprintf("%s, which hosts this room, takes no attachments from this server: post a link instead", m.p.host))
		}
	}
	out := map[string]any{"text": body.Text}
	if body.Format != "" {
		out["format"] = body.Format
	}
	if mentions := mapMentions(body.Mentions, m.ownerID); len(mentions) > 0 {
		out["mentions"] = mentions
	}
	return out, nil
}

// ownerMessage is the owner's message_id of the message id here, a copy,
// "" for none.
func (m *mirror) ownerMessage(id apron.LogID) string {
	for _, remote := range m.p.link.Remotes(id) {
		if remote.Kind == "" {
			return remote.Message
		}
	}
	return ""
}

// ---- Users ----

// ownRecord is the name the mirror last sent the owner for one of this
// server's users, the ID of the request, and whether the owner answered it,
// with a refusal too: one not answered may be the user's name there, or not.
type ownRecord struct {
	Name string `json:"name"`
	ID   string `json:"id,omitempty"`
	Sent bool   `json:"sent"`
}

// ownerID is the user_id on the owner of the user here localID: an owner's
// user's, of which its remote user here is; this server's user's, or that
// of a remote user of another link here, as the owner's results and
// records said; or else this server's user's as the owner derives it,
// <user_id>@<this server's host>, and the other's as it is.
func (m *mirror) ownerID(localID string) string {
	u, ok := m.f.host.User(localID)
	if !ok {
		return localID
	}
	if u.Remote.Server == m.p.address && u.Remote.Via == "" {
		return u.Remote.UserID
	}
	if owner, ok := m.ownerOf(localID); ok {
		return owner
	}
	if u.Remote.Server != "" {
		return localID
	}
	id, err := apron.RemoteUserID(localID, m.f.self)
	if err != nil {
		return localID + "@" + m.f.selfHost
	}
	return id
}

// localID is the user_id here of the owner's user ownerID, as a mention
// maps it: one seen, as the mirror wrote it; else by its form, as the
// recipe has it: one that ends with @ and this server's host is this
// server's user, one with another @ stays as it is, and any other is the
// owner's user, with @ and the owner's host.
func (m *mirror) localID(ownerID string) string {
	if local, ok := m.localOf(ownerID); ok {
		return local
	}
	if id, ok := strings.CutSuffix(ownerID, "@"+m.f.selfHost); ok && id != "" && !strings.Contains(id, "@") {
		return id
	}
	if strings.Contains(ownerID, "@") {
		return ownerID
	}
	if id, err := apron.RemoteUserID(ownerID, m.p.address); err == nil {
		return id
	}
	return ownerID + "@" + m.p.host
}

// noteUser keeps that the owner's user ownerID is the user here localID.
func (m *mirror) noteUser(ownerID, localID string) {
	local, _ := m.localOf(ownerID)
	owner, _ := m.ownerOf(localID)
	if local == localID && owner == ownerID {
		return
	}
	kv := m.f.host.Store()
	_ = kv.Put(m.key("user", ownerID), localID)
	_ = kv.Put(m.key("local", localID), ownerID)
}

// localOf is the user here the owner's user ownerID is, as noted.
func (m *mirror) localOf(ownerID string) (string, bool) {
	var local string
	found, _ := m.f.host.Store().Get(m.key("user", ownerID), &local)
	return local, found && local != ""
}

// ownerOf is the owner's user_id of the user here localID, as noted.
func (m *mirror) ownerOf(localID string) (string, bool) {
	var owner string
	found, _ := m.f.host.Store().Get(m.key("local", localID), &owner)
	return owner, found && owner != ""
}

// sendProfile sends the name of this server's user localID to the owner,
// with a me request as its remote user there, when it first sends for the
// user, and when the name changed since it last did; the result says the
// user's ID there. It forgets the user's mark (profileChanged) once the
// owner answered for the name the user has.
func (m *mirror) sendProfile(ctx context.Context, conn *client.Conn, localID string) error {
	// One at a time of a user's: the same name sent at once by a write and
	// by a join would be one request id twice.
	done := make(chan struct{})
	for {
		m.mu.Lock()
		sending := m.naming[localID]
		if sending == nil {
			m.naming[localID] = done
		}
		m.mu.Unlock()
		if sending == nil {
			break
		}
		select {
		case <-sending:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.naming, localID)
		close(done)
	}()
	kv := m.f.host.Store()
	for {
		u, ok := m.f.host.User(localID)
		if !ok {
			return kv.Delete(m.key("dirty", localID))
		}
		if err := m.sendName(ctx, conn, u); err != nil {
			return err
		}
		// A change of the name while it was sent is seen here, or finds the
		// name kept (profileChanged) and marks it after this.
		if err := kv.Delete(m.key("dirty", localID)); err != nil {
			return err
		}
		if now, ok := m.f.host.User(localID); !ok || now.Name == u.Name {
			return nil
		}
	}
}

// sendName sends the name of this server's user u to the owner, unless it
// is the one it last sent. One that the owner refuses, such as one too long
// there, is not sent again until the user has another.
func (m *mirror) sendName(ctx context.Context, conn *client.Conn, u aprond.User) error {
	kv := m.f.host.Store()
	key := m.key("own", u.ID)
	var own ownRecord
	if _, err := kv.Get(key, &own); err != nil {
		return err
	}
	if own.Sent && own.Name == u.Name {
		return nil
	}
	if own.Sent || own.ID == "" || own.Name != u.Name {
		// Kept before it goes, as the owner may take a name whose answer is
		// lost: another, the one before too, is then sent all the same. Each
		// change has an ID of its own, which only a resend of it has: with
		// one made from the name, a user who took an earlier name again would
		// send a duplicate of that request, which changes nothing (§1.2).
		own = ownRecord{Name: u.Name, ID: rand.Text()}
		if err := kv.Put(key, own); err != nil {
			return err
		}
	}
	params := map[string]any{"ext": asUser(u.ID)}
	if u.Name != "" {
		params["name"] = u.Name
	}
	// The user's writes wait for this one.
	ctx, cancel := context.WithTimeout(ctx, m.f.within)
	defer cancel()
	raw, _, err := m.call(ctx, conn, requestID(u.ID, "me:"+own.ID), "me", params, false)
	if refusal(err) {
		m.f.host.Logger().Info("the owner refused a user's name", "owner", m.p.address, "user", u.ID, "error", err)
	} else if err != nil {
		return err
	}
	var result struct {
		You apron.User `json:"you"`
	}
	if json.Unmarshal(raw, &result) == nil && result.You.UserID != "" {
		m.noteUser(result.You.UserID, u.ID)
	}
	own.Sent = true
	return kv.Put(key, own)
}

// profileChanged follows a change of a user's profile here: the name of
// one of this server's users that a mirror sent to its owner goes again,
// marked to go on the next connection, if there is none.
func (f *Federation) profileChanged(_ context.Context, userID string) {
	u, ok := f.host.User(userID)
	if !ok || u.Remote.Server != "" {
		return
	}
	f.mu.Lock()
	var mirrors []*mirror
	for _, p := range f.peers {
		if p.mirror != nil {
			mirrors = append(mirrors, p.mirror)
		}
	}
	f.mu.Unlock()
	kv := f.host.Store()
	for _, m := range mirrors {
		var own ownRecord
		if found, _ := kv.Get(m.key("own", userID), &own); !found || own.Sent && own.Name == u.Name {
			continue
		}
		if err := m.renamed(userID); err != nil {
			f.host.Logger().Warn("marking a name to send to an owner", "owner", m.p.address, "user", userID, "error", err)
		}
	}
}

// renamed marks the name of this server's user to go to the owner.
func (m *mirror) renamed(userID string) error {
	if err := m.f.host.Store().Put(m.key("dirty", userID), true); err != nil {
		return err
	}
	m.wakeUp()
	return nil
}

// ---- Memberships ----

// pending is a join or a leave of this server's user in a mirror room, to
// send to the owner, kept until it answers.
type pending struct {
	User   string      `json:"user"`
	Room   string      `json:"room"`
	Joined bool        `json:"joined"`
	LogID  apron.LogID `json:"log_id"`
}

// follow follows this server's log for its users' joins and leaves of
// mirror rooms, which go to the owners, but those the links wrote, which
// came from there.
func (f *Federation) follow(_ context.Context, e aprond.Event) error {
	if e.Kind != aprond.EventMembership || e.Link != "" {
		return nil
	}
	var record apron.Membership
	if err := json.Unmarshal(e.Record, &record); err != nil {
		return aprond.SkipEvent(err)
	}
	s, ok := f.shareOf(record.RoomID)
	if !ok || s.stopped() {
		return nil
	}
	m := s.m
	queued := false
	for _, member := range record.Members {
		u, ok := f.host.User(member.User.UserID)
		if !ok || strings.HasPrefix(u.ID, "~") || u.Remote.Server != "" {
			continue
		}
		if err := m.queueMembership(pending{User: u.ID, Room: s.OwnerRoom, Joined: member.Joined, LogID: record.LogID}); err != nil {
			return err
		}
		queued = true
	}
	if queued {
		m.wakeUp()
	}
	return nil
}

// queueMembership keeps a join or a leave to send to the owner, in the
// order of its log_id.
func (m *mirror) queueMembership(change pending) error {
	return m.f.host.Store().Put(m.key("pending", fmt.Sprintf("%020d", change.LogID), change.User), change)
}

// ---- The work beside a session ----

// putOff is what the owner put off, or failed at tries times in a row: when
// to ask again.
type putOff struct {
	until time.Time
	tries int
}

const (
	// listKey is the owner's list in mirror.later, where the others are a
	// user's name, by the user, and a user's joins and leaves, by the user and
	// membershipsKey.
	listKey        = ""
	membershipsKey = " memberships"
	// mostPutOff is the longest that the mirror leaves alone what the owner
	// failed at, twice as long each time in a row, and mostTries how often it
	// asks for a join, a leave, or a name before it drops it: in half an hour.
	mostPutOff = 10 * time.Minute
	mostTries  = 11
)

// work asks the owner for what the mirror wants of it, and sends what waits
// for it, beside a session, each time it is woken: the list of the link's
// rooms, then each user's name, joins, and leaves, in order. What the owner
// puts off, or fails at, waits, and holds up nothing of the others'.
func (m *mirror) work(ctx context.Context, conn *client.Conn, q *frameQueue) {
	done, ok := m.keepAwakeOn(conn)
	for ok {
		m.workOnce(ctx, conn, q)
		done()
		select {
		case <-ctx.Done():
			return
		case <-m.wake:
		}
		if done, ok = m.keepAwakeOn(conn); !ok {
			// It came after the mirror let go of the connection, and asks for
			// the next one (run).
			m.wakeUp()
		}
	}
}

// workOnce is a turn of work, which keeps the mirror awake (work).
func (m *mirror) workOnce(ctx context.Context, conn *client.Conn, q *frameQueue) {
	if m.retry != nil {
		m.retry.Stop()
	}
	// The first due of those put off wakes the mirror: asleep by then, or
	// between connections, it connects for it.
	defer func() {
		var first time.Time
		for _, p := range m.later {
			if first.IsZero() || p.until.Before(first) {
				first = p.until
			}
		}
		if !first.IsZero() {
			m.retry = time.AfterFunc(time.Until(first), m.wakeUp)
		}
	}()
	m.mu.Lock()
	if m.anew {
		delete(m.later, listKey)
	}
	m.anew = false
	m.mu.Unlock()
	kv := m.f.host.Store()
	// waiting are the keys of what waits, by what it is of (mirror.later).
	waiting := map[string][]string{listKey: nil}
	pending := m.key("pending", "")
	keys := kv.Keys(pending)
	slices.Sort(keys)
	for _, key := range keys {
		_, userID, _ := strings.Cut(strings.TrimPrefix(key, pending), " ")
		waiting[userID+membershipsKey] = append(waiting[userID+membershipsKey], key)
	}
	for _, key := range kv.Keys(m.key("dirty", "")) {
		waiting[strings.TrimPrefix(key, m.key("dirty", ""))] = []string{key}
	}
	maps.DeleteFunc(m.later, func(who string, _ putOff) bool { _, ok := waiting[who]; return !ok })
	// Those never put off first: the list, then each user's name before the
	// user's joins and leaves.
	limits := 0
	turns := slices.SortedFunc(maps.Keys(waiting), func(a, b string) int {
		return cmp.Or(m.later[a].until.Compare(m.later[b].until), strings.Compare(a, b))
	})
	for _, who := range turns {
		if m.later[who].until.After(time.Now()) {
			continue
		}
		var err error
		if userID, memberships := strings.CutSuffix(who, membershipsKey); who == listKey {
			err = m.askList(ctx, conn, q)
		} else if memberships {
			err = m.sendMemberships(ctx, conn, userID, waiting[who])
		} else if err = m.sendProfile(ctx, conn, userID); err != nil && m.givesUp(ctx, who, err) {
			err = kv.Delete(waiting[who][0])
		}
		if err == nil {
			delete(m.later, who)
			continue
		}
		if ctx.Err() != nil || errors.Is(err, apron.ErrClosed) {
			return
		}
		tries := m.later[who].tries + 1
		delay, _, limited := apron.RetryDelay(err)
		if limited {
			tries--
			limits++
		} else {
			delay = min(m.f.least<<min(tries, 10), mostPutOff)
			m.f.host.Logger().Info("the owner did not answer the mirror", "owner", m.p.address, "what", cmp.Or(who, "its list of rooms"), "tries", tries, "error", err)
		}
		m.later[who] = putOff{until: time.Now().Add(delay), tries: tries}
		if limits == 2 {
			// The limit is the link's, not one user's: the rest wait too, and
			// come first next time.
			return
		}
	}
}

// givesUp reports whether the mirror asks the owner no more for what it
// answered with err: it refused it, or failed at it mostTries times in a row.
func (m *mirror) givesUp(ctx context.Context, who string, err error) bool {
	_, _, limited := apron.RetryDelay(err)
	last := m.later[who].tries+1 >= mostTries
	return refusal(err) || last && !limited && ctx.Err() == nil && !errors.Is(err, apron.ErrClosed)
}

// sendMemberships sends the owner the joins and leaves of this server's user
// that keys keep, in order, each until the owner answers it (givesUp), as the
// user with the name it has here, if the owner takes that now.
func (m *mirror) sendMemberships(ctx context.Context, conn *client.Conn, userID string, keys []string) error {
	kv := m.f.host.Store()
	if _, put := m.later[userID]; !put {
		if err := m.sendProfile(ctx, conn, userID); errors.Is(err, apron.ErrClosed) {
			return err
		} else if err != nil {
			// It goes on its own.
			if err := m.renamed(userID); err != nil {
				return err
			}
		}
	}
	for _, key := range keys {
		var change pending
		if found, err := kv.Get(key, &change); err != nil || !found {
			continue
		}
		method := "room_leave"
		if change.Joined {
			method = "room_join"
		}
		s, shared := m.share(change.Room)
		params := map[string]any{"room_id": change.Room, "ext": asUser(change.User)}
		asking, cancel := context.WithTimeout(ctx, m.f.within)
		_, _, err := m.call(asking, conn, requestID(change.User, method+":"+change.LogID.String()), method, params, false)
		cancel()
		if err != nil {
			if !m.givesUp(ctx, userID+membershipsKey, err) {
				return err
			}
			m.f.host.Logger().Info("the owner refused a membership", "owner", m.p.address, "user", change.User, "room", change.Room, "error", err)
			if shared && remoteReason(err) == "not_joined" {
				m.stop(s, m.stoppedBy())
			}
		}
		if err := kv.Delete(key); err != nil {
			return err
		}
		// The next one has its own tries.
		delete(m.later, userID+membershipsKey)
	}
	return nil
}
