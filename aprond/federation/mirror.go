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
// room; Start the owner room's latest_log_id when it was connected, before
// which nothing of it is copied. A stopped share takes no more writes, and
// keeps its copies.
type share struct {
	OwnerRoom  string      `json:"owner_room"`
	MirrorRoom string      `json:"mirror_room"`
	Parent     string      `json:"parent,omitempty"`
	Start      apron.LogID `json:"start"`
	Stopped    bool        `json:"stopped,omitempty"`

	m *mirror
}

// rewind is a room to read again from From, or, without Room, every room:
// one connected while the mirror reads the owner's log already, whose
// records the mirror skipped before its mirror room existed.
type rewind struct {
	Room string      `json:"room"`
	From apron.LogID `json:"from"`
}

// mirrorState is what the store keeps of a mirror, but its place.
type mirrorState struct {
	Token   string   `json:"token"`
	Shares  []share  `json:"shares"`
	Rewinds []rewind `json:"rewinds,omitempty"`
}

// mirror is the mirror role for one owner.
type mirror struct {
	f *Federation
	p *peer

	// Guarded by f.mu: the token the mirror signs in with; the shares, by
	// the owner's room_id, which mirror now, and those stopped; the
	// owner's rooms that a /remote connect under way connects; the rooms
	// to read again; its place in the owner's log, up to which it applied
	// every record; and the latest record it began to apply (reach), which
	// its place reaches once that is done.
	token      string
	shares     map[string]*share
	stopped    []*share
	connecting map[string]bool
	rewinds    []rewind
	cursor     apron.LogID
	reached    apron.LogID

	// wake asks the goroutine to connect, or, connected, to read the log
	// again and send what waits.
	wake chan struct{}
	// slots bounds the requests at once on the connection, and pace the
	// frames a second (the recipe's convention).
	slots chan struct{}
	pace  *rate.Limiter

	// profileMu is held while a name is sent (sendProfile).
	profileMu sync.Mutex
	// threadMu is held while a mirror thread is made (makeThread), which
	// /remote connect's listing of the threads and the owner's records of
	// them, on the mirror's connection, may both ask for at once.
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
	// running is set once the goroutine runs; flushing while flush runs,
	// and flushNext is the flush to run then, asked for meanwhile, on the
	// connection there was: this one may be of the session before.
	running, flushing bool
	flushNext         func()
	// state is the connection's, as /remote list shows it.
	state MirrorState
}

func newMirror(f *Federation, p *peer) *mirror {
	return &mirror{
		f: f, p: p, shares: make(map[string]*share), connecting: make(map[string]bool), wake: make(chan struct{}, 1),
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
	m.token, m.rewinds = state.Token, state.Rewinds
	for i := range state.Shares {
		s := &state.Shares[i]
		s.m = m
		if s.Stopped {
			m.stopped = append(m.stopped, s)
		} else {
			m.shares[s.OwnerRoom] = s
		}
		f.rooms[s.MirrorRoom] = s
	}
	return m, nil
}

// saveLocked keeps the mirror's state in the store; f.mu is held.
func (m *mirror) saveLocked() error {
	state := mirrorState{Token: m.token, Rewinds: m.rewinds}
	for _, s := range m.shares {
		state.Shares = append(state.Shares, *s)
	}
	for _, s := range m.stopped {
		state.Shares = append(state.Shares, *s)
	}
	slices.SortFunc(state.Shares, func(a, b share) int { return strings.Compare(a.MirrorRoom, b.MirrorRoom) })
	return m.f.host.Store().Put(keyMirror+m.p.address, state)
}

// sharesList is a copy of the mirror's shares, stopped ones too.
func (m *mirror) sharesList() []share {
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	var list []share
	for _, s := range m.shares {
		list = append(list, *s)
	}
	for _, s := range m.stopped {
		list = append(list, *s)
	}
	slices.SortFunc(list, func(a, b share) int { return strings.Compare(a.MirrorRoom, b.MirrorRoom) })
	return list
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

// mirrorsLocked reports whether s, a share or a copy of one, mirrors now:
// it neither stopped nor made way for a later one of its room; f.mu is
// held.
func (m *mirror) mirrorsLocked(s *share) bool {
	now, ok := m.shares[s.OwnerRoom]
	return ok && now.MirrorRoom == s.MirrorRoom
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

// reach notes that the mirror applies the owner's records up to id from
// now on, by the shares there are then.
func (m *mirror) reach(id apron.LogID) {
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	m.reached = max(m.reached, id)
}

// readAgainLocked keeps that r is to be read again, if the mirror may have
// passed records after r.From; f.mu is held, and the caller saves the
// state.
func (m *mirror) readAgainLocked(r rewind) {
	if r.From < max(m.cursor, m.reached) {
		m.rewinds = append(m.rewinds, r)
	}
}

// position is the mirror's place.
func (m *mirror) position() apron.LogID {
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	return m.cursor
}

// wakeUp asks the goroutine to connect, or to read again.
func (m *mirror) wakeUp() {
	select {
	case m.wake <- struct{}{}:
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
// invite's token, checks that the link is this server's, makes a mirror
// room for the invite's room, with its members and the threads the link
// has joined, and mirrors it from now on.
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
	// What the mirror applied by now, the listings below have.
	seen := max(m.cursor, m.reached)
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
	listed, err := conn.RoomList(ctx, apron.RoomListParams{RoomID: ownerRoom, Members: true})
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
	s := &share{OwnerRoom: ownerRoom, MirrorRoom: mirrorRoom, Start: room.LatestLogID, m: m}
	f.mu.Lock()
	fresh := m.cursor == 0
	m.token = token
	m.shares[ownerRoom] = s
	f.rooms[mirrorRoom] = s
	if fresh {
		m.cursor = room.LatestLogID
	} else {
		m.readAgainLocked(rewind{Room: ownerRoom, From: room.LatestLogID})
	}
	err = m.saveLocked()
	if err == nil {
		// Under f.mu, as the mirror may move its place meanwhile.
		err = f.host.Store().Put(m.key("cursor"), m.cursor)
	}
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
	users := usersByID(listed.Users)
	m.seed(ctx, mirrorRoom, room.Members, users)
	m.seedThreads(ctx, conn, s)
	// The owner's records since it listed the room, which the mirror may
	// have applied before the listings were: messages of a thread that had
	// no mirror thread yet, and leaves of members seeded since. Every room,
	// as the threads are rooms of their own, but none from before: the
	// room's latest record may be far older than the others'.
	f.mu.Lock()
	m.readAgainLocked(rewind{From: max(room.LatestLogID, seen)})
	err = m.saveLocked()
	f.mu.Unlock()
	if err != nil {
		return err
	}
	m.start()
	m.wakeUp()
	call.Notice(fmt.Sprintf("Connected: room `%s` mirrors %s of %s from now on.", mirrorRoom, cmp.Or(room.Title, "room `"+ownerRoom+"`"), p.host))
	return nil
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
func (m *mirror) seed(ctx context.Context, mirrorRoom string, members []apron.CurrentUser, users map[string]apron.User) {
	for _, member := range members {
		u, ok := users[member.UserID]
		if !ok {
			u = member.User
		}
		actor, _, err := m.remoteUser(ctx, u)
		if err != nil || actor == nil {
			continue
		}
		if err := actor.Join(ctx, mirrorRoom); err != nil && !refusal(err) {
			m.f.host.Logger().Warn("joining an owner's member to a mirror room", "owner", m.p.address, "user", actor.UserID(), "error", err)
		}
	}
}

// seedThreads makes a mirror thread for each thread of the share's room
// that the link has joined, at any depth, with its members.
func (m *mirror) seedThreads(ctx context.Context, conn *client.Conn, s *share) {
	listed, err := conn.RoomList(ctx, apron.RoomListParams{ParentRoomID: s.OwnerRoom, Filter: apron.RoomsJoined, Members: true})
	if err != nil {
		m.f.host.Logger().Warn("listing the threads of a shared room", "owner", m.p.address, "room", s.OwnerRoom, "error", err)
		return
	}
	users := usersByID(listed.Users)
	for _, thread := range listed.Joined {
		if thread.Private {
			continue
		}
		made, err := m.makeThread(ctx, thread.Room, s, s.Start, thread.Members, users)
		if err != nil || made == nil {
			continue
		}
		m.seedThreads(ctx, conn, made)
	}
}

// makeThread makes the mirror thread of the owner's thread record, a
// thread of the share parent's room, from start, with its first members:
// this server's own users join it as themselves, and the owner's as
// their remote users. A thread mirrored already gets the members alone.
// It returns the thread's share, nil when parent's room stopped.
func (m *mirror) makeThread(ctx context.Context, record apron.Room, parent *share, start apron.LogID, members []apron.CurrentUser, users map[string]apron.User) (*share, error) {
	// One at a time, so that a thread gets one mirror thread.
	m.threadMu.Lock()
	defer m.threadMu.Unlock()
	m.f.mu.Lock()
	if s, ok := m.shares[record.RoomID]; ok {
		m.f.mu.Unlock()
		m.seed(ctx, s.MirrorRoom, members, users)
		return s, nil
	}
	if !m.mirrorsLocked(parent) {
		m.f.mu.Unlock()
		return nil, nil
	}
	m.f.mu.Unlock()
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
	s := &share{OwnerRoom: record.RoomID, MirrorRoom: id, Parent: parent.OwnerRoom, Start: start, m: m}
	m.f.mu.Lock()
	mirrored := m.mirrorsLocked(parent)
	if mirrored {
		m.shares[record.RoomID] = s
	} else {
		// The room stopped as its thread was made (stop), which stops too.
		s.Stopped = true
		m.stopped = append(m.stopped, s)
	}
	m.f.rooms[id] = s
	err = m.saveLocked()
	m.f.mu.Unlock()
	if err != nil || !mirrored {
		return nil, err
	}
	if err := m.f.bind(m.p); err != nil {
		return nil, err
	}
	m.seed(ctx, id, members, users)
	return s, nil
}

// unshare is /remote unshare in a mirror room: the link leaves the owner's
// room, which stops sharing it with this server, and the room stops.
func (m *mirror) unshare(ctx context.Context, s share) error {
	if s.Stopped {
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
		s.Stopped = true
		m.stopped = append(m.stopped, s)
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
	if err := m.checkShares(ctx, conn); err != nil {
		return err
	}
	go m.flush(ctx, conn)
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
			go m.flush(ctx, conn)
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
	m.mu.Lock()
	m.busy++
	q := m.queue
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.busy--
		m.active = time.Now()
		m.mu.Unlock()
	}()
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

// checkShares stops the mirror rooms whose rooms the link is no longer
// in, which history without room_id leaves out, or that are public for a
// room the owner made private, and the mirror threads whose threads the
// link left.
func (m *mirror) checkShares(ctx context.Context, conn *client.Conn) error {
	// The shares from before the owner lists the rooms: one that a /remote
	// connect keeps meanwhile is of a room the link may have joined since.
	shares := m.sharesList()
	raw, _, err := m.call(ctx, conn, "", "room_list", apron.RoomListParams{Filter: apron.RoomsJoined}, false)
	if err != nil {
		return err
	}
	var listed apron.RoomListResult
	if err := json.Unmarshal(raw, &listed); err != nil {
		return err
	}
	joined := make(map[string]apron.RoomView)
	for _, room := range listed.Joined {
		joined[room.RoomID] = room
	}
	parents := make(map[string]bool)
	for _, s := range shares {
		switch {
		case s.Stopped:
		case s.Parent != "":
			parents[s.Parent] = true
		default:
			room, ok := joined[s.OwnerRoom]
			if !ok {
				m.stop(ctx, s.OwnerRoom, m.stoppedBy())
				continue
			}
			m.checkPrivate(ctx, s, room.Private)
		}
	}
	for parent := range parents {
		if _, ok := m.share(parent); !ok {
			continue
		}
		shares := m.sharesList()
		raw, _, err := m.call(ctx, conn, "", "room_list", apron.RoomListParams{ParentRoomID: parent, Filter: apron.RoomsJoined}, false)
		if refusal(err) {
			continue
		}
		if err != nil {
			return err
		}
		var threads apron.RoomListResult
		if err := json.Unmarshal(raw, &threads); err != nil {
			return err
		}
		in := make(map[string]bool)
		for _, room := range threads.Joined {
			in[room.RoomID] = true
		}
		for _, s := range shares {
			if !s.Stopped && s.Parent == parent && !in[s.OwnerRoom] {
				m.stop(ctx, s.OwnerRoom, m.stoppedBy())
			}
		}
	}
	return nil
}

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
// link is in as one, and then the rooms to read again, applying each
// page's records in log_id order across its arrays.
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
		if err := m.applyPage(ctx, page, false); err != nil {
			return err
		}
		if page.LastLogID == 0 || !page.More {
			if page.LastLogID > 0 {
				return cmp.Or(m.advance(page.LastLogID), m.rewind(ctx, conn))
			}
			return m.rewind(ctx, conn)
		}
		if err := m.advance(page.LastLogID); err != nil {
			return err
		}
		after = page.LastLogID + 1
	}
}

// rewind reads again the rooms connected while the mirror read the log
// already, from where each mirror room starts to the mirror's place.
func (m *mirror) rewind(ctx context.Context, conn *client.Conn) error {
	for {
		m.f.mu.Lock()
		if len(m.rewinds) == 0 {
			m.f.mu.Unlock()
			return nil
		}
		r := m.rewinds[0]
		through := m.cursor
		m.f.mu.Unlock()
		after := r.From + 1
		for after <= through {
			page, err := m.history(ctx, conn, apron.HistoryParams{RoomID: r.Room, After: apron.At(after), Before: apron.At(through), Limit: historyPage})
			if refusal(err) {
				break
			}
			if err != nil {
				return err
			}
			if err := m.applyPage(ctx, page, false); err != nil {
				return err
			}
			if page.LastLogID == 0 || !page.More {
				break
			}
			after = page.LastLogID + 1
		}
		// The first alone, as only this removes any: the same one added
		// meanwhile is of records this may have read before it was.
		m.f.mu.Lock()
		m.rewinds = m.rewinds[1:]
		err := m.saveLocked()
		m.f.mu.Unlock()
		if err != nil {
			return err
		}
	}
}

// history reads a page of the owner's log.
func (m *mirror) history(ctx context.Context, conn *client.Conn, params apron.HistoryParams) (apron.HistoryResult, error) {
	raw, _, err := m.call(ctx, conn, "", "history", params, false)
	if err != nil {
		return apron.HistoryResult{}, err
	}
	var page apron.HistoryResult
	err = json.Unmarshal(raw, &page)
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
