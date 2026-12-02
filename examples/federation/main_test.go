package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/aprontest"
	"github.com/apron-chat/apron-server-go/apron/client"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
	"github.com/apron-chat/apron-server-go/store"
)

// The two servers' addresses, which name them: their remote users are
// carol@a.example and bob@b.example. The mirror connects to the owner at
// its test server's URL (--federation.dial).
const (
	ownerAddress  = "wss://a.example/ws"
	mirrorAddress = "wss://b.example/ws"
)

// world is an owner, A, whose room ownerRoom a mirror, B, mirrors in
// mirrorRoom: Carol is an admin of A's, Dave an admin of B's, and Bob a
// user of B's in the mirror room.
type world struct {
	t                     *testing.T
	a, b                  *aprondtest.Server
	owner, mirror         *Federation
	memory                *store.Memory
	carol, dave, bob      *aprondtest.Client
	ownerRoom, mirrorRoom string
	// invite is the one Carol's /federation invite gave.
	invite string
}

func serveOwner(t *testing.T, others ...aprond.Extension) (*aprondtest.Server, *Federation) {
	f := &Federation{}
	f.Settings.Self = ownerAddress
	f.Settings.Mirrors = []string{mirrorAddress}
	return aprondtest.Serve(t, aprond.DefaultConfig(), append([]aprond.Extension{f}, others...)...), f
}

func serveMirror(t *testing.T, memory *store.Memory, ownerURL string, others ...aprond.Extension) (*aprondtest.Server, *Federation) {
	f := &Federation{least: 50 * time.Millisecond}
	f.Settings.Self = mirrorAddress
	f.Settings.Dial = []string{ownerAddress + "=" + ownerURL}
	config := aprond.DefaultConfig()
	config.Store = memory
	config.Delegation = []string{"federation"}
	return aprondtest.Serve(t, config, append([]aprond.Extension{f}, others...)...), f
}

// setUp sets up the world: Carol shares a room of A's with B, and Dave
// connects a room of B's to it, which Bob joins. A runs the others too.
func setUp(t *testing.T, others ...aprond.Extension) *world {
	return setUpWith(t, others, nil)
}

// setUpWith is setUp, with A running ownerOthers too, and B
// mirrorOthers.
func setUpWith(t *testing.T, ownerOthers, mirrorOthers []aprond.Extension) *world {
	w := &world{t: t, memory: store.NewMemory()}
	w.a, w.owner = serveOwner(t, ownerOthers...)
	w.carol = w.a.Member("carol", aprond.RoleAdmin)
	var err error
	if w.ownerRoom, err = w.carol.CreateRoom("Ops", false); err != nil {
		t.Fatal(err)
	}
	if _, err := w.carol.Post(w.ownerRoom, "before the share"); err != nil {
		t.Fatal(err)
	}
	notices, err := w.carol.Command(w.ownerRoom, "/federation invite "+mirrorAddress)
	if err != nil || len(notices) != 1 {
		t.Fatalf("/federation invite: %q, %v", notices, err)
	}
	invite := regexp.MustCompile("`(https://link\\.apron\\.chat/#[^`]+)`").FindStringSubmatch(notices[0])
	if invite == nil || !strings.Contains(invite[1], "server=wss://a.example/ws&room="+w.ownerRoom+"&token=") {
		t.Fatalf("no invite in %q", notices[0])
	}

	w.invite = invite[1]
	w.b, w.mirror = serveMirror(t, w.memory, w.a.WebSocketURL(), mirrorOthers...)
	w.dave = w.b.Member("dave", aprond.RoleAdmin)
	if w.mirrorRoom, err = w.dave.CreateRoom("Ops on a.example", false); err != nil {
		t.Fatal(err)
	}
	if _, err := w.dave.Command(w.mirrorRoom, "/federation connect `"+invite[1]+"`"); err != nil {
		t.Fatalf("/federation connect: %v", err)
	}
	w.bob = w.b.Member("bob")
	if err := w.bob.Call("room_join", map[string]string{"room_id": w.mirrorRoom}, nil); err != nil {
		t.Fatal(err)
	}
	w.connected()
	return w
}

// connected waits until the mirror is connected to the owner.
func (w *world) connected() {
	w.t.Helper()
	m := w.mirrorOf()
	eventually(w.t, "the mirror connects", func() bool {
		m.connMu.Lock()
		defer m.connMu.Unlock()
		return m.conn != nil
	})
}

func (w *world) mirrorOf() *mirror {
	w.mirror.mu.Lock()
	defer w.mirror.mu.Unlock()
	return w.mirror.peers[ownerAddress].mirror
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
	latest := make(map[apron.LogID]apron.Message)
	var order []apron.LogID
	after := apron.LogID(0)
	for {
		var page apron.HistoryResult
		if err := c.Call("history", apron.HistoryParams{RoomID: roomID, After: apron.At(after)}, &page); err != nil {
			t.Fatal(err)
		}
		for _, m := range page.Messages {
			if _, ok := latest[m.MessageID]; !ok {
				order = append(order, m.MessageID)
			}
			if m.LogID >= latest[m.MessageID].LogID {
				latest[m.MessageID] = m
			}
		}
		if !page.More {
			break
		}
		after = page.LastLogID + 1
	}
	var all []apron.Message
	for _, id := range order {
		all = append(all, latest[id])
	}
	return all
}

// summary is the room's messages as "author: text", a tombstone's text
// "(deleted)", for comparing rooms in one line.
func summary(ms []apron.Message) []string {
	var lines []string
	for _, m := range ms {
		text := m.Body.Text
		if m.Deleted {
			text = "(deleted)"
		}
		lines = append(lines, m.From.UserID+": "+text)
	}
	return lines
}

func reactionsOf(t *testing.T, c *aprondtest.Client, match func(apron.Reactions) bool) apron.Reactions {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var found apron.Reactions
	if _, err := c.Conn.Expect(ctx, func(f aprontest.Frame) bool {
		var r apron.Reactions
		if f.Method != "reactions" || json.Unmarshal(f.Params, &r) != nil || !match(r) {
			return false
		}
		found = r
		return true
	}); err != nil {
		t.Fatalf("no reactions matched: %v", err)
	}
	return found
}

// TestOwnerToMirror: what Carol does on A reaches B's mirror room, from
// her remote user carol@a.example, each message a copy that names its
// original: posts, edits, reactions, deletions, and her name.
func TestOwnerToMirror(t *testing.T) {
	w := setUp(t)
	hello, err := w.carol.Post(w.ownerRoom, "hello from **a**", aprond.Markdown())
	if err != nil {
		t.Fatal(err)
	}
	copied := w.bob.Message(func(m apron.Message) bool { return m.RoomID == w.mirrorRoom && m.PrevLogID == 0 })
	remote, ok := copied.Ext.Remote()
	want := apron.Remote{Server: ownerAddress, UserID: "carol", RoomID: w.ownerRoom, MessageID: hello.String(), At: hello}
	if copied.From.UserID != "carol@a.example" || copied.Body.Text != "hello from **a**" || copied.Body.Format != apron.Markdown || !ok || !remote.Equal(want) {
		t.Fatalf("the copy: %+v, remote %+v", copied, remote)
	}
	if from, ok := copied.From.Ext.Remote(); !ok || !from.Equal(apron.Remote{Server: ownerAddress, UserID: "carol"}) {
		t.Fatalf("the copy's from: %+v", copied.From)
	}
	// The message from before the share is not copied.
	if got := summary(messages(t, w.bob, w.mirrorRoom)); !slices.Equal(got, []string{"carol@a.example: hello from **a**"}) {
		t.Fatalf("the mirror room: %q", got)
	}

	// A reply to it replies to its copy.
	reply, err := w.carol.Post(w.ownerRoom, "a reply", aprond.ReplyTo(hello))
	if err != nil {
		t.Fatal(err)
	}
	if m := w.bob.Message(func(m apron.Message) bool { return m.Body.Text == "a reply" }); m.ReplyTo.MessageID != copied.MessageID {
		t.Fatalf("the reply's copy replies to %s, not %s", m.ReplyTo.MessageID, copied.MessageID)
	}

	if err := w.carol.Edit(w.ownerRoom, hello, "hello from a, edited"); err != nil {
		t.Fatal(err)
	}
	edited := w.bob.Message(func(m apron.Message) bool { return m.MessageID == copied.MessageID && m.PrevLogID != 0 })
	if remote, _ := edited.Ext.Remote(); edited.Body.Text != "hello from a, edited" || remote.MessageID != hello.String() {
		t.Fatalf("the edit's copy: %+v", edited)
	}

	if err := w.carol.Call("reactions", map[string]any{"message_id": hello, "emojis": []string{"👍", "🎉"}}, nil); err != nil {
		t.Fatal(err)
	}
	r := reactionsOf(t, w.bob, func(r apron.Reactions) bool {
		return r.MessageID == copied.MessageID && len(r.Reactions[0].Emojis) == 2
	})
	if r.Reactions[0].From.UserID != "carol@a.example" {
		t.Fatalf("the reactions' copy: %+v", r)
	}
	// Taking one away takes it away here.
	if err := w.carol.Call("reactions", map[string]any{"message_id": hello, "emojis": []string{"🎉"}}, nil); err != nil {
		t.Fatal(err)
	}
	reactionsOf(t, w.bob, func(r apron.Reactions) bool {
		return r.MessageID == copied.MessageID && slices.Equal(r.Reactions[0].Emojis, []string{"🎉"})
	})

	if err := w.carol.Call("me", map[string]string{"name": "Carol A."}, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "Carol's new name reaches B", func() bool {
		u, ok := w.mirror.host.User("carol@a.example")
		return ok && u.Name == "Carol A."
	})

	if err := w.carol.Delete(w.ownerRoom, hello); err != nil {
		t.Fatal(err)
	}
	w.bob.Message(func(m apron.Message) bool { return m.MessageID == copied.MessageID && m.Deleted })
	if _, err := w.carol.Post(w.ownerRoom, "last"); err != nil {
		t.Fatal(err)
	}
	w.bob.Message(func(m apron.Message) bool { return m.Body.Text == "last" })
	want2 := []string{"carol@a.example: (deleted)", "carol@a.example: a reply", "carol@a.example: last"}
	if got := summary(messages(t, w.bob, w.mirrorRoom)); !slices.Equal(got, want2) {
		t.Fatalf("the mirror room: %q", got)
	}
	_ = reply
}

// TestMirrorToOwner: what Bob writes in B's mirror room reaches A's room
// from his remote user there, bob@b.example, and B's room shows it once,
// as his: B's message is the one A's record maps to, by the link's index.
// His edits, deletions, and reactions go the same way, and nothing comes
// back as a copy.
func TestMirrorToOwner(t *testing.T) {
	w := setUp(t)
	hi, err := w.bob.Post(w.mirrorRoom, "hi from b")
	if err != nil {
		t.Fatal(err)
	}
	onA := w.carol.Message(func(m apron.Message) bool { return m.RoomID == w.ownerRoom && m.Body.Text == "hi from b" })
	if from, _ := onA.From.Ext.Remote(); onA.From.UserID != "bob@b.example" || !from.Equal(apron.Remote{Server: mirrorAddress, UserID: "bob"}) {
		t.Fatalf("Bob's message on A: %+v", onA)
	}
	if remote, _ := onA.Ext.Remote(); remote.RoomID != w.mirrorRoom || remote.MessageID != hi.String() {
		t.Fatalf("Bob's message on A names %+v", remote)
	}
	link := w.mirrorOf().p.link
	eventually(t, "B's index links Bob's message to A's", func() bool {
		remotes := link.Remotes(hi)
		return len(remotes) == 1 && remotes[0].Message == onA.MessageID.String() && remotes[0].Room == w.ownerRoom
	})
	if linked, ok := link.Find(w.ownerRoom, onA.MessageID.String()); !ok || linked.MessageID != hi || linked.Author != "bob" {
		t.Fatalf("B's index: %+v, %v", linked, ok)
	}

	// Bob reacts to a copy of Carol's, and edits his message.
	hello, err := w.carol.Post(w.ownerRoom, "hello from a")
	if err != nil {
		t.Fatal(err)
	}
	copied := w.bob.Message(func(m apron.Message) bool { return m.Body.Text == "hello from a" })
	if err := w.bob.Call("reactions", map[string]any{"message_id": copied.MessageID, "emojis": []string{"❤️"}}, nil); err != nil {
		t.Fatal(err)
	}
	r := reactionsOf(t, w.carol, func(r apron.Reactions) bool { return r.MessageID == hello })
	if r.Reactions[0].From.UserID != "bob@b.example" || !slices.Equal(r.Reactions[0].Emojis, []string{"❤️"}) {
		t.Fatalf("Bob's reaction on A: %+v", r)
	}
	if err := w.bob.Edit(w.mirrorRoom, hi, "hi from b, edited"); err != nil {
		t.Fatal(err)
	}
	w.carol.Message(func(m apron.Message) bool { return m.MessageID == onA.MessageID && m.Body.Text == "hi from b, edited" })

	// A second message, then a deletion.
	second, err := w.bob.Post(w.mirrorRoom, "second")
	if err != nil {
		t.Fatal(err)
	}
	secondOnA := w.carol.Message(func(m apron.Message) bool { return m.Body.Text == "second" })
	eventually(t, "B records the second", func() bool { return len(link.Remotes(second)) == 1 })
	if err := w.bob.Delete(w.mirrorRoom, second); err != nil {
		t.Fatal(err)
	}
	w.carol.Message(func(m apron.Message) bool { return m.MessageID == secondOnA.MessageID && m.Deleted })
	if _, err := w.carol.Post(w.ownerRoom, "last"); err != nil {
		t.Fatal(err)
	}
	w.bob.Message(func(m apron.Message) bool { return m.Body.Text == "last" })
	w.a.Settle()
	w.b.Settle()

	// No echo: each room has each message once, each side's own as
	// written by its own user.
	wantA := []string{"carol: before the share", "bob@b.example: hi from b, edited", "carol: hello from a", "bob@b.example: (deleted)", "carol: last"}
	if got := summary(messages(t, w.carol, w.ownerRoom)); !slices.Equal(got, wantA) {
		t.Fatalf("A's room: %q", got)
	}
	wantB := []string{"bob: hi from b, edited", "carol@a.example: hello from a", "bob: (deleted)", "carol@a.example: last"}
	if got := summary(messages(t, w.bob, w.mirrorRoom)); !slices.Equal(got, wantB) {
		t.Fatalf("B's room: %q", got)
	}
	// Bob's reaction is his own on B, once, and no copy of it.
	var reactions []apron.Reactions
	var page apron.HistoryResult
	if err := w.bob.Call("history", apron.HistoryParams{RoomID: w.mirrorRoom, After: apron.At(0)}, &page); err != nil {
		t.Fatal(err)
	}
	for _, r := range page.Reactions {
		if r.MessageID == copied.MessageID {
			reactions = append(reactions, r)
		}
	}
	if len(reactions) != 1 || reactions[0].Reactions[0].From.UserID != "bob" {
		t.Fatalf("the reactions on B: %+v", reactions)
	}
}

// TestMirrorRestart: the mirror catches up from its cursor after a
// restart, with what the owner's room had meanwhile, and posts nothing
// twice, also when it reads the log again from the share's start, as
// after a crash that lost its cursor but not what it wrote (the index).
func TestMirrorRestart(t *testing.T) {
	w := setUp(t)
	first, err := w.carol.Post(w.ownerRoom, "first")
	if err != nil {
		t.Fatal(err)
	}
	w.bob.Message(func(m apron.Message) bool { return m.Body.Text == "first" })
	if err := w.carol.Edit(w.ownerRoom, first, "first, edited"); err != nil {
		t.Fatal(err)
	}
	if err := w.carol.Call("reactions", map[string]any{"message_id": first, "emojis": []string{"👍"}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := w.bob.Post(w.mirrorRoom, "from bob"); err != nil {
		t.Fatal(err)
	}
	w.carol.Message(func(m apron.Message) bool { return m.Body.Text == "from bob" })
	w.bob.Message(func(m apron.Message) bool { return m.Body.Text == "first, edited" })
	reactionsOf(t, w.bob, func(r apron.Reactions) bool {
		return len(r.Reactions) > 0 && r.Reactions[0].From.UserID == "carol@a.example"
	})
	w.b.Settle()
	before := summary(messages(t, w.bob, w.mirrorRoom))

	// The cursor goes back to the share's start, as if the mirror had
	// crashed before keeping it, and B stops.
	m := w.mirrorOf()
	s, _ := m.share(w.ownerRoom)
	if err := w.mirror.host.Store().Put(m.key("cursor"), s.Start); err != nil {
		t.Fatal(err)
	}
	bobToken := w.bob.Token
	if err := w.b.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}

	// Meanwhile, on A.
	if _, err := w.carol.Post(w.ownerRoom, "while b was down"); err != nil {
		t.Fatal(err)
	}

	w.b, w.mirror = serveMirror(t, w.memory, w.a.WebSocketURL())
	w.bob = w.b.Dial()
	if err := w.bob.SignInWithToken(bobToken); err != nil {
		t.Fatal(err)
	}
	w.connected()
	var top apron.HistoryResult
	if err := w.carol.Call("history", apron.HistoryParams{RoomID: w.ownerRoom, Limit: 1}, &top); err != nil {
		t.Fatal(err)
	}
	latest := top.LatestLogID
	m = w.mirrorOf()
	eventually(t, "the mirror catches up", func() bool { return m.position() >= latest })
	want := append(slices.Clone(before), "carol@a.example: while b was down")
	if got := summary(messages(t, w.bob, w.mirrorRoom)); !slices.Equal(got, want) {
		t.Fatalf("after the restart, B's room:\n%q\nwant\n%q", got, want)
	}
	// Carol's reaction was not made again: one record of it.
	var page apron.HistoryResult
	if err := w.bob.Call("history", apron.HistoryParams{RoomID: w.mirrorRoom, After: apron.At(0)}, &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Reactions) != 1 {
		t.Fatalf("reactions on B after the restart: %+v", page.Reactions)
	}

	// Bob writes after the restart, once on A too.
	if _, err := w.bob.Post(w.mirrorRoom, "after the restart"); err != nil {
		t.Fatal(err)
	}
	w.carol.Message(func(m apron.Message) bool { return m.Body.Text == "after the restart" })
	w.a.Settle()
	w.b.Settle()
	count := 0
	for _, line := range summary(messages(t, w.carol, w.ownerRoom)) {
		if strings.HasSuffix(line, ": from bob") || strings.HasSuffix(line, ": after the restart") {
			count++
		}
	}
	if count != 2 {
		t.Fatalf("Bob's messages on A: %d, want 2: %q", count, summary(messages(t, w.carol, w.ownerRoom)))
	}
}

// TestRefusals: federation.act is the link account's alone; a mirror's
// own users cannot be posted as on the owner by anyone else; and a share
// needs an admin and a trusted mirror.
func TestRefusals(t *testing.T) {
	w := setUp(t)
	mallory := w.a.Member("mallory")
	if err := mallory.Call("room_join", map[string]string{"room_id": w.ownerRoom}, nil); err != nil {
		t.Fatal(err)
	}
	err := mallory.Call("federation.act", map[string]any{
		"user_id": "bob", "method": "message", "params": map[string]any{"room_id": w.ownerRoom, "body": map[string]string{"text": "forged"}},
	}, nil)
	if e, ok := err.(*aprond.Error); !ok || e.Code != apron.CodeDenied {
		t.Fatalf("federation.act by someone else: %v", err)
	}
	if _, err := mallory.Command(w.ownerRoom, "/federation invite "+mirrorAddress); err == nil {
		t.Fatal("someone who is not an admin shared a room")
	}
	if _, err := w.carol.Command(w.ownerRoom, "/federation invite wss://c.example/ws"); err == nil {
		t.Fatal("shared a room with a server not trusted")
	}
	if _, err := w.dave.Command(w.mirrorRoom, "/federation connect `https://link.apron.chat/#server=wss://a.example/ws&room=general&token=wrong`"); err == nil {
		t.Fatal("connected with a wrong token")
	}
	// A private room of the owner's is mirrored only in a private room.
	secret, err := w.carol.CreateRoom("Secret", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.carol.Command(secret, "/federation invite "+mirrorAddress); err == nil || !strings.Contains(err.Error(), "add @link-b.example") {
		t.Fatalf("a private room shared before its link is added: %v", err)
	}
	if err := w.carol.Call("room_join", map[string]string{"room_id": secret, "user_id": "link-b.example"}, nil); err != nil {
		t.Fatal(err)
	}
	notices, err := w.carol.Command(secret, "/federation invite "+mirrorAddress)
	if err != nil {
		t.Fatal(err)
	}
	invite := regexp.MustCompile("`(https://link\\.apron\\.chat/#[^`]+)`").FindStringSubmatch(notices[0])[1]
	public, err := w.dave.CreateRoom("Public", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.dave.Command(public, "/federation connect "+invite); err == nil || !strings.Contains(err.Error(), "private") {
		t.Fatalf("a private room mirrored in a public one: %v", err)
	}
	private, err := w.dave.CreateRoom("Private", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.dave.Command(private, "/federation connect "+invite); err != nil {
		t.Fatal(err)
	}
	if _, err := w.carol.Post(secret, "psst"); err != nil {
		t.Fatal(err)
	}
	w.dave.Message(func(m apron.Message) bool { return m.RoomID == private && m.Body.Text == "psst" })
}

// TestLinkWire: what the mirror sends the owner, as the link account,
// sent again: a request id of <user_id>:<id> sent again is a duplicate
// (§1.2), and so, by the link's index, is the same message of the
// mirror's in another request; a write outside the shared rooms is
// refused with ext:remote's not_joined.
func TestLinkWire(t *testing.T) {
	w := setUp(t)
	_, _, token, _ := parseInvite(w.invite)
	link, err := client.Dial(t.Context(), w.a.WebSocketURL(), apron.AuthParams{Scheme: "token", Token: token})
	if err != nil {
		t.Fatal(err)
	}
	defer link.Close()
	act := func(id string, params map[string]any) (apron.LogID, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		raw, err := link.CallID(ctx, id, "federation.act", map[string]any{"user_id": "eve", "name": "Eve", "method": "message", "params": params})
		if err != nil {
			return 0, err
		}
		var result apron.MessageResult
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		return result.MessageID, nil
	}
	post := map[string]any{
		"room_id": w.ownerRoom, "body": map[string]string{"text": "sent twice"},
		"ext": map[string]any{"remote": map[string]string{"room_id": w.mirrorRoom, "message_id": "123"}},
	}
	first, err := act("eve:123", post)
	if err != nil {
		t.Fatal(err)
	}
	again, err := act("eve:123", post)
	if err != nil || again != first {
		t.Fatalf("the same request again: %s, %v; want %s", again, err, first)
	}
	other, err := act("eve:other", post)
	if err != nil || other != first {
		t.Fatalf("the same message in another request: %s, %v; want %s", other, err, first)
	}
	count := 0
	for _, line := range summary(messages(t, w.carol, w.ownerRoom)) {
		if line == "eve@b.example: sent twice" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("Eve's message on A %d times", count)
	}

	_, err = act("eve:general", map[string]any{"room_id": "general", "body": map[string]string{"text": "elsewhere"}})
	var e *apron.Error
	if !errors.As(err, &e) || e.Code != apron.CodeDenied || !strings.Contains(string(e.Data.(jsontext.Value)), `"not_joined"`) {
		t.Fatalf("a write outside the shared room: %v, %+v", err, e)
	}
}

// TestRemovedOnOwner: the owner's admin removes Bob's remote user from
// the room; his next write on B is refused by the owner, which B tells
// him in a notice, but the message stays on B, which committed it before
// the owner answered (the recipe writes it only once the owner's record
// arrives).
func TestRemovedOnOwner(t *testing.T) {
	w := setUp(t)
	if _, err := w.bob.Post(w.mirrorRoom, "joined"); err != nil {
		t.Fatal(err)
	}
	w.carol.Message(func(m apron.Message) bool { return m.Body.Text == "joined" })
	if err := w.carol.Call("room_leave", map[string]string{"room_id": w.ownerRoom, "user_id": "bob@b.example"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := w.bob.Post(w.mirrorRoom, "after the removal"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := w.bob.Conn.Expect(ctx, func(f aprontest.Frame) bool {
		var m apron.Message
		// The notice says so for the owner's error data
		// {"ext": {"remote": "removed"}}, not only its message.
		return f.Method == "message" && json.Unmarshal(f.Params, &m) == nil && m.From.UserID == "~private" &&
			m.Body.Text == "Not sent to a.example: you were removed from this room there."
	}); err != nil {
		t.Fatalf("no notice: %v", err)
	}
	if got := summary(messages(t, w.bob, w.mirrorRoom)); !slices.Contains(got, "bob: after the removal") {
		t.Fatalf("B's room: %q", got)
	}
	for _, line := range summary(messages(t, w.carol, w.ownerRoom)) {
		if strings.HasSuffix(line, "after the removal") {
			t.Fatalf("A has it: %q", line)
		}
	}
}

// TestRename: Bob's name reaches A with his next write, as aprond tells
// an extension of no profile change (the recipe's mirror sends a me).
func TestRename(t *testing.T) {
	w := setUp(t)
	if err := w.bob.Call("me", map[string]string{"name": "Bob B."}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := w.bob.Post(w.mirrorRoom, "renamed"); err != nil {
		t.Fatal(err)
	}
	if m := w.carol.Message(func(m apron.Message) bool { return m.Body.Text == "renamed" }); m.From.Name != "Bob B." {
		t.Fatalf("Bob's name on A: %+v", m.From)
	}
}

// TestReconnect: the connection to the owner ends, and stays down for a
// while; what the owner's room has meanwhile is read with history once the
// mirror connects again, each record once, and Bob's write waits for the
// connection. B's room then has Bob's message first, which B committed
// first, and A's has Carol's first: the order differs, as the mirror's
// writes are committed here before the owner's (README, the mirror's
// writes).
func TestReconnect(t *testing.T) {
	w := setUp(t)
	w.down()
	if _, err := w.carol.Post(w.ownerRoom, "while the link was down"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.bob.Post(w.mirrorRoom, "bob while the link was down"); err != nil {
		t.Fatal(err)
	}
	// Down: neither has reached the other.
	time.Sleep(200 * time.Millisecond)
	if got := summary(messages(t, w.bob, w.mirrorRoom)); !slices.Equal(got, []string{"bob: bob while the link was down"}) {
		t.Fatalf("B's room while down: %q", got)
	}
	if got := summary(messages(t, w.carol, w.ownerRoom)); slices.Contains(got, "bob@b.example: bob while the link was down") {
		t.Fatalf("A's room while down: %q", got)
	}
	w.up()
	w.bob.Message(func(m apron.Message) bool { return m.Body.Text == "while the link was down" })
	w.carol.Message(func(m apron.Message) bool { return m.Body.Text == "bob while the link was down" })
	w.a.Settle()
	w.b.Settle()
	want := []string{"bob: bob while the link was down", "carol@a.example: while the link was down"}
	if got := summary(messages(t, w.bob, w.mirrorRoom)); !slices.Equal(got, want) {
		t.Fatalf("B's room: %q, want %q", got, want)
	}
	want = []string{"carol: before the share", "carol: while the link was down", "bob@b.example: bob while the link was down"}
	if got := summary(messages(t, w.carol, w.ownerRoom)); !slices.Equal(got, want) {
		t.Fatalf("A's room: %q, want %q", got, want)
	}
}

// bridgeExtension keeps its Host, to bind a link at run time, as a
// bridge on A, such as to an IRC network, does.
type bridgeExtension struct{ host *aprond.Host }

func (*bridgeExtension) Name() string { return "irc-bridge" }
func (b *bridgeExtension) Init(r *aprond.Registrar) error {
	b.host = r.Host
	return nil
}

// A user that A bridges from a third server, such as an IRC network, is
// on B a remote user of B's link to A, relayed from that server: its
// user_id ends with that server's host, and its ext.remote names that
// server, with via A, as its copies do.
func TestThirdServerUsers(t *testing.T) {
	ctx := t.Context()
	irc := &bridgeExtension{}
	w := setUp(t, irc)
	const network = "ircs://irc.example"
	link, err := irc.host.Remote(network, aprond.LinkOptions{Rooms: []aprond.LinkRoom{{Room: w.ownerRoom, Remote: "#ops", Direction: aprond.LinkIn}}})
	if err != nil {
		t.Fatal(err)
	}
	alice, err := link.User(ctx, aprond.RemoteUserKey{ID: "alice"}, aprond.RemoteUserOptions{Name: "Alice"})
	if err != nil {
		t.Fatal(err)
	}
	onA, err := alice.Post(ctx, w.ownerRoom, "from irc", aprond.WithRemote(apron.Remote{RoomID: "#ops", MessageID: "m1"}))
	if err != nil {
		t.Fatal(err)
	}
	copied := w.bob.Message(func(m apron.Message) bool { return m.Body.Text == "from irc" })
	remote, _ := copied.Ext.Remote()
	if want := (apron.Remote{Server: network, Via: ownerAddress, UserID: "alice", RoomID: w.ownerRoom, MessageID: onA.String(), At: onA}); !remote.Equal(want) {
		t.Fatalf("the copy's remote %+v, want %+v", remote, want)
	}
	if from, _ := copied.From.Ext.Remote(); copied.From.UserID != "alice@irc.example" || copied.From.Name != "Alice" ||
		!from.Equal(apron.Remote{Server: network, Via: ownerAddress, UserID: "alice"}) {
		t.Fatalf("the copy's from %+v", copied.From)
	}
	// Its reactions, and its name, are mirrored as anyone's of A's.
	hello, err := w.carol.Post(w.ownerRoom, "hello")
	if err != nil {
		t.Fatal(err)
	}
	if err := alice.React(ctx, hello, "👍", true); err != nil {
		t.Fatal(err)
	}
	reactionsOf(t, w.bob, func(r apron.Reactions) bool {
		return len(r.Reactions) == 1 && r.Reactions[0].From.UserID == "alice@irc.example"
	})
	if err := alice.SetProfile(ctx, apron.MeParams{Name: apron.To("Alicia")}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the relayed user's name follows", func() bool {
		u, ok := w.mirror.host.User("alice@irc.example")
		return ok && u.Name == "Alicia"
	})
}

// A user of a network that B bridges itself, which A relays too, is not
// mirrored on B: B's link to A relays no user of a server B links to, so
// that the direct path wins, and the mirror skips its records.
func TestBridgedOnBoth(t *testing.T) {
	ctx := t.Context()
	onA, onB := &bridgeExtension{}, &bridgeExtension{}
	w := setUpWith(t, []aprond.Extension{onA}, []aprond.Extension{onB})
	const network = "ircs://irc.example"
	if _, err := onB.host.Remote(network, aprond.LinkOptions{Rooms: []aprond.LinkRoom{{Room: w.mirrorRoom, Remote: "#ops", Direction: aprond.LinkIn}}}); err != nil {
		t.Fatal(err)
	}
	link, err := onA.host.Remote(network, aprond.LinkOptions{Rooms: []aprond.LinkRoom{{Room: w.ownerRoom, Remote: "#ops", Direction: aprond.LinkIn}}})
	if err != nil {
		t.Fatal(err)
	}
	alice, err := link.User(ctx, aprond.RemoteUserKey{ID: "alice"}, aprond.RemoteUserOptions{Name: "Alice"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := alice.Post(ctx, w.ownerRoom, "from irc", aprond.WithRemote(apron.Remote{RoomID: "#ops", MessageID: "m1"})); err != nil {
		t.Fatal(err)
	}
	if _, err := w.carol.Post(w.ownerRoom, "after"); err != nil {
		t.Fatal(err)
	}
	w.bob.Message(func(m apron.Message) bool { return m.Body.Text == "after" })
	if got := summary(messages(t, w.bob, w.mirrorRoom)); slices.ContainsFunc(got, func(line string) bool { return strings.Contains(line, "from irc") }) {
		t.Fatalf("the network's user was mirrored: %q", got)
	}
	if _, ok := w.mirror.host.User("alice@irc.example"); ok {
		t.Fatal("the mirror made the network's user")
	}
}

// storeOnly is an extension that hands its tests its store.
type storeOnly struct{ kv aprond.KV }

func (*storeOnly) Name() string                     { return "acted" }
func (x *storeOnly) Init(r *aprond.Registrar) error { x.kv = r.Store(); return nil }

// The owner keeps the latest maxActed acts of a mirror's link, a key for
// each slot of their ring, written once for each act; a restart reads
// them back, and moves those a store before kept in one list.
func TestActedRing(t *testing.T) {
	x := &storeOnly{}
	aprondtest.Serve(t, aprond.DefaultConfig(), x)
	p := &peer{address: mirrorAddress}
	const n = maxActed + 10
	for i := range n {
		if err := p.keepActed(x.kv, "bob:"+strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	if keys := x.kv.Keys(actedKey(mirrorAddress) + " "); len(keys) != maxActed {
		t.Fatalf("%d keys, want %d", len(keys), maxActed)
	}
	again := &peer{address: mirrorAddress}
	if err := again.loadActed(x.kv); err != nil {
		t.Fatal(err)
	}
	for _, q := range []*peer{p, again} {
		if q.acted("bob:9") || !q.acted("bob:10") || !q.acted("bob:"+strconv.Itoa(n-1)) {
			t.Fatal("the ring keeps other acts than the latest")
		}
	}
	// The next act takes the oldest one's slot.
	if err := again.keepActed(x.kv, "bob:next"); err != nil || again.acted("bob:10") || !again.acted("bob:next") {
		t.Fatalf("after the next act: %v", err)
	}

	if err := x.kv.Put(actedKey(ownerAddress), []string{"carol:1", "carol:2"}); err != nil {
		t.Fatal(err)
	}
	listed := &peer{address: ownerAddress}
	if err := listed.loadActed(x.kv); err != nil || !listed.acted("carol:1") || !listed.acted("carol:2") {
		t.Fatalf("the list a store before kept: %v", err)
	}
	if found, _ := x.kv.Get(actedKey(ownerAddress), new([]string)); found {
		t.Fatal("the list stays")
	}
}
