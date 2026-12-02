package main

import (
	"encoding/json/v2"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
)

// stopped waits for the notice in the mirror room that it stopped
// mirroring, as c, a member, sees it, with why in it.
func (w *world) stopped(c *aprondtest.Client, why string) {
	w.t.Helper()
	c.Message(func(m apron.Message) bool {
		return m.RoomID == w.mirrorRoom && strings.Contains(m.Body.Text, "no longer mirrors") && strings.Contains(m.Body.Text, why)
	})
	eventually(w.t, "the share is gone", func() bool {
		_, ok := w.mirrorOf().share(w.ownerRoom)
		return !ok
	})
}

// apart checks that the two rooms no longer share what is written in
// them: Bob's message stays on B, Carol's on A.
func (w *world) apart() {
	w.t.Helper()
	if _, err := w.bob.Post(w.mirrorRoom, "bob after"); err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.carol.Post(w.ownerRoom, "carol after"); err != nil {
		w.t.Fatal(err)
	}
	w.bob.Message(func(m apron.Message) bool { return m.Body.Text == "bob after" })
	w.carol.Message(func(m apron.Message) bool { return m.Body.Text == "carol after" })
	w.a.Settle()
	w.b.Settle()
	for _, line := range summary(messages(w.t, w.carol, w.ownerRoom)) {
		if strings.HasSuffix(line, "bob after") {
			w.t.Fatalf("A has B's later message: %q", line)
		}
	}
	for _, line := range summary(messages(w.t, w.bob, w.mirrorRoom)) {
		if strings.HasSuffix(line, "carol after") {
			w.t.Fatalf("B has A's later message: %q", line)
		}
	}
}

// TestUnshareOnOwner: the owner's admin stops sharing the room; the link
// leaves it, the mirror room stops, and keeps its copies.
func TestUnshareOnOwner(t *testing.T) {
	w := setUp(t)
	if _, err := w.carol.Post(w.ownerRoom, "shared"); err != nil {
		t.Fatal(err)
	}
	w.bob.Message(func(m apron.Message) bool { return m.Body.Text == "shared" })
	if _, err := w.carol.Command(w.ownerRoom, "/federation unshare"); err != nil {
		t.Fatal(err)
	}
	w.stopped(w.bob, "stopped sharing")
	w.apart()
	if got := summary(messages(t, w.bob, w.mirrorRoom)); !slices.Contains(got, "carol@a.example: shared") {
		t.Fatalf("the copies are gone: %q", got)
	}
	if _, err := w.carol.Command(w.ownerRoom, "/federation unshare"); err == nil {
		t.Fatal("unshared a room shared with no one")
	}
}

// TestLinkRemovedOnOwner: removing the link account from the room, the
// recipe's way for the owner's admin, stops sharing it, on both servers,
// across a restart of the owner's too.
func TestLinkRemovedOnOwner(t *testing.T) {
	w := setUp(t)
	if err := w.carol.Call("room_leave", map[string]string{"room_id": w.ownerRoom, "user_id": "link-b.example"}, nil); err != nil {
		t.Fatal(err)
	}
	w.stopped(w.bob, "stopped sharing")
	w.a.Settle()
	w.owner.mu.Lock()
	rooms := slices.Clone(w.owner.peers[mirrorAddress].ownerRooms)
	w.owner.mu.Unlock()
	if len(rooms) != 0 {
		t.Fatalf("A still shares %q", rooms)
	}
	w.apart()
}

// TestUnshareOnMirror: the mirror's admin stops mirroring; the link
// leaves the owner's room, which stops sharing it there too.
func TestUnshareOnMirror(t *testing.T) {
	w := setUp(t)
	if _, err := w.dave.Command(w.mirrorRoom, "/federation unshare"); err != nil {
		t.Fatal(err)
	}
	w.stopped(w.dave, "")
	eventually(t, "A stops sharing", func() bool {
		w.owner.mu.Lock()
		defer w.owner.mu.Unlock()
		return len(w.owner.peers[mirrorAddress].ownerRooms) == 0
	})
	w.apart()
}

// TestOwnerRoomBecomesPrivate: the owner's room becomes private; the
// public mirror room stops mirroring it, as the recipe says, so that its
// later messages are not shown to B's public room. aprond fixes a room's
// private at its creation, so the owner's room record comes from another
// owner here, handed to the mirror as the session would.
func TestOwnerRoomBecomesPrivate(t *testing.T) {
	w := setUp(t)
	m := w.mirrorOf()
	m.connMu.Lock()
	conn := m.conn
	m.connMu.Unlock()
	if err := m.apply(t.Context(), conn, record{logID: w.owner.host.LastLogID() + 1, room: &apron.Room{RoomID: w.ownerRoom, Private: true}}, true, m.position()); err != nil {
		t.Fatal(err)
	}
	w.stopped(w.bob, "became private")
	w.apart()
}

// TestMoves: a message moved out of the shared room is deleted on B, as
// the recipe says; one moved into it is copied.
func TestMoves(t *testing.T) {
	w := setUp(t)
	elsewhere, err := w.carol.CreateRoom("Elsewhere", false)
	if err != nil {
		t.Fatal(err)
	}
	out, err := w.carol.Post(w.ownerRoom, "moving out")
	if err != nil {
		t.Fatal(err)
	}
	w.bob.Message(func(m apron.Message) bool { return m.Body.Text == "moving out" })
	in, err := w.carol.Post(elsewhere, "moving in")
	if err != nil {
		t.Fatal(err)
	}
	move := func(id apron.LogID, to, text string) {
		t.Helper()
		if err := w.carol.Call("message", map[string]any{"message_id": id, "room_id": to, "body": map[string]string{"text": text}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	move(out, elsewhere, "moving out")
	move(in, w.ownerRoom, "moving in")
	w.bob.Message(func(m apron.Message) bool { return m.Body.Text == "moving in" && m.RoomID == w.mirrorRoom })
	w.bob.Message(func(m apron.Message) bool { return m.Deleted && m.RoomID == w.mirrorRoom })
	want := []string{"carol@a.example: (deleted)", "carol@a.example: moving in"}
	if got := summary(messages(t, w.bob, w.mirrorRoom)); !slices.Equal(got, want) {
		t.Fatalf("B's room: %q, want %q", got, want)
	}
}

// TestManyInvites: once the mirror has its link token, later invites
// carry none, so the owner's link account never runs out of tokens (a bot
// holds at most 10); each later room is mirrored.
func TestManyInvites(t *testing.T) {
	w := setUp(t)
	for i := range 12 {
		room, err := w.carol.CreateRoom("Room", false)
		if err != nil {
			t.Fatal(err)
		}
		notices, err := w.carol.Command(room, "/federation invite "+mirrorAddress)
		if err != nil {
			t.Fatalf("invite %d: %v", i, err)
		}
		invite := regexp.MustCompile("`(https://link\\.apron\\.chat/#[^`]+)`").FindStringSubmatch(notices[0])[1]
		if strings.Contains(invite, "token=") {
			t.Fatalf("a later invite carries a token: %s", invite)
		}
		mirrorRoom, err := w.dave.CreateRoom("Mirror", false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.dave.Command(mirrorRoom, "/federation connect "+invite); err != nil {
			t.Fatalf("connect %d: %v", i, err)
		}
		if _, err := w.carol.Post(room, "hello "+room); err != nil {
			t.Fatal(err)
		}
		w.dave.Message(func(m apron.Message) bool { return m.RoomID == mirrorRoom && m.Body.Text == "hello "+room })
	}
	if n := len(w.owner.peers[mirrorAddress].bot.ServiceTokens()); n > 3 {
		t.Fatalf("the link account holds %d tokens", n)
	}
}

// TestSecondShare: a room shared while the mirror is connected is
// mirrored from its connect on, whatever the mirror read meanwhile, and
// the first room goes on.
func TestSecondShare(t *testing.T) {
	w := setUp(t)
	second, err := w.carol.CreateRoom("Second", false)
	if err != nil {
		t.Fatal(err)
	}
	notices, err := w.carol.Command(second, "/federation invite "+mirrorAddress)
	if err != nil {
		t.Fatal(err)
	}
	invite := regexp.MustCompile("`(https://link\\.apron\\.chat/#[^`]+)`").FindStringSubmatch(notices[0])[1]
	// Before the connect: not copied, though the link reads it.
	if _, err := w.carol.Post(second, "before the connect"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.carol.Post(w.ownerRoom, "in the first"); err != nil {
		t.Fatal(err)
	}
	w.bob.Message(func(m apron.Message) bool { return m.Body.Text == "in the first" })
	mirrorRoom, err := w.dave.CreateRoom("Second on a.example", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.dave.Command(mirrorRoom, "/federation connect "+invite); err != nil {
		t.Fatal(err)
	}
	if _, err := w.carol.Post(second, "after the connect"); err != nil {
		t.Fatal(err)
	}
	w.dave.Message(func(m apron.Message) bool { return m.RoomID == mirrorRoom && m.Body.Text == "after the connect" })
	w.b.Settle()
	if got := summary(messages(t, w.dave, mirrorRoom)); !slices.Equal(got, []string{"carol@a.example: after the connect"}) {
		t.Fatalf("the second mirror room: %q", got)
	}
	if got := summary(messages(t, w.bob, w.mirrorRoom)); !slices.Equal(got, []string{"carol@a.example: in the first"}) {
		t.Fatalf("the first mirror room: %q", got)
	}
}

// TestRecordRefused: Bob's message moves out of the mirror room before
// the mirror sends it (the owner is unreachable meanwhile), so the link
// may not record it once the owner posted it: the event is skipped, and
// does not hold up Bob's later writes.
func TestRecordRefused(t *testing.T) {
	w := setUp(t)
	w.down()
	other, err := w.bob.CreateRoom("Bob's", false)
	if err != nil {
		t.Fatal(err)
	}
	id, err := w.bob.Post(w.mirrorRoom, "moved away")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.bob.Call("message", map[string]any{"message_id": id, "room_id": other, "body": map[string]string{"text": "moved away"}}, nil); err != nil {
		t.Fatal(err)
	}
	w.up()
	w.carol.Message(func(m apron.Message) bool { return m.Body.Text == "moved away" })
	if _, err := w.bob.Post(w.mirrorRoom, "later"); err != nil {
		t.Fatal(err)
	}
	w.carol.Message(func(m apron.Message) bool { return m.Body.Text == "later" })
}

// down ends the mirror's connection to the owner, and keeps it from
// connecting again until up.
func (w *world) down() {
	w.t.Helper()
	w.mirror.mu.Lock()
	w.mirror.dial[ownerAddress] = "ws://127.0.0.1:1/ws"
	w.mirror.mu.Unlock()
	m := w.mirrorOf()
	m.connMu.Lock()
	conn := m.conn
	m.connMu.Unlock()
	if err := conn.Close(); err != nil {
		w.t.Fatal(err)
	}
	eventually(w.t, "the connection ends", func() bool {
		m.connMu.Lock()
		defer m.connMu.Unlock()
		return m.conn == nil
	})
}

// up lets the mirror connect to the owner again.
func (w *world) up() {
	w.mirror.mu.Lock()
	w.mirror.dial[ownerAddress] = w.a.WebSocketURL()
	w.mirror.mu.Unlock()
}

// TestReactionsRefusedKey: a reactions record of the owner's with a key B
// refuses (a custom emoji B does not have) leaves out only that key, and
// the other users' sets are applied all the same. A, also aprond, refuses
// such keys too, so the record is handed to the mirror as the session
// would.
func TestReactionsRefusedKey(t *testing.T) {
	w := setUp(t)
	id, err := w.carol.Post(w.ownerRoom, "react to this")
	if err != nil {
		t.Fatal(err)
	}
	w.bob.Message(func(m apron.Message) bool { return m.Body.Text == "react to this" })
	m := w.mirrorOf()
	m.connMu.Lock()
	conn := m.conn
	m.connMu.Unlock()
	r := apron.Reactions{LogID: w.owner.host.LastLogID() + 1, RoomID: w.ownerRoom, MessageID: id, Reactions: []apron.Reaction{
		{From: apron.User{UserID: "carol", Name: "Carol"}, Emojis: []string{":nosuch:", "👍"}},
		{From: apron.User{UserID: "erin", Name: "Erin"}, Emojis: []string{"🎉"}},
	}}
	if err := m.apply(t.Context(), conn, record{logID: r.LogID, reactions: &r}, true, m.position()); err != nil {
		t.Fatal(err)
	}
	w.b.Settle()
	var page apron.HistoryResult
	if err := w.bob.Call("history", apron.HistoryParams{RoomID: w.mirrorRoom, After: apron.At(0)}, &page); err != nil {
		t.Fatal(err)
	}
	got := make(map[string][]string)
	for _, record := range page.Reactions {
		for _, reaction := range record.Reactions {
			got[reaction.From.UserID] = reaction.Emojis
		}
	}
	if !slices.Equal(got["carol@a.example"], []string{"👍"}) || !slices.Equal(got["erin@a.example"], []string{"🎉"}) {
		t.Fatalf("the sets on B: %q", got)
	}
}

// TestRewindKeepsShareStarts: a room shared while the mirror runs rewinds
// the read to that room's start, which reads the first room's records
// again from before ITS share too: those are not copied.
func TestRewindKeepsShareStarts(t *testing.T) {
	w := setUp(t)
	// R2 is shared before more happens in the first room, so its start is
	// before the cursor once the mirror connects it.
	second, err := w.carol.CreateRoom("Second", false)
	if err != nil {
		t.Fatal(err)
	}
	notices, err := w.carol.Command(second, "/federation invite "+mirrorAddress)
	if err != nil {
		t.Fatal(err)
	}
	invite := regexp.MustCompile("`(https://link\\.apron\\.chat/#[^`]+)`").FindStringSubmatch(notices[0])[1]
	if _, err := w.carol.Post(w.ownerRoom, "after the share"); err != nil {
		t.Fatal(err)
	}
	w.bob.Message(func(m apron.Message) bool { return m.Body.Text == "after the share" })
	mirrorRoom, err := w.dave.CreateRoom("Second on a.example", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.dave.Command(mirrorRoom, "/federation connect "+invite); err != nil {
		t.Fatal(err)
	}
	if _, err := w.carol.Post(second, "in the second"); err != nil {
		t.Fatal(err)
	}
	w.dave.Message(func(m apron.Message) bool { return m.RoomID == mirrorRoom && m.Body.Text == "in the second" })
	w.b.Settle()
	// "before the share", which setUp posted, stays A's alone.
	if got := summary(messages(t, w.bob, w.mirrorRoom)); !slices.Equal(got, []string{"carol@a.example: after the share"}) {
		t.Fatalf("the first mirror room after the rewind: %q", got)
	}
}

// TestReactionRefusedAlone: a set of one key B refuses clears the remote
// user's set, rather than leaving the one before.
func TestReactionRefusedAlone(t *testing.T) {
	w := setUp(t)
	id, err := w.carol.Post(w.ownerRoom, "react")
	if err != nil {
		t.Fatal(err)
	}
	w.bob.Message(func(m apron.Message) bool { return m.Body.Text == "react" })
	if err := w.carol.Call("reactions", map[string]any{"message_id": id, "emojis": []string{"👍"}}, nil); err != nil {
		t.Fatal(err)
	}
	reactionsOf(t, w.bob, func(r apron.Reactions) bool { return len(r.Reactions) == 1 && len(r.Reactions[0].Emojis) == 1 })
	m := w.mirrorOf()
	m.connMu.Lock()
	conn := m.conn
	m.connMu.Unlock()
	r := apron.Reactions{LogID: w.owner.host.LastLogID() + 1, RoomID: w.ownerRoom, MessageID: id, Reactions: []apron.Reaction{
		{From: apron.User{UserID: "carol", Name: "Carol"}, Emojis: []string{":nosuch:"}},
	}}
	if err := m.apply(t.Context(), conn, record{logID: r.LogID, reactions: &r}, true, m.position()); err != nil {
		t.Fatal(err)
	}
	reactionsOf(t, w.bob, func(r apron.Reactions) bool { return len(r.Reactions) == 1 && len(r.Reactions[0].Emojis) == 0 })
}

// TestLinkTokenRevoked: the owner revokes the link token; the mirror
// stops connecting, the next invite carries a token again, and connecting
// it starts the mirror again, for every room it mirrors.
func TestLinkTokenRevoked(t *testing.T) {
	w := setUp(t)
	w.owner.mu.Lock()
	p := w.owner.peers[mirrorAddress]
	id := p.linkToken
	w.owner.mu.Unlock()
	if ok, err := p.bot.RevokeToken(t.Context(), id); err != nil || !ok {
		t.Fatalf("revoke: %v, %v", ok, err)
	}
	m := w.mirrorOf()
	eventually(t, "the mirror stops", func() bool {
		m.connMu.Lock()
		defer m.connMu.Unlock()
		return !m.running
	})
	second, err := w.carol.CreateRoom("Second", false)
	if err != nil {
		t.Fatal(err)
	}
	notices, err := w.carol.Command(second, "/federation invite "+mirrorAddress)
	if err != nil {
		t.Fatal(err)
	}
	invite := regexp.MustCompile("`(https://link\\.apron\\.chat/#[^`]+)`").FindStringSubmatch(notices[0])[1]
	if !strings.Contains(invite, "token=") {
		t.Fatalf("the invite after the revoke has no token: %s", invite)
	}
	mirrorRoom, err := w.dave.CreateRoom("Second on a.example", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.dave.Command(mirrorRoom, "/federation connect "+invite); err != nil {
		t.Fatal(err)
	}
	if _, err := w.carol.Post(w.ownerRoom, "back"); err != nil {
		t.Fatal(err)
	}
	w.bob.Message(func(m apron.Message) bool { return m.Body.Text == "back" })
}

// TestRedactedPostAgain: FollowBy hands an event again after a restart (at
// least once), and the post of a message deleted meanwhile comes redacted,
// as its tombstone (Event.Redacted): Link.Outbound sends it to no
// partition, so the mirror asks for nothing, as the deletion's own event
// follows. A tombstone that is no redacted post, the deletion's, handed
// again is the same request as before, which the owner takes as a
// duplicate rather than refusing.
func TestRedactedPostAgain(t *testing.T) {
	w := setUp(t)
	id, err := w.bob.Post(w.mirrorRoom, "soon gone")
	if err != nil {
		t.Fatal(err)
	}
	w.carol.Message(func(m apron.Message) bool { return m.Body.Text == "soon gone" })
	if err := w.bob.Delete(w.mirrorRoom, id); err != nil {
		t.Fatal(err)
	}
	w.carol.Message(func(m apron.Message) bool { return m.Deleted })
	w.b.Settle()
	tombstone, err := json.Marshal(apron.Message{MessageID: id, LogID: id, RoomID: w.mirrorRoom, From: apron.User{UserID: "bob", Name: "Bob"}, Deleted: true})
	if err != nil {
		t.Fatal(err)
	}
	e := aprond.Event{Kind: aprond.EventMessage, LogID: id, Rooms: []string{w.mirrorRoom}, Record: tombstone, Redacted: true}
	if partitions := w.mirror.partition(e); len(partitions) != 0 {
		t.Fatalf("the redacted post goes out to %q", partitions)
	}
	e.Redacted = false
	partitions := w.mirror.partition(e)
	if len(partitions) != 1 {
		t.Fatalf("partitions: %q", partitions)
	}
	if err := w.mirror.follow(t.Context(), partitions[0], e); err != nil {
		t.Fatal(err)
	}
	// A refusal's notice would reach Bob at once.
	time.Sleep(200 * time.Millisecond)
	if n := notices(w.bob); len(n) != 0 {
		t.Fatalf("Bob got notices: %q", n)
	}
}
