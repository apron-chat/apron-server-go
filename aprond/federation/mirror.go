package federation

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/client"
	"github.com/apron-chat/apron-server-go/aprond"
)

// The mirror's side, for one owner: its token, the mirror rooms and
// threads, its place in the owner's log, and its connection, which one
// goroutine keeps (run): it signs in as the link, stops the mirror rooms
// whose rooms the link has left, reads the owner's log from its place,
// every shared room as one, with history, then applies what arrives live,
// and closes the connection once it has nothing to do for the linger,
// when the owner can wake it with a webhook.

// share is a mirror room or thread: the owner's room it mirrors, and the
// room here. Parent is the owner's room it is a thread of, "" for a mirror
// room; Start the owner's latest log_id when the room was connected, up to
// which nothing of it, or of its threads, is copied.
type share struct {
	OwnerRoom  string      `json:"owner_room"`
	MirrorRoom string      `json:"mirror_room"`
	Parent     string      `json:"parent,omitempty"`
	Start      apron.LogID `json:"start"`
	State      shareState  `json:"state,omitempty"`

	m *mirror
}

// shareState is how far a share is. A mirror room goes through them in
// order, each kept before the next begins, so that what a closed connection
// or a restart cuts short is done again on the next connection; a thread
// starts at shareMirrors, as what it lacks its mirror room's state says.
type shareState string

const (
	// shareListing is a mirror room /remote connect made, whose members and
	// threads the mirror has yet to take from the owner's listings (fill).
	shareListing shareState = "listing"
	// shareReading is one that has them, whose records since Start the
	// mirror has yet to read again (readAgain): it passed those of a thread
	// before that had its mirror thread, and what the owner logged after it
	// answered a listing may have been applied before the listing.
	shareReading shareState = "reading"
	// shareMirrors is one that has every record up to the mirror's place.
	shareMirrors shareState = ""
	// shareStopped is one that no longer mirrors: it takes no more writes,
	// and keeps its copies.
	shareStopped shareState = "stopped"
)

func (s share) stopped() bool { return s.State == shareStopped }

// mirrorState is what the store keeps of a mirror, but its place.
type mirrorState struct {
	Token  string        `json:"token"`
	Shares []storedShare `json:"shares"`
	// Rewinds are the rooms to read again that a version before shareState
	// left, which shareReading is now.
	Rewinds []struct {
		Room string `json:"room"`
	} `json:"rewinds,omitempty"`
}

// storedShare is a share with what a version before shareState kept of it,
// and reads, after a rollback.
type storedShare struct {
	share   `json:",embed"`
	Stopped bool `json:"stopped,omitempty"`
}

// mirror is the mirror role for one owner.
type mirror struct {
	f *Federation
	p *peer

	// Guarded by f.mu: the token the mirror signs in with; the shares that
	// have not stopped, by the owner's room_id (f.rooms has those that did
	// too); the owner's rooms that a /remote connect under way connects; and
	// its place in the owner's log, up to which it applied every record.
	token      string
	shares     map[string]*share
	connecting map[string]bool
	cursor     apron.LogID

	// wake asks the goroutine to connect, or, connected, to read the log
	// again and send what waits.
	wake chan struct{}
	// fresh asks a session's keepShares to fill the rooms that a /remote
	// connect made since.
	fresh chan struct{}
	// slots bounds the requests at once on the connection, and pace the
	// frames a second (the recipe's convention).
	slots chan struct{}
	pace  *rate.Limiter

	// profileMu is held while a name is sent (sendProfile).
	profileMu sync.Mutex
	// threadMu is held while a mirror thread is made (makeThread), which
	// the owner's listing of the threads (fill) and its records of them may
	// both ask for at once.
	threadMu sync.Mutex

	mu sync.Mutex
	// conn is the connection to the owner, nil while there is none, and
	// queue its live frames; connected is closed once there is one.
	conn      *client.Conn
	queue     *frameQueue
	connected chan struct{}
	// applied is the number of the latest of queue's frames applied, and
	// appliedChanged is closed when it moves.
	applied        uint64
	appliedChanged chan struct{}
	// endpointID and keys are the webhook's (wake.go), kept while the
	// mirror sleeps, which its calls are checked with; busy counts the
	// requests under way, and active is when the connection last did
	// anything.
	endpointID string
	keys       []ed25519.PublicKey
	busy       int
	active     time.Time
	// running is set once the goroutine runs.
	running bool
	// state is the connection's, as /remote list shows it.
	state MirrorState
}

func newMirror(f *Federation, p *peer) *mirror {
	return &mirror{
		f: f, p: p, shares: make(map[string]*share), connecting: make(map[string]bool),
		wake: make(chan struct{}, 1), fresh: make(chan struct{}, 1),
		slots: make(chan struct{}, 4), pace: rate.NewLimiter(10, 10), connected: make(chan struct{}),
		state: MirrorConnecting,
	}
}

// MirrorState is the state of a mirror's connection to the owner of the
// rooms it mirrors, as /remote list shows it.
type MirrorState string

const (
	// MirrorConnecting is a mirror that connects: at a start, or again
	// after its connection ended, after a wait that grows from a second
	// to 30.
	MirrorConnecting MirrorState = "connecting"
	// MirrorConnected is one connected, which has the owner's records
	// live.
	MirrorConnected MirrorState = "connected"
	// MirrorAsleep is one that closed its connection after the linger with
	// nothing to do. It connects again when the owner calls its webhook,
	// for its users' writes, and every ten minutes.
	MirrorAsleep MirrorState = "asleep"
	// MirrorRefused is one whose token the owner refused, or that /remote
	// revoke forgot. It tries again as one asleep does, and connects once
	// a /remote connect gives it a token the owner takes.
	MirrorRefused MirrorState = "refused"
)

// Mirroring is the state of this server's connection to the owner at the
// address owner, whose rooms it mirrors, and false when it mirrors none,
// and never did, of that owner's.
func (f *Federation) Mirroring(owner string) (MirrorState, bool) {
	address, err := apron.NormalizeAddress(owner)
	if err != nil {
		return "", false
	}
	f.mu.Lock()
	p := f.peers[address]
	var m *mirror
	if p != nil {
		m = p.mirror
	}
	f.mu.Unlock()
	if m == nil {
		return "", false
	}
	return m.connState(), true
}

// connState is the state of the mirror's connection.
func (m *mirror) connState() MirrorState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state
}

// setState sets the state of the mirror's connection.
func (m *mirror) setState(state MirrorState) {
	m.mu.Lock()
	m.state = state
	m.mu.Unlock()
}

// key is a store key of the mirror's: kind, the owner's address, and the
// parts.
func (m *mirror) key(kind string, parts ...string) string {
	return strings.Join(append([]string{kind, m.p.address}, parts...), " ")
}

// loadMirror reads the mirror of p's from the store.
func loadMirror(f *Federation, p *peer) (*mirror, error) {
	m := newMirror(f, p)
	kv := f.host.Store()
	var state mirrorState
	if _, err := kv.Get(keyMirror+p.address, &state); err != nil {
		return nil, err
	}
	if _, err := kv.Get(m.key("cursor"), &m.cursor); err != nil {
		return nil, err
	}
	m.token = state.Token
	for i := range state.Shares {
		s := &state.Shares[i].share
		s.m = m
		if state.Shares[i].Stopped {
			s.State = shareStopped
		}
		if !s.stopped() {
			m.shares[s.OwnerRoom] = s
		}
		f.rooms[s.MirrorRoom] = s
	}
	for _, r := range state.Rewinds {
		if s, ok := m.shares[r.Room]; ok && s.State == shareMirrors {
			s.State = shareReading
		}
	}
	return m, nil
}

// saveLocked keeps the mirror's state in the store; f.mu is held.
func (m *mirror) saveLocked() error {
	state := mirrorState{Token: m.token}
	for _, s := range m.listLocked() {
		state.Shares = append(state.Shares, storedShare{s, s.stopped()})
	}
	return m.f.host.Store().Put(keyMirror+m.p.address, state)
}

// listLocked is a copy of the mirror's shares, stopped ones too; f.mu is
// held.
func (m *mirror) listLocked() []share {
	var list []share
	for _, s := range m.f.rooms {
		if s.m == m {
			list = append(list, *s)
		}
	}
	slices.SortFunc(list, func(a, b share) int { return strings.Compare(a.MirrorRoom, b.MirrorRoom) })
	return list
}

// sharesList is listLocked, without f.mu held.
func (m *mirror) sharesList() []share {
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	return m.listLocked()
}

// share is a copy of the mirror's share of the owner's room, and whether
// it mirrors now.
func (m *mirror) share(ownerRoom string) (share, bool) {
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	s, ok := m.shares[ownerRoom]
	if !ok {
		return share{}, false
	}
	return *s, true
}

// mirrorsLocked reports whether the share s has not stopped since it was
// copied; f.mu is held.
func (m *mirror) mirrorsLocked(s share) bool { return !m.f.rooms[s.MirrorRoom].stopped() }

// mirrors is mirrorsLocked, without f.mu held.
func (m *mirror) mirrors(s share) bool {
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	return m.mirrorsLocked(s)
}

// shareOf is a copy of the share of the mirror room or thread roomID
// here, stopped or not, and whether the room mirrors one.
func (f *Federation) shareOf(roomID string) (share, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.rooms[roomID]
	if !ok {
		return share{}, false
	}
	return *s, true
}

// advance keeps id as the mirror's place, when it is past it.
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

// position is the mirror's place.
func (m *mirror) position() apron.LogID {
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	return m.cursor
}

// wakeUp asks the goroutine to connect, or to read again.
func (m *mirror) wakeUp() { ask(m.wake) }

// ask leaves a request on c, which holds one at a time, for the goroutine
// that receives from it: more before it does are the same one.
func ask(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// forgetToken forgets the token, so that the mirror connects no more
// until a /remote connect gives it another (/remote revoke).
func (m *mirror) forgetToken() error {
	m.f.mu.Lock()
	m.token = ""
	err := m.saveLocked()
	m.f.mu.Unlock()
	m.mu.Lock()
	conn := m.conn
	m.mu.Unlock()
	if conn != nil {
		conn.Close()
	}
	return err
}

// ---- /remote connect, unshare, and stopping ----

// connect is /remote connect <invite>: it signs in to the owner with the
// invite's token, checks that the link is this server's, and makes a mirror
// room for the invite's room, which mirrors it from now on. The mirror's
// session gives it the room's members and the threads the link has joined
// (fill), as only it goes on when the connection ends, which connect waits
// for, for a while.
func (f *Federation) connect(ctx context.Context, call *aprond.CommandCall, invite string) error {
	server, ownerRoom, token, ok := parseInvite(invite)
	if !ok {
		return call.UsageError("the invite /remote invite gave on the other server, with server, room, and token")
	}
	address, err := apron.NormalizeAddress(server)
	if err != nil || address == f.self {
		return aprond.InvalidParams("The invite names no other server")
	}
	p := f.peer(address)
	f.mu.Lock()
	if p.mirror == nil {
		p.mirror = newMirror(f, p)
	}
	m := p.mirror
	if s, ok := m.shares[ownerRoom]; ok {
		f.mu.Unlock()
		return aprond.InvalidParams(fmt.Sprintf("Room `%s` of %s is mirrored here already, in `%s`", ownerRoom, p.host, s.MirrorRoom))
	}
	// Claimed until its share is kept, so that two admins who connect it at
	// once do not each make a mirror room of it.
	if m.connecting[ownerRoom] {
		f.mu.Unlock()
		return aprond.InvalidParams(fmt.Sprintf("Room `%s` of %s is being connected already", ownerRoom, p.host))
	}
	m.connecting[ownerRoom] = true
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(m.connecting, ownerRoom)
		f.mu.Unlock()
	}()
	conn, err := client.Dial(ctx, f.dialURL(address), apron.AuthParams{Scheme: "token", Token: token})
	if err != nil {
		return aprond.InvalidParams(fmt.Sprintf("%s refused the invite: %v", p.host, err))
	}
	defer conn.Close()
	you := conn.Identity()
	if remote, _ := you.Ext.Remote(); remote.Server != f.self || remote.UserID != "" {
		return aprond.InvalidParams(fmt.Sprintf("The invite signs in as %s, which is no link of this server's (%s) on %s", you.UserID, f.self, p.host))
	}
	// What the owner logged by now, of every room of the link's, before it
	// lists the room: its threads' records are no part of the room's latest.
	asking, cancel := context.WithTimeout(ctx, f.within)
	defer cancel()
	latest, err := m.history(asking, conn, apron.HistoryParams{Limit: 1})
	var listed apron.RoomListResult
	if err == nil {
		listed, err = m.list(asking, conn, apron.RoomListParams{RoomID: ownerRoom})
	}
	if err != nil && !refusal(err) {
		return aprond.InvalidParams(fmt.Sprintf("%s did not answer: %v", p.host, err))
	}
	if err != nil || len(listed.Joined) == 0 {
		return aprond.InvalidParams(fmt.Sprintf("%s does not share room `%s` with this server", p.host, ownerRoom))
	}
	room := listed.Joined[0]
	if room.IsThread() {
		return aprond.InvalidParams("The invite names a thread: invite to its room")
	}
	if err := f.bind(p); err != nil {
		return err
	}
	mirrorRoom, err := p.link.CreateRoom(ctx, aprond.LinkRoomOptions{
		Title: room.Title, Description: room.Description, Private: room.Private, Members: []string{call.User.ID},
	})
	if err != nil {
		return err
	}
	s := &share{OwnerRoom: ownerRoom, MirrorRoom: mirrorRoom, Start: max(latest.LatestLogID, room.LatestLogID), State: shareListing, m: m}
	f.mu.Lock()
	m.token = token
	if m.cursor == 0 {
		// Kept first, so that a crash in between leaves no share whose owner's
		// log is read from its start.
		m.cursor = s.Start
		err = f.host.Store().Put(m.key("cursor"), m.cursor)
	}
	m.shares[ownerRoom] = s
	f.rooms[mirrorRoom] = s
	err = cmp.Or(err, m.saveLocked())
	f.mu.Unlock()
	if err == nil {
		err = f.bind(p)
	}
	if err != nil {
		return err
	}
	// The admin's join goes to the owner, which the log's follower may
	// have passed over before the share was kept.
	if err := m.queueMembership(pending{User: call.User.ID, Room: ownerRoom, Joined: true, LogID: f.host.LastLogID()}); err != nil {
		return err
	}
	m.start()
	ask(m.fresh)
	m.wakeUp()
	// As long as a write waits for the owner.
	filling, stop := context.WithTimeout(ctx, f.within)
	defer stop()
	for {
		now, ok := m.share(ownerRoom)
		if !ok {
			return aprond.InvalidParams(p.host + " stopped sharing the room with this server as it was connected")
		}
		if now.State != shareListing || filling.Err() != nil {
			notice := fmt.Sprintf("Connected: room `%s` mirrors %s of %s from now on.", mirrorRoom, cmp.Or(room.Title, "room `"+ownerRoom+"`"), p.host)
			if now.State == shareListing {
				notice += " Not all its members and threads are here yet: the rest follow as " + p.host + " lists them."
			}
			call.Notice(notice)
			return nil
		}
		select {
		case <-filling.Done():
		case <-f.host.Context().Done():
			// The next start goes on with it.
			return aprond.ErrServerClosed
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// usersByID are complete user objects by user_id.
func usersByID(users []apron.CurrentUser) map[string]apron.User {
	byID := make(map[string]apron.User, len(users))
	for _, u := range users {
		byID[u.UserID] = u.User
	}
	return byID
}

// seed joins the owner's members of a room to its mirror room, the
// owner's users and those it relays as remote users here, from the
// owner's member list: not links, nor this server's own users, whose
// memberships here are this server's.
func (m *mirror) seed(ctx context.Context, mirrorRoom string, members []apron.CurrentUser, users map[string]apron.User) error {
	for _, member := range members {
		u, ok := users[member.UserID]
		if !ok {
			u = member.User
		}
		actor, _, err := m.remoteUser(ctx, u)
		if err != nil {
			return err
		}
		if actor == nil {
			continue
		}
		if err := m.skipRefusal(actor.Join(ctx, mirrorRoom), "a member of the owner's"); err != nil {
			return err
		}
	}
	return nil
}

// fill gives the mirror room s, which /remote connect made, its members and
// its threads, at any depth, with theirs, from the owner's listings. What
// the owner logged as it did is then read again (shareReading).
func (m *mirror) fill(ctx context.Context, conn *client.Conn, s share) error {
	listed, err := m.list(ctx, conn, apron.RoomListParams{RoomID: s.OwnerRoom, Members: true})
	if refusal(err) || err == nil && len(listed.Joined) == 0 {
		m.stop(ctx, s.OwnerRoom, m.stoppedBy())
		return nil
	}
	if err != nil {
		return err
	}
	if err := m.seed(ctx, s.MirrorRoom, listed.Joined[0].Members, usersByID(listed.Users)); err != nil {
		return err
	}
	if _, err := m.fillThreads(ctx, conn, s); err != nil {
		return err
	}
	err = m.setShareState(s, shareListing, shareReading)
	m.wakeUp()
	return err
}

// fillThreads makes a mirror thread for each thread of the share's room
// that the link has joined, with its members, and then for theirs. It
// reports false when the owner lists no threads of a thread, as one that has
// none refuses to: asking it for the next would spend its limit on lists.
func (m *mirror) fillThreads(ctx context.Context, conn *client.Conn, s share) (lists bool, err error) {
	listed, err := m.list(ctx, conn, apron.RoomListParams{ParentRoomID: s.OwnerRoom, Filter: apron.RoomsJoined, Members: true})
	if refusal(err) {
		// Unless the link just left this one.
		room, _ := m.list(ctx, conn, apron.RoomListParams{RoomID: s.OwnerRoom})
		return len(room.Joined) == 0, nil
	}
	if err != nil {
		return true, err
	}
	users := usersByID(listed.Users)
	var threads []share
	for _, view := range listed.Joined {
		thread, err := m.mirrorThread(ctx, view, s, users)
		if err := m.skipRefusal(err, "a thread of the owner's"); err != nil {
			return true, err
		}
		// One listed under a room that it is no thread of, as only a server
		// gone wrong would, might lead back here, without end.
		if thread != nil && thread.Parent == s.OwnerRoom {
			threads = append(threads, *thread)
		}
	}
	for _, thread := range threads {
		if lists, err := m.fillThreads(ctx, conn, thread); err != nil || !lists {
			return true, err
		}
	}
	return true, nil
}

// setShareState moves the share s from one state to the next, unless it is
// in another by now, such as stopped.
func (m *mirror) setShareState(s share, from, to shareState) error {
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	now := m.f.rooms[s.MirrorRoom]
	if now.State != from {
		return nil
	}
	now.State = to
	return m.saveLocked()
}

// mirrorThread makes the mirror thread of the owner's thread view, a thread
// of the share parent's room, or finds it, and joins its members to it. It
// returns nil for a private thread, which is not mirrored, and when
// parent's room stopped.
func (m *mirror) mirrorThread(ctx context.Context, view apron.RoomView, parent share, users map[string]apron.User) (*share, error) {
	if view.Private {
		return nil, nil
	}
	thread, err := m.makeThread(ctx, view.Room, parent, view.Members, users)
	if err != nil || thread == nil {
		return nil, err
	}
	return thread, m.seed(ctx, thread.MirrorRoom, view.Members, users)
}

// makeThread makes the mirror thread of the owner's thread record, a
// thread of the share parent's room, with those of members, of which users
// has the complete objects, that are this server's own users. It returns
// the thread's share, the one it has already too, and nil when parent's
// room stopped.
func (m *mirror) makeThread(ctx context.Context, record apron.Room, parent share, members []apron.CurrentUser, users map[string]apron.User) (*share, error) {
	// One at a time, so that a thread gets one mirror thread.
	m.threadMu.Lock()
	defer m.threadMu.Unlock()
	if s, ok := m.share(record.RoomID); ok {
		return &s, nil
	}
	if !m.mirrors(parent) {
		return nil, nil
	}
	var own []string
	for _, member := range members {
		u, ok := users[member.UserID]
		if !ok {
			u = member.User
		}
		if id, mine := m.ownUser(u); mine {
			if _, exists := m.f.host.User(id); exists {
				own = append(own, id)
			}
		}
	}
	id, err := m.p.link.CreateRoom(ctx, aprond.LinkRoomOptions{Parent: parent.MirrorRoom, Title: record.Title, Description: record.Description, Members: own})
	if err != nil {
		return nil, err
	}
	s := share{OwnerRoom: record.RoomID, MirrorRoom: id, Parent: parent.OwnerRoom, Start: parent.Start, m: m}
	m.f.mu.Lock()
	kept := s
	mirrored := m.mirrorsLocked(parent)
	if mirrored {
		m.shares[record.RoomID] = &kept
	} else {
		// The room stopped as its thread was made (stop), which stops too.
		kept.State = shareStopped
	}
	m.f.rooms[id] = &kept
	err = m.saveLocked()
	m.f.mu.Unlock()
	if err != nil || !mirrored {
		return nil, err
	}
	return &s, m.f.bind(m.p)
}

// unshare is /remote unshare in a mirror room: the link leaves the owner's
// room, which stops sharing it with this server, and the room stops.
func (m *mirror) unshare(ctx context.Context, s share) error {
	if s.stopped() {
		return aprond.InvalidParams("This room no longer mirrors " + m.p.host)
	}
	conn, err := m.connection(ctx)
	if err != nil {
		return unreachable(m.p.host)
	}
	if _, _, err := m.call(ctx, conn, "", "room_leave", apron.RoomLeaveParams{RoomID: s.OwnerRoom}, false); err != nil && !refusal(err) {
		return unreachable(m.p.host)
	}
	m.stop(ctx, s.OwnerRoom, "This room no longer mirrors "+m.p.host+": it was unshared here.")
	return nil
}

// stop stops mirroring the owner's room, and its threads: the link no
// longer acts in the mirror room, which keeps its copies, takes no more
// writes, and is told why.
func (m *mirror) stop(ctx context.Context, ownerRoom, why string) {
	m.f.mu.Lock()
	var stopped []*share
	var stopLocked func(room string)
	stopLocked = func(room string) {
		s, ok := m.shares[room]
		if !ok {
			return
		}
		delete(m.shares, room)
		s.State = shareStopped
		stopped = append(stopped, s)
		for _, other := range m.shares {
			if other.Parent == room {
				stopLocked(other.OwnerRoom)
			}
		}
	}
	stopLocked(ownerRoom)
	err := m.saveLocked()
	m.f.mu.Unlock()
	if len(stopped) == 0 {
		return
	}
	logger := m.f.host.Logger()
	if err == nil {
		err = m.f.bind(m.p)
	}
	if err != nil {
		logger.Warn("stopping a mirror room", "owner", m.p.address, "room", ownerRoom, "error", err)
	}
	for _, s := range stopped {
		logger.Info("a mirror room stops", "owner", m.p.address, "room", s.OwnerRoom, "mirror_room", s.MirrorRoom, "why", why)
		if s.OwnerRoom == ownerRoom {
			if err := m.f.host.RoomNotice(s.MirrorRoom, why); err != nil {
				logger.Warn("telling a mirror room it stopped", "room", s.MirrorRoom, "error", err)
			}
		}
	}
}

// stoppedBy is the notice of a mirror room the owner stopped sharing.
func (m *mirror) stoppedBy() string {
	return "This room no longer mirrors " + m.p.host + ", which stopped sharing it with this server."
}

// ---- The connection ----

// dialURL is where to dial the server at address.
func (f *Federation) dialURL(address string) string {
	if target, ok := f.dial[address]; ok {
		return target
	}
	return address
}

// errIdle ends a session that had nothing to do for the linger;
// errRefused one whose token the owner no longer takes, or that is no
// link of this server's.
var (
	errIdle    = errors.New("federation: idle")
	errRefused = errors.New("federation: the owner refused the link's token")
)

// pollEvery is how often a mirror that sleeps reads its owner's log, in
// case a webhook call was lost.
const pollEvery = 10 * time.Minute

// start runs the mirror's goroutine, once.
func (m *mirror) start() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running {
		return
	}
	m.running = true
	m.f.host.Go(m.run)
}

// run keeps the mirror's connection: it connects at once, and again after
// an end, after a wait that grows to 30 seconds, or when woken; and,
// after an idle end or a refused token, when woken, or every pollEvery.
func (m *mirror) run(ctx context.Context) {
	logger := m.f.host.Logger()
	backoff := m.f.least
	asleep := false
	for ctx.Err() == nil {
		if asleep {
			timer := time.NewTimer(pollEvery)
			select {
			case <-ctx.Done():
			case <-m.wake:
			case <-timer.C:
			}
			timer.Stop()
		}
		began := time.Now()
		err := m.session(ctx)
		switch {
		case ctx.Err() != nil:
			return
		case errors.Is(err, errIdle):
			m.setState(MirrorAsleep)
			asleep, backoff = true, m.f.least
			continue
		case errors.Is(err, errRefused):
			logger.Warn("the owner refuses the mirror's link", "owner", m.p.address, "error", err)
			m.setState(MirrorRefused)
			asleep = true
			continue
		}
		m.setState(MirrorConnecting)
		asleep = false
		logger.Info("the mirror's connection to its owner ended", "owner", m.p.address, "error", err)
		if time.Since(began) > 30*time.Second {
			backoff = m.f.least
		}
		// A write of a user's that waits for a connection (connection)
		// wakes the mirror at once, rather than after the wait.
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
		case <-m.wake:
		case <-timer.C:
		}
		timer.Stop()
		backoff = min(2*backoff, 30*time.Second)
	}
}

// session is one connection to the owner, until it ends.
func (m *mirror) session(ctx context.Context) error {
	m.f.mu.Lock()
	token := m.token
	m.f.mu.Unlock()
	if token == "" {
		return errRefused
	}
	q := newFrameQueue()
	conn, err := client.Dial(ctx, m.f.dialURL(m.p.address), apron.AuthParams{Scheme: "token", Token: token}, client.OnFrame(q.push))
	if e, ok := errors.AsType[*apron.Error](err); ok && e.Code == apron.CodeDenied {
		return fmt.Errorf("%w: %v", errRefused, err)
	}
	if err != nil {
		return err
	}
	defer conn.Close()
	if remote, _ := conn.Identity().Ext.Remote(); remote.Server != m.f.self || remote.UserID != "" {
		return fmt.Errorf("%w: %s is no link of this server's", errRefused, conn.UserID())
	}
	// What works beside the session ends with it, before the next begins.
	var beside sync.WaitGroup
	defer beside.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	m.setConn(conn, q)
	defer m.setConn(nil, nil)
	// A /remote revoke since the token was read above forgot it, and found
	// no connection to close; one from now on closes this one.
	m.f.mu.Lock()
	token = m.token
	m.f.mu.Unlock()
	if token == "" {
		return errRefused
	}
	sleeps := m.registerWake(ctx, conn)
	if err := m.checkRooms(ctx, conn); err != nil {
		return err
	}
	waiting := make(chan struct{}, 1)
	ask(waiting)
	beside.Go(func() { m.keepSending(ctx, conn, waiting) })
	beside.Go(func() { m.keepShares(ctx, conn) })
	if err := m.catchUp(ctx, conn); err != nil {
		return err
	}
	if err := m.applyQueued(ctx, conn); err != nil {
		return err
	}
	linger := m.f.Settings.Linger
	tick := time.NewTicker(max(linger/4, 100*time.Millisecond))
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-m.wake:
			if err := m.catchUp(ctx, conn); err != nil {
				return err
			}
			ask(waiting)
		case <-q.ready:
			if err := m.applyQueued(ctx, conn); err != nil {
				return err
			}
		case <-conn.Done():
			_ = m.applyQueued(ctx, conn)
			return conn.Err()
		case <-tick.C:
			if sleeps && linger > 0 {
				// What arrived meanwhile is applied before the close.
				if err := m.applyQueued(ctx, conn); err != nil {
					return err
				}
				if m.sleep(linger) {
					return errIdle
				}
			}
		}
	}
}

// setConn sets the connection to the owner and its queue, nil for none.
func (m *mirror) setConn(conn *client.Conn, q *frameQueue) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setConnLocked(conn, q)
}

// setConnLocked is setConn; m.mu is held.
func (m *mirror) setConnLocked(conn *client.Conn, q *frameQueue) {
	if conn == nil && m.conn == nil {
		return
	}
	m.conn, m.queue, m.applied = conn, q, 0
	m.active = time.Now()
	if conn != nil {
		m.state = MirrorConnected
		close(m.connected)
	} else {
		m.connected = make(chan struct{})
	}
	if m.appliedChanged != nil {
		close(m.appliedChanged)
		m.appliedChanged = nil
	}
}

// sleep lets go of the connection, for the session to close it, once it
// had nothing to do for the linger, and reports whether it did: in one
// step, so that the owner's call of the webhook either keeps the
// connection (active) or finds none, and wakes the mirror.
func (m *mirror) sleep(linger time.Duration) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.busy > 0 || time.Since(m.active) < linger {
		return false
	}
	m.setConnLocked(nil, nil)
	return true
}

// connection returns the connection to the owner, waking the goroutine
// and waiting for it, for a while, when there is none.
func (m *mirror) connection(ctx context.Context) (*client.Conn, error) {
	m.start()
	ctx, cancel := context.WithTimeout(ctx, m.f.waitConn)
	defer cancel()
	for {
		m.mu.Lock()
		conn, connected := m.conn, m.connected
		m.mu.Unlock()
		if conn != nil {
			return conn, nil
		}
		m.wakeUp()
		select {
		case <-connected:
		case <-ctx.Done():
			return nil, errNotConnected
		}
	}
}

// keepAwake keeps the mirror from letting go of its connection (sleep)
// until done is called, and for the linger from then on.
func (m *mirror) keepAwake() (done func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.busy++
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.busy--
		m.active = time.Now()
	}
}

// call sends a request on the connection, at most 4 at once and 10 a
// second; ordered, it returns once the frames the owner sent before the
// reply are queued, with their number, for waitApplied. id "" is the
// connection's own.
func (m *mirror) call(ctx context.Context, conn *client.Conn, id, method string, params any, ordered bool) (result []byte, mark uint64, err error) {
	select {
	case m.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	}
	defer func() { <-m.slots }()
	if err := m.pace.Wait(ctx); err != nil {
		return nil, 0, err
	}
	defer m.keepAwake()()
	m.mu.Lock()
	q := m.queue
	m.mu.Unlock()
	switch {
	case ordered:
		result, err = conn.CallOrdered(ctx, id, method, params)
		if q != nil {
			mark = q.count()
		}
	case id != "":
		result, err = conn.CallID(ctx, id, method, params)
	default:
		result, err = conn.Call(ctx, method, params)
	}
	return result, mark, err
}

// read is call for what the mirror reads of the owner's for itself, its log
// and its rooms: it waits as long as the owner's limits have it wait, on the
// connection, but a minute at most before it asks again. Another connection
// would be held to the same limits, and begin by reading the same again.
func (m *mirror) read(ctx context.Context, conn *client.Conn, method string, params, result any) error {
	for {
		raw, _, err := m.call(ctx, conn, "", method, params, false)
		delay, _, later := apron.RetryDelay(err)
		if !later {
			if err != nil {
				return err
			}
			return json.Unmarshal(raw, result)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-conn.Done():
			return conn.Err()
		case <-time.After(min(delay, time.Minute)):
		}
	}
}

// list reads a list of the owner's rooms.
func (m *mirror) list(ctx context.Context, conn *client.Conn, params apron.RoomListParams) (apron.RoomListResult, error) {
	var listed apron.RoomListResult
	err := m.read(ctx, conn, "room_list", params, &listed)
	return listed, err
}

// waitApplied waits until the frames up to mark of the connection conn's
// queue are applied, conn ends, or ctx is done.
func (m *mirror) waitApplied(ctx context.Context, conn *client.Conn, mark uint64) bool {
	for {
		m.mu.Lock()
		if m.conn != conn {
			m.mu.Unlock()
			return false
		}
		if m.applied >= mark {
			m.mu.Unlock()
			return true
		}
		if m.appliedChanged == nil {
			m.appliedChanged = make(chan struct{})
		}
		changed := m.appliedChanged
		m.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return false
		}
	}
}

// setApplied notes that the queue's frames up to seq are applied.
func (m *mirror) setApplied(q *frameQueue, seq uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.queue != q {
		return
	}
	m.applied = seq
	m.active = time.Now()
	if m.appliedChanged != nil {
		close(m.appliedChanged)
		m.appliedChanged = nil
	}
}

// checkRooms stops the mirror rooms whose rooms the link is no longer in,
// which history without room_id leaves out, or that are public for a room
// the owner made private.
func (m *mirror) checkRooms(ctx context.Context, conn *client.Conn) error {
	// The shares from before the owner lists the rooms: one that a /remote
	// connect keeps meanwhile is of a room the link may have joined since.
	shares := m.sharesList()
	listed, err := m.list(ctx, conn, apron.RoomListParams{Filter: apron.RoomsJoined})
	if err != nil {
		return err
	}
	joined := make(map[string]apron.RoomView)
	for _, room := range listed.Joined {
		joined[room.RoomID] = room
	}
	for _, s := range shares {
		if s.stopped() || s.Parent != "" {
			continue
		}
		room, ok := joined[s.OwnerRoom]
		if !ok {
			m.stop(ctx, s.OwnerRoom, m.stoppedBy())
			continue
		}
		m.checkPrivate(ctx, s, room.Private)
	}
	return nil
}

// checkThreads stops the mirror threads of the owner's room or thread
// parent whose threads the link is no longer in.
func (m *mirror) checkThreads(ctx context.Context, conn *client.Conn, parent string) error {
	// From before the list, as in checkRooms.
	shares := m.sharesList()
	listed, err := m.list(ctx, conn, apron.RoomListParams{ParentRoomID: parent, Filter: apron.RoomsJoined})
	if refusal(err) {
		return nil
	}
	if err != nil {
		return err
	}
	joined := make(map[string]bool)
	for _, room := range listed.Joined {
		joined[room.RoomID] = true
	}
	for _, s := range shares {
		if !s.stopped() && s.Parent == parent && !joined[s.OwnerRoom] {
			m.stop(ctx, s.OwnerRoom, m.stoppedBy())
		}
	}
	return nil
}

// keepShares works beside a session at what takes a list of the owner's for
// each room and thread, which the owner may limit to a few a minute: it
// gives the mirror rooms that /remote connect made their members and threads
// (fill), those left from the session before too, and, when there are none
// to do, checks once the threads there are (checkThreads).
func (m *mirror) keepShares(ctx context.Context, conn *client.Conn) {
	var parents []string
	for _, s := range m.sharesList() {
		if !s.stopped() && s.Parent != "" && !slices.Contains(parents, s.Parent) {
			parents = append(parents, s.Parent)
		}
	}
	step := func() (more bool, err error) {
		defer m.keepAwake()()
		for _, s := range m.sharesList() {
			if s.State == shareListing {
				return true, m.fill(ctx, conn, s)
			}
		}
		if len(parents) == 0 {
			return false, nil
		}
		parent := parents[0]
		parents = parents[1:]
		return true, m.checkThreads(ctx, conn, parent)
	}
	for ctx.Err() == nil {
		more, err := step()
		if err != nil && ctx.Err() == nil {
			m.f.host.Logger().Warn("reading the lists of the owner's rooms", "owner", m.p.address, "error", err)
		}
		var again <-chan time.Time
		switch {
		case err != nil:
			again = time.After(retryEvery)
		case more:
			continue
		}
		select {
		case <-ctx.Done():
		case <-m.fresh:
		case <-again:
		}
	}
}

// retryEvery is how long the mirror waits before it does again what failed
// for a reason that may pass.
const retryEvery = 30 * time.Second

// checkPrivate stops a public mirror room whose owner's room is private:
// its copies would show the owner's room to people who may not see it
// there. A private mirror room of a public room stays private.
func (m *mirror) checkPrivate(ctx context.Context, s share, private bool) {
	if room, ok := m.f.host.Room(s.MirrorRoom); private && ok && !room.Restricted && s.Parent == "" {
		m.stop(ctx, s.OwnerRoom, "This room no longer mirrors "+m.p.host+": the room there became private, and this one is public.")
	}
}

// ---- Reading the log ----

// historyPage is the most records a history page of the mirror's asks for.
const historyPage = 200

// catchUp reads the owner's log after the mirror's place, every room the
// link is in as one, and then what to read again.
func (m *mirror) catchUp(ctx context.Context, conn *client.Conn) error {
	after := m.position() + 1
	for {
		page, err := m.history(ctx, conn, apron.HistoryParams{After: apron.At(after), Limit: historyPage})
		if err != nil {
			return err
		}
		if bound := page.LowerBound(); bound > after && after > 1 {
			m.f.host.Logger().Warn("the owner's history no longer holds what the mirror missed", "owner", m.p.address, "from", after.String(), "to", bound.String())
		}
		if err := m.applyPage(ctx, page, ""); err != nil {
			return err
		}
		if page.LastLogID == 0 || !page.More {
			if page.LastLogID > 0 {
				return cmp.Or(m.advance(page.LastLogID), m.readAgain(ctx, conn))
			}
			return m.readAgain(ctx, conn)
		}
		if err := m.advance(page.LastLogID); err != nil {
			return err
		}
		after = page.LastLogID + 1
	}
}

// readAgain reads again, for each mirror room in shareReading, the owner's
// records from where it starts to the mirror's place, and applies those of
// the room and its threads.
func (m *mirror) readAgain(ctx context.Context, conn *client.Conn) error {
	for _, s := range m.sharesList() {
		if s.State != shareReading {
			continue
		}
		through := m.position()
		for after := s.Start + 1; after <= through; {
			page, err := m.history(ctx, conn, apron.HistoryParams{After: apron.At(after), Before: apron.At(through), Limit: historyPage})
			if err != nil {
				return err
			}
			if err := m.applyPage(ctx, page, s.OwnerRoom); err != nil {
				return err
			}
			if page.LastLogID == 0 || !page.More {
				break
			}
			after = page.LastLogID + 1
		}
		if err := m.setShareState(s, shareReading, shareMirrors); err != nil {
			return err
		}
	}
	return nil
}

// partOf reports whether a record is of the mirror room of the owner's room
// top, or of a thread below it: of one that is not mirrored yet, by the
// room its record says it is a thread of.
func (m *mirror) partOf(r record, top string) bool {
	room := r.roomID()
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	if _, ok := m.shares[room]; !ok && r.room != nil {
		room = r.room.ParentRoomID
	}
	for {
		s, ok := m.shares[room]
		switch {
		case !ok:
			return false
		case s.OwnerRoom == top:
			return true
		}
		room = s.Parent
	}
}

// history reads a page of the owner's log.
func (m *mirror) history(ctx context.Context, conn *client.Conn, params apron.HistoryParams) (apron.HistoryResult, error) {
	var page apron.HistoryResult
	err := m.read(ctx, conn, "history", params, &page)
	return page, err
}

// applyQueued applies the frames that arrived live, and moves the
// mirror's place past each record.
func (m *mirror) applyQueued(ctx context.Context, conn *client.Conn) error {
	m.mu.Lock()
	q := m.queue
	m.mu.Unlock()
	if q == nil {
		return nil
	}
	for _, f := range q.take() {
		if err := m.applyFrame(ctx, conn, f.frame); err != nil {
			return err
		}
		m.setApplied(q, f.seq)
	}
	return nil
}

// frameQueue holds the frames the owner sends live, numbered, for the
// session to apply in order: unbounded, as the session may be catching
// up meanwhile.
type frameQueue struct {
	mu     sync.Mutex
	frames []queued
	pushed uint64
	ready  chan struct{}
}

type queued struct {
	frame apron.Frame
	seq   uint64
}

func newFrameQueue() *frameQueue { return &frameQueue{ready: make(chan struct{}, 1)} }

func (q *frameQueue) push(frame apron.Frame) {
	q.mu.Lock()
	q.pushed++
	q.frames = append(q.frames, queued{frame, q.pushed})
	q.mu.Unlock()
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

func (q *frameQueue) take() []queued {
	q.mu.Lock()
	defer q.mu.Unlock()
	frames := q.frames
	q.frames = nil
	return frames
}

// count is the number of the latest frame pushed.
func (q *frameQueue) count() uint64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.pushed
}
