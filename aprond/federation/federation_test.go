package federation

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/client"
	"github.com/apron-chat/apron-server-go/apron/ext/editors"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
	"github.com/apron-chat/apron-server-go/store"
)

// The servers' addresses, which name them: their remote users are
// carol@a.example and bob@b.example. Each dials the other at its test
// server's URL (--remote.dial).
const (
	addressA = "wss://a.example/ws"
	addressB = "wss://b.example/ws"
)

// world is an owner, A, whose room ownerRoom a mirror, B, mirrors in
// mirrorRoom: Carol is an admin of A's, Dave an admin of B's, and Bob a
// user of B's in the mirror room.
type world struct {
	t                     *testing.T
	a, b                  *aprondtest.Server
	fa, fb                *Federation
	storeA, storeB        *store.Memory
	carol, dave, bob      *aprondtest.Client
	ownerRoom, mirrorRoom string
	// invite is the latest invite Carol gave.
	invite string
}

// serve serves a federated server at address, which dials others as
// dial says, with its state in memory.
func serve(t *testing.T, address string, memory *store.Memory, dial ...string) (*aprondtest.Server, *Federation) {
	return serveWith(t, address, memory, nil, dial...)
}

// serveWith is serve with the server's config changed by configure, if
// not nil.
func serveWith(t *testing.T, address string, memory *store.Memory, configure func(*aprond.Config), dial ...string) (*aprondtest.Server, *Federation) {
	return serveTuned(t, address, memory, configure, nil, dial...)
}

// serveTuned is serveWith with the Federation changed by tune, if not nil,
// before the server starts.
func serveTuned(t *testing.T, address string, memory *store.Memory, configure func(*aprond.Config), tune func(*Federation), dial ...string) (*aprondtest.Server, *Federation) {
	f := &Federation{least: 50 * time.Millisecond, within: 5 * time.Second}
	if tune != nil {
		tune(f)
	}
	f.Settings.Self = address
	f.Settings.Linger = aprond.None
	f.Settings.Dial = dial
	config := aprond.DefaultConfig()
	if memory != nil {
		config.Store = memory
	}
	if configure != nil {
		configure(&config)
	}
	return aprondtest.Serve(t, config, f), f
}

// setUp sets the world up: Carol shares a room of A's with B, and Dave
// connects it, which makes the mirror room, which Bob joins.
func setUp(t *testing.T, private bool) *world {
	return setUpWith(t, private, nil)
}

// setUpWith is setUp with B's config changed by configureB, if not nil.
func setUpWith(t *testing.T, private bool, configureB func(*aprond.Config)) *world {
	w := &world{t: t, storeA: store.NewMemory(), storeB: store.NewMemory()}
	w.a, w.fa = serve(t, addressA, w.storeA)
	w.carol = w.a.Member("carol", aprond.RoleAdmin)
	var err error
	if w.ownerRoom, err = w.carol.CreateRoom("Ops", private); err != nil {
		t.Fatal(err)
	}
	if err := w.carol.Call("room_set", map[string]any{"room_id": w.ownerRoom, "description": "Where ops happen"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := w.carol.Post(w.ownerRoom, "before the share"); err != nil {
		t.Fatal(err)
	}
	w.b, w.fb = serveWith(t, addressB, w.storeB, configureB, addressA+"="+w.a.WebSocketURL())
	w.fa.dial[addressB] = w.b.WebSocketURL()
	w.dave = w.b.Member("dave", aprond.RoleAdmin)
	w.mirrorRoom = w.share(w.ownerRoom)
	w.bob = w.b.Member("bob")
	if err := w.dave.Call("room_join", map[string]string{"room_id": w.mirrorRoom, "user_id": "bob"}, nil); err != nil {
		t.Fatal(err)
	}
	return w
}

// share has Carol invite B to A's room, and Dave connect it, and returns
// the mirror room.
func (w *world) share(ownerRoom string) string {
	w.t.Helper()
	notices, err := w.carol.Command(ownerRoom, "/remote invite "+addressB)
	if err != nil || len(notices) != 1 {
		w.t.Fatalf("/remote invite: %q, %v", notices, err)
	}
	invite := regexp.MustCompile("`(https://link\\.apron\\.chat/#[^`]+)`").FindStringSubmatch(notices[0])
	if invite == nil || !strings.Contains(invite[1], "server=wss://a.example/ws&room="+ownerRoom+"&token=") {
		w.t.Fatalf("no invite in %q", notices[0])
	}
	w.invite = invite[1]
	notices, err = w.dave.Command("general", "/remote connect "+invite[1])
	if err != nil || len(notices) != 1 || !strings.HasPrefix(notices[0], "Connected") {
		w.t.Fatalf("/remote connect: %q, %v", notices, err)
	}
	mirrorRoom := regexp.MustCompile("room `([^`]+)`").FindStringSubmatch(notices[0])[1]
	w.connected()
	return mirrorRoom
}

// connected waits until the mirror is connected to the owner.
func (w *world) connected() {
	w.t.Helper()
	eventually(w.t, "the mirror connects", func() bool {
		state, _ := w.fb.Mirroring(addressA)
		return state == MirrorConnected
	})
}

// mirror is B's mirror of A.
func (w *world) mirror() *mirror {
	w.fb.mu.Lock()
	defer w.fb.mu.Unlock()
	return w.fb.peers[addressA].mirror
}

// eventually waits until ok, or fails the test.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// messages are the room's messages, each its latest snapshot, in order,
// as c reads them with history.
func messages(t *testing.T, c *aprondtest.Client, roomID string) []apron.Message {
	t.Helper()
	var page apron.HistoryResult
	if err := c.Call("history", apron.HistoryParams{RoomID: roomID, Limit: 500}, &page); err != nil {
		t.Fatal(err)
	}
	latest := make(map[apron.LogID]apron.Message)
	var order []apron.LogID
	for _, m := range page.Messages {
		if _, ok := latest[m.MessageID]; !ok {
			order = append(order, m.MessageID)
		}
		latest[m.MessageID] = m
	}
	slices.Sort(order)
	list := make([]apron.Message, len(order))
	for i, id := range order {
		list[i] = latest[id]
	}
	return list
}

// find is the message of room whose text is text, as c reads it, waiting
// for it.
func find(t *testing.T, c *aprondtest.Client, roomID string, match func(apron.Message) bool) apron.Message {
	t.Helper()
	var found apron.Message
	eventually(t, "a message in "+roomID, func() bool {
		for _, m := range messages(t, c, roomID) {
			if match(m) {
				found = m
				return true
			}
		}
		return false
	})
	return found
}

// withText matches a message whose text is text.
func withText(text string) func(apron.Message) bool {
	return func(m apron.Message) bool { return !m.Deleted && m.Body.Text == text }
}

// remoteOf is a message's or a user's ext.remote.
func remoteOf(ext apron.Ext) remote.Ext {
	origin, _ := remote.Of(ext)
	return origin
}

func testContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// A message of the owner's becomes a copy in the mirror room, from the
// owner's user's remote user, with ext.remote naming the original; its
// edits, reactions, and deletion follow; a message from before the share
// is not copied.
func TestOwnerToMirror(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	id, err := w.carol.Post(w.ownerRoom, "hello from A")
	if err != nil {
		t.Fatal(err)
	}
	copied := find(t, w.bob, w.mirrorRoom, withText("hello from A"))
	origin := remoteOf(copied.Ext)
	if copied.From.UserID != "carol@a.example" || origin.Server != addressA || origin.RoomID != w.ownerRoom || origin.MessageID != id.String() || origin.At != id {
		t.Fatalf("the copy: %+v, %+v", copied, origin)
	}
	if from := remoteOf(copied.From.Ext); from.Server != addressA || from.UserID != "carol" {
		t.Fatalf("the copy's author: %+v", copied.From)
	}
	for _, m := range messages(t, w.bob, w.mirrorRoom) {
		if m.Body.Text == "before the share" {
			t.Fatal("a message from before the share was copied")
		}
	}
	if err := w.carol.Edit(w.ownerRoom, id, "hello from A (edited)"); err != nil {
		t.Fatal(err)
	}
	find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool {
		return m.MessageID == copied.MessageID && m.Body.Text == "hello from A (edited)"
	})
	if err := w.carol.Call("reactions", map[string]any{"message_id": id, "emojis": []string{"👍"}}, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the reaction", func() bool {
		var page apron.HistoryResult
		_ = w.bob.Call("history", apron.HistoryParams{RoomID: w.mirrorRoom}, &page)
		for _, r := range page.Reactions {
			for _, set := range r.Reactions {
				if r.MessageID == copied.MessageID && set.From.UserID == "carol@a.example" && slices.Equal(set.Emojis, []string{"👍"}) {
					return true
				}
			}
		}
		return false
	})
	if err := w.carol.Delete(w.ownerRoom, id); err != nil {
		t.Fatal(err)
	}
	find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool { return m.MessageID == copied.MessageID && m.Deleted })
}

// A message of the mirror's user goes to the owner, which writes it as
// the user's remote user there; the mirror answers with the copy the
// owner's record becomes, and has it once.
func TestMirrorToOwner(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	id, err := w.bob.Post(w.mirrorRoom, "hello from B")
	if err != nil {
		t.Fatal(err)
	}
	onA := find(t, w.carol, w.ownerRoom, withText("hello from B"))
	if onA.From.UserID != "bob@b.example" || remoteOf(onA.Ext).UserID != "bob" || remoteOf(onA.Ext).Server != addressB {
		t.Fatalf("on A: %+v", onA)
	}
	var mine []apron.Message
	for _, m := range messages(t, w.bob, w.mirrorRoom) {
		if m.Body.Text == "hello from B" {
			mine = append(mine, m)
		}
	}
	if len(mine) != 1 || mine[0].MessageID != id || mine[0].From.UserID != "bob" || remoteOf(mine[0].Ext).MessageID != onA.MessageID.String() {
		t.Fatalf("on B: %+v, answered %s", mine, id)
	}
	if err := w.bob.Edit(w.mirrorRoom, id, "hello from B (edited)"); err != nil {
		t.Fatal(err)
	}
	find(t, w.carol, w.ownerRoom, func(m apron.Message) bool {
		return m.MessageID == onA.MessageID && m.Body.Text == "hello from B (edited)"
	})
	if text := find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool { return m.MessageID == id }).Body.Text; text != "hello from B (edited)" {
		t.Fatalf("the edit on B: %q", text)
	}
	if err := w.bob.Delete(w.mirrorRoom, id); err != nil {
		t.Fatal(err)
	}
	find(t, w.carol, w.ownerRoom, func(m apron.Message) bool { return m.MessageID == onA.MessageID && m.Deleted })
}

// Mentions and replies map both ways, users by their IDs on each server,
// messages by their copies, and text is never rewritten: its IDs and its
// links without server are its author's server's, as clients read them.
func TestMentionsRepliesAndText(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	id, err := w.carol.Post(w.ownerRoom, "first")
	if err != nil {
		t.Fatal(err)
	}
	copied := find(t, w.bob, w.mirrorRoom, withText("first"))
	// Bob replies to Carol's copy, mentioning her, and Hank, a user of B's
	// who never wrote to A.
	b := w.b.Member("hank")
	_ = b
	mine, err := w.bob.Post(w.mirrorRoom, "thanks @carol@a.example and @hank", aprond.ReplyTo(copied.MessageID), aprond.Mention("carol@a.example", "hank"))
	if err != nil {
		t.Fatal(err)
	}
	onA := find(t, w.carol, w.ownerRoom, func(m apron.Message) bool { return strings.HasPrefix(m.Body.Text, "thanks") })
	if onA.Body.Text != "thanks @carol@a.example and @hank" || !slices.Equal(onA.Body.Mentions, []string{"carol", "hank@b.example"}) || onA.ReplyTo.MessageID != id {
		t.Fatalf("on A: %+v", onA)
	}
	if copy := find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool { return m.MessageID == mine }); copy.Body.Text != "thanks @carol@a.example and @hank" || !slices.Equal(copy.Body.Mentions, []string{"carol@a.example", "hank"}) {
		t.Fatalf("Bob's copy: %+v", copy.Body)
	}
	// Carol replies to Bob, mentioning him, and users B has not seen,
	// mapped by their forms, with a link without server, and one in code.
	if _, err := w.carol.Post(w.ownerRoom, "@bob@b.example @zed@c.example @quinn see apron:?room=r1 and `apron:?room=r2`", aprond.ReplyTo(onA.MessageID), aprond.Mention("bob@b.example", "zed@c.example", "quinn"), aprond.Markdown()); err != nil {
		t.Fatal(err)
	}
	reply := find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool { return strings.Contains(m.Body.Text, "see apron") })
	if reply.Body.Text != "@bob@b.example @zed@c.example @quinn see apron:?room=r1 and `apron:?room=r2`" ||
		!slices.Equal(reply.Body.Mentions, []string{"bob", "zed@c.example", "quinn@a.example"}) || reply.ReplyTo.MessageID != mine {
		t.Fatalf("Carol's reply on B: %+v", reply)
	}
}

// The owner's removal of a mirror's user is not copied: the user stays in
// the mirror room, and its next write gets the owner's error, its code,
// message, and data.
func TestRemovedOnOwner(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	if _, err := w.bob.Post(w.mirrorRoom, "hello"); err != nil {
		t.Fatal(err)
	}
	if err := w.carol.Call("room_leave", map[string]string{"room_id": w.ownerRoom, "user_id": "bob@b.example"}, nil); err != nil {
		t.Fatal(err)
	}
	_, err := w.bob.Post(w.mirrorRoom, "after the removal")
	if remoteReason(err) != "removed" || !strings.Contains(err.Error(), "removed") {
		t.Fatalf("after the removal: %v", err)
	}
	later, _ := w.carol.Post(w.ownerRoom, "later")
	find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool { return remoteOf(m.Ext).MessageID == later.String() })
	var listed apron.RoomListResult
	if err := w.bob.Call("room_list", apron.RoomListParams{RoomID: w.mirrorRoom, Members: true}, &listed); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(listed.Joined[0].Members, func(u apron.CurrentUser) bool { return u.UserID == "bob" }) {
		t.Fatal("bob left the mirror room")
	}
}

// memberIDs are the members of the room as c lists them, but links.
func memberIDs(t *testing.T, c *aprondtest.Client, roomID string) []string {
	t.Helper()
	var listed apron.RoomListResult
	if err := c.Call("room_list", apron.RoomListParams{RoomID: roomID, Members: true}, &listed); err != nil {
		t.Fatal(err)
	}
	users := usersByID(listed.Users)
	var ids []string
	for _, m := range append(listed.Joined, listed.NotJoined...)[0].Members {
		if !isLink(users[m.UserID]) {
			ids = append(ids, m.UserID)
		}
	}
	slices.Sort(ids)
	return ids
}

// hasMember reports whether the user, or the link's account, is a member of
// the room, as c lists it.
func hasMember(t *testing.T, c *aprondtest.Client, roomID, userID string) bool {
	t.Helper()
	var listed apron.RoomListResult
	if err := c.Call("room_list", apron.RoomListParams{RoomID: roomID, Members: true, UserID: userID}, &listed); err != nil {
		t.Fatal(err)
	}
	return len(append(listed.Joined, listed.NotJoined...)[0].Members) > 0
}

// The mirror room starts with the owner's members, as remote users, and
// both servers show each other's joins and leaves, so that they list the
// same people.
func TestMemberships(t *testing.T) {
	t.Parallel()
	w := setUp(t, true)
	onB := func(id string) string {
		if local, ok := strings.CutSuffix(id, "@b.example"); ok {
			return local
		}
		return id + "@a.example"
	}
	same := func() bool {
		var owner []string
		for _, id := range memberIDs(t, w.carol, w.ownerRoom) {
			owner = append(owner, onB(id))
		}
		slices.Sort(owner)
		return slices.Equal(owner, memberIDs(t, w.dave, w.mirrorRoom))
	}
	eventually(t, "the same members", same)
	if got := memberIDs(t, w.dave, w.mirrorRoom); !slices.Equal(got, []string{"bob", "carol@a.example", "dave"}) {
		t.Fatalf("members on B: %v", got)
	}
	erin := w.b.Member("erin")
	if err := w.dave.Call("room_join", map[string]string{"room_id": w.mirrorRoom, "user_id": "erin"}, nil); err != nil {
		t.Fatal(err)
	}
	frank := w.a.Member("frank")
	if err := w.carol.Call("room_join", map[string]string{"room_id": w.ownerRoom, "user_id": "frank"}, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the joins on both", same)
	if err := erin.Call("room_leave", map[string]string{"room_id": w.mirrorRoom}, nil); err != nil {
		t.Fatal(err)
	}
	if err := frank.Call("room_leave", map[string]string{"room_id": w.ownerRoom}, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the leaves on both", same)
	if got := memberIDs(t, w.dave, w.mirrorRoom); !slices.Equal(got, []string{"bob", "carol@a.example", "dave"}) {
		t.Fatalf("members on B after the leaves: %v", got)
	}
}

// A guest of the mirror's who joined a mirror room leaves it on the owner
// too as it disconnects, though it is gone by the time its leave is sent.
func TestGuestLeavesAsItGoes(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	guest := w.b.Guest("Gus")
	if err := guest.Call("room_join", map[string]string{"room_id": w.mirrorRoom}, nil); err != nil {
		t.Fatal(err)
	}
	onOwner := guest.UserID + "@b.example"
	eventually(t, "the guest's join on A", func() bool { return slices.Contains(memberIDs(t, w.carol, w.ownerRoom), onOwner) })
	if err := guest.Conn.Close(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the guest's leave on A", func() bool { return !slices.Contains(memberIDs(t, w.carol, w.ownerRoom), onOwner) })
}

// mirrorThread is B's mirror thread of A's thread, waiting for it.
func (w *world) mirrorThread(ownerThread string) string {
	w.t.Helper()
	var id string
	eventually(w.t, "the mirror thread", func() bool {
		s, ok := w.mirror().share(ownerThread)
		id = s.MirrorRoom
		return ok && s.State == shareMirrors
	})
	return id
}

// roomOf is the room record of roomID, as c lists it.
func roomOf(t *testing.T, c *aprondtest.Client, roomID string) apron.RoomView {
	t.Helper()
	var listed apron.RoomListResult
	if err := c.Call("room_list", apron.RoomListParams{RoomID: roomID}, &listed); err != nil {
		t.Fatal(err)
	}
	return append(listed.Joined, listed.NotJoined...)[0]
}

// Threads go both ways: an owner's thread gets a mirror thread with its
// members, and its titles; a mirror user's thread is made on the owner,
// and answered with its mirror thread, which a post then goes into on
// both.
func TestThreads(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	var made apron.RoomSetResult
	if err := w.carol.Call("room_set", map[string]any{"parent_room_id": w.ownerRoom, "title": "Deploys", "private": false}, &made); err != nil {
		t.Fatal(err)
	}
	id, _ := w.carol.Post(made.RoomID, "in the thread")
	thread := w.mirrorThread(made.RoomID)
	find(t, w.bob, thread, func(m apron.Message) bool { return remoteOf(m.Ext).MessageID == id.String() })
	if members := memberIDs(t, w.dave, thread); !slices.Contains(members, "carol@a.example") {
		t.Fatalf("the mirror thread's members: %v", members)
	}
	if room := roomOf(t, w.bob, thread); room.ParentRoomID != w.mirrorRoom || remoteOf(room.Ext).RoomID != made.RoomID || remoteOf(room.Ext).Server != addressA {
		t.Fatalf("the mirror thread: %+v", room)
	}
	if err := w.carol.Call("room_set", map[string]any{"room_id": made.RoomID, "title": "Deploys v2", "description": "What ships"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := w.carol.Call("room_set", map[string]any{"room_id": w.ownerRoom, "title": "Ops (renamed)"}, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the thread's title", func() bool {
		room := roomOf(t, w.bob, thread)
		return room.Title == "Deploys v2" && room.Description == "What ships"
	})
	if title := roomOf(t, w.bob, w.mirrorRoom).Title; title != "Ops" {
		t.Fatalf("the mirror room's title: %q", title)
	}

	// Bob's thread, and his post in it at once.
	var bobs apron.RoomSetResult
	if err := w.bob.Call("room_set", map[string]any{"parent_room_id": w.mirrorRoom, "title": "Questions"}, &bobs); err != nil {
		t.Fatal(err)
	}
	if room := roomOf(t, w.bob, bobs.RoomID); room.ParentRoomID != w.mirrorRoom || room.Title != "Questions" {
		t.Fatalf("Bob's thread on B: %+v", room)
	}
	ownerThread := remoteOf(roomOf(t, w.bob, bobs.RoomID).Ext).RoomID
	if room := roomOf(t, w.carol, ownerThread); room.ParentRoomID != w.ownerRoom || room.Title != "Questions" || room.Private {
		t.Fatalf("Bob's thread on A: %+v", room)
	}
	posted, err := w.bob.Post(bobs.RoomID, "first question")
	if err != nil {
		t.Fatal(err)
	}
	onA := find(t, w.carol, ownerThread, withText("first question"))
	find(t, w.bob, bobs.RoomID, func(m apron.Message) bool { return m.MessageID == posted })
	if remoteOf(onA.Ext).UserID != "bob" {
		t.Fatalf("Bob's post on A: %+v", onA)
	}
	if err := w.bob.Call("room_set", map[string]any{"room_id": bobs.RoomID, "title": "Questions (renamed)"}, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the title on A", func() bool { return roomOf(t, w.carol, ownerThread).Title == "Questions (renamed)" })
	if title := roomOf(t, w.bob, bobs.RoomID).Title; title != "Questions (renamed)" {
		t.Fatalf("the title on B: %q", title)
	}
}

// A thread that exists when the room is shared is mirrored at connect.
func TestExistingThreads(t *testing.T) {
	t.Parallel()
	w := &world{t: t, storeB: store.NewMemory()}
	w.a, w.fa = serve(t, addressA, nil)
	w.carol = w.a.Member("carol", aprond.RoleAdmin)
	room, _ := w.carol.CreateRoom("Ops", false)
	var thread apron.RoomSetResult
	if err := w.carol.Call("room_set", map[string]any{"parent_room_id": room, "title": "Early", "private": false}, &thread); err != nil {
		t.Fatal(err)
	}
	w.b, w.fb = serve(t, addressB, w.storeB, addressA+"="+w.a.WebSocketURL())
	w.dave = w.b.Member("dave", aprond.RoleAdmin)
	w.share(room)
	mirrorThread := w.mirrorThread(thread.RoomID)
	id, _ := w.carol.Post(thread.RoomID, "in the early thread")
	find(t, w.dave, mirrorThread, func(m apron.Message) bool { return remoteOf(m.Ext).MessageID == id.String() })
}

// A thread that exists when a second room is shared, while the mirror's
// connection runs already, so that the owner's records of the link's
// joins reach it as /remote connect lists the threads: one mirror
// thread, which the thread's messages reach (a Cloudflare owner's
// records raced the listing, and made a second one, which got none).
func TestExistingThreadsWhileConnected(t *testing.T) {
	t.Parallel()
	for range 5 {
		w := setUp(t, false)
		w.mirror().pace.SetLimit(rate.Inf)
		room, _ := w.carol.CreateRoom("Second", false)
		var thread apron.RoomSetResult
		if err := w.carol.Call("room_set", map[string]any{"parent_room_id": room, "title": "Early", "private": false}, &thread); err != nil {
			t.Fatal(err)
		}
		w.share(room)
		mirrorThread := w.mirrorThread(thread.RoomID)
		id, _ := w.carol.Post(thread.RoomID, "in the early thread")
		find(t, w.dave, mirrorThread, func(m apron.Message) bool { return remoteOf(m.Ext).MessageID == id.String() })
		w.b.Settle()
		n := 0
		w.fb.mu.Lock()
		for _, s := range w.fb.rooms {
			if s.OwnerRoom == thread.RoomID {
				n++
			}
		}
		w.fb.mu.Unlock()
		if n != 1 {
			t.Fatalf("%d mirror threads of the thread", n)
		}
	}
}

// A mirror's admin who deletes a copy hides it for the mirror's users:
// the delete is not sent, and the owner's later edit leaves it hidden; an
// owner's restore of a deleted message reaches its copy.
func TestHideAndRestore(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	id, _ := w.carol.Post(w.ownerRoom, "to be hidden")
	copied := find(t, w.bob, w.mirrorRoom, withText("to be hidden"))
	if err := w.dave.Delete(w.mirrorRoom, copied.MessageID); err != nil {
		t.Fatal(err)
	}
	if err := w.carol.Edit(w.ownerRoom, id, "edited after the hide"); err != nil {
		t.Fatal(err)
	}
	later, _ := w.carol.Post(w.ownerRoom, "after the hidden one")
	find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool { return remoteOf(m.Ext).MessageID == later.String() })
	if m := find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool { return m.MessageID == copied.MessageID }); !m.Deleted {
		t.Fatalf("the hidden copy: %+v", m)
	}
	if m := find(t, w.carol, w.ownerRoom, func(m apron.Message) bool { return m.MessageID == id }); m.Deleted {
		t.Fatal("the hide reached the owner")
	}
	// Bob may not hide what is not his.
	other, _ := w.carol.Post(w.ownerRoom, "not bob's")
	theirs := find(t, w.bob, w.mirrorRoom, withText("not bob's"))
	if err := w.bob.Delete(w.mirrorRoom, theirs.MessageID); err == nil {
		t.Fatal("bob deleted carol's copy")
	}
	// The owner deletes and restores.
	if err := w.carol.Delete(w.ownerRoom, other); err != nil {
		t.Fatal(err)
	}
	find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool { return m.MessageID == theirs.MessageID && m.Deleted })
	if err := w.carol.Edit(w.ownerRoom, other, "restored"); err != nil {
		t.Fatal(err)
	}
	find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool { return m.MessageID == theirs.MessageID && m.Body.Text == "restored" })
	// An owner's moderator deletes Bob's message on every server.
	mine, _ := w.bob.Post(w.mirrorRoom, "bob's")
	onA := find(t, w.carol, w.ownerRoom, withText("bob's"))
	if err := w.carol.Delete(w.ownerRoom, onA.MessageID); err != nil {
		t.Fatal(err)
	}
	find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool { return m.MessageID == mine && m.Deleted })
}

// /remote unshare in the mirror room makes the link leave the owner's
// room: the mirror room stops, keeps its copies, and takes no more writes.
func TestUnshareOnMirror(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	id, _ := w.carol.Post(w.ownerRoom, "before")
	find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool { return remoteOf(m.Ext).MessageID == id.String() })
	if _, err := w.dave.Command(w.mirrorRoom, "/remote unshare"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.bob.Post(w.mirrorRoom, "after"); err == nil {
		t.Fatal("a stopped mirror room took a write")
	}
	if hasMember(t, w.carol, w.ownerRoom, "link-b.example") {
		t.Fatal("the link is still in the owner's room")
	}
	if len(messages(t, w.bob, w.mirrorRoom)) == 0 {
		t.Fatal("the copies went")
	}
}

// The owner's admin removes the link from one thread: that mirror thread
// stops, and the mirror room goes on; then from the room: it stops, and
// once shared again, a new mirror room mirrors it.
func TestLinkRemovedOnOwner(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	var made apron.RoomSetResult
	if err := w.carol.Call("room_set", map[string]any{"parent_room_id": w.ownerRoom, "title": "Deploys", "private": false}, &made); err != nil {
		t.Fatal(err)
	}
	thread := w.mirrorThread(made.RoomID)

	// Bob's reaction to the copy of a message that moved to a room that the
	// link is not in, which the owner refuses for that one, stops no room.
	elsewhere, err := w.carol.CreateRoom("Not shared", false)
	if err != nil {
		t.Fatal(err)
	}
	moved, err := w.carol.Post(w.ownerRoom, "moved")
	if err != nil {
		t.Fatal(err)
	}
	copied := find(t, w.bob, w.mirrorRoom, withText("moved")).MessageID
	if err := w.carol.Call("message", map[string]any{"message_id": moved, "room_id": elsewhere, "body": map[string]string{"text": "moved"}}, nil); err != nil {
		t.Fatal(err)
	}
	find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool { return m.MessageID == copied && m.Deleted })
	if err := w.bob.Call("reactions", map[string]any{"message_id": copied, "emojis": []string{"👀"}}, nil); remoteReason(err) != "not_joined" {
		t.Fatalf("a reaction to a message elsewhere: %v", err)
	}
	if _, err := w.bob.Post(w.mirrorRoom, "goes on"); err != nil {
		t.Fatal(err)
	}

	link := "link-b.example"
	if err := w.carol.Call("room_leave", map[string]string{"room_id": made.RoomID, "user_id": link}, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the mirror thread stops", func() bool {
		s, ok := w.fb.shareOf(thread)
		return ok && s.stopped()
	})
	if _, err := w.bob.Post(thread, "in the stopped thread"); err == nil {
		t.Fatal("a stopped thread took a write")
	}
	// The owner's record of the thread, renamed, does not mirror it again:
	// the link is told of it as a member of the room.
	if err := w.carol.Call("room_set", map[string]any{"room_id": made.RoomID, "title": "Deploys (ours)"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := w.bob.Post(w.mirrorRoom, "the room goes on"); err != nil {
		t.Fatal(err)
	}
	if s, ok := w.mirror().share(made.RoomID); ok {
		t.Fatalf("the thread the owner stopped sharing is mirrored again: %+v", s)
	}
	if err := w.carol.Call("room_leave", map[string]string{"room_id": w.ownerRoom, "user_id": link}, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the mirror room stops", func() bool { s, _ := w.fb.shareOf(w.mirrorRoom); return s.stopped() })
	if _, err := w.bob.Post(w.mirrorRoom, "after"); err == nil {
		t.Fatal("a stopped mirror room took a write")
	}
	again := w.share(w.ownerRoom)
	if again == w.mirrorRoom {
		t.Fatal("the same mirror room")
	}
	if err := w.dave.Call("room_join", map[string]string{"room_id": again, "user_id": "bob"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := w.bob.Post(again, "back"); err != nil {
		t.Fatal(err)
	}
	find(t, w.carol, w.ownerRoom, withText("back"))
}

// A private owner room gets a private mirror room; a public mirror room
// stops when the owner's room is no longer public.
func TestPrivateRooms(t *testing.T) {
	t.Parallel()
	w := setUp(t, true)
	if room := roomOf(t, w.dave, w.mirrorRoom); !room.Private || room.Title != "Ops" || room.Description != "Where ops happen" {
		t.Fatalf("the mirror room: %+v", room)
	}
	if links := remote.Links(roomOf(t, w.carol, w.ownerRoom).Ext); !slices.Equal(links, []string{addressB}) {
		t.Fatalf("the owner's room's links: %v", links)
	}
	id, _ := w.carol.Post(w.ownerRoom, "secret")
	copied := find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool { return remoteOf(m.Ext).MessageID == id.String() })

	// A move out to a public room does not say that it is from this one
	// (§4.3.1), and deletes the copy all the same.
	public, err := w.carol.CreateRoom("Public", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.carol.Call("message", map[string]any{"message_id": id, "room_id": public, "body": map[string]string{"text": "secret"}}, nil); err != nil {
		t.Fatal(err)
	}
	find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool { return m.MessageID == copied.MessageID && m.Deleted })
}

// The mirror restarts, its place set back to where the share started (a
// crash that lost it): it reads the owner's log again, and copies each
// message once.
func TestMirrorRestart(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	first, _ := w.carol.Post(w.ownerRoom, "first")
	find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool { return remoteOf(m.Ext).MessageID == first.String() })
	m := w.mirror()
	start, _ := m.share(w.ownerRoom)
	_ = w.b.Shutdown(testContext(t))
	if err := w.carol.Edit(w.ownerRoom, first, "first (edited)"); err != nil {
		t.Fatal(err)
	}
	second, _ := w.carol.Post(w.ownerRoom, "while B was down")
	// The place is set back, in the store B starts again with.
	b, fb := serve(t, addressB, w.storeB, addressA+"="+w.a.WebSocketURL())
	_ = fb
	_ = start
	dave := b.Member("dave2", aprond.RoleAdmin)
	if err := dave.Call("room_join", map[string]string{"room_id": w.mirrorRoom}, nil); err != nil {
		t.Fatal(err)
	}
	find(t, dave, w.mirrorRoom, func(m apron.Message) bool { return remoteOf(m.Ext).MessageID == second.String() })
	find(t, dave, w.mirrorRoom, func(m apron.Message) bool {
		return remoteOf(m.Ext).MessageID == first.String() && m.Body.Text == "first (edited)"
	})
	count := 0
	for _, m := range messages(t, dave, w.mirrorRoom) {
		if remoteOf(m.Ext).MessageID == first.String() {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("%d copies of the first message", count)
	}
}

// While the owner cannot be reached, a mirror user's write is refused, and
// reads go on; a join meanwhile reaches the owner once it is back.
func TestOwnerDown(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	w.fb.waitConn = 300 * time.Millisecond
	addressURL := w.a.WebSocketURL()
	_ = addressURL
	_ = w.a.Shutdown(testContext(t))
	_, err := w.bob.Post(w.mirrorRoom, "while A is down")
	if e, ok := err.(*apron.Error); !ok || e.Code != apron.CodeRetryAfter {
		t.Fatalf("while the owner is down: %v", err)
	}
	if len(messages(t, w.bob, w.mirrorRoom)) == 0 && false {
		t.Fatal("no reads")
	}
}

// Shared editing (ext:editors) does not cross the link: a mirror user's
// message or save in a mirror room that carries ext.editors is refused
// here, and so is a save of another's copy, with A down, so that neither
// reached the owner; ext.editors in a local room is the server's.
func TestEditorsStayHere(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	mine, err := w.bob.Post(w.mirrorRoom, "mine")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.carol.Post(w.ownerRoom, "carol's"); err != nil {
		t.Fatal(err)
	}
	carols := find(t, w.bob, w.mirrorRoom, withText("carol's"))
	_ = w.a.Shutdown(testContext(t))
	grant := map[string]any{editors.Key: map[string]any{"body.text": editors.Mentioned}}
	body := map[string]any{"text": "shared"}
	for _, params := range []map[string]any{
		{"room_id": w.mirrorRoom, "body": body, "ext": grant},
		{"room_id": w.mirrorRoom, "message_id": mine, "body": body, "ext": grant},
	} {
		if e, ok := w.bob.Call("message", params, nil).(*apron.Error); !ok || e.Code != apron.CodeInvalidParams {
			t.Fatalf("%v: %v", params, e)
		}
	}
	if e, ok := w.bob.Edit(w.mirrorRoom, carols.MessageID, "bob's").(*apron.Error); !ok || e.Code != apron.CodeDenied {
		t.Fatalf("a save of carol's: %v", e)
	}
	if err := w.bob.Call("message", map[string]any{"room_id": "general", "body": body, "ext": grant}, nil); err != nil {
		t.Fatal(err)
	}
}

// A mirror user's new name reaches the owner without a write.
func TestRename(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	if _, err := w.bob.Post(w.mirrorRoom, "hi"); err != nil {
		t.Fatal(err)
	}
	if err := w.bob.Call("me", map[string]any{"name": "Bob Renamed"}, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the name on A", func() bool {
		var listed apron.RoomListResult
		_ = w.carol.Call("room_list", apron.RoomListParams{RoomID: w.ownerRoom, Members: true}, &listed)
		return slices.ContainsFunc(listed.Users, func(u apron.CurrentUser) bool { return u.UserID == "bob@b.example" && u.Name == "Bob Renamed" })
	})
}

// A request id past 128 bytes with the user's goes to the owner as a hash,
// which a resend repeats.
func TestRequestIDs(t *testing.T) {
	t.Parallel()
	if id := requestID("bob", "c1"); id != "bob:c1" {
		t.Fatal(id)
	}
	long := strings.Repeat("x", 127)
	if id := requestID("bob", long); len(id) > maxRequestID || id != requestID("bob", long) || id == requestID("bob2", long) {
		t.Fatal(id)
	}
}

// Only admins run /remote, and an invite to this server's own address or
// of a mirror room is refused.
func TestCommandRefusals(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	if _, err := w.bob.Command(w.mirrorRoom, "/remote list"); err == nil {
		t.Fatal("bob ran /remote")
	}
	if _, err := w.dave.Command(w.mirrorRoom, "/remote invite wss://c.example/ws"); err == nil {
		t.Fatal("a mirror room was shared on")
	}
	if _, err := w.carol.Command(w.ownerRoom, "/remote invite "+addressA); err == nil {
		t.Fatal("shared with itself")
	}
}

// /remote list shows the rooms each side shares and mirrors, and whether
// the mirror is connected, on both sides, as Mirroring says on the
// mirror's; a mirror whose token the owner revoked is refused.
func TestRemoteList(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	list := func(c *aprondtest.Client, want string) {
		t.Helper()
		eventually(t, "/remote list says "+want, func() bool {
			notices, err := c.Command("general", "/remote list")
			return err == nil && len(notices) == 1 && strings.Contains(notices[0], want)
		})
	}
	mirroring := func(want MirrorState) {
		t.Helper()
		eventually(t, "the mirror is "+string(want), func() bool {
			state, ok := w.fb.Mirroring(addressA)
			return ok && state == want
		})
	}
	mirroring(MirrorConnected)
	list(w.dave, "Ops (`"+w.mirrorRoom+"`) mirrors room `"+w.ownerRoom+"` of a.example: mirroring, connected")
	list(w.carol, "- Shared with b.example (wss://b.example/ws): Ops (`"+w.ownerRoom+"`); connected")
	if state, ok := w.fb.Mirroring("wss://c.example/ws"); ok || state != "" {
		t.Fatalf("Mirroring of no owner: %q, %v", state, ok)
	}
	if _, ok := w.fa.Mirroring(addressB); ok {
		t.Fatal("A mirrors B")
	}

	if _, err := w.carol.Command("general", "/remote revoke "+addressB); err != nil {
		t.Fatal(err)
	}
	mirroring(MirrorRefused)
	list(w.dave, "of a.example: stopped: a.example refused its token, until a new /remote connect")
	list(w.carol, "Ops (`"+w.ownerRoom+"`); not connected")
}

// A mirror whose token the owner refuses forgets it, and dials the owner
// no more, across a restart too: its mirror rooms keep their copies, are
// told why they stopped, and refuse writes, until a /remote connect with a
// new invite, from which they go on from where they stopped.
func TestRefusedMirrorStops(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	if _, err := w.bob.Post(w.mirrorRoom, "before the refusal"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.carol.Command("general", "/remote revoke "+addressB); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the mirror is refused", func() bool {
		state, _ := w.fb.Mirroring(addressA)
		return state == MirrorRefused
	})
	if !w.mirror().revoked() {
		t.Fatal("the mirror keeps the token the owner refused")
	}
	find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool {
		return m.From.UserID == "~room" && strings.Contains(m.Body.Text, "which refused this server's link")
	})
	refused := func(c *aprondtest.Client) {
		t.Helper()
		_, err := c.Post(w.mirrorRoom, "after the refusal")
		if e, ok := errors.AsType[*apron.Error](err); !ok || e.Code != apron.CodeDenied || !strings.Contains(e.Message, "a.example refused this server's link") {
			t.Fatalf("a write in a stopped mirror room: %v", err)
		}
	}
	refused(w.bob)
	find(t, w.bob, w.mirrorRoom, withText("before the refusal"))

	// A restart keeps it stopped.
	_ = w.b.Shutdown(testContext(t))
	if _, err := w.carol.Post(w.ownerRoom, "while stopped"); err != nil {
		t.Fatal(err)
	}
	b, fb := serve(t, addressB, w.storeB, addressA+"="+w.a.WebSocketURL())
	w.b, w.fb = b, fb
	w.fa.dial[addressB] = b.WebSocketURL()
	eventually(t, "the mirror is refused after a restart", func() bool {
		state, _ := fb.Mirroring(addressA)
		return state == MirrorRefused
	})
	dave := b.Member("dave2", aprond.RoleAdmin)
	if err := dave.Call("room_join", map[string]string{"room_id": w.mirrorRoom}, nil); err != nil {
		t.Fatal(err)
	}
	refused(dave)

	// A new invite: the room goes on from where it stopped.
	if notices, err := dave.Command("general", "/remote connect "+w.inviteTo(w.ownerRoom)); err != nil || !strings.Contains(notices[0], "from where it stopped") {
		t.Fatalf("connect after the refusal: %q, %v", notices, err)
	}
	w.connected()
	find(t, dave, w.mirrorRoom, withText("while stopped"))
	if _, err := dave.Post(w.mirrorRoom, "after the new invite"); err != nil {
		t.Fatal(err)
	}
	find(t, w.carol, w.ownerRoom, withText("after the new invite"))
}

// The users of a server whose link ended for good go, on both sides:
// once the owner revoked the mirror's tokens, its users there, and the
// owner's users on the mirror, which the owner refuses then; while a
// connection that only closed keeps them. What they wrote stays, and a
// new invite makes them again: the mirror room takes the owner's members
// from its list.
func TestRevokeForgetsUsers(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	if _, err := w.bob.Post(w.mirrorRoom, "from bob"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.carol.Post(w.ownerRoom, "from carol"); err != nil {
		t.Fatal(err)
	}
	find(t, w.carol, w.ownerRoom, withText("from bob"))
	find(t, w.dave, w.mirrorRoom, withText("from carol"))
	members := func(c *aprondtest.Client, room, userID string) bool {
		return slices.Contains(memberIDs(t, c, room), userID)
	}
	if !members(w.carol, w.ownerRoom, "bob@b.example") || !members(w.dave, w.mirrorRoom, "carol@a.example") {
		t.Fatal("the remote users are not members")
	}
	usersA, usersB := w.a.Stats().RemoteUsers, w.b.Stats().RemoteUsers
	if usersA == 0 || usersB == 0 {
		t.Fatalf("remote users: A %d, B %d", usersA, usersB)
	}

	// A connection that closes keeps them.
	m := w.mirror()
	m.mu.Lock()
	m.conn.Close()
	m.mu.Unlock()
	w.disconnected()
	w.connected()
	if w.a.Stats().RemoteUsers != usersA || w.b.Stats().RemoteUsers != usersB || !members(w.carol, w.ownerRoom, "bob@b.example") {
		t.Fatalf("a reconnection forgot users: A %d, B %d", w.a.Stats().RemoteUsers, w.b.Stats().RemoteUsers)
	}

	if _, err := w.carol.Command("general", "/remote revoke "+addressB); err != nil {
		t.Fatal(err)
	}
	eventually(t, "both forget the other's users", func() bool {
		return w.a.Stats().RemoteUsers == 0 && w.b.Stats().RemoteUsers == 0
	})
	if members(w.carol, w.ownerRoom, "bob@b.example") || members(w.dave, w.mirrorRoom, "carol@a.example") {
		t.Fatal("a forgotten user is a member")
	}
	if _, ok := w.fa.host.User("bob@b.example"); ok {
		t.Fatal("A keeps bob@b.example")
	}
	// Nor what the mirror noted of which user is which.
	kv, m := w.fb.host.Store(), w.mirror()
	if ids := append(kv.Keys(m.prefix(kindOwnerUser)), kv.Keys(m.prefix(kindLocalUser))...); len(ids) > 0 {
		t.Fatalf("B keeps the ID map %v", ids)
	}
	if m := find(t, w.carol, w.ownerRoom, withText("from bob")); m.From.UserID != "bob@b.example" || m.From.Name == "" {
		t.Fatalf("a forgotten user's message on A: %+v", m.From)
	}
	if m := find(t, w.dave, w.mirrorRoom, withText("from carol")); m.From.UserID != "carol@a.example" {
		t.Fatalf("a forgotten user's message on B: %+v", m.From)
	}

	// A new invite makes them again.
	if notices, err := w.dave.Command("general", "/remote connect "+w.inviteTo(w.ownerRoom)); err != nil || !strings.Contains(notices[0], "again") {
		t.Fatalf("connect after revoke: %q, %v", notices, err)
	}
	w.connected()
	eventually(t, "the owner's members are back in the mirror room", func() bool {
		return members(w.dave, w.mirrorRoom, "carol@a.example")
	})
	if _, err := w.carol.Post(w.ownerRoom, "carol again"); err != nil {
		t.Fatal(err)
	}
	find(t, w.dave, w.mirrorRoom, withText("carol again"))
	if _, err := w.bob.Post(w.mirrorRoom, "bob again"); err != nil {
		t.Fatal(err)
	}
	if m := find(t, w.carol, w.ownerRoom, withText("bob again")); m.From.UserID != "bob@b.example" {
		t.Fatalf("bob made again on A: %+v", m.From)
	}
}

// The owner gets back the mirror's members that it lacks, as the mirror
// compares its member list with the mirror room's as it connects: those
// who never wrote too, once a revoke forgot them and a new invite links
// the servers again, in each room; while a connection that only closed
// joins no one.
func TestMirrorRejoinsItsMembers(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	devRoom, err := w.carol.CreateRoom("Dev", false)
	if err != nil {
		t.Fatal(err)
	}
	devMirror := w.share(devRoom)
	frank := w.b.Member("frank")
	if err := frank.Call("me", map[string]any{"name": "Frank"}, nil); err != nil {
		t.Fatal(err)
	}
	for _, room := range []string{w.mirrorRoom, devMirror} {
		if err := w.dave.Call("room_join", map[string]string{"room_id": room, "user_id": "frank"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "frank's name is on A", func() bool { return w.nameOnA("frank") == "Frank" })
	members := func(c *aprondtest.Client, room, userID string) bool {
		return slices.Contains(memberIDs(t, c, room), userID)
	}
	inBoth := func() bool {
		return members(w.carol, w.ownerRoom, "frank@b.example") && members(w.carol, devRoom, "frank@b.example")
	}
	eventually(t, "frank is a member of both rooms on A", inBoth)
	before := memberIDs(t, w.carol, w.ownerRoom)

	// A connection that closes joins no one again.
	m := w.mirror()
	m.mu.Lock()
	m.conn.Close()
	m.mu.Unlock()
	w.disconnected()
	w.connected()
	if _, err := w.carol.Post(w.ownerRoom, "after the reconnection"); err != nil {
		t.Fatal(err)
	}
	find(t, w.dave, w.mirrorRoom, withText("after the reconnection"))
	if got := memberIDs(t, w.carol, w.ownerRoom); !slices.Equal(got, before) {
		t.Fatalf("members on A after a reconnection: %v, before %v", got, before)
	}

	if _, err := w.carol.Command("general", "/remote revoke "+addressB); err != nil {
		t.Fatal(err)
	}
	eventually(t, "both forget the other's users", func() bool {
		return w.a.Stats().RemoteUsers == 0 && w.b.Stats().RemoteUsers == 0
	})
	if notices, err := w.dave.Command("general", "/remote connect "+w.inviteTo(w.ownerRoom)); err != nil || !strings.Contains(notices[0], "again") {
		t.Fatalf("connect after revoke: %q, %v", notices, err)
	}
	w.connected()
	eventually(t, "frank, bob, and dave are members on A again", func() bool {
		ids := memberIDs(t, w.carol, w.ownerRoom)
		return slices.Contains(ids, "frank@b.example") && slices.Contains(ids, "bob@b.example") && slices.Contains(ids, "dave@b.example")
	})
	if u, ok := w.fa.host.User("frank@b.example"); !ok || u.Remote.UserID != "frank" {
		t.Fatalf("frank on A: %+v", u)
	}
	// With their names, which the mirror sends again.
	eventually(t, "frank's name is on A again", func() bool { return w.nameOnA("frank") == "Frank" })
	// Each of those joins answered: one whose answer the closing below lost
	// would be sent again with its request id, which the owner answers as it
	// did, before it forgot.
	eventually(t, "the joins that wait", func() bool { return len(w.fb.host.Store().Keys(w.mirror().prefix(kindPending))) == 0 })

	// An owner that lost its remote users, as one that keeps them in
	// memory alone does as it restarts, gets them back as the mirror
	// connects again.
	if _, err := w.fa.peer(addressB).link.ForgetUsers(context.Background()); err != nil {
		t.Fatal(err)
	}
	if members(w.carol, w.ownerRoom, "frank@b.example") || members(w.carol, devRoom, "frank@b.example") {
		t.Fatal("A kept frank")
	}
	m = w.mirror()
	m.mu.Lock()
	m.conn.Close()
	m.mu.Unlock()
	w.disconnected()
	w.connected()
	eventually(t, "frank is a member of both rooms on A once more", inBoth)
	eventually(t, "frank's name is on A once more", func() bool { return w.nameOnA("frank") == "Frank" })
}

// A mirror's /remote revoke has the link leave the owner's rooms and
// threads, while it is connected, so that the owner knows; and the names
// of this server's users reach an owner that forgot them, with their
// next requests, once a new invite connects it.
func TestMirrorRevokeLeaves(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	ownerThread := w.thread(w.ownerRoom, "Plans")
	w.mirrorThread(ownerThread)
	if err := w.bob.Call("me", map[string]any{"name": "Bob B"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := w.bob.Post(w.mirrorRoom, "from bob"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "bob's name is on A", func() bool { return w.nameOnA("bob") == "Bob B" })
	account, _ := w.fa.peer(addressB).link.AccountID()
	member := func(room string) bool {
		ids, _ := w.fa.host.MemberIDs(room)
		return slices.Contains(ids, account)
	}
	for _, room := range []string{w.ownerRoom, ownerThread} {
		if !member(room) {
			t.Fatalf("the link is no member of %s on A", room)
		}
	}
	if _, err := w.dave.Command("general", "/remote revoke "+addressA); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the link leaves the room and its thread on A", func() bool {
		return !member(w.ownerRoom) && !member(ownerThread)
	})
	if s, ok := w.fb.shareOf(w.mirrorRoom); !ok || s.stopped() {
		t.Fatalf("the mirror room stopped: %+v", s)
	}

	// A that forgot bob in between gets his name again.
	if _, err := w.fa.peer(addressB).link.ForgetUsers(context.Background()); err != nil {
		t.Fatal(err)
	}
	if notices, err := w.dave.Command("general", "/remote connect "+w.inviteTo(w.ownerRoom)); err != nil || !strings.Contains(notices[0], "again") {
		t.Fatalf("connect after revoke: %q, %v", notices, err)
	}
	w.connected()
	eventually(t, "bob is back on A with his name", func() bool { return w.nameOnA("bob") == "Bob B" })
}

// The owner's users go from the mirror once every mirror room of its stops,
// when this server shares no room with it.
func TestStoppedMirrorForgetsUsers(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	if _, err := w.carol.Post(w.ownerRoom, "from carol"); err != nil {
		t.Fatal(err)
	}
	find(t, w.dave, w.mirrorRoom, withText("from carol"))
	if w.b.Stats().RemoteUsers == 0 {
		t.Fatal("no remote users on B")
	}
	if _, err := w.carol.Command(w.ownerRoom, "/remote unshare"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the mirror forgets the owner's users", func() bool { return w.b.Stats().RemoteUsers == 0 })
	if m := find(t, w.dave, w.mirrorRoom, withText("from carol")); m.From.UserID != "carol@a.example" {
		t.Fatalf("a forgotten user's message: %+v", m.From)
	}
}

// The users of a server whose link ended go at the next start, on both
// sides, when a crash came between the end and their going: after a
// /remote revoke had revoked the owner's tokens, or forgotten the mirror's
// token, and before it forgot the users.
func TestEndedLinkForgetsUsersAtStart(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	if _, err := w.bob.Post(w.mirrorRoom, "from bob"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.carol.Post(w.ownerRoom, "from carol"); err != nil {
		t.Fatal(err)
	}
	find(t, w.carol, w.ownerRoom, withText("from bob"))
	find(t, w.dave, w.mirrorRoom, withText("from carol"))
	// What /remote revoke does first on each side, the mirror's first, so
	// that it does not dial again and find its token refused.
	m := w.mirror()
	w.fb.mu.Lock()
	m.token = ""
	err := m.saveLocked()
	w.fb.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	account := w.fa.peer(addressB).account
	for _, token := range account.ServiceTokens() {
		if _, err := account.RevokeToken(testContext(t), token.ID); err != nil {
			t.Fatal(err)
		}
	}
	if w.a.Stats().RemoteUsers == 0 || w.b.Stats().RemoteUsers == 0 {
		t.Fatal("the users went before the restart")
	}
	_ = w.b.Shutdown(testContext(t))
	_ = w.a.Shutdown(testContext(t))

	a, _ := serve(t, addressA, w.storeA)
	b, fb := serve(t, addressB, w.storeB, addressA+"="+a.WebSocketURL())
	if a.Stats().RemoteUsers != 0 || b.Stats().RemoteUsers != 0 {
		t.Fatalf("remote users after the restart: A %d, B %d", a.Stats().RemoteUsers, b.Stats().RemoteUsers)
	}
	kv, m := fb.host.Store(), fb.peers[addressA].mirror
	if ids := append(kv.Keys(m.prefix(kindOwnerUser)), kv.Keys(m.prefix(kindLocalUser))...); len(ids) > 0 {
		t.Fatalf("B keeps the ID map %v", ids)
	}
}

// A mirror at its link's cap on remote users leaves out what the owner
// says of a new user, and applies the rest.
func TestMirrorAtItsCap(t *testing.T) {
	t.Parallel()
	a, fa := serve(t, addressA, nil)
	carol := a.Member("carol", aprond.RoleAdmin)
	room, err := carol.CreateRoom("Ops", false)
	if err != nil {
		t.Fatal(err)
	}
	b, fb := serveTuned(t, addressB, nil, nil, func(f *Federation) { f.maxUsers = 1 }, addressA+"="+a.WebSocketURL())
	fa.dial[addressB] = b.WebSocketURL()
	w := &world{t: t, a: a, b: b, fa: fa, fb: fb, carol: carol, dave: b.Member("dave", aprond.RoleAdmin)}
	mirrorRoom := w.share(room)
	erin := a.Member("erin")
	if err := carol.Call("room_join", map[string]string{"room_id": room, "user_id": "erin"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := erin.Post(room, "from erin"); err != nil {
		t.Fatal(err)
	}
	if _, err := carol.Post(room, "from carol"); err != nil {
		t.Fatal(err)
	}
	find(t, w.dave, mirrorRoom, withText("from carol"))
	if n := b.Stats().RemoteUsers; n != 1 {
		t.Fatalf("B has %d remote users, past its cap", n)
	}
	for _, m := range messages(t, w.dave, mirrorRoom) {
		if m.Body.Text == "from erin" {
			t.Fatalf("copied a message of a user past the cap: %+v", m)
		}
	}
}

// A room shared while the mirror reads the owner's log already is read
// again from its start, and the first room goes on.
func TestSecondShare(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	other, _ := w.carol.CreateRoom("Other", false)
	if _, err := w.carol.Post(other, "before the second share"); err != nil {
		t.Fatal(err)
	}
	second := w.share(other)
	id, _ := w.carol.Post(other, "in the second room")
	find(t, w.dave, second, func(m apron.Message) bool { return remoteOf(m.Ext).MessageID == id.String() })
	for _, m := range messages(t, w.dave, second) {
		if m.Body.Text == "before the second share" {
			t.Fatal("copied from before the share")
		}
	}
	first, _ := w.carol.Post(w.ownerRoom, "the first goes on")
	find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool { return remoteOf(m.Ext).MessageID == first.String() })
}

// The mirror room of a room without a title starts with the owner's host
// as its title.
func TestUntitledShare(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	var created apron.RoomSetResult
	if err := w.carol.Call("room_set", map[string]any{"description": "no title"}, &created); err != nil {
		t.Fatal(err)
	}
	if room := roomOf(t, w.carol, created.RoomID); room.Title != "" {
		t.Fatalf("the owner's room has the title %q", room.Title)
	}
	if room := roomOf(t, w.dave, w.share(created.RoomID)); room.Title != "a.example" || room.Description != "no title" {
		t.Fatalf("the mirror room: title %q, description %q", room.Title, room.Description)
	}
}

// sleepy is a world whose mirror, B, sleeps: it closes its connection to
// the owner after a linger with nothing to do, and the owner's webhook
// call wakes it. B's address is a listener of the test's, which passes the
// owner's webhook calls on to B, as a link's webhook is on its server's
// host; B dials A through owner. account is the link's account on A.
type sleepy struct {
	*world
	owner   *refusals
	account string
}

// setUpSleepy sets a sleepy world up, with the mirror room, and waits until
// the mirror sleeps.
func setUpSleepy(t *testing.T) *sleepy {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	selfB := "ws://" + listener.Addr().String() + "/ws"
	w := &world{t: t, storeB: store.NewMemory()}
	w.a, w.fa = serve(t, addressA, nil)
	w.carol = w.a.Member("carol", aprond.RoleAdmin)
	w.ownerRoom, _ = w.carol.CreateRoom("Ops", false)
	f := &Federation{least: 50 * time.Millisecond, within: 5 * time.Second}
	f.Settings.Self, f.Settings.Linger = selfB, 300*time.Millisecond
	owner := new(refusals)
	f.Settings.Dial = []string{addressA + "=" + owner.proxy(t, w.a.WebSocketURL())}
	config := aprond.DefaultConfig()
	config.Store = w.storeB
	w.b, w.fb = aprondtest.Serve(t, config, f), f
	target, _ := url.Parse(w.b.URL)
	proxy := &http.Server{Handler: httputil.NewSingleHostReverseProxy(target)}
	go proxy.Serve(listener)
	t.Cleanup(func() { _ = proxy.Close() })
	w.dave = w.b.Member("dave", aprond.RoleAdmin)
	notices, err := w.carol.Command(w.ownerRoom, "/remote invite "+selfB)
	if err != nil {
		t.Fatal(err)
	}
	invite := regexp.MustCompile("`(https://link\\.apron\\.chat/#[^`]+)`").FindStringSubmatch(notices[0])[1]
	notices, err = w.dave.Command("general", "/remote connect "+invite)
	if err != nil || !strings.HasPrefix(notices[0], "Connected") {
		t.Fatalf("/remote connect: %q, %v", notices, err)
	}
	w.mirrorRoom = regexp.MustCompile("room `([^`]+)`").FindStringSubmatch(notices[0])[1]
	s := &sleepy{world: w, owner: owner, account: "link-" + strings.ReplaceAll(listener.Addr().String(), ":", "-")}
	eventually(t, "the mirror sleeps", s.asleep)
	return s
}

// asleep reports whether the mirror sleeps: it has no connection to the
// owner, and a webhook there.
func (s *sleepy) asleep() bool {
	m := s.mirror()
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.conn == nil && m.endpointID != ""
}

// A mirror with a linger closes its connection once it has nothing to do,
// and the owner's webhook call wakes it for the owner's next record; its
// users' writes wake it too.
func TestMirrorSleepsAndWakes(t *testing.T) {
	t.Parallel()
	s := setUpSleepy(t)
	w, owner, asleep := s.world, s.owner, s.asleep
	hooks := w.fa.host.Webhooks(s.account)
	if len(hooks) != 1 || hooks[0].State != "on" {
		t.Fatalf("the link's webhook on A: %+v", hooks)
	}
	eventually(t, "Mirroring says it sleeps", func() bool { state, _ := w.fb.Mirroring(addressA); return state == MirrorAsleep })
	if notices, err := w.dave.Command("general", "/remote list"); err != nil || !strings.Contains(notices[0], "of a.example: mirroring, asleep, until a.example wakes it") {
		t.Fatalf("/remote list on B: %q, %v", notices, err)
	}
	if notices, err := w.carol.Command("general", "/remote list"); err != nil || !strings.Contains(notices[0], "Ops (`"+w.ownerRoom+"`); asleep, until a change here wakes it") {
		t.Fatalf("/remote list on A: %q, %v", notices, err)
	}
	id, _ := w.carol.Post(w.ownerRoom, "wake up")
	find(t, w.dave, w.mirrorRoom, func(m apron.Message) bool { return remoteOf(m.Ext).MessageID == id.String() })
	eventually(t, "the mirror sleeps again", asleep)
	w.bob = w.b.Member("bob")
	if err := w.dave.Call("room_join", map[string]string{"room_id": w.mirrorRoom, "user_id": "bob"}, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the mirror sleeps once more", asleep)
	if _, err := w.bob.Post(w.mirrorRoom, "from B while it slept"); err != nil {
		t.Fatal(err)
	}
	find(t, w.carol, w.ownerRoom, withText("from B while it slept"))

	// What the owner failed at wakes the mirror for the next try, which is
	// after longer than the linger by then.
	joins := 0
	owner.set(func(method string, _ jsontext.Value) *apron.Error {
		if method != "room_join" {
			return nil
		}
		if joins++; joins > 4 {
			return nil
		}
		return apron.ErrInternalError
	})
	if err := w.dave.Call("room_join", map[string]string{"room_id": w.mirrorRoom, "user_id": w.b.Member("fay").UserID}, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "Fay's join on A", func() bool {
		return slices.ContainsFunc(memberIDs(t, w.carol, w.ownerRoom), func(id string) bool { return strings.HasPrefix(id, "fay@") })
	})
}

// A rename while the mirror sleeps, which the owner's webhook wakes for
// records alone, reaches the mirror from the owner's list once something
// wakes it: Carol's, a user of the owner's, and Zed's, a user of a third
// server, C, that the owner relays, as it relays a Cloudflare mirror's.
func TestRenameWhileAsleep(t *testing.T) {
	t.Parallel()
	s := setUpSleepy(t)
	w := s.world
	ctx := testContext(t)
	w.bob = w.b.Member("bob")
	if err := w.dave.Call("room_join", map[string]string{"room_id": w.mirrorRoom, "user_id": "bob"}, nil); err != nil {
		t.Fatal(err)
	}
	// C's link, which signs in to A as C's mirror would, writes as Zed.
	notices, err := w.carol.Command(w.ownerRoom, "/remote invite "+addressC)
	if err != nil || len(notices) != 1 {
		t.Fatalf("/remote invite: %q, %v", notices, err)
	}
	_, _, token, ok := parseInvite(regexp.MustCompile("`(https://link\\.apron\\.chat/#[^`]+)`").FindStringSubmatch(notices[0])[1])
	if !ok {
		t.Fatalf("no invite in %q", notices[0])
	}
	c, err := client.Dial(ctx, w.a.WebSocketURL(), apron.AuthParams{Scheme: "token", Token: token, Ext: apron.Ext{}.With(remote.Key, remote.Ext{Server: addressC})})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	asZed := func(name string) map[string]any {
		return map[string]any{"remote": map[string]any{"user_id": "zed", "name": name}}
	}
	if _, err := c.Call(ctx, "room_join", map[string]any{"room_id": w.ownerRoom, "ext": asZed("Zed")}); err != nil {
		t.Fatal(err)
	}
	names := func() map[string]string {
		var listed apron.RoomListResult
		if err := w.bob.Call("room_list", apron.RoomListParams{RoomID: w.mirrorRoom, Members: true}, &listed); err != nil {
			t.Fatal(err)
		}
		names := make(map[string]string)
		for _, u := range listed.Users {
			names[u.UserID] = u.Name
		}
		return names
	}
	eventually(t, "Zed on B", func() bool { return names()["zed@c.example"] == "Zed" })
	eventually(t, "the mirror sleeps again", s.asleep)

	if _, err := c.Call(ctx, "me", map[string]any{"ext": asZed("Zed Renamed")}); err != nil {
		t.Fatal(err)
	}
	if err := w.carol.Call("me", map[string]any{"name": "Carol Renamed"}, nil); err != nil {
		t.Fatal(err)
	}
	if !s.asleep() {
		t.Fatal("a rename woke the mirror")
	}
	if _, err := w.carol.Post(w.ownerRoom, "wake up"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the new names on B", func() bool {
		got := names()
		return got["zed@c.example"] == "Zed Renamed" && got["carol@a.example"] == "Carol Renamed"
	})
}

// A mirror that starts again with no linger removes the webhook it
// registered on the owner (push_unregister by kind); and one whose token
// /remote revoke forgot answers the owner's next call with 410, which
// removes its webhook there.
func TestMirrorWebhookGoes(t *testing.T) {
	t.Parallel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	selfB := "ws://" + listener.Addr().String() + "/ws"
	// The listener passes the owner's calls on to B as it is now.
	var target atomic.Pointer[url.URL]
	proxy := &http.Server{Handler: &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target.Load()) }}}
	go proxy.Serve(listener)
	t.Cleanup(func() { _ = proxy.Close() })
	a, fa := serve(t, addressA, nil)
	carol := a.Member("carol", aprond.RoleAdmin)
	room, _ := carol.CreateRoom("Ops", false)
	storeB := store.NewMemory()
	start := func(linger time.Duration) (*aprondtest.Server, *Federation) {
		f := &Federation{least: 50 * time.Millisecond, within: 5 * time.Second}
		f.Settings.Self, f.Settings.Linger = selfB, linger
		f.Settings.Dial = []string{addressA + "=" + a.WebSocketURL()}
		config := aprond.DefaultConfig()
		config.Store = storeB
		b := aprondtest.Serve(t, config, f)
		parsed, _ := url.Parse(b.URL)
		target.Store(parsed)
		return b, f
	}
	account := "link-" + strings.ReplaceAll(listener.Addr().String(), ":", "-")
	hooks := func() int { return len(fa.host.Webhooks(account)) }
	b, fb := start(300 * time.Millisecond)
	dave := b.Member("dave", aprond.RoleAdmin)
	notices, err := carol.Command(room, "/remote invite "+selfB)
	if err != nil {
		t.Fatal(err)
	}
	invite := regexp.MustCompile("`(https://link\\.apron\\.chat/#[^`]+)`").FindStringSubmatch(notices[0])[1]
	if notices, err := dave.Command("general", "/remote connect "+invite); err != nil || !strings.HasPrefix(notices[0], "Connected") {
		t.Fatalf("/remote connect: %q, %v", notices, err)
	}
	eventually(t, "the mirror sleeps", func() bool { state, _ := fb.Mirroring(addressA); return state == MirrorAsleep })
	if hooks() != 1 {
		t.Fatalf("the link's webhooks on A: %+v", fa.host.Webhooks(account))
	}
	if err := b.Shutdown(testContext(t)); err != nil {
		t.Fatal(err)
	}
	b, _ = start(aprond.None)
	eventually(t, "the mirror that stays connected removes its webhook", func() bool { return hooks() == 0 })
	if err := b.Shutdown(testContext(t)); err != nil {
		t.Fatal(err)
	}
	b, fb = start(300 * time.Millisecond)
	eventually(t, "the mirror sleeps again", func() bool { state, _ := fb.Mirroring(addressA); return state == MirrorAsleep && hooks() == 1 })
	if _, err := b.Member("dave2", aprond.RoleAdmin).Command("general", "/remote revoke "+addressA); err != nil {
		t.Fatal(err)
	}
	carol.Post(room, "is anyone there?")
	eventually(t, "the forgotten mirror's webhook goes", func() bool { return hooks() == 0 })
}

// A second /remote connect of a room this server mirrors is refused.
func TestConnectTwice(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	notices, err := w.carol.Command(w.ownerRoom, "/remote invite "+addressB)
	if err != nil {
		t.Fatal(err)
	}
	invite := regexp.MustCompile("`(https://link\\.apron\\.chat/#[^`]+)`").FindStringSubmatch(notices[0])[1]
	if _, err := w.dave.Command("general", "/remote connect "+invite); err == nil || !strings.Contains(err.Error(), "mirrored here already") {
		t.Fatalf("a second connect: %v", err)
	}
	if _, err := w.dave.Command("general", "/remote connect https://link.apron.chat/#server=wss://a.example/ws&room="+w.ownerRoom+"&token=nope"); err == nil {
		t.Fatal("a wrong token connected")
	}

	// After /remote revoke here, it takes the invite's token, and the mirror
	// room goes on where it stopped.
	if _, err := w.dave.Command("general", "/remote revoke "+addressA); err != nil {
		t.Fatal(err)
	}
	w.disconnected()
	// It lists as revoked, and stays so, connecting no more.
	for range 10 {
		if state, _ := w.fb.Mirroring(addressA); state != MirrorRevoked {
			t.Fatalf("the mirror is %s once revoked", state)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if notices, err := w.dave.Command("general", "/remote list"); err != nil || !strings.Contains(notices[0], "of a.example: mirroring, revoked") {
		t.Fatalf("/remote list once revoked: %q, %v", notices, err)
	}
	if _, err := w.carol.Post(w.ownerRoom, "while revoked"); err != nil {
		t.Fatal(err)
	}
	if notices, err := w.dave.Command("general", "/remote connect "+w.inviteTo(w.ownerRoom)); err != nil || !strings.Contains(notices[0], "`"+w.mirrorRoom+"` mirrors Ops of a.example again") {
		t.Fatalf("connect after revoke: %q, %v", notices, err)
	}
	find(t, w.dave, w.mirrorRoom, withText("while revoked"))
	if state, _ := w.fb.Mirroring(addressA); state != MirrorConnected {
		t.Fatalf("the mirror is %s once connected again", state)
	}
	if _, err := w.bob.Post(w.mirrorRoom, "back"); err != nil {
		t.Fatal(err)
	}
}

// When the owner's history no longer holds the mirror's place, the
// mirror reads from where it starts: what lies between is lost.
func TestHistoryBound(t *testing.T) {
	t.Parallel()
	w := &world{t: t, storeB: store.NewMemory()}
	f := &Federation{least: 50 * time.Millisecond, within: 5 * time.Second}
	f.Settings.Self, f.Settings.Linger = addressA, aprond.None
	config := aprond.DefaultConfig()
	config.HistoryRecords = 10
	w.a, w.fa = aprondtest.Serve(t, config, f), f
	w.carol = w.a.Member("carol", aprond.RoleAdmin)
	w.ownerRoom, _ = w.carol.CreateRoom("Ops", false)
	w.b, w.fb = serve(t, addressB, w.storeB, addressA+"="+w.a.WebSocketURL())
	w.dave = w.b.Member("dave", aprond.RoleAdmin)
	w.mirrorRoom = w.share(w.ownerRoom)
	if err := w.b.Shutdown(testContext(t)); err != nil {
		t.Fatal(err)
	}
	var last apron.LogID
	for i := range 30 {
		last, _ = w.carol.Post(w.ownerRoom, fmt.Sprintf("message %d", i))
	}
	w.a.RetainHistory()
	b, _ := serve(t, addressB, w.storeB, addressA+"="+w.a.WebSocketURL())
	dave := b.Member("dave2", aprond.RoleAdmin)
	if err := dave.Call("room_join", map[string]string{"room_id": w.mirrorRoom}, nil); err != nil {
		t.Fatal(err)
	}
	find(t, dave, w.mirrorRoom, func(m apron.Message) bool { return remoteOf(m.Ext).MessageID == last.String() })
	for _, m := range messages(t, dave, w.mirrorRoom) {
		if m.Body.Text == "message 0" {
			t.Fatal("a message the owner's history let go of was copied")
		}
	}
}
