package federation

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/client"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/aprond"
)

// The mirror's side, for one owner: its token, the mirror rooms and
// threads, its place in the owner's log, and its connection, which one
// goroutine keeps (run). It signs in as the link, reads the owner's log from
// its place, every shared room as one, with history, once, then applies what
// arrives live, and closes the connection once it has nothing to do for the
// linger, when the owner can wake it with a webhook (session).
//
// That goroutine alone applies what the owner says, in the order it said it:
// its records, the link's joins and leaves, and its list of the rooms the
// link is in, which says what history does not (applyList). So it alone
// makes mirror threads, fills the rooms, and moves them from one state to
// the next (shareState), and waits for nothing but the log. A second one
// asks for that list, and sends what waits for the owner (work).

// share is a mirror room or thread: the owner's room it mirrors, and the
// room here. Parent is the owner's room it is a thread of, "" for a mirror
// room; Start the owner's log_id up to which nothing of it is copied: its
// latest when the room was connected, or when the thread was shared.
type share struct {
	OwnerRoom  string      `json:"owner_room"`
	MirrorRoom string      `json:"mirror_room"`
	Parent     string      `json:"parent,omitempty"`
	Start      apron.LogID `json:"start"`
	State      shareState  `json:"state,omitempty"`

	// read is how far one in shareReading has been read again, past Start.
	read apron.LogID
	m    *mirror
}

// shareState is how far a share is. Each goes through them in order, kept
// before the next begins, so that what a closed connection or a restart cuts
// short is done again. Its state says which records it takes (takes): those
// that arrive, or those read again, never both, so that it has them in the
// order of the log.
type shareState string

const (
	// shareListing is a mirror room or thread whose members are still to
	// come from the owner's list, or from the link's joining it (fill). It
	// takes no records.
	shareListing shareState = "listing"
	// shareReading is one that lacks the records from its Start to the
	// mirror's place, which it takes as they are read again (readAgain).
	shareReading shareState = "reading"
	// shareMirrors is one that has every record up to the mirror's place,
	// and takes those that arrive.
	shareMirrors shareState = ""
	// shareStopped is one that no longer mirrors: it takes no more writes,
	// and keeps its copies.
	shareStopped shareState = "stopped"
)

func (s share) stopped() bool { return s.State == shareStopped }

// mirrorState is what the store keeps of a mirror, but its places.
type mirrorState struct {
	Token string `json:"token"`
	// Refused is set when the owner refused the token, which the mirror
	// then forgot (refuse).
	Refused bool          `json:"refused,omitempty"`
	Shares  []storedShare `json:"shares"`
	// Rewinds are what a version before shareState left to read again: the
	// records after From of the owner's room Room, or of every one.
	Rewinds []struct {
		Room string      `json:"room"`
		From apron.LogID `json:"from"`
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

	// Guarded by f.mu: the token the mirror signs in with, "" once /remote
	// revoke forgot it, or once the owner refused it, when refused is set; the
	// shares that
	// have not stopped, by the owner's room_id (f.rooms has those that did
	// too); the owner's rooms that a /remote connect under way connects; its
	// place in the owner's log, up to which it applied every record; and
	// look, its place when it first wanted the owner's list of the link's rooms
	// that it still waits for, as a connection began or a room was connected,
	// or 0 once one is applied whole (applyList): a thread that the list shows
	// may have been shared since then.
	token      string
	refused    bool
	shares     map[string]*share
	connecting map[string]bool
	cursor     apron.LogID
	look       apron.LogID

	// wake asks for a connection, and, on one, for a turn of work.
	wake chan struct{}
	// slots bounds the requests at once on the connection, and pace the
	// frames a second (the recipe's convention).
	slots chan struct{}
	pace  *rate.Limiter

	// later is what the owner put off, or failed at, by what it is of
	// (listKey), and retry the timer that wakes the mirror for the first of
	// them (putOff). The work's alone.
	later map[string]putOff
	retry *time.Timer
	// asked is how often the mirror asked for the members of each of the
	// owner's rooms that needs them still (askList). The work's alone.
	asked map[string]int
	// unlisted is set when the last connection ended before the owner's list:
	// the link may have been out of any room for as long. The session's alone.
	unlisted bool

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
	// want is the list of the link's rooms that the mirror is to ask for, and
	// anew is set when it is for a room connected since the last, whatever the
	// owner failed at before.
	want wantedList
	anew bool
	// state is the connection's, as /remote list shows it.
	state MirrorState
}

func newMirror(f *Federation, p *peer) *mirror {
	return &mirror{
		f: f, p: p, shares: make(map[string]*share), connecting: make(map[string]bool),
		wake: make(chan struct{}, 1), later: make(map[string]putOff),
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
	// MirrorRefused is one whose token the owner refused, which it
	// forgot. Its mirror rooms stop, for now: they keep their copies, and
	// take no more writes. It does not connect until a /remote connect
	// gives it another token, and then the rooms go on from where they
	// stopped.
	MirrorRefused MirrorState = "refused"
	// MirrorRevoked is one whose token /remote revoke forgot here. It
	// does not connect until a /remote connect gives it another.
	MirrorRevoked MirrorState = "revoked"
)

// Mirroring is the state of this server's connection to the owner at the
// address owner, whose rooms it mirrors, and false when it mirrors none,
// and never did, of that owner's.
func (f *Federation) Mirroring(owner string) (MirrorState, bool) {
	address, err := remote.NormalizeAddress(owner)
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

// loadMirror reads the mirror of p's from the store.
func loadMirror(f *Federation, p *peer) (*mirror, error) {
	m := newMirror(f, p)
	kv := f.host.Store()
	var state mirrorState
	if _, err := kv.Get(mirrorKey(p.address), &state); err != nil {
		return nil, err
	}
	if _, err := kv.Get(m.cursorKey(), &m.cursor); err != nil {
		return nil, err
	}
	if _, err := kv.Get(m.lookKey(), &m.look); err != nil {
		return nil, err
	}
	m.token, m.refused, m.unlisted = state.Token, state.Refused, m.look != 0
	// A version that sent each user's name once kept which it sent; each
	// request carries the name now (asUser).
	for _, key := range kv.Keys(m.prefix(kindOwn)) {
		if err := kv.Delete(key); err != nil {
			return nil, err
		}
	}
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
		for _, s := range m.shares {
			if r.Room == "" || r.Room == s.OwnerRoom {
				// The records between are applied: only those after From
				// were read again.
				s.State, s.Start = shareReading, max(s.Start, r.From)
			}
		}
	}
	return m, nil
}

// saveLocked keeps the mirror's state in the store; f.mu is held.
func (m *mirror) saveLocked() error {
	state := mirrorState{Token: m.token, Refused: m.refused}
	for _, s := range m.listLocked() {
		state.Shares = append(state.Shares, storedShare{s, s.stopped()})
	}
	return m.f.host.Store().Put(mirrorKey(m.p.address), state)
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

// takes is the share of the owner's room, and whether it takes the record
// logID of the room's that came from from: a record read again when it is in
// shareReading, and any other when it is in shareMirrors.
func (m *mirror) takes(room string, logID apron.LogID, from source) (share, bool) {
	s, ok := m.share(room)
	if from == again {
		return s, ok && s.State == shareReading && logID > max(s.Start, s.read)
	}
	return s, ok && s.State == shareMirrors && logID > s.Start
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
	return m.f.host.Store().Put(m.cursorKey(), id)
}

// position is the mirror's place.
func (m *mirror) position() apron.LogID {
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	return m.cursor
}

// wakeUp asks for a connection, and for a turn of work on it. More before
// that begins are the same one.
func (m *mirror) wakeUp() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// forgetToken forgets the token, so that the mirror connects no more
// until a /remote connect gives it another (/remote revoke). Its
// connection, if it has one, first has the link leave each room of the
// owner's it mirrors (leave), in the background, and then closes.
func (m *mirror) forgetToken() error {
	m.f.mu.Lock()
	m.token, m.refused = "", false
	err := m.saveLocked()
	m.f.mu.Unlock()
	m.setState(MirrorRevoked)
	m.mu.Lock()
	conn := m.conn
	m.mu.Unlock()
	if conn == nil {
		return err
	}
	shares := m.sharesList()
	if !m.f.host.Go(func(ctx context.Context) {
		defer conn.Close()
		m.leave(ctx, conn, shares)
	}) {
		conn.Close()
	}
	return err
}

// revoked reports whether the mirror has no token, which /remote revoke
// forgot, or the owner refused (refuse), and which a /remote connect has
// not replaced since.
func (m *mirror) revoked() bool {
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	return m.token == ""
}

// tokenless is the state of a mirror without a token: MirrorRefused or
// MirrorRevoked.
func (m *mirror) tokenless() MirrorState {
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	if m.refused {
		return MirrorRefused
	}
	return MirrorRevoked
}

// refuse forgets token, which the owner refused, unless a /remote connect
// gave the mirror another meanwhile: the mirror tries it no more, and its
// mirror rooms stop until a /remote connect gives it a token the owner
// takes (MirrorRefused). Each is told so.
func (m *mirror) refuse(token string) error {
	m.f.mu.Lock()
	if m.token != token {
		m.f.mu.Unlock()
		return nil
	}
	m.token, m.refused = "", true
	err := m.saveLocked()
	var rooms []string
	for _, s := range m.shares {
		if s.Parent == "" {
			rooms = append(rooms, s.MirrorRoom)
		}
	}
	m.f.mu.Unlock()
	m.setState(MirrorRefused)
	slices.Sort(rooms)
	why := "This room no longer mirrors " + m.p.host + ", which refused this server's link: it keeps its copies, and takes no more writes until a new invite from " + m.p.host + " is connected with /remote connect."
	for _, room := range rooms {
		if err := m.f.host.RoomNotice(room, why); err != nil {
			m.f.host.Logger().Warn("telling a mirror room it stopped", "room", room, "error", err)
		}
	}
	return err
}

// leave has the link leave the owner's rooms and threads of shares that
// did not stop, threads first, on conn, as it is revoked here: the owner,
// which cannot know of that otherwise, then ends the link's part in them
// and may let go of this server's users there, as one does that ends a
// link and its remote users once it leaves. The shares stay, for a new
// /remote connect. It is best effort, for a while at most (within): what
// the owner refuses, or does not answer, stays as it is.
func (m *mirror) leave(ctx context.Context, conn *client.Conn, shares []share) {
	shares = slices.DeleteFunc(shares, share.stopped)
	thread := func(s share) int {
		if s.Parent != "" {
			return 0
		}
		return 1
	}
	slices.SortStableFunc(shares, func(a, b share) int { return cmp.Compare(thread(a), thread(b)) })
	ctx, cancel := context.WithTimeout(ctx, m.f.within)
	defer cancel()
	for _, s := range shares {
		if _, _, err := m.call(ctx, conn, "", "room_leave", apron.RoomLeaveParams{RoomID: s.OwnerRoom}, false); err != nil {
			m.f.host.Logger().Info("the link did not leave a room of the owner's as it was revoked", "owner", m.p.address, "room", s.OwnerRoom, "error", err)
			if ctx.Err() != nil || errors.Is(err, apron.ErrClosed) {
				return
			}
		}
	}
}

// forgetIDs forgets what the mirror noted of which user here each of the
// owner's users is, of the user_ids of this server's users there
// (noteUser), and of which the owner removed from its rooms
// (sendMemberships), as the owner's users here go (Federation.retire): the
// users are gone, and the owner's answers and records note them again as
// they are made again.
func (m *mirror) forgetIDs() error {
	kv := m.f.host.Store()
	for _, kind := range []string{kindOwnerUser, kindLocalUser, kindRemoved} {
		for _, key := range kv.Keys(m.prefix(kind)) {
			if err := kv.Delete(key); err != nil {
				return err
			}
		}
	}
	return nil
}

// ended reports whether the mirror mirrors nothing of its owner's any
// more, for now: it has no token, as the owner refused it, or every mirror
// room stopped (Federation.retire).
func (m *mirror) ended() bool {
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	return m.token == "" || len(m.shares) == 0
}

// relist has the mirror rooms and threads that did not stop take their
// members from the owner's list again (shareListing), at the next
// connection, as their link forgets the owner's users (Federation.retire).
// One that mirrors whole comes up from the mirror's place, so that it
// reads again only what the owner said since; one being read again keeps
// its start, which it has yet to read from.
func (m *mirror) relist() error {
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	changed := false
	for _, s := range m.shares {
		switch s.State {
		case shareMirrors:
			s.Start = max(s.Start, m.cursor)
		case shareReading:
		default:
			continue
		}
		s.State, s.read, changed = shareListing, 0, true
	}
	if !changed {
		return nil
	}
	return m.saveLocked()
}

// ---- /remote connect, unshare, and stopping ----

// connect is /remote connect <invite>: it signs in to the owner with the
// invite's token, checks that the link is this server's, and makes a mirror
// room for the invite's room, which mirrors it from now on. The mirror's
// session gives it the room's members and threads, from the owner's list
// (applyList), as only it goes on when the connection ends, which connect
// waits for, for a while. A room that is mirrored already, by a mirror that
// signs in no more, goes on with the invite's token.
func (f *Federation) connect(ctx context.Context, call *aprond.CommandCall, invite string) error {
	server, ownerRoom, token, ok := parseInvite(invite)
	if !ok {
		return call.UsageError("the invite /remote invite gave on the other server, with server, room, and token")
	}
	address, err := remote.NormalizeAddress(server)
	if err != nil || address == f.self {
		return aprond.InvalidParams("The invite names no other server")
	}
	p := f.peer(address)
	f.mu.Lock()
	if p.mirror == nil {
		p.mirror = newMirror(f, p)
	}
	m := p.mirror
	mirrored, again := m.shares[ownerRoom]
	if s := mirrored; again && m.token != "" {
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
	if signIn(f.self, you, nil) != signedIn {
		return aprond.InvalidParams(fmt.Sprintf("The invite signs in as %s, which is no link of this server's (%s) on %s", you.UserID, f.self, p.host))
	}
	// What the owner logged by now, of every room of the link's, before it
	// lists the room: its threads' records are no part of the room's latest.
	asking, cancel := context.WithTimeout(ctx, f.within)
	defer cancel()
	var latest apron.HistoryResult
	var listed apron.RoomListResult
	err = m.read(asking, conn, "history", apron.HistoryParams{Limit: 1}, &latest)
	if err == nil {
		err = m.read(asking, conn, "room_list", apron.RoomListParams{RoomID: ownerRoom}, &listed)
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
	title := cmp.Or(room.Title, "room `"+ownerRoom+"`")
	f.mu.Lock()
	if again = again && !mirrored.stopped(); again {
		m.token, m.refused = token, false
		err = m.saveLocked()
	}
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if again {
		m.start()
		m.wakeUp()
		call.Notice(fmt.Sprintf("Connected: room `%s` mirrors %s of %s again, from where it stopped.", mirrored.MirrorRoom, title, p.host))
		return nil
	}
	if err := f.bind(p); err != nil {
		return err
	}
	// A room without a title starts as the owner's host, rather than a
	// bare room_id on this server.
	mirrorRoom, err := p.link.CreateRoom(ctx, aprond.LinkRoomOptions{
		Title: cmp.Or(room.Title, p.host), Description: room.Description, Private: room.Private, Members: []string{call.User.ID},
	})
	if err != nil {
		return err
	}
	s := &share{OwnerRoom: ownerRoom, MirrorRoom: mirrorRoom, Start: max(latest.LatestLogID, room.LatestLogID), State: shareListing, m: m}
	f.mu.Lock()
	m.token, m.refused = token, false
	if m.cursor == 0 {
		// Kept first, so that a crash in between leaves no share whose owner's
		// log is read from its start.
		m.cursor = s.Start
		err = f.host.Store().Put(m.cursorKey(), m.cursor)
	}
	if m.look == 0 {
		// What is said in its threads from now on finds no mirror thread, until
		// the list that has them all.
		err = cmp.Or(err, m.setLookLocked(min(m.cursor, s.Start)))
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
	m.mu.Lock()
	m.anew = true
	m.mu.Unlock()
	m.start()
	m.wakeUp()
	// As long as a write waits for the owner.
	filling, stop := context.WithTimeout(ctx, f.within)
	defer stop()
	for {
		now, _ := f.shareOf(mirrorRoom)
		if now.stopped() {
			return aprond.InvalidParams(p.host + " stopped sharing the room with this server as it was connected")
		}
		if now.State != shareListing || filling.Err() != nil {
			notice := fmt.Sprintf("Connected: room `%s` mirrors %s of %s from now on.", mirrorRoom, title, p.host)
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

// seed joins the owner's members of a room to its mirror room s, the
// owner's users and those it relays as remote users here, from the
// owner's member list: not links, nor this server's own users, whose
// memberships here are this server's. It returns those that are left at
// until, if that is not zero, for another time.
func (m *mirror) seed(ctx context.Context, s share, members []apron.CurrentUser, users map[string]apron.User, until time.Time) (left []apron.CurrentUser, err error) {
	for i, member := range members {
		if i > 0 && !until.IsZero() && time.Now().After(until) {
			return members[i:], nil
		}
		u, ok := users[member.UserID]
		if !ok {
			u = member.User
		}
		actor, _, err := m.remoteUser(ctx, u)
		if err != nil {
			return nil, err
		}
		if actor == nil {
			continue
		}
		if err := m.skipRefusal(actor.Join(ctx, s.MirrorRoom), "a member of the owner's"); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// fill gives the share s, which is in shareListing and which the link is
// bound with, the members of view, the owner's room, and then has it read
// again what the mirror passed since its Start, if anything. It stops at
// until, with the members that are left in view, and reports whether none are.
func (m *mirror) fill(ctx context.Context, s share, view *apron.RoomView, users map[string]apron.User, until time.Time) (whole bool, err error) {
	left, err := m.seed(ctx, s, view.Members, users, until)
	if err != nil {
		return false, err
	}
	if len(left) > 0 {
		view.Members = left
		return false, nil
	}
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	now := m.f.rooms[s.MirrorRoom]
	if now.State != shareListing {
		return true, nil
	}
	now.State = shareMirrors
	if m.cursor > now.Start {
		now.State = shareReading
	}
	return true, m.saveLocked()
}

// sinceLocked is the owner's log_id from which on the mirror may lack
// records of a room that the link joined by now: its place, or, until the
// owner's list of the link's rooms is applied, its place when it first wanted
// that. f.mu is held.
func (m *mirror) sinceLocked() apron.LogID {
	if m.look != 0 {
		return m.look
	}
	return m.cursor
}

// lacks has the shares that mirror read again what the owner logged since
// sinceLocked, as the link was, or may have been, out of their rooms
// meanwhile. One that is being read has those to come (readAgain).
func (m *mirror) lacks(shares ...share) error {
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	changed := false
	for _, s := range shares {
		if now := m.f.rooms[s.MirrorRoom]; now.State == shareMirrors {
			now.State, now.Start, now.read = shareReading, max(now.Start, m.sinceLocked()), 0
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return m.saveLocked()
}

// makeThread makes the mirror thread of the owner's thread view, a thread of
// parent's room, which the link has joined, with its members, of whom users
// has the complete objects, and which mirrors it from start on (newThread).
func (m *mirror) makeThread(ctx context.Context, view apron.RoomView, parent share, start apron.LogID, users map[string]apron.User) error {
	s, made, err := m.newThread(ctx, view, parent, start, users)
	if err != nil || !made {
		return err
	}
	_, err = m.fill(ctx, s, &view, users, time.Time{})
	return err
}

// newThread is makeThread but for the members of the owner's, which the
// share it returns, in shareListing, lacks. It makes none, and no error, of
// one that this server refuses, such as one with a title longer than it
// allows, which the next list tries again.
func (m *mirror) newThread(ctx context.Context, view apron.RoomView, parent share, start apron.LogID, users map[string]apron.User) (made share, ok bool, err error) {
	if parent.State == shareListing {
		// The command that made it may not have come to this yet.
		if err := m.f.bind(m.p); err != nil {
			return share{}, false, err
		}
	}
	var own []string
	for _, member := range view.Members {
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
	id, err := m.p.link.CreateRoom(ctx, aprond.LinkRoomOptions{Parent: parent.MirrorRoom, Title: view.Title, Description: view.Description, Members: own})
	if err != nil {
		return share{}, false, m.skipRefusal(err, "a thread of the owner's")
	}
	s := &share{OwnerRoom: view.RoomID, MirrorRoom: id, Parent: parent.OwnerRoom, Start: max(start, parent.Start), State: shareListing, m: m}
	m.f.mu.Lock()
	if m.f.rooms[parent.MirrorRoom].stopped() {
		// Its room stopped as it was made (stop), which stops it too.
		s.State = shareStopped
	} else {
		m.shares[s.OwnerRoom] = s
	}
	m.f.rooms[id] = s
	made = *s
	err = m.saveLocked()
	m.f.mu.Unlock()
	if err == nil && !made.stopped() {
		err = m.f.bind(m.p)
	}
	return made, !made.stopped(), err
}

// unshare is /remote unshare in a mirror room: the link leaves the owner's
// room, which stops sharing it with this server, and the room stops.
func (m *mirror) unshare(ctx context.Context, s share) error {
	if s.stopped() {
		return aprond.InvalidParams("This room no longer mirrors " + m.p.host)
	}
	if m.revoked() {
		// Without a token there is no link to leave with: the room stops
		// here alone.
		m.stop(s, "This room no longer mirrors "+m.p.host+": it was unshared here.")
		return nil
	}
	conn, err := m.connection(ctx)
	if err != nil {
		return unreachable(m.p.host)
	}
	if _, _, err := m.call(ctx, conn, "", "room_leave", apron.RoomLeaveParams{RoomID: s.OwnerRoom}, false); err != nil && !refusal(err) {
		return unreachable(m.p.host)
	}
	m.stop(s, "This room no longer mirrors "+m.p.host+": it was unshared here.")
	return nil
}

// stop stops the share s, and its threads: the link no longer acts in the
// mirror room, which keeps its copies, takes no more writes, and is told
// why. One that stopped already changes nothing, as the owner's room may
// have another mirror room since.
func (m *mirror) stop(s share, why string) {
	m.f.mu.Lock()
	var stopped []*share
	var stopLocked func(s *share)
	stopLocked = func(s *share) {
		if s.stopped() {
			return
		}
		delete(m.shares, s.OwnerRoom)
		s.State = shareStopped
		stopped = append(stopped, s)
		for _, other := range m.shares {
			if other.Parent == s.OwnerRoom {
				stopLocked(other)
			}
		}
	}
	stopLocked(m.f.rooms[s.MirrorRoom])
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
		logger.Warn("stopping a mirror room", "owner", m.p.address, "room", s.OwnerRoom, "error", err)
	}
	for _, one := range stopped {
		logger.Info("a mirror room stops", "owner", m.p.address, "room", one.OwnerRoom, "mirror_room", one.MirrorRoom, "why", why)
	}
	if err := m.f.host.RoomNotice(s.MirrorRoom, why); err != nil {
		logger.Warn("telling a mirror room it stopped", "room", s.MirrorRoom, "error", err)
	}
	// Once every mirror room of the owner's stopped, its users here go,
	// unless this server shares rooms with it still.
	if _, err := m.f.retire(m.f.host.Context(), m.p); err != nil {
		logger.Warn("forgetting the users of an owner the mirror stopped mirroring", "owner", m.p.address, "error", err)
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
	errRevoked = errors.New("federation: /remote revoke forgot the link's token")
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
// an end, after a wait that grows to 30 seconds, or when woken; after an
// idle end, when woken, or every pollEvery; and without a token, which
// /remote revoke forgot, or the owner refused, not until a /remote connect
// gives it one, and wakes it.
func (m *mirror) run(ctx context.Context) {
	logger := m.f.host.Logger()
	backoff := m.f.least
	asleep := false
	for ctx.Err() == nil {
		if m.revoked() {
			m.setState(m.tokenless())
			select {
			case <-ctx.Done():
			case <-m.wake:
			}
			if !m.revoked() {
				m.setState(MirrorConnecting)
				asleep, backoff = false, m.f.least
			}
			continue
		}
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
		case errors.Is(err, errRefused) && m.revoked():
			// The session forgot the token (refuse), and the mirror waits for
			// a /remote connect, above. Its users here go, once this server
			// shares nothing with the owner either.
			logger.Warn("the owner refuses the mirror's link", "owner", m.p.address, "error", err)
			if _, err := m.f.retire(ctx, m.p); err != nil && ctx.Err() == nil {
				logger.Warn("forgetting the users of an owner that refuses the mirror", "owner", m.p.address, "error", err)
			}
			continue
		case errors.Is(err, errRevoked) || errors.Is(err, errRefused) || m.revoked():
			// Revoked here, which waits for a /remote connect, above; or a
			// token refused that one replaced since, which connects at once.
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
		return errRevoked
	}
	q := newFrameQueue()
	// The auth names this server, as the link's user does in its result.
	auth := apron.AuthParams{Scheme: "token", Token: token, Ext: apron.Ext{}.With(remote.Key, remote.Ext{Server: m.f.self})}
	conn, err := client.Dial(ctx, m.f.dialURL(m.p.address), auth, client.OnFrame(q.push))
	var you apron.User
	if err == nil {
		defer conn.Close()
		you = conn.Identity()
	}
	switch signIn(m.f.self, you, err) {
	case signInRetry:
		return err
	case signInRefused:
		if err == nil {
			err = fmt.Errorf("%s is no link of this server's", you.UserID)
		}
		if forgetErr := m.refuse(token); forgetErr != nil {
			m.f.host.Logger().Warn("forgetting a token the owner refused", "owner", m.p.address, "error", forgetErr)
		}
		return fmt.Errorf("%w: %v", errRefused, err)
	}
	// The work beside the session ends with it, before the next begins.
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
		return errRevoked
	}
	if m.unlisted {
		// The link may have been out of any room since the last list, and in
		// it again by now: each share reads again what it may lack before it
		// takes what arrives, so that it has the owner's records in order.
		if err := m.lacks(m.sharesList()...); err != nil {
			return err
		}
	}
	m.unlisted = true
	sleeps := m.registerWake(ctx, conn)
	if err := m.catchUp(ctx, conn); err != nil {
		return err
	}
	// From here on, so that the list is from after the log so far.
	m.mu.Lock()
	m.want = max(m.want, roomsList)
	m.mu.Unlock()
	beside.Go(func() { m.work(ctx, conn, q) })
	linger := m.f.Settings.Linger
	tick := time.NewTicker(max(linger/4, 100*time.Millisecond))
	defer tick.Stop()
	// put is when to read again, after the owner put that off.
	var put <-chan time.Time
	for {
		if err := m.applyQueued(ctx, q); err != nil {
			return err
		}
		if q.list != nil {
			continue
		}
		// Not before the list, which says what the link is out of, and history
		// lacks.
		if put == nil && q.listed {
			more, delay, err := m.readAgain(ctx, conn, q)
			if err != nil {
				return err
			}
			if more {
				continue
			}
			if delay > 0 {
				put = time.After(delay)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-q.ready:
		case <-put:
			put = nil
		case <-conn.Done():
			_ = m.applyQueued(ctx, q)
			return conn.Err()
		case <-tick.C:
			if sleeps && linger > 0 && put == nil {
				// What arrived meanwhile is applied before the close.
				if err := m.applyQueued(ctx, q); err != nil {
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
	return m.rest
}

// keepAwakeOn is keepAwake, unless the mirror let go of conn already.
func (m *mirror) keepAwakeOn(conn *client.Conn) (done func(), ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.conn != conn {
		return nil, false
	}
	m.busy++
	return m.rest, true
}

// rest is the end of what kept the mirror awake.
func (m *mirror) rest() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.busy--
	m.active = time.Now()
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

// get is call for what the mirror reads of the owner's for itself, its log
// and its rooms, ordered, with the result read into result, for as long as a
// write waits.
func (m *mirror) get(ctx context.Context, conn *client.Conn, method string, params, result any) error {
	ctx, cancel := context.WithTimeout(ctx, m.f.within)
	defer cancel()
	raw, _, err := m.call(ctx, conn, "", method, params, true)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, result)
}

// read is get when there is nothing to do without the result: it waits as
// long as the owner's limits have it wait, but a minute at most before it
// asks again, rather than ask on another connection, which would be held to
// the same limits.
func (m *mirror) read(ctx context.Context, conn *client.Conn, method string, params, result any) error {
	for {
		err := m.get(ctx, conn, method, params, result)
		delay, later := apron.RetryDelay(err)
		if !later {
			return err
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

// ---- The owner's list of the link's rooms ----

// wantedList is a list that the mirror is to ask the owner for: none, the
// rooms the link is in, or those with their members.
type wantedList int

const (
	noList wantedList = iota
	roomsList
	membersList
)

// listing is the owner's list of the rooms and threads that the link is in,
// with the members of those that the mirror asked them of, else nil, and the
// complete users. asked is the number of the frames queued, and shares the
// mirror rooms there were, as it was asked for, and those made of it since.
// tried are the threads that the mirror made, or was refused, of it;
// checked the mirror rooms whose members here it compared with the owner's
// (rejoin); and applied is closed once it is applied.
type listing struct {
	joined  []apron.RoomView
	users   map[string]apron.User
	asked   uint64
	shares  map[string]bool
	tried   map[string]bool
	checked map[string]bool
	applied chan struct{}
}

func newListing(asked uint64) *listing {
	return &listing{
		asked: asked, users: make(map[string]apron.User), shares: make(map[string]bool), tried: make(map[string]bool),
		checked: make(map[string]bool), applied: make(chan struct{}),
	}
}

// askList asks for the list that the mirror wants, if any, with the members
// when a share is to be filled, or has members of this server's that the
// owner is to have (rejoin), and waits until the session applied it, in
// its place among the frames (applyList). An owner leaves the members out of
// a list that would be too long with them: those of the rooms that need them
// are asked for one room at a time, as far as the owner gives them now, those
// first that the mirror asked for the least. So one that the owner fails at
// each time holds up no other, and is filled without members in the end
// (mostTries), as one is whose members the owner refuses.
func (m *mirror) askList(ctx context.Context, conn *client.Conn, q *frameQueue) error {
	l := newListing(q.count())
	m.mu.Lock()
	want := m.want
	m.want = noList
	m.mu.Unlock()
	// own are the owner's rooms whose mirror rooms have members of this
	// server's, which the owner may have forgotten.
	own := make(map[string]bool)
	for _, s := range m.sharesList() {
		l.shares[s.MirrorRoom] = true
		if s.State == shareListing {
			want = membersList
		}
		if !s.stopped() && len(m.ownMembers(s)) > 0 {
			own[s.OwnerRoom] = true
		}
	}
	if want == noList {
		return nil
	}
	if len(own) > 0 {
		want = membersList
	}
	var listed apron.RoomListResult
	if err := m.get(ctx, conn, "room_list", apron.RoomListParams{Filter: apron.RoomsJoined, Members: want == membersList}, &listed); err != nil {
		m.mu.Lock()
		m.want = max(m.want, want)
		m.mu.Unlock()
		return err
	}
	l.joined, l.users = listed.Joined, usersByID(listed.Users)
	var need []*apron.RoomView
	asked := make(map[string]int)
	for i := range l.joined {
		view := &l.joined[i]
		s, ok := m.share(view.RoomID)
		if needs := s.State == shareListing || !ok && m.mirrorable(*view) || own[view.RoomID]; view.Members == nil && want == membersList && needs {
			need = append(need, view)
			asked[view.RoomID] = m.asked[view.RoomID]
		}
	}
	m.asked = asked
	slices.SortStableFunc(need, func(a, b *apron.RoomView) int { return cmp.Compare(asked[a.RoomID], asked[b.RoomID]) })
	var failed error
	for _, view := range need {
		var one apron.RoomListResult
		err := m.get(ctx, conn, "room_list", apron.RoomListParams{RoomID: view.RoomID, Members: true}, &one)
		if _, limited := apron.RetryDelay(err); limited || errors.Is(err, apron.ErrClosed) || ctx.Err() != nil {
			failed = err
			break
		}
		asked[view.RoomID]++
		if err != nil && !refusal(err) && asked[view.RoomID] < mostTries {
			failed = err
			continue
		}
		// Not nil, so that one that the owner lists no members of is not asked
		// for again; one that the link is no longer in is passed over (moved).
		view.Members = []apron.CurrentUser{}
		if len(one.Joined) > 0 {
			view.Members = append(view.Members, one.Joined[0].Members...)
			maps.Copy(l.users, usersByID(one.Users))
		}
	}
	q.add(queued{list: l})
	select {
	case <-l.applied:
	case <-ctx.Done():
	}
	return failed
}

// mirrorable reports whether the owner's room, which has no mirror room, is
// a thread to make one of.
func (m *mirror) mirrorable(view apron.RoomView) bool {
	_, ok := m.share(view.ParentRoomID)
	return ok && !view.Private
}

// listPiece is about how long the mirror applies an owner's list for before
// it applies the frames that arrived meanwhile, which writes wait for.
const listPiece = 50 * time.Millisecond

// applyList brings the shares in line with the owner's list, which names
// every room and thread that the link is in, at any depth (§4.2.1). It stops
// those that the link is not in, which history leaves out without a word;
// fills those that /remote connect made, or a crash left unfilled; and makes
// the threads that lack a mirror thread, which were shared while the mirror
// was away, or before their room was connected; and gives the remote users
// here the names the list has, which changed while the mirror was away
// (renameListed). A room that the link joined or left, and a user that
// changed, since the list was asked for is as the frame said (moved,
// renamed), which may be from after the list. It does a
// piece of that (listPiece), and reports whether it is the last: each begins
// anew, with what is left to do.
func (m *mirror) applyList(ctx context.Context, q *frameQueue, l *listing) (whole bool, err error) {
	m.f.mu.Lock()
	until := time.Now().Add(m.f.piece)
	m.f.mu.Unlock()
	joined := make(map[string]*apron.RoomView)
	for i := range l.joined {
		view := &l.joined[i]
		if last := q.moved[view.RoomID]; last.seq <= l.asked || last.joined {
			joined[view.RoomID] = view
		}
	}
	for id, last := range q.renamed {
		if last.seq > l.asked {
			l.users[id] = last.user
		}
	}
	// lacking is set when another list is to fill or make a room.
	lacking := false
	var unfilled []share
	for _, s := range m.sharesList() {
		if s.stopped() || !l.shares[s.MirrorRoom] {
			// One made since may be of a room that the link joined since.
			continue
		}
		view, ok := joined[s.OwnerRoom]
		if !ok {
			if q.moved[s.OwnerRoom].seq <= l.asked {
				m.stop(s, m.stoppedBy())
			}
			continue
		}
		switch {
		case m.checkPrivate(s, view.Private) || s.State != shareListing:
		case view.Members == nil:
			lacking = true
		default:
			unfilled = append(unfilled, s)
		}
	}
	if err := m.rejoin(l, joined); err != nil {
		return false, err
	}
	if len(unfilled) > 0 {
		// The command that made one may not have come to this yet, and the
		// owner's users join only a room that the link is bound with.
		if err := m.f.bind(m.p); err != nil {
			return false, err
		}
	}
	for _, s := range unfilled {
		if filled, err := m.fill(ctx, s, joined[s.OwnerRoom], l.users, until); err != nil || !filled {
			return false, err
		}
	}
	for more := true; more; {
		more = false
		for i := range l.joined {
			view, ok := joined[l.joined[i].RoomID]
			if !ok || l.tried[view.RoomID] || !m.mirrorable(*view) {
				continue
			}
			if _, ok := m.share(view.RoomID); ok {
				continue
			}
			// A room connected since comes up from later on than this list, which
			// may lack what changed in the thread before that.
			parent, _ := m.share(view.ParentRoomID)
			if view.Members == nil || !l.shares[parent.MirrorRoom] {
				lacking = true
				continue
			}
			if time.Now().After(until) {
				return false, nil
			}
			m.f.mu.Lock()
			start := m.sinceLocked()
			m.f.mu.Unlock()
			// Once more, as its own threads may be listed before it.
			l.tried[view.RoomID], more = true, true
			s, ok, err := m.newThread(ctx, *view, parent, start, l.users)
			if err != nil {
				return false, err
			}
			if !ok {
				continue
			}
			l.shares[s.MirrorRoom] = true
			if filled, err := m.fill(ctx, s, view, l.users, until); err != nil || !filled {
				return false, err
			}
		}
	}
	if lacking {
		m.mu.Lock()
		m.want = membersList
		m.mu.Unlock()
		m.wakeUp()
		return true, nil
	}
	m.renameListed(ctx, l.users)
	clear(q.moved)
	clear(q.renamed)
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	for _, s := range m.shares {
		if s.State == shareListing {
			// Connected since, with threads that this list may lack.
			return true, nil
		}
	}
	return true, m.setLookLocked(0)
}

// ownMembers are the user_ids of this server's users, but its links and
// system identities, that are members of the mirror room of s, sorted:
// those whose joins go to the owner (Federation.follow).
func (m *mirror) ownMembers(s share) []string {
	ids, _ := m.f.host.MemberIDs(s.MirrorRoom)
	own := ids[:0]
	for _, id := range ids {
		if u, ok := m.f.host.User(id); ok && !strings.HasPrefix(id, "~") && u.Remote.Server == "" {
			own = append(own, id)
		}
	}
	return own
}

// rejoin compares the members here of each mirror room the list has the
// owner's complete members of with those, once, and has the mirror send
// the owner a join of each of this server's users that the owner lacks,
// unless one of theirs waits, or the owner removed them from the room,
// with their names (asUser): so an owner that forgot this server's users,
// as one does once it revoked the link, or as one that keeps remote users
// in memory alone does as it restarts, has them again, those who never
// wrote too. A room the owner lists only some members of, past its
// limit (member_count), is left as it is, as is one whose members the
// owner left out.
func (m *mirror) rejoin(l *listing, joined map[string]*apron.RoomView) error {
	kv := m.f.host.Store()
	var waiting map[[2]string]bool
	queued := 0
	for _, s := range m.sharesList() {
		view, ok := joined[s.OwnerRoom]
		if !ok || s.stopped() || l.checked[s.MirrorRoom] || view.Members == nil || view.MemberCount > len(view.Members) {
			continue
		}
		l.checked[s.MirrorRoom] = true
		own := m.ownMembers(s)
		if len(own) == 0 {
			continue
		}
		there := make(map[string]bool, len(view.Members))
		for _, member := range view.Members {
			u, ok := l.users[member.UserID]
			if !ok {
				u = member.User
			}
			if local, ok := m.ownUser(u); ok {
				there[local] = true
			}
		}
		if waiting == nil {
			waiting = make(map[[2]string]bool)
			for _, key := range kv.Keys(m.prefix(kindPending)) {
				var change pending
				if found, err := kv.Get(key, &change); err == nil && found {
					waiting[[2]string{change.User, change.Room}] = true
				}
			}
		}
		for _, id := range own {
			if there[id] || waiting[[2]string{id, s.OwnerRoom}] {
				continue
			}
			if removed, err := kv.Get(m.removedKey(id, s.OwnerRoom), new(bool)); err != nil || removed {
				continue
			}
			if err := m.queueMembership(pending{User: id, Room: s.OwnerRoom, Joined: true, LogID: m.f.host.LastLogID()}); err != nil {
				return err
			}
			queued++
		}
	}
	if queued > 0 {
		m.f.host.Logger().Info("the owner lacked members of this server's; the mirror joins them again", "owner", m.p.address, "joins", queued)
		m.wakeUp()
	}
	return nil
}

// setLookLocked sets the place that a thread the owner's list shows may have
// been shared since (sinceLocked), 0 for the mirror's own. f.mu is held.
func (m *mirror) setLookLocked(place apron.LogID) error {
	if m.look == place {
		return nil
	}
	m.look = place
	return m.f.host.Store().Put(m.lookKey(), place)
}

// checkPrivate stops a public mirror room whose owner's room is private:
// its copies would show the owner's room to people who may not see it
// there. A private mirror room of a public room stays private. It reports
// whether it stopped it.
func (m *mirror) checkPrivate(s share, private bool) bool {
	room, ok := m.f.host.Room(s.MirrorRoom)
	stops := private && ok && !room.Restricted && s.Parent == ""
	if stops {
		m.stop(s, "This room no longer mirrors "+m.p.host+": the room there became private, and this one is public.")
	}
	return stops
}

// ---- Reading the log ----

// historyPage is the most records a history page of the mirror's asks for.
const historyPage = 200

// readAgainEvery is how long the mirror waits to read again (readAgain) after
// the owner failed at it.
const readAgainEvery = 30 * time.Second

// catchUp reads the owner's log after the mirror's place, every room the
// link is in as one. A connection does so once, as it begins: what the owner
// logs from then on arrives.
func (m *mirror) catchUp(ctx context.Context, conn *client.Conn) error {
	m.f.mu.Lock()
	after := m.cursor + 1
	err := m.setLookLocked(m.sinceLocked())
	m.f.mu.Unlock()
	if err != nil {
		return err
	}
	for {
		var page apron.HistoryResult
		if err := m.read(ctx, conn, "history", apron.HistoryParams{After: apron.At(after), Limit: historyPage}, &page); err != nil {
			return err
		}
		if bound := page.LowerBound(); bound > after && after > 1 {
			m.f.host.Logger().Warn("the owner's history no longer holds what the mirror missed", "owner", m.p.address, "from", after.String(), "to", bound.String())
		}
		if page.LastLogID == 0 {
			return nil
		}
		if err := m.applyPage(ctx, page, missed); err != nil {
			return err
		}
		if err := m.advance(page.LastLogID); err != nil {
			return err
		}
		if !page.More {
			return nil
		}
		after = page.LastLogID + 1
	}
}

// readAgain reads a page of the owner's log again for the shares that are in
// shareReading, all at once, from the first that one lacks to the mirror's
// place, and has those that lack no more mirror from then on. It reports
// whether there is more to read, or how long to wait first, after the owner
// put it off or failed at it.
//
// A page lacks the records of a room that the link was out of as the owner
// made it, which the owner said before it: that page is none of the room's.
func (m *mirror) readAgain(ctx context.Context, conn *client.Conn, q *frameQueue) (more bool, wait time.Duration, err error) {
	through := m.position()
	from := through
	var reading []share
	for _, s := range m.sharesList() {
		if s.State == shareReading {
			reading = append(reading, s)
			from = min(from, max(s.Start, s.read))
		}
	}
	if len(reading) == 0 {
		return false, 0, nil
	}
	read := through
	var left map[string]bool
	if from < through {
		var page apron.HistoryResult
		if err := m.get(ctx, conn, "history", apron.HistoryParams{After: apron.At(from + 1), Before: apron.At(through), Limit: historyPage}, &page); err != nil {
			delay, later := apron.RetryDelay(err)
			switch {
			case errors.Is(err, apron.ErrClosed) || ctx.Err() != nil:
				return false, 0, err
			case !later:
				m.f.host.Logger().Warn("reading the owner's log again", "owner", m.p.address, "error", err)
				delay = readAgainEvery
			}
			return false, delay, nil
		}
		left = q.left()
		if err := m.applyPage(ctx, page, again); err != nil {
			return false, 0, err
		}
		if page.LastLogID > 0 && page.More {
			read = page.LastLogID
		}
	}
	m.f.mu.Lock()
	defer m.f.mu.Unlock()
	for _, s := range reading {
		now := m.f.rooms[s.MirrorRoom]
		if now.State != shareReading || left[s.OwnerRoom] {
			continue
		}
		if now.read = max(now.read, read); read == through {
			now.State = shareMirrors
		}
	}
	if read < through {
		return true, 0, nil
	}
	return false, 0, m.saveLocked()
}

// applyQueued applies what arrived live, and moves the mirror's place past
// each record; and a piece of the owner's list, if one has arrived.
func (m *mirror) applyQueued(ctx context.Context, q *frameQueue) error {
	arrived := q.take()
	for i, next := range arrived {
		if next.list != nil {
			q.list = next.list
		} else if err := m.applyFrame(ctx, q, next, arrived[i+1:]); err != nil {
			return err
		}
		m.setApplied(q, next.seq)
	}
	if q.list == nil {
		return nil
	}
	whole, err := m.applyList(ctx, q, q.list)
	if whole && err == nil {
		close(q.list.applied)
		q.list, q.listed, m.unlisted = nil, true, false
	}
	return err
}

// frameQueue holds the frames the owner sends live, numbered, and its lists
// of the link's rooms, for the session to apply in order: unbounded, as the
// session may be catching up meanwhile.
type frameQueue struct {
	// moved are the owner's rooms that the link joined or left, and renamed its
	// users that changed, by a frame applied since the last list was, list the
	// one being applied, if any, and listed whether one was. The session's
	// alone.
	moved   map[string]moved
	renamed map[string]renamed
	list    *listing
	listed  bool

	mu     sync.Mutex
	queued []queued
	pushed uint64
	ready  chan struct{}
}

// queued is a frame, or a list, and its number.
type queued struct {
	frame apron.Frame
	list  *listing
	seq   uint64
}

// moved is the number of the latest frame that says that the link joined a
// room, or left it.
type moved struct {
	seq    uint64
	joined bool
}

// renamed is a user as the latest frame about the user has it, and its number.
type renamed struct {
	seq  uint64
	user apron.User
}

func newFrameQueue() *frameQueue {
	return &frameQueue{moved: make(map[string]moved), renamed: make(map[string]renamed), ready: make(chan struct{}, 1)}
}

func (q *frameQueue) push(frame apron.Frame) { q.add(queued{frame: frame}) }

// add queues next, and returns its number.
func (q *frameQueue) add(next queued) uint64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.pushed++
	next.seq = q.pushed
	q.queued = append(q.queued, next)
	select {
	case q.ready <- struct{}{}:
	default:
	}
	return next.seq
}

func (q *frameQueue) take() []queued {
	q.mu.Lock()
	defer q.mu.Unlock()
	taken := q.queued
	q.queued = nil
	return taken
}

// left are the owner's rooms that a frame still queued says the link left.
func (q *frameQueue) left() map[string]bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	left := make(map[string]bool)
	for _, next := range q.queued {
		head, err := next.frame.Head()
		var update apron.RoomUpdate
		if err == nil && head.Method == "room_update" && json.Unmarshal(head.Params, &update) == nil {
			for _, room := range update.Left {
				left[room.RoomID] = true
			}
		}
	}
	return left
}

// count is the number of the latest one queued.
func (q *frameQueue) count() uint64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.pushed
}
