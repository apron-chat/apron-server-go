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
// (the bot the invite's token signs in as, with the link token it
// exchanges that for), reads the owner's log, every shared room as one,
// with history from where it stopped, then live, and writes each record
// into the mirror room through its link to the owner's address: the
// owner's users as remote users of the link (carol@a.example), each
// message a copy with ext.remote naming the owner's room and message,
// posted once however often it is read, by the link's index. Records of
// its own users, which the owner wrote as its remote users
// (bob@b.example), are theirs here already: it only records which message
// here each is.
//
// Its users' writes in the mirror room are committed here first, as
// aprond gives an extension no way to take over a request (the recipe
// writes the copy only once the owner's record arrives): FollowBy with
// Link.Outbound hands each to the mirror, which sends it to the owner
// through federation.act, with the request id <user_id>:<id>, and records
// the owner's message_id of it in the link's index.
//
// A mirror room stops mirroring, and stays with its copies, when the
// owner stops sharing its room (the link leaves it, or is removed), when
// the owner's room becomes private and the mirror room is public, and on
// /federation unshare in the mirror room, which makes the link leave the
// owner's room.

// mirror is the mirror role for one owner.
type mirror struct {
	f *Federation
	p *peer

	// token signs in to the owner, until expires (zero for an invite's,
	// which the mirror exchanges for the link token); shares are the rooms
	// mirrored, by the owner's room_id; cursor is the log_id of the last
	// record of the owner's log applied, and rewind, when not zero, where
	// the session reads from again, for a room shared while it runs.
	// Guarded by f.mu.
	token   string
	expires time.Time
	shares  map[string]*share
	cursor  apron.LogID
	rewind  apron.LogID

	// conn is the connection to the owner, nil while there is none;
	// connected is closed once there is one; failed counts the attempts
	// of each outbound request the owner failed with internal_error.
	// Guarded by connMu.
	connMu    sync.Mutex
	conn      *client.Conn
	connected chan struct{}
	failed    map[string]int
	// running is set while the session's reconnect loop runs.
	running bool
	// wake tells the session to read the log again from rewind.
	wake chan struct{}
}

// share is one mirrored room, as the store keeps it.
type share struct {
	OwnerRoom  string `json:"owner_room"`
	MirrorRoom string `json:"mirror_room"`
	// Start is the owner room's latest_log_id when the mirror connected
	// to it: what is older is not copied.
	Start apron.LogID `json:"start"`
}

func newMirror(f *Federation, p *peer) *mirror {
	return &mirror{f: f, p: p, shares: make(map[string]*share), connected: make(chan struct{}), failed: make(map[string]int), wake: make(chan struct{}, 1)}
}

func (m *mirror) key(parts ...string) string {
	return mirrorPrefix + m.p.address + " " + strings.Join(parts, " ")
}

// load reads the mirror's token, cursor, and shares from the store.
func (m *mirror) load() error {
	kv := m.f.host.Store()
	if _, err := kv.Get(m.key("token"), &m.token); err != nil {
		return err
	}
	if _, err := kv.Get(m.key("expires"), &m.expires); err != nil {
		return err
	}
	if _, err := kv.Get(m.key("cursor"), &m.cursor); err != nil {
		return err
	}
	if _, err := kv.Get(m.key("rewind"), &m.rewind); err != nil {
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

// mirrorOf is the mirror whose mirror room the room is, nil for none.
func (f *Federation) mirrorOf(room string) *mirror {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.peers {
		if p.mirror == nil {
			continue
		}
		for _, s := range p.mirror.shares {
			if s.MirrorRoom == room {
				return p.mirror
			}
		}
	}
	return nil
}

// advance keeps the cursor at id.
func (m *mirror) advance(id apron.LogID) error {
	m.f.mu.Lock()
	if id <= m.cursor {
		m.f.mu.Unlock()
		return nil
	}
	m.cursor = id
	m.f.mu.Unlock()
	return m.f.host.Store().Put(m.key("cursor"), id)
}

// setToken keeps the token the mirror signs in with, and when it expires.
func (m *mirror) setToken(token string, expires time.Time) error {
	kv := m.f.host.Store()
	if err := kv.Put(m.key("token"), token); err != nil {
		return err
	}
	if err := kv.Put(m.key("expires"), expires); err != nil {
		return err
	}
	m.f.mu.Lock()
	m.token, m.expires = token, expires
	m.f.mu.Unlock()
	return nil
}

// exchange gets the link token from the owner (federation.token), on a
// connection signed in with the mirror's token, which it replaces.
func exchange(ctx context.Context, conn *client.Conn) (token string, expires time.Time, err error) {
	raw, err := conn.Call(ctx, "federation.token", struct{}{})
	if err != nil {
		return "", time.Time{}, err
	}
	var result struct {
		Token   string    `json:"token"`
		Expires time.Time `json:"expires"`
	}
	if err := json.Unmarshal(raw, &result); err != nil || result.Token == "" {
		return "", time.Time{}, cmp.Or(err, errors.New("federation.token returned no token"))
	}
	return result.Token, result.Expires, nil
}

// connect makes the room the command runs in the mirror room of the room
// an invite shares: it signs in to the owner with the link token, or, for
// the first, with the invite's, which it exchanges for the link token,
// reads where the owner's room is now,
// from which it mirrors, and keeps the share.
func (f *Federation) connect(ctx context.Context, call *aprond.CommandCall) (map[string]any, error) {
	server, room, token, ok := parseInvite(call.Args)
	if !ok {
		return nil, call.UsageError("the invite is the link /federation invite gave, with server and room")
	}
	address, err := apron.NormalizeAddress(server)
	if err != nil || address == f.self {
		return nil, aprond.InvalidParams("The invite names no other server")
	}
	p := f.peer(address)
	f.mu.Lock()
	// A mirror with a link token connects with it, whatever the invite
	// carries; the first invite carries the token to connect with, which
	// it exchanges for the link token.
	linked := p.mirror != nil && p.mirror.token != ""
	inviteToken := token
	if linked {
		token = p.mirror.token
	}
	inUse := slices.Contains(p.ownerRooms, call.Room.ID)
	for _, other := range f.peers {
		inUse = inUse || slices.Contains(other.ownerRooms, call.Room.ID)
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
	if token == "" {
		return nil, aprond.InvalidParams("The invite has no token, and this server has no link to " + hostOf(address) + " yet: ask for an invite with one")
	}
	// The recipe's mirror checks here that the link is bound to its own
	// address (you.ext.remote.server); a bot has no ext.remote, so the
	// prototype only checks that the token signs in and reads the room.
	conn, err := client.Dial(ctx, f.dialURL(address), apron.AuthParams{Scheme: "token", Token: token})
	if err != nil && linked && inviteToken != "" {
		// The link token no longer signs in (it expired while the mirror
		// was away, say): the invite's token does, which is exchanged for
		// a new link token.
		linked = false
		conn, err = client.Dial(ctx, f.dialURL(address), apron.AuthParams{Scheme: "token", Token: inviteToken})
	}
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
	var linkToken string
	var expires time.Time
	if !linked {
		if linkToken, expires, err = exchange(ctx, conn); err != nil {
			return nil, aprond.InvalidParams("The owner gave no link token: " + err.Error())
		}
	}
	latest := list.Joined[i].LatestLogID
	s := &share{OwnerRoom: room, MirrorRoom: call.Room.ID, Start: latest}
	f.mu.Lock()
	fresh := p.mirror == nil
	if fresh {
		p.mirror = newMirror(f, p)
	}
	m := p.mirror
	f.mu.Unlock()
	if linkToken != "" {
		if err := m.setToken(linkToken, expires); err != nil {
			return nil, err
		}
	}
	if err := f.host.Store().Put(m.key("room", room), s); err != nil {
		return nil, err
	}
	f.mu.Lock()
	m.shares[room] = s
	// The session reads the log from the new room's start: what it read
	// past that, before the room was shared, it skipped. Reading the
	// other rooms' records again changes nothing (the index, and the
	// latest snapshot applied of each copy).
	switch {
	case fresh || m.cursor == 0:
		m.cursor = latest
	case latest < m.cursor && (m.rewind == 0 || latest < m.rewind):
		m.rewind = latest
	}
	cursor, rewind := m.cursor, m.rewind
	f.mu.Unlock()
	if rewind != 0 {
		if err := f.host.Store().Put(m.key("rewind"), rewind); err != nil {
			return nil, err
		}
	}
	if err := f.host.Store().Put(m.key("cursor"), cursor); err != nil {
		return nil, err
	}
	if err := f.bind(p); err != nil {
		return nil, err
	}
	// A session that stopped, such as on a token the owner no longer
	// took, starts again.
	m.start()
	select {
	case m.wake <- struct{}{}:
	default:
	}
	call.Notice("This room now mirrors room `" + room + "` of " + hostOf(address) + ".")
	return nil, nil
}

// unshare is /federation unshare in a mirror room: the link leaves the
// owner's room, which stops sharing it there, and the room stops
// mirroring it.
func (m *mirror) unshare(ctx context.Context, mirrorRoom string) error {
	m.f.mu.Lock()
	var ownerRoom string
	for _, s := range m.shares {
		if s.MirrorRoom == mirrorRoom {
			ownerRoom = s.OwnerRoom
		}
	}
	m.f.mu.Unlock()
	conn, err := m.waitConn(ctx)
	if err != nil {
		return aprond.RetryAfter("Not connected to "+hostOf(m.p.address)+": try again later", time.Minute)
	}
	err = conn.RoomLeave(ctx, apron.RoomLeaveParams{RoomID: ownerRoom})
	if err != nil && !refusal(err) {
		return err
	}
	m.stop(ctx, ownerRoom, "This room no longer mirrors room `"+ownerRoom+"` of "+hostOf(m.p.address)+".")
	return nil
}

// stop stops mirroring the owner's room: the share is forgotten, the
// link no longer acts in the mirror room, whose remote users leave it
// (not as removals), and the room, which keeps its copies, is told why.
func (m *mirror) stop(ctx context.Context, ownerRoom, why string) {
	m.f.mu.Lock()
	s, ok := m.shares[ownerRoom]
	delete(m.shares, ownerRoom)
	m.f.mu.Unlock()
	if !ok {
		return
	}
	logger := m.f.host.Logger()
	logger.Info("a mirror room stops mirroring", "owner", m.p.address, "room", ownerRoom, "mirror_room", s.MirrorRoom, "why", why)
	if err := m.f.host.Store().Delete(m.key("room", ownerRoom)); err != nil {
		logger.Warn("forgetting a share", "room", ownerRoom, "error", err)
	}
	if err := m.f.bind(m.p); err != nil {
		logger.Warn("forgetting a share", "room", ownerRoom, "error", err)
	}
	if err := m.f.host.RoomNotice(s.MirrorRoom, why); err != nil {
		logger.Warn("telling a mirror room it stopped", "room", s.MirrorRoom, "error", err)
	}
}

// parseInvite reads an invite: an Appendix A.4 link, in either form, with
// or without the backticks of its code span, and with or without a token.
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
	return server, room, token, server != "" && room != ""
}

// dialURL is the URL to connect to the server at address at.
func (f *Federation) dialURL(address string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if target, ok := f.dial[address]; ok {
		return target
	}
	return address
}

// start keeps a connection to the owner, until the server shuts down.
func (m *mirror) start() {
	m.connMu.Lock()
	defer m.connMu.Unlock()
	if m.running {
		return
	}
	m.running = true
	m.f.host.Go(func(ctx context.Context) {
		err := bridge.Reconnect(ctx, m.f.host.Logger(), m.f.least, 30*time.Second, m.session)
		m.connMu.Lock()
		m.running = false
		m.connMu.Unlock()
		if ctx.Err() == nil {
			// Such as a token the owner no longer takes: a later
			// /federation connect, with an invite's token, starts again.
			m.f.host.Logger().Warn("the mirror stopped connecting to its owner", "owner", m.p.address, "error", err)
		}
	})
}

// session is one connection to the owner: it exchanges an invite's
// token, or one past half its lifetime, for the link token; stops the
// mirror rooms whose room the link is no longer in, or that are public
// for a private room; reads the owner's log from the cursor, every shared
// room as one, with history; and then applies the records that arrive
// live, which it queued meanwhile, past the cursor, so that none is
// missed between the two, nor applied twice.
func (m *mirror) session(ctx context.Context) error {
	m.f.mu.Lock()
	token, expires := m.token, m.expires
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
	if time.Until(expires) < linkLifetime/2 {
		// A failed exchange is tried again on the next connection: the
		// token signs in still.
		token, expires, err := exchange(ctx, conn)
		if err == nil {
			err = m.setToken(token, expires)
		}
		if err != nil {
			m.f.host.Logger().Warn("exchanging the token for a link token", "owner", m.p.address, "error", err)
		}
	}
	list, err := conn.RoomList(ctx, apron.RoomListParams{})
	if err != nil {
		return err
	}
	joined := make(map[string]apron.RoomView)
	for _, room := range list.Joined {
		joined[room.RoomID] = room
	}
	m.f.mu.Lock()
	shares := m.sharesLocked()
	m.f.mu.Unlock()
	for _, s := range shares {
		room, ok := joined[s.OwnerRoom]
		if !ok {
			m.stop(ctx, s.OwnerRoom, "This room no longer mirrors room `"+s.OwnerRoom+"` of "+hostOf(m.p.address)+", which stopped sharing it.")
			continue
		}
		m.checkPrivate(ctx, s, room.Private)
	}
	m.setConn(conn)
	defer m.setConn(nil)
	if err := m.catchUp(ctx, conn); err != nil {
		return err
	}
	apply := func() error {
		for _, frame := range queue.take() {
			if err := m.applyFrame(ctx, conn, frame); err != nil {
				return err
			}
		}
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-m.wake:
			if err := m.catchUp(ctx, conn); err != nil {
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

// checkPrivate stops a public mirror room whose owner's room is private,
// as the recipe says: its copies would show the owner's room to people
// who may not see it there.
func (m *mirror) checkPrivate(ctx context.Context, s share, private bool) {
	if room, ok := m.f.host.Room(s.MirrorRoom); private && ok && !room.Restricted {
		m.stop(ctx, s.OwnerRoom, "This room no longer mirrors room `"+s.OwnerRoom+"` of "+hostOf(m.p.address)+", which became private, as this room is public.")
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
	logID      apron.LogID
	message    *apron.Message
	reactions  *apron.Reactions
	room       *apron.Room
	membership *apron.Membership
}

// roomID is the room the record is of.
func (r record) roomID() string {
	switch {
	case r.message != nil:
		return r.message.RoomID
	case r.reactions != nil:
		return r.reactions.RoomID
	case r.room != nil:
		return r.room.RoomID
	case r.membership != nil:
		return r.membership.RoomID
	}
	return ""
}

// catchUp applies the owner's log after the cursor (or the rewind, for a
// room shared since), every room the link is in as one log, in log_id
// order across each page's arrays, as the recipe says. From a rewind, it
// applies again the other rooms' records before the cursor, which changes
// nothing: their copies are in the index, and the latest snapshot and
// reactions applied of each are kept.
func (m *mirror) catchUp(ctx context.Context, conn *client.Conn) (err error) {
	m.f.mu.Lock()
	after, rewound := m.cursor+1, m.rewind
	if rewound != 0 {
		after = rewound + 1
	}
	m.f.mu.Unlock()
	if rewound != 0 {
		// Kept in the store until the read from it is done, so that a
		// restart meanwhile reads from it again.
		defer func() {
			m.f.mu.Lock()
			done := m.rewind == rewound && err == nil
			if done {
				m.rewind = 0
			}
			m.f.mu.Unlock()
			if done && err == nil {
				_ = m.f.host.Store().Delete(m.key("rewind"))
			}
		}()
	}
	for page, err := range conn.HistoryPages(ctx, apron.HistoryParams{After: apron.At(after)}) {
		if err != nil {
			return err
		}
		if bound := page.LowerBound(); bound > after {
			m.f.host.Logger().Warn("the owner no longer holds records the mirror missed", "owner", m.p.address, "from", after, "to", bound)
		}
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
		slices.SortFunc(records, func(a, b record) int { return cmp.Compare(a.logID, b.logID) })
		for _, r := range records {
			if err := m.applyRecord(ctx, conn, r, false, after-1); err != nil {
				return err
			}
		}
		// The cursor moves once a page: a page read again, after a crash,
		// changes nothing, as reading the log again does not.
		if err := m.advance(page.LastLogID); err != nil {
			return err
		}
	}
	return nil
}

// applyFrame applies a frame the owner sent live.
func (m *mirror) applyFrame(ctx context.Context, conn *client.Conn, frame apron.Frame) error {
	head, err := frame.Head()
	if err != nil {
		return nil
	}
	switch head.Method {
	case "message":
		var msg apron.Message
		if json.Unmarshal(head.Params, &msg) != nil || msg.MessageID == 0 {
			return nil
		}
		return m.apply(ctx, conn, record{logID: msg.LogID, message: &msg}, true, m.position())
	case "reactions":
		var r apron.Reactions
		if json.Unmarshal(head.Params, &r) != nil {
			return nil
		}
		return m.apply(ctx, conn, record{logID: r.LogID, reactions: &r}, true, m.position())
	case "room_update":
		var u apron.RoomUpdate
		if json.Unmarshal(head.Params, &u) != nil {
			return nil
		}
		for _, left := range u.Left {
			m.stop(ctx, left.RoomID, "This room no longer mirrors room `"+left.RoomID+"` of "+hostOf(m.p.address)+", which stopped sharing it.")
		}
		for _, room := range u.Updated {
			if s, ok := m.share(room.RoomID); ok {
				m.checkPrivate(ctx, s, room.Private)
			}
		}
		for i := range u.Memberships {
			if err := m.apply(ctx, conn, record{logID: u.Memberships[i].LogID, membership: &u.Memberships[i]}, true, m.position()); err != nil {
				return err
			}
		}
	case "user":
		var u apron.UserUpdate
		if json.Unmarshal(head.Params, &u) != nil {
			return nil
		}
		return m.applyProfile(ctx, u.New.User)
	}
	return nil
}

// position is the cursor.
func (m *mirror) position() apron.LogID {
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	return m.cursor
}

// apply applies one record of the owner's log past through
// (applyRecord), and moves the cursor.
func (m *mirror) apply(ctx context.Context, conn *client.Conn, r record, live bool, through apron.LogID) error {
	if r.logID <= through && r.room == nil {
		return nil
	}
	if err := m.applyRecord(ctx, conn, r, live, through); err != nil {
		return err
	}
	return m.advance(r.logID)
}

// applyRecord applies one record of the owner's log past through (room
// records whatever their log_id, as the recipe says). A write that this
// server refuses, such as a copy of a message in a room the link no
// longer acts in, is logged and skipped; any other error ends the
// session, which reads the record again.
func (m *mirror) applyRecord(ctx context.Context, conn *client.Conn, r record, live bool, through apron.LogID) error {
	if r.logID <= through && r.room == nil {
		return nil
	}
	// What a share's room had before the share is not mirrored, also when
	// a rewind, for a room shared since, reads it again.
	if room := r.roomID(); room != "" {
		if s, ok := m.share(room); ok && r.logID <= s.Start {
			if r.message == nil || r.message.PrevRoomID == "" {
				return nil
			}
		}
	}
	var err error
	switch {
	case r.message != nil:
		err = m.applyMessage(ctx, *r.message, live)
	case r.reactions != nil:
		err = m.applyReactions(ctx, *r.reactions)
	case r.room != nil:
		if s, ok := m.share(r.room.RoomID); ok {
			m.checkPrivate(ctx, s, r.room.Private)
		}
	case r.membership != nil:
		m.applyMembership(ctx, conn, *r.membership)
	}
	if e, ok := errors.AsType[*apron.Error](err); ok && e.Code != apron.CodeRetryAfter && e.Code != apron.CodeInternalError {
		m.f.host.Logger().Warn("the mirror's server refused a record of the owner's", "owner", m.p.address, "log_id", r.logID.String(), "error", err)
		err = nil
	}
	return err
}

// forgetDiscarded lets go of the mirror's keys of the messages whose
// copies history retention discarded here, which nothing reads once the
// copy is gone: the latest snapshot and reactions applied of each of
// the owner's messages (changeCopy, applyReactions), for the mirror
// rooms whose floors moved, and the reactions sent of each message here
// (sendReactions). A message the index no longer finds is gone.
func (m *mirror) forgetDiscarded(floors map[string]apron.LogID) error {
	m.f.mu.Lock()
	shares := m.sharesLocked()
	m.f.mu.Unlock()
	kv, link := m.f.host.Store(), m.p.link
	moved := false
	for _, s := range shares {
		if _, ok := floors[s.MirrorRoom]; !ok {
			continue
		}
		moved = true
		for _, kind := range []string{"seen", "reactions"} {
			prefix := m.key(kind, s.OwnerRoom, "")
			for _, key := range kv.Keys(prefix) {
				if _, found := link.Find(s.OwnerRoom, strings.TrimPrefix(key, prefix)); found {
					continue
				}
				if err := kv.Delete(key); err != nil {
					return err
				}
			}
		}
	}
	if !moved {
		return nil
	}
	prefix := m.key("sent", "")
	for _, key := range kv.Keys(prefix) {
		if id, err := apron.ParseLogID(strings.TrimPrefix(key, prefix)); err == nil {
			if _, kept := link.Message(id); kept {
				continue
			}
		}
		if err := kv.Delete(key); err != nil {
			return err
		}
	}
	return nil
}

// applyMembership stops a mirror room when the record shows the link's
// own leave of its room (after the share began: an older one is of an
// earlier share).
func (m *mirror) applyMembership(ctx context.Context, conn *client.Conn, record apron.Membership) {
	s, ok := m.share(record.RoomID)
	if !ok || record.LogID <= s.Start {
		return
	}
	for _, member := range record.Members {
		if !member.Joined && member.User.UserID == conn.UserID() {
			m.stop(ctx, s.OwnerRoom, "This room no longer mirrors room `"+s.OwnerRoom+"` of "+hostOf(m.p.address)+", which stopped sharing it.")
		}
	}
}

// origin is where a user of the owner's records is from.
type origin uint8

const (
	// fromOwner is a user of the owner's, which is a remote user here.
	fromOwner origin = iota
	// fromHere is a user of this server's, which the owner wrote as its
	// remote user.
	fromHere
	// fromRelayed is a remote user of the owner's of a third server
	// (another mirror, or a network the owner bridges), whose
	// ext.remote names its server: a remote user here too, of that
	// server, relayed by the link to the owner (RemoteUserKey.Server).
	fromRelayed
	// fromElsewhere is a user of a third server whose server the owner
	// does not name, and fromSystem a system identity: neither is
	// mirrored.
	fromElsewhere
	fromSystem
)

// originOf is where the owner's user u is from, and who it is there, as
// the recipe maps them: by ext.remote, and else by the form of the
// user_id. The key is its ID there, with, for a user relayed from a third
// server, that server's address, the key of its remote user here
// (aprond.Link.User).
func (m *mirror) originOf(u apron.User) (from origin, key aprond.RemoteUserKey) {
	if strings.HasPrefix(u.UserID, "~") {
		return fromSystem, aprond.RemoteUserKey{}
	}
	if remote, ok := u.Ext.Remote(); ok {
		switch {
		case remote.Server == m.f.self:
			return fromHere, aprond.RemoteUserKey{ID: remote.UserID}
		case remote.UserID != "" && remote.Server != m.p.address && remote.Via != m.f.self:
			return fromRelayed, aprond.RemoteUserKey{Server: remote.Server, ID: remote.UserID}
		}
		return fromElsewhere, aprond.RemoteUserKey{}
	}
	if id, host, ok := strings.Cut(u.UserID, "@"); ok {
		if mine, _ := apron.RemoteUserID(id, m.f.self); strings.EqualFold(mine, id+"@"+host) {
			return fromHere, aprond.RemoteUserKey{ID: id}
		}
		return fromElsewhere, aprond.RemoteUserKey{}
	}
	return fromOwner, aprond.RemoteUserKey{ID: u.UserID}
}

// remoteUser is the Actor of the remote user here of the owner's user u,
// of the owner's or relayed from a third server, made with its name if
// new, or nil for one that is not mirrored: of this server, a system
// identity, of a server the owner does not name, or one that another
// link here relays, links to, or took over (aprond.ErrRemoteUserTaken),
// such as a user of an IRC network both servers bridge, whose own link
// here posts its users: the mirror logs it, and skips its records.
func (m *mirror) remoteUser(ctx context.Context, u apron.User) (*aprond.Actor, error) {
	from, key := m.originOf(u)
	if from != fromOwner && from != fromRelayed {
		return nil, nil
	}
	actor, err := m.p.link.User(ctx, key, aprond.RemoteUserOptions{Name: u.Name})
	if from == fromRelayed && err != nil && ctx.Err() == nil {
		m.f.host.Logger().Warn("not mirroring a user the owner relays", "user", u.UserID, "server", key.Server, "error", err)
		return nil, nil
	}
	return actor, err
}

// applyMessage writes a snapshot of the owner's into a mirror room. A
// snapshot that moved a message out of a shared room deletes its copy
// there, as the recipe says; one that moved a message into a shared room
// is copied there as new.
func (m *mirror) applyMessage(ctx context.Context, msg apron.Message, live bool) error {
	moved := msg.PrevRoomID != "" && msg.PrevRoomID != msg.RoomID
	if from, ok := m.share(msg.PrevRoomID); moved && ok && msg.LogID > from.Start {
		if linked, found := m.p.link.Find(from.OwnerRoom, msg.MessageID.String()); found {
			gone := msg
			gone.Deleted = true
			if err := m.changeCopy(ctx, from, linked, gone); err != nil {
				return err
			}
		}
	}
	s, ok := m.share(msg.RoomID)
	if !ok || msg.LogID <= s.Start {
		return nil
	}
	link := m.p.link
	ownerID := msg.MessageID.String()
	from, key := m.originOf(msg.From)
	linked, found := link.Find(s.OwnerRoom, ownerID)
	if found && from == fromHere && !msg.Deleted {
		// Every edit of this server's user's message on the owner came
		// from here: one that arrives is the owner's record of an edit
		// here, maybe not the latest, which must not undo a later one.
		return nil
	}
	if found {
		return m.changeCopy(ctx, s, linked, msg)
	}
	// Not copied yet: a new message, one moved in, or, on a page that the
	// owner compacted, or whose start its retention let go of, a later
	// snapshot of a message from after the share, are copied; a change of
	// a message from before the share, or a tombstone, is not.
	if msg.Deleted || (msg.PrevLogID != 0 && msg.MessageID <= s.Start && !moved) {
		return nil
	}
	if from == fromHere {
		return m.recordOwn(ctx, s, msg, key.ID)
	}
	actor, err := m.remoteUser(ctx, msg.From)
	if actor == nil || err != nil {
		return err
	}
	// A message posted again, with the same owner's message_id, posts
	// nothing, and answers the one posted before.
	_, err = actor.Post(ctx, s.MirrorRoom, textOf(msg), m.postOptions(s, msg, live)...)
	return err
}

// changeCopy applies a new snapshot of a message copied: only if it is
// newer than the one applied, as reading the log again, after a crash or
// a rewind, hands the older ones again.
func (m *mirror) changeCopy(ctx context.Context, s share, linked aprond.Linked, msg apron.Message) error {
	kv, link := m.f.host.Store(), m.p.link
	seenKey := m.key("seen", s.OwnerRoom, msg.MessageID.String())
	var seen apron.LogID
	if _, err := kv.Get(seenKey, &seen); err != nil || msg.LogID <= seen || linked.Deleted {
		// aprond has no restore: a deleted copy stays deleted.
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
			err = m.p.link.Record(ctx, here, aprond.RemoteMessage{Room: s.OwnerRoom, Message: msg.MessageID.String()})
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
// Each set is applied apart: one this server refuses leaves out the
// emoji it refuses, such as a custom one it does not have, as the recipe
// says, and the other users' sets are applied all the same.
func (m *mirror) applyReactions(ctx context.Context, r apron.Reactions) error {
	s, ok := m.share(r.RoomID)
	if !ok {
		return nil
	}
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
		actor, err := m.remoteUser(ctx, reaction.From)
		if err != nil {
			return err
		}
		if actor == nil {
			continue
		}
		if err := setReactions(ctx, actor, linked.MessageID, reaction.Emojis); err != nil {
			if !refusal(err) {
				return err
			}
			m.f.host.Logger().Warn("the mirror's server refused a reaction set of the owner's", "user", actor.UserID(), "message_id", linked.MessageID.String(), "error", err)
		}
	}
	return kv.Put(seenKey, r.LogID)
}

// refusal reports whether err is a refusal that the same request would
// get again: an Apron error but retry_after and internal_error, and not
// the error a closed connection ended with, such as a token's expiry.
func refusal(err error) bool {
	e, ok := errors.AsType[*apron.Error](err)
	return ok && e.Code != apron.CodeRetryAfter && e.Code != apron.CodeInternalError && !errors.Is(err, apron.ErrClosed)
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

// applyProfile updates the name of the owner's user u, if it is a remote
// user here already.
func (m *mirror) applyProfile(ctx context.Context, u apron.User) error {
	from, key := m.originOf(u)
	if from != fromOwner && from != fromRelayed || u.Name == "" {
		return nil
	}
	userID, ok := m.p.link.UserID(key)
	if !ok {
		return nil
	}
	if here, ok := m.f.host.User(userID); !ok || here.Name == u.Name {
		return nil
	}
	actor, err := m.p.link.Actor(ctx, userID)
	if err != nil {
		return nil // another link's
	}
	return actor.SetProfile(ctx, apron.MeParams{Name: apron.To(u.Name)})
}

// outboundRooms are the partitions of the shared rooms an event goes out
// to on their owners (FollowBy's), each the owner's address and its
// room_id: of a mirror room's events, but those the link's own acts
// wrote, which came from the owner (Link.Outbound), which names the
// owner's room. The owner's address keeps two owners' rooms of one
// room_id apart.
func (f *Federation) outboundRooms(e aprond.Event) []string {
	f.mu.Lock()
	var links []*aprond.Link
	for _, p := range f.peers {
		if p.mirror != nil && p.link != nil {
			links = append(links, p.link)
		}
	}
	f.mu.Unlock()
	var rooms []string
	for _, link := range links {
		for _, room := range link.Outbound(e) {
			rooms = append(rooms, link.Address()+" "+room)
		}
	}
	return rooms
}

// memberships is the partition of memberships (FollowBy's), which no
// outbound room's is, as an address has no space.
const memberships = "~memberships"

// partition is FollowBy's: memberships, which tell when a link account
// leaves a shared room (owner role), and the events of each mirror room
// that go out to its owner (mirror role), each mirror room apart, so that
// one waiting on its owner holds up no other.
func (f *Federation) partition(e aprond.Event) []string {
	if e.Kind == aprond.EventMembership {
		return []string{memberships}
	}
	return f.outboundRooms(e)
}

// follow handles the events FollowBy hands it, by their partition.
func (f *Federation) follow(ctx context.Context, partition string, e aprond.Event) error {
	if partition == memberships {
		return f.followLinks(ctx, e)
	}
	return f.outbound(ctx, partition, e)
}

// outbound sends a write of this server's user in a mirror room to the
// owner and its room that partition names. A failed send fails the
// event, which FollowBy hands again.
func (f *Federation) outbound(ctx context.Context, partition string, e aprond.Event) error {
	address, room, _ := strings.Cut(partition, " ")
	f.mu.Lock()
	var m *mirror
	var s share
	if p := f.peers[address]; p != nil && p.mirror != nil {
		for _, candidate := range p.mirror.shares {
			if candidate.OwnerRoom == room {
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
		if remote.Room == s.OwnerRoom && remote.Kind == "" {
			return remote.Message
		}
	}
	return ""
}

// sendMessage sends a new message, an edit, or a deletion of this
// server's user to the owner, and records the owner's message_id of a
// new one. The owner posts it with this server's room and message_id
// (ext.remote), by which its record, when it arrives, is known as this
// message (recordOwn), whichever comes first. A record this server
// refuses, such as of a message moved out of the mirror room meanwhile,
// skips the event, which would otherwise hold up every later one of the
// room.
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
	deleted := msg.Deleted || m.p.link.Moved(e, s.OwnerRoom)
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
			return aprond.SkipEvent(cmp.Or(err, errors.New("the owner's result has no message_id")))
		}
		err = m.p.link.Record(ctx, msg.MessageID, aprond.RemoteMessage{Room: s.OwnerRoom, Message: posted.MessageID.String()})
		if err != nil && ctx.Err() == nil {
			return aprond.SkipEvent(err)
		}
		return err
	}
	ownerID := m.ownerMessage(s, msg.MessageID)
	if ownerID == "" {
		// A message from before the share, or one the owner refused.
		return nil
	}
	// The request id names the operation as well as the record: FollowBy
	// hands an event again after a restart (at least once), and the
	// earlier records of a message deleted meanwhile come redacted, as its
	// tombstone, so the post's own event then asks for the deletion, which
	// must be the same request as the deletion's, not the post's id with
	// other params (which the owner refuses).
	params := map[string]any{"room_id": s.OwnerRoom, "message_id": ownerID}
	id := "e" + msg.LogID.String()
	if deleted {
		params["deleted"] = true
		id = "d" + msg.MessageID.String()
	} else {
		params["body"] = body
	}
	_, err := m.act(ctx, s, author, id, "message", params)
	return err
}

// sendReactions sends the reactions of this server's users to the owner:
// the whole set of each user whose set changed since the mirror last sent
// it (an emptied one included), as a reactions request has it.
func (m *mirror) sendReactions(ctx context.Context, s share, e aprond.Event) error {
	var r apron.Reactions
	if err := json.Unmarshal(e.Record, &r); err != nil {
		return nil
	}
	ownerID := m.ownerMessage(s, r.MessageID)
	if ownerID == "" {
		return nil
	}
	kv := m.f.host.Store()
	sentKey := m.key("sent", r.MessageID.String())
	sent := make(map[string][]string)
	if _, err := kv.Get(sentKey, &sent); err != nil {
		return err
	}
	now := make(map[string][]string)
	for _, reaction := range r.Reactions {
		if _, ok := m.author(reaction.From.UserID); ok {
			now[reaction.From.UserID] = reaction.Emojis
		}
	}
	for userID := range sent {
		if _, ok := now[userID]; !ok {
			now[userID] = nil
		}
	}
	for userID, emojis := range now {
		if slices.Equal(emojis, sent[userID]) {
			continue
		}
		author, ok := m.author(userID)
		if !ok {
			continue
		}
		params := map[string]any{"message_id": ownerID, "emojis": append([]string{}, emojis...)}
		if _, err := m.act(ctx, s, author, "r"+e.LogID.String(), "reactions", params); err != nil {
			return err
		}
		if len(emojis) == 0 {
			delete(sent, userID)
		} else {
			sent[userID] = emojis
		}
		if err := kv.Put(sentKey, sent); err != nil {
			return err
		}
	}
	return nil
}

// maxFailures is how often the owner may fail one request with
// internal_error before the mirror gives up on it, so that it does not
// hold up the room's later writes for good.
const maxFailures = 5

// act sends a request of the user to the owner, through federation.act,
// with the request id <user_id>:<id>, so that one sent again, after a
// restart too, is a duplicate there (§1.2). The owner's refusal, such as
// removed for a user its moderators removed, is told to the user, as a
// ~private notice, as aprond gives the mirror no way to answer the
// user's own request with it; the write stays here (gap). not_joined
// means the owner stopped sharing the room, which stops the mirror room.
// It returns a nil result then.
func (m *mirror) act(ctx context.Context, s share, author aprond.User, id, method string, params any) (jsontext.Value, error) {
	conn, err := m.waitConn(ctx)
	if err != nil {
		return nil, err
	}
	requestID := requestID(author.ID, id)
	result, err := conn.CallID(ctx, requestID, "federation.act", map[string]any{
		"user_id": author.ID, "name": author.Name, "id": id, "method": method, "params": params,
	})
	e, refused := errors.AsType[*apron.Error](err)
	refused = refused && !errors.Is(err, apron.ErrClosed)
	if err == nil {
		m.connMu.Lock()
		delete(m.failed, requestID)
		m.connMu.Unlock()
	}
	if refused && e.Code == apron.CodeInternalError {
		m.connMu.Lock()
		m.failed[requestID]++
		refused = m.failed[requestID] >= maxFailures
		m.connMu.Unlock()
	}
	if !refused || e.Code == apron.CodeRetryAfter {
		return result, err
	}
	m.connMu.Lock()
	delete(m.failed, requestID)
	m.connMu.Unlock()
	m.f.host.Logger().Warn("the owner refused a write", "user", author.ID, "method", method, "error", err)
	host := hostOf(m.p.address)
	switch remoteReason(e) {
	case "not_joined":
		m.stop(ctx, s.OwnerRoom, "This room no longer mirrors room `"+s.OwnerRoom+"` of "+host+", which stopped sharing it.")
		m.f.host.Notice(author.ID, s.MirrorRoom, "Not sent to "+host+", which no longer shares this room.")
	case "removed":
		m.f.host.Notice(author.ID, s.MirrorRoom, "Not sent to "+host+": you were removed from this room there.")
	default:
		m.f.host.Notice(author.ID, s.MirrorRoom, "Not sent to "+host+": "+e.Message)
	}
	return nil, nil
}

// remoteReason is the reason ext:remote gives an error, such as
// not_joined or removed, "" for none.
func remoteReason(e *apron.Error) string {
	var data struct {
		Ext struct {
			Remote string `json:"remote"`
		} `json:"ext"`
	}
	if e.Data == nil || e.DecodeData(&data) != nil {
		return ""
	}
	return data.Ext.Remote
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
