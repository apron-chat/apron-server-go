package main

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/client"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/bridge"
)

// The mirror's side. The mirror signs in to the owner as its link account
// (the bot the invite's token signs in as), reads each shared room's
// history from where it stopped, then live, and writes each record into
// the mirror room through its link to the owner's address: the owner's
// users as remote users of the link (carol@a.example), each message a
// copy with ext.remote naming the owner's room and message, posted once
// however often it is read, by the link's index. Records of its own users,
// which the owner wrote as its remote users (bob@b.example), are theirs
// here already: it only records which message here each is.
//
// Its users' writes in the mirror room are committed here first, as
// aprond gives an extension no way to take over a request (the recipe
// writes the copy only once the owner's record arrives): FollowBy with
// Link.Outbound hands each to the mirror, which sends it to the owner
// through federation.act, with the request id <user_id>:<id>, and records
// the owner's message_id of it in the link's index.

// mirror is the mirror role for one owner.
type mirror struct {
	f *Federation
	p *peer

	// token signs in to the owner, and shares are the rooms mirrored, by
	// the owner's room_id. Guarded by f.mu.
	token  string
	shares map[string]*share

	// conn is the connection to the owner, nil while there is none;
	// connected is closed once there is one. Guarded by connMu.
	connMu    sync.Mutex
	conn      *client.Conn
	connected chan struct{}
	// added hands the session rooms shared while it runs, to catch up on.
	added chan string
}

// share is one mirrored room, as the store keeps it.
type share struct {
	OwnerRoom  string `json:"owner_room"`
	MirrorRoom string `json:"mirror_room"`
	// Start is the owner room's latest_log_id when the mirror connected
	// to it, and Cursor the log_id of the last record of it applied.
	Start  apron.LogID `json:"start"`
	Cursor apron.LogID `json:"cursor"`
}

func newMirror(f *Federation, p *peer) *mirror {
	return &mirror{f: f, p: p, shares: make(map[string]*share), connected: make(chan struct{}), added: make(chan string, 16)}
}

func (m *mirror) key(parts ...string) string {
	return mirrorPrefix + m.p.address + " " + strings.Join(parts, " ")
}

// load reads the mirror's token and shares from the store.
func (m *mirror) load() error {
	kv := m.f.host.Store()
	if _, err := kv.Get(m.key("token"), &m.token); err != nil {
		return err
	}
	for _, key := range kv.Keys(m.key("room", "")) {
		s := new(share)
		if _, err := kv.Get(key, s); err != nil {
			return err
		}
		m.shares[s.OwnerRoom] = s
	}
	return nil
}

// sharesLocked are the shares, in no order; f.mu is held.
func (m *mirror) sharesLocked() []share {
	var shares []share
	for _, s := range m.shares {
		shares = append(shares, *s)
	}
	return shares
}

// share returns a copy of the share of the owner's room, and whether
// there is one.
func (m *mirror) share(ownerRoom string) (share, bool) {
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	s, ok := m.shares[ownerRoom]
	if !ok {
		return share{}, false
	}
	return *s, true
}

// advance keeps the cursor of the owner's room at id.
func (m *mirror) advance(ownerRoom string, id apron.LogID) error {
	m.f.mu.Lock()
	s, ok := m.shares[ownerRoom]
	if !ok || id <= s.Cursor {
		m.f.mu.Unlock()
		return nil
	}
	s.Cursor = id
	stored := *s
	m.f.mu.Unlock()
	return m.f.host.Store().Put(m.key("room", ownerRoom), stored)
}

// connect makes the room the command runs in the mirror room of the room
// an invite shares: it signs in to the owner with the invite's token,
// reads where the owner's room is now, from which it mirrors, and keeps
// the share.
func (f *Federation) connect(ctx context.Context, call *aprond.CommandCall) (map[string]any, error) {
	server, room, token, ok := parseInvite(call.Args)
	if !ok {
		return nil, call.UsageError("the invite is the link /federation invite gave, with server, room, and token")
	}
	address, err := apron.NormalizeAddress(server)
	if err != nil || address == f.self {
		return nil, aprond.InvalidParams("The invite names no other server")
	}
	p := f.peer(address)
	f.mu.Lock()
	inUse := slices.Contains(p.ownerRooms, call.Room.ID)
	for _, other := range f.peers {
		if other.mirror != nil {
			for _, s := range other.mirror.shares {
				inUse = inUse || s.MirrorRoom == call.Room.ID || (other == p && s.OwnerRoom == room)
			}
		}
	}
	f.mu.Unlock()
	if inUse {
		return nil, aprond.InvalidParams("This room, or the invite's room, is shared already")
	}
	// The recipe's mirror checks here that the link is bound to its own
	// address (you.ext.remote.server); a bot has no ext.remote, so the
	// prototype only checks that the token signs in and reads the room.
	conn, err := client.Dial(ctx, f.dialURL(address), apron.AuthParams{Scheme: "token", Token: token})
	if err != nil {
		return nil, aprond.InvalidParams("The owner refused the invite: " + err.Error())
	}
	defer conn.Close()
	list, err := conn.RoomList(ctx, apron.RoomListParams{})
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(list.Joined, func(v apron.RoomView) bool { return v.RoomID == room })
	switch {
	case i < 0:
		return nil, aprond.InvalidParams("The owner does not share the invite's room with this server")
	case list.Joined[i].Private && !call.Room.Restricted:
		// The mirror room is private when the owner's is, so that its
		// lock tells the truth.
		return nil, aprond.InvalidParams("The owner's room is private: connect it in a private room")
	}
	latest := list.Joined[i].LatestLogID
	s := &share{OwnerRoom: room, MirrorRoom: call.Room.ID, Start: latest, Cursor: latest}
	kv := f.host.Store()
	if err := kv.Put(mirrorPrefix+address+" token", token); err != nil {
		return nil, err
	}
	if err := kv.Put(mirrorPrefix+address+" room "+room, s); err != nil {
		return nil, err
	}
	f.mu.Lock()
	fresh := p.mirror == nil
	if fresh {
		p.mirror = newMirror(f, p)
	}
	p.mirror.token = token
	p.mirror.shares[room] = s
	f.mu.Unlock()
	if err := f.bind(p); err != nil {
		return nil, err
	}
	if fresh {
		p.mirror.start()
	} else {
		select {
		case p.mirror.added <- room:
		default:
		}
	}
	call.Notice("This room now mirrors room `" + room + "` of " + hostOf(address) + ".")
	return nil, nil
}

// parseInvite reads an invite: an Appendix A.4 link, in either form, with
// or without the backticks of its code span.
func parseInvite(invite string) (server, room, token string, ok bool) {
	invite = strings.Trim(strings.TrimSpace(invite), "`")
	_, query, found := strings.Cut(invite, "#")
	if !found {
		if query, found = strings.CutPrefix(invite, "apron:?"); !found {
			return "", "", "", false
		}
	}
	values, err := url.ParseQuery(query)
	if err != nil {
		return "", "", "", false
	}
	server, room, token = values.Get("server"), values.Get("room"), values.Get("token")
	return server, room, token, server != "" && room != "" && token != ""
}

// dialURL is the URL to connect to the server at address at.
func (f *Federation) dialURL(address string) string {
	if target, ok := f.dial[address]; ok {
		return target
	}
	return address
}

// start keeps a connection to the owner, until the server shuts down.
func (m *mirror) start() {
	m.f.host.Go(func(ctx context.Context) {
		_ = bridge.Reconnect(ctx, m.f.host.Logger(), m.f.least, 30*time.Second, m.session)
	})
}

// session is one connection to the owner: it catches up on each shared
// room from its cursor, with history, and then applies the records that
// arrive live, which it queued meanwhile, past each room's cursor, so
// that none is missed between the two, nor applied twice.
func (m *mirror) session(ctx context.Context) error {
	m.f.mu.Lock()
	token := m.token
	m.f.mu.Unlock()
	queue := newFrameQueue()
	conn, err := client.Dial(ctx, m.f.dialURL(m.p.address), apron.AuthParams{Scheme: "token", Token: token}, client.OnFrame(queue.push))
	if e, ok := errors.AsType[*apron.Error](err); ok && e.Code == apron.CodeDenied {
		return bridge.Unauthorized(err)
	}
	if err != nil {
		return err
	}
	defer conn.Close()
	m.setConn(conn)
	defer m.setConn(nil)
	m.f.mu.Lock()
	rooms := make([]string, 0, len(m.shares))
	for room := range m.shares {
		rooms = append(rooms, room)
	}
	m.f.mu.Unlock()
	// The rooms caught up on: a live record of another, shared while the
	// session runs, waits for its catching up, which reads it.
	caughtUp := make(map[string]bool)
	catchUp := func(room string) error {
		err := m.catchUp(ctx, conn, room)
		caughtUp[room] = err == nil
		return err
	}
	for _, room := range rooms {
		if err := catchUp(room); err != nil {
			return err
		}
	}
	apply := func() error {
		for _, frame := range queue.take() {
			if err := m.applyFrame(ctx, frame, caughtUp); err != nil {
				return err
			}
		}
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case room := <-m.added:
			if err := catchUp(room); err != nil {
				return err
			}
		case <-queue.ready:
			if err := apply(); err != nil {
				return err
			}
		case <-conn.Done():
			if err := apply(); err != nil {
				return err
			}
			return conn.Err()
		}
	}
}

// setConn sets the connection to the owner, nil for none.
func (m *mirror) setConn(conn *client.Conn) {
	m.connMu.Lock()
	defer m.connMu.Unlock()
	m.conn = conn
	if conn != nil {
		close(m.connected)
	} else {
		m.connected = make(chan struct{})
	}
}

// waitConn returns the connection to the owner, once there is one.
func (m *mirror) waitConn(ctx context.Context) (*client.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, waitFor)
	defer cancel()
	for {
		m.connMu.Lock()
		conn, connected := m.conn, m.connected
		m.connMu.Unlock()
		if conn != nil {
			return conn, nil
		}
		select {
		case <-connected:
		case <-ctx.Done():
			return nil, errNoConnection
		}
	}
}

// record is one record of the owner's log, of a history page or live.
type record struct {
	logID     apron.LogID
	message   *apron.Message
	reactions *apron.Reactions
}

// catchUp applies the owner room's records after its cursor, in log_id
// order across each page's arrays, as the recipe says.
func (m *mirror) catchUp(ctx context.Context, conn *client.Conn, ownerRoom string) error {
	s, ok := m.share(ownerRoom)
	if !ok {
		return nil
	}
	after := s.Cursor + 1
	for page, err := range conn.HistoryPages(ctx, apron.HistoryParams{RoomID: ownerRoom, After: apron.At(after)}) {
		if err != nil {
			return err
		}
		if bound := page.LowerBound(); bound > after {
			m.f.host.Logger().Warn("the owner no longer holds records the mirror missed", "room", ownerRoom, "from", after, "to", bound)
		}
		var records []record
		for i := range page.Messages {
			records = append(records, record{logID: page.Messages[i].LogID, message: &page.Messages[i]})
		}
		for i := range page.Reactions {
			records = append(records, record{logID: page.Reactions[i].LogID, reactions: &page.Reactions[i]})
		}
		slices.SortFunc(records, func(a, b record) int { return cmp.Compare(a.logID, b.logID) })
		for _, r := range records {
			if err := m.apply(ctx, ownerRoom, r, false); err != nil {
				return err
			}
		}
		if err := m.advance(ownerRoom, page.LastLogID); err != nil {
			return err
		}
	}
	return nil
}

// applyFrame applies a frame the owner sent live, of a room caught up on.
func (m *mirror) applyFrame(ctx context.Context, frame apron.Frame, caughtUp map[string]bool) error {
	head, err := frame.Head()
	if err != nil {
		return nil
	}
	switch head.Method {
	case "message":
		var msg apron.Message
		if json.Unmarshal(head.Params, &msg) != nil || msg.MessageID == 0 || !caughtUp[msg.RoomID] {
			return nil
		}
		return m.apply(ctx, msg.RoomID, record{logID: msg.LogID, message: &msg}, true)
	case "reactions":
		var r apron.Reactions
		if json.Unmarshal(head.Params, &r) != nil || !caughtUp[r.RoomID] {
			return nil
		}
		return m.apply(ctx, r.RoomID, record{logID: r.LogID, reactions: &r}, true)
	case "user":
		var u apron.UserUpdate
		if json.Unmarshal(head.Params, &u) != nil {
			return nil
		}
		return m.applyProfile(ctx, u.New.User)
	}
	return nil
}

// apply applies one record of the owner's room, once its cursor is past
// it, and moves the cursor. A write that this server refuses, such as a
// reaction with an emoji it does not know, is logged and skipped; any
// other error ends the session, which reads the record again.
func (m *mirror) apply(ctx context.Context, ownerRoom string, r record, live bool) error {
	s, ok := m.share(ownerRoom)
	if !ok || r.logID <= s.Cursor {
		return nil
	}
	var err error
	switch {
	case r.message != nil:
		err = m.applyMessage(ctx, s, *r.message, live)
	case r.reactions != nil:
		err = m.applyReactions(ctx, s, *r.reactions)
	}
	if e, ok := errors.AsType[*apron.Error](err); ok && e.Code != apron.CodeRetryAfter && e.Code != apron.CodeInternalError {
		m.f.host.Logger().Warn("the mirror's server refused a record of the owner's", "room", ownerRoom, "log_id", r.logID.String(), "error", err)
		err = nil
	}
	if err != nil {
		return err
	}
	return m.advance(ownerRoom, r.logID)
}

// origin is where a user of the owner's records is from.
type origin uint8

const (
	// fromOwner is a user of the owner's, which is a remote user here.
	fromOwner origin = iota
	// fromHere is a user of this server's, which the owner wrote as its
	// remote user.
	fromHere
	// fromElsewhere is a remote user of the owner's of a third server
	// (another mirror, or a bridged network), and fromSystem a system
	// identity: neither is mirrored.
	fromElsewhere
	fromSystem
)

// originOf is where the owner's user u is from, and its ID there, as the
// recipe maps them: by ext.remote, and else by the form of the user_id.
func (m *mirror) originOf(u apron.User) (origin, string) {
	if strings.HasPrefix(u.UserID, "~") {
		return fromSystem, ""
	}
	if remote, ok := u.Ext.Remote(); ok {
		if remote.Server == m.f.self {
			return fromHere, remote.UserID
		}
		return fromElsewhere, ""
	}
	if id, host, ok := strings.Cut(u.UserID, "@"); ok {
		if mine, _ := apron.RemoteUserID(id, m.f.self); strings.EqualFold(mine, id+"@"+host) {
			return fromHere, id
		}
		return fromElsewhere, ""
	}
	return fromOwner, u.UserID
}

// applyMessage writes a snapshot of the owner's into the mirror room.
func (m *mirror) applyMessage(ctx context.Context, s share, msg apron.Message, live bool) error {
	link, kv := m.p.link, m.f.host.Store()
	ownerID := msg.MessageID.String()
	from, id := m.originOf(msg.From)
	linked, found := link.Find(s.OwnerRoom, ownerID)
	if !found {
		if msg.Deleted || msg.PrevLogID != 0 {
			// A change of a message from before the share, or one never
			// copied, which is not posted as new.
			return nil
		}
		switch from {
		case fromHere:
			return m.recordOwn(ctx, s, msg, id)
		case fromOwner:
			actor, err := link.User(ctx, id, aprond.RemoteUserOptions{Name: msg.From.Name, RemoteID: id})
			if err != nil {
				return err
			}
			// A message posted again, with the same owner's message_id,
			// posts nothing, and answers the one posted before.
			_, err = actor.Post(ctx, s.MirrorRoom, textOf(msg), m.postOptions(s, msg, live)...)
			return err
		}
		return nil
	}
	// A new snapshot of a message copied: only if it is newer than the
	// one applied, as reading the room again, after a crash, hands the
	// older ones again.
	seenKey := m.key("seen", s.OwnerRoom, ownerID)
	var seen apron.LogID
	if _, err := kv.Get(seenKey, &seen); err != nil || msg.LogID <= seen || linked.Deleted {
		return err
	}
	// Nothing to do for what is so here already, such as the owner's
	// record of an edit of this server's user's, which came from here.
	if current, ok := link.Message(linked.MessageID); !msg.Deleted && ok && current.Body.Text == textOf(msg) {
		return kv.Put(seenKey, msg.LogID)
	}
	actor, err := link.Actor(ctx, linked.Author)
	switch {
	case errors.Is(err, aprond.ErrMayNotAct):
		// A message of a user of this server who has not let the link act
		// as them: the owner's delete of it, by a moderator, or a change
		// of it the owner made, cannot be applied here.
		m.f.host.Logger().Warn("cannot apply the owner's change of a message here", "author", linked.Author, "message_id", linked.MessageID.String(), "error", err)
		return kv.Put(seenKey, msg.LogID)
	case err != nil:
		return err
	}
	if msg.Deleted {
		err = actor.Delete(ctx, linked.MessageID)
	} else {
		err = actor.Edit(ctx, linked.MessageID, textOf(msg))
	}
	if err != nil {
		return err
	}
	return kv.Put(seenKey, msg.LogID)
}

// recordOwn records which message here the owner's record of a message
// of this server's user is: the one the owner's ext.remote names, as the
// owner posted it with this server's room and message (WithRemote). A
// record that names none, which this prototype's owner never writes, is
// posted as the user, if they let the link act as them.
func (m *mirror) recordOwn(ctx context.Context, s share, msg apron.Message, userID string) error {
	remote, _ := msg.Ext.Remote()
	if remote.RoomID == s.MirrorRoom {
		here, err := apron.ParseLogID(remote.MessageID)
		if err == nil {
			err = m.p.link.Record(ctx, here, apron.Remote{RoomID: s.OwnerRoom, MessageID: msg.MessageID.String()})
		}
		if err != nil && ctx.Err() == nil {
			// Such as a message here that is gone, or that the owner's
			// record names wrongly: nothing to record.
			m.f.host.Logger().Warn("recording the owner's record of a message of this server's", "message_id", remote.MessageID, "error", err)
			return nil
		}
		return err
	}
	actor, err := m.p.link.Actor(ctx, userID)
	if err != nil {
		m.f.host.Logger().Warn("a message of a user of this server's on the owner names no message here", "user", userID, "message_id", msg.MessageID.String(), "error", err)
		return nil
	}
	_, err = actor.Post(ctx, s.MirrorRoom, textOf(msg), m.postOptions(s, msg, false)...)
	return err
}

// postOptions are the options of a copy of msg: its format, the message
// it replies to, if copied, and its origin; without push for one read
// with history, after an outage.
func (m *mirror) postOptions(s share, msg apron.Message, live bool) []aprond.PostOption {
	options := []aprond.PostOption{aprond.WithRemote(apron.Remote{RoomID: s.OwnerRoom, MessageID: msg.MessageID.String(), At: msg.MessageID})}
	if msg.Body.Format == apron.Markdown {
		options = append(options, aprond.Markdown())
	}
	if !msg.ReplyTo.IsZero() {
		if linked, ok := m.p.link.Find(s.OwnerRoom, msg.ReplyTo.MessageID.String()); ok {
			options = append(options, aprond.ReplyTo(linked.MessageID))
		}
	}
	if !live {
		options = append(options, aprond.WithoutPush())
	}
	return options
}

// textOf is the text of a copy: the message's, or, for one with only
// embeds, such as an upload, which the prototype does not copy, a note.
func textOf(msg apron.Message) string {
	if msg.Body.Text == "" && len(msg.Body.Embeds) > 0 {
		return "(an attachment, not mirrored)"
	}
	return msg.Body.Text
}

// applyReactions applies the owner's reactions record: each set of a
// user of the owner's replaces that remote user's set here, with a
// reactions request, as the record's sets are whole (Actor.React changes
// one emoji). The sets of this server's users are theirs here already.
// A set with an emoji this server refuses, such as a custom one it does
// not have, is refused whole (the recipe leaves out only that emoji).
func (m *mirror) applyReactions(ctx context.Context, s share, r apron.Reactions) error {
	link, kv := m.p.link, m.f.host.Store()
	ownerID := r.MessageID.String()
	seenKey := m.key("reactions", s.OwnerRoom, ownerID)
	var seen apron.LogID
	if _, err := kv.Get(seenKey, &seen); err != nil || r.LogID <= seen {
		return err
	}
	linked, found := link.Find(s.OwnerRoom, ownerID)
	if !found || linked.Deleted {
		return nil
	}
	for _, reaction := range r.Reactions {
		from, id := m.originOf(reaction.From)
		if from != fromOwner {
			continue
		}
		actor, err := link.User(ctx, id, aprond.RemoteUserOptions{Name: reaction.From.Name, RemoteID: id})
		if err != nil {
			return err
		}
		emojis := append([]string{}, reaction.Emojis...)
		if _, err := actor.Call(ctx, "reactions", map[string]any{"message_id": linked.MessageID, "emojis": emojis}); err != nil {
			return err
		}
	}
	return kv.Put(seenKey, r.LogID)
}

// applyProfile updates the name of the owner's user u, if it is a remote
// user here already.
func (m *mirror) applyProfile(ctx context.Context, u apron.User) error {
	from, id := m.originOf(u)
	if from != fromOwner || u.Name == "" {
		return nil
	}
	userID, err := apron.RemoteUserID(id, m.p.address)
	if err != nil {
		return nil
	}
	if here, ok := m.f.host.User(userID); !ok || here.Name == u.Name {
		return nil
	}
	actor, err := m.p.link.User(ctx, id, aprond.RemoteUserOptions{})
	if err != nil {
		return err
	}
	return actor.SetProfile(ctx, apron.MeParams{Name: apron.To(u.Name)})
}

// outboundRoom is the mirror room an event goes out to its owner from,
// or "" (FollowBy's partition): one of a mirror room's, but those the
// link's own acts wrote, which came from the owner (Link.Outbound).
func (f *Federation) outboundRoom(e aprond.Event) string {
	f.mu.Lock()
	var links []*aprond.Link
	for _, p := range f.peers {
		if p.mirror != nil && p.link != nil {
			links = append(links, p.link)
		}
	}
	f.mu.Unlock()
	for _, link := range links {
		if room := link.Outbound(e); room != "" {
			return room
		}
	}
	return ""
}

// outbound sends a write of this server's user in a mirror room to the
// owner. A failed send fails the event, which FollowBy hands again.
func (f *Federation) outbound(ctx context.Context, e aprond.Event) error {
	room := f.outboundRoom(e)
	f.mu.Lock()
	var m *mirror
	var s share
	for _, p := range f.peers {
		if p.mirror == nil {
			continue
		}
		for _, candidate := range p.mirror.shares {
			if candidate.MirrorRoom == room {
				m, s = p.mirror, *candidate
			}
		}
	}
	f.mu.Unlock()
	if m == nil {
		return nil
	}
	switch e.Kind {
	case aprond.EventMessage:
		return m.sendMessage(ctx, s, e)
	case aprond.EventReactions:
		return m.sendReactions(ctx, s, e)
	}
	return nil
}

// author is the user here who wrote what goes out, and whether it goes
// out: a person or a bot of this server's, not a remote user of another
// link's, whose user_id the owner could not make a remote user of.
func (m *mirror) author(userID string) (aprond.User, bool) {
	u, ok := m.f.host.User(userID)
	return u, ok && !strings.HasPrefix(userID, "~") && u.Remote.Server == ""
}

// ownerMessage is the owner's message_id of the message id here, as the
// link's index has it, "" for none.
func (m *mirror) ownerMessage(s share, id apron.LogID) string {
	for _, remote := range m.p.link.Remotes(id) {
		if remote.RoomID == s.OwnerRoom {
			return remote.MessageID
		}
	}
	return ""
}

// sendMessage sends a new message, an edit, or a deletion of this
// server's user to the owner, and records the owner's message_id of a
// new one. The owner posts it with this server's room and message_id
// (ext.remote), by which its record, when it arrives, is known as this
// message (recordOwn), whichever comes first.
func (m *mirror) sendMessage(ctx context.Context, s share, e aprond.Event) error {
	msg, ok := aprond.DecodeMessage(e)
	if !ok {
		return nil
	}
	author, ok := m.author(msg.From.UserID)
	if !ok {
		return nil
	}
	body := map[string]any{"text": msg.Body.Text}
	if msg.Body.Format != "" {
		body["format"] = msg.Body.Format
	}
	deleted := msg.Deleted || m.p.link.Moved(e)
	if msg.PrevLogID == 0 && !deleted {
		params := map[string]any{
			"room_id": s.OwnerRoom,
			"body":    body,
			"ext": map[string]any{apron.RemoteExt: apron.Remote{
				RoomID: s.MirrorRoom, MessageID: msg.MessageID.String(), At: msg.MessageID,
			}},
		}
		if !msg.ReplyTo.IsZero() {
			if replyTo := m.ownerMessage(s, msg.ReplyTo.MessageID); replyTo != "" {
				params["reply_to"] = map[string]string{"message_id": replyTo}
			}
		}
		result, err := m.act(ctx, s, author, msg.MessageID.String(), "message", params)
		if err != nil || result == nil {
			return err
		}
		var posted struct {
			MessageID apron.LogID `json:"message_id"`
		}
		if err := json.Unmarshal(result, &posted); err != nil || posted.MessageID == 0 {
			return err
		}
		return m.p.link.Record(ctx, msg.MessageID, apron.Remote{RoomID: s.OwnerRoom, MessageID: posted.MessageID.String()})
	}
	ownerID := m.ownerMessage(s, msg.MessageID)
	if ownerID == "" {
		// A message from before the share, or one the owner refused.
		return nil
	}
	params := map[string]any{"room_id": s.OwnerRoom, "message_id": ownerID}
	if deleted {
		params["deleted"] = true
	} else {
		params["body"] = body
	}
	_, err := m.act(ctx, s, author, msg.LogID.String(), "message", params)
	return err
}

// sendReactions sends the reactions of this server's users to the owner:
// each user's whole set, as a reactions request has it.
func (m *mirror) sendReactions(ctx context.Context, s share, e aprond.Event) error {
	var r apron.Reactions
	if err := json.Unmarshal(e.Record, &r); err != nil {
		return nil
	}
	ownerID := m.ownerMessage(s, r.MessageID)
	if ownerID == "" {
		return nil
	}
	for _, reaction := range r.Reactions {
		author, ok := m.author(reaction.From.UserID)
		if !ok {
			continue
		}
		params := map[string]any{"message_id": ownerID, "emojis": append([]string{}, reaction.Emojis...)}
		if _, err := m.act(ctx, s, author, "r"+e.LogID.String(), "reactions", params); err != nil {
			return err
		}
	}
	return nil
}

// act sends a request of the user to the owner, through federation.act,
// with the request id <user_id>:<id>, so that one sent again, after a
// restart too, is a duplicate there (§1.2). The owner's refusal, such as
// denied for a user its moderators removed, is told to the user, as a
// ~private notice, as aprond gives the mirror no way to answer the
// user's own request with it; the write stays here (gap). It returns a
// nil result then.
func (m *mirror) act(ctx context.Context, s share, author aprond.User, id, method string, params any) (jsontext.Value, error) {
	conn, err := m.waitConn(ctx)
	if err != nil {
		return nil, err
	}
	result, err := conn.CallID(ctx, requestID(author.ID, id), "federation.act", map[string]any{
		"user_id": author.ID, "name": author.Name, "method": method, "params": params,
	})
	if e, ok := errors.AsType[*apron.Error](err); ok && e.Code != apron.CodeRetryAfter && e.Code != apron.CodeInternalError {
		m.f.host.Logger().Warn("the owner refused a write", "user", author.ID, "method", method, "error", err)
		m.f.host.Notice(author.ID, s.MirrorRoom, "Not sent to "+hostOf(m.p.address)+": "+e.Message)
		return nil, nil
	}
	return result, err
}

// frameQueue holds the frames the owner sends live, for the session to
// apply in order; it is unbounded, as the session may be catching up.
type frameQueue struct {
	mu     sync.Mutex
	frames []apron.Frame
	ready  chan struct{}
}

func newFrameQueue() *frameQueue { return &frameQueue{ready: make(chan struct{}, 1)} }

func (q *frameQueue) push(frame apron.Frame) {
	q.mu.Lock()
	q.frames = append(q.frames, frame)
	q.mu.Unlock()
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

func (q *frameQueue) take() []apron.Frame {
	q.mu.Lock()
	defer q.mu.Unlock()
	frames := q.frames
	q.frames = nil
	return frames
}
