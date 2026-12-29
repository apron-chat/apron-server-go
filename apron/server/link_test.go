package server_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/aprontest"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/apron/server"
)

// remote.Tokens.Mirror is a Config.Links.
var _ = server.Config{Links: remote.Tokens{}.Mirror}

// linkRoom is a backend of one room, whose every connection is a member,
// a Local one as it asked to be: a message is sent to every member, from
// its connection's user.
type linkRoom struct {
	backend
	s *server.Server

	mu      sync.Mutex
	members map[*server.Conn]string
	exts    []apron.Ext
	renames int
	// hold, if set, holds up the opening of bob@mirror.example's
	// connection until it is closed, once holding is; opened is closed
	// once bob is a member.
	hold, holding, opened chan struct{}
}

func (b *linkRoom) connected(_ context.Context, c *server.Conn) error {
	held := b.hold != nil && c.UserID() == "bob@mirror.example"
	if held {
		close(b.holding)
		<-b.hold
	}
	if c.Local() {
		b.mu.Lock()
		b.members[c] = c.UserID()
		b.mu.Unlock()
	}
	if held {
		close(b.opened)
	}
	return nil
}

func (b *linkRoom) Disconnected(c *server.Conn) {
	b.mu.Lock()
	delete(b.members, c)
	b.mu.Unlock()
}

func (b *linkRoom) memberIDs() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Sorted(maps.Values(b.members))
}

func (b *linkRoom) Message(_ context.Context, c *server.Conn, p apron.MessageParams, reply server.Reply[apron.MessageResult]) error {
	b.mu.Lock()
	b.exts = append(b.exts, p.Ext)
	b.mu.Unlock()
	id := b.clock.Next()
	frame, err := apron.Encode(apron.Message{MessageID: id, LogID: id, RoomID: "general", From: c.Identity(), Body: p.Body})
	if err != nil {
		return err
	}
	b.s.Broadcast(frame, func(c *server.Conn) bool { return c.UserID() != "" })
	return reply.Send(apron.MessageResult{MessageID: id})
}

func (b *linkRoom) Me(_ context.Context, c *server.Conn, p apron.MeParams, reply server.Reply[apron.CurrentUser]) error {
	you := c.Identity()
	if len(p.Name.Value) > 20 {
		return apron.InvalidParams("A name is at most 20 bytes")
	}
	if p.Name.Set {
		you.Name = p.Name.Value
		c.SetIdentity(you)
		b.mu.Lock()
		b.renames++
		b.mu.Unlock()
	}
	return reply.Send(apron.CurrentUser{User: you})
}

const mirror = "wss://mirror.example"

func newLinkRoom(t *testing.T) (*linkRoom, *server.Server) {
	return newLinks(t, map[string]string{"secret": mirror})
}

// newLinks is newLinkRoom with the mirrors of links, by token.
func newLinks(t *testing.T, links map[string]string) (*linkRoom, *server.Server) {
	b := &linkRoom{members: map[*server.Conn]string{}}
	b.s = wired(b, server.Config{
		OnlyRoom:  "general",
		OnConnect: b.connected,
		Links: func(_ context.Context, token string) (string, bool) {
			mirror, ok := links[token]
			return mirror, ok
		},
	})
	return b, b.s
}

// signInLink signs a new connection of s in as the link of token.
func signInLink(t *testing.T, s *server.Server, token string) *aprontest.Client {
	t.Helper()
	link := aprontest.Connect(t, s)
	if _, err := link.Auth(wait(t), map[string]string{"scheme": "token", "token": token}); err != nil {
		t.Fatal(err)
	}
	return link
}

// reply takes frames until the reply to id.
func reply(t *testing.T, c *aprontest.Client, id string) aprontest.Frame {
	t.Helper()
	f, err := c.Expect(wait(t), func(f aprontest.Frame) bool { return f.ID == id })
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// messageFrom takes frames until a message, and returns its from.
func messageFrom(t *testing.T, c *aprontest.Client) apron.User {
	t.Helper()
	for {
		f := next(t, c)
		if f.Method != "message" {
			continue
		}
		var m apron.Message
		if err := f.Decode(&m); err != nil {
			t.Fatal(err)
		}
		return m.From
	}
}

// A mirror signs in with its token as its link, which is sent the room's
// records, and whose requests with ext.remote.user_id act as remote users,
// each on a connection of its own that the backend admits as any other.
func TestLinks(t *testing.T) {
	b, s := newLinkRoom(t)
	ada, err := s.Local(server.LocalOptions{User: apron.User{UserID: "ada", Name: "Ada"}})
	if err != nil {
		t.Fatal(err)
	}
	defer ada.Close()

	// Another token is no link's, and the backend offers no token
	// scheme: an invite that is wrong or revoked.
	other := aprontest.Connect(t, s)
	_, err = other.Auth(wait(t), map[string]string{"scheme": "token", "token": "wrong"})
	if e, ok := errors.AsType[*apron.Error](err); !ok || e.Code != apron.CodeUnsupported || e.Message != "Invalid invite" {
		t.Errorf("a wrong token: %v, want unsupported, Invalid invite", err)
	}

	link := aprontest.Connect(t, s)
	if info := link.ServerInfo(); !slices.Contains(info.Capabilities, "ext:remote") {
		t.Errorf("capabilities %v lack ext:remote", info.Capabilities)
	}
	result, err := link.Auth(wait(t), map[string]string{"scheme": "token", "token": "secret"})
	if err != nil {
		t.Fatal(err)
	}
	if r, _ := remote.Of(result.You.Ext); r.Server != mirror || r.UserID != "" {
		t.Errorf("link's you: %+v, want ext.remote.server %s", result.You, mirror)
	}
	if got, want := b.memberIDs(), []string{"ada", "mirror.example"}; !slices.Equal(got, want) {
		t.Errorf("members %v, want %v", got, want)
	}

	// The link is sent the room's records, as its member is.
	if _, err := ada.Call(wait(t), "message", map[string]any{"body": map[string]string{"text": "hi"}}); err != nil {
		t.Fatal(err)
	}
	if from := messageFrom(t, link); from.UserID != "ada" {
		t.Errorf("message from %+v, want ada", from)
	}

	// A request with ext.remote.user_id acts as the remote user, without
	// ext.remote, which acts as a user on this server alone.
	if _, err := link.Call(wait(t), "me", map[string]any{"name": "Bob", "ext": map[string]any{"remote": map[string]string{"user_id": "bob"}}}); err != nil {
		t.Fatal(err)
	}
	_, err = link.Call(wait(t), "message", map[string]any{
		"room_id": "general", "body": map[string]string{"text": "hello"},
		"ext": map[string]any{"remote": map[string]string{"user_id": "bob"}, "x": 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	from := messageFrom(t, link)
	if r, _ := remote.Of(from.Ext); from.UserID != "bob@mirror.example" || from.Name != "Bob" || r.Server != mirror || r.UserID != "bob" {
		t.Errorf("message from %+v, want bob@mirror.example, Bob, ext.remote bob of %s", from, mirror)
	}
	b.mu.Lock()
	ext := b.exts[len(b.exts)-1]
	b.mu.Unlock()
	if _, ok := ext[remote.Key]; ok || ext["x"] == nil {
		t.Errorf("the backend got ext %v, want x without remote", ext)
	}
	if got, want := b.memberIDs(), []string{"ada", "bob@mirror.example", "mirror.example"}; !slices.Equal(got, want) {
		t.Errorf("members %v, want %v", got, want)
	}

	// ext.remote acts only in the methods that take it, and not as
	// another server's user.
	for method, params := range map[string]map[string]any{
		"history": {"ext": map[string]any{"remote": map[string]string{"user_id": "bob"}}},
		"message": {"body": map[string]string{"text": "x"}, "ext": map[string]any{"remote": map[string]string{"user_id": "bob", "server": "wss://else.example"}}},
	} {
		if _, err := link.Call(wait(t), method, params); err == nil {
			t.Errorf("%s %v: no error", method, params)
		}
	}

	// Leaving the one room ends the remote user's connection.
	if _, err := link.Call(wait(t), "room_leave", map[string]any{"room_id": "general", "ext": map[string]any{"remote": map[string]string{"user_id": "bob"}}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return !slices.Contains(b.memberIDs(), "bob@mirror.example") })

	// The link and its remote users stay, as accounts do, while no
	// connection of the link is open; the next one is the same link.
	if _, err := link.Call(wait(t), "me", map[string]any{"ext": map[string]any{"remote": map[string]string{"user_id": "carol"}}}); err != nil {
		t.Fatal(err)
	}
	link.Close()
	again := aprontest.Connect(t, s)
	if _, err := again.Auth(wait(t), map[string]string{"scheme": "token", "token": "secret"}); err != nil {
		t.Fatal(err)
	}
	if got, want := b.memberIDs(), []string{"ada", "carol@mirror.example", "mirror.example"}; !slices.Equal(got, want) {
		t.Errorf("members %v, want %v", got, want)
	}
	if _, err := ada.Call(wait(t), "message", map[string]any{"body": map[string]string{"text": "again"}}); err != nil {
		t.Fatal(err)
	}
	if from := messageFrom(t, again); from.UserID != "ada" {
		t.Errorf("message from %+v, want ada", from)
	}
}

// A link's request names its remote user with ext.remote.name: a new
// user takes it, and one whose name differs is renamed first, as me
// renames, once; a user made again, after its connection ended, takes it
// from its next request; and an explicit me's name wins.
func TestLinkRemoteNames(t *testing.T) {
	b, s := newLinkRoom(t)
	link := aprontest.Connect(t, s)
	if _, err := link.Auth(wait(t), map[string]string{"scheme": "token", "token": "secret"}); err != nil {
		t.Fatal(err)
	}
	post := func(remote map[string]string) apron.User {
		t.Helper()
		if _, err := link.Call(wait(t), "message", map[string]any{"body": map[string]string{"text": "x"}, "ext": map[string]any{"remote": remote}}); err != nil {
			t.Fatal(err)
		}
		return messageFrom(t, link)
	}
	renames := func() int {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.renames
	}
	if from := post(map[string]string{"user_id": "bob"}); from.Name != "bob" {
		t.Fatalf("a user made without a name: %+v", from)
	}
	if from := post(map[string]string{"user_id": "bob", "name": "Bob"}); from.Name != "Bob" || renames() != 1 {
		t.Fatalf("renamed by ext.remote.name: %+v, %d renames", from, renames())
	}
	if from := post(map[string]string{"user_id": "bob", "name": "Bob"}); from.Name != "Bob" || renames() != 1 {
		t.Fatalf("the same name again: %+v, %d renames", from, renames())
	}
	if from := post(map[string]string{"user_id": "carol", "name": "Carol"}); from.Name != "Carol" || renames() != 1 {
		t.Fatalf("a user made with a name: %+v, %d renames", from, renames())
	}
	// An empty name is none, and one the backend refuses fails nothing.
	if from := post(map[string]string{"user_id": "bob", "name": ""}); from.Name != "Bob" {
		t.Fatalf("an empty name: %+v", from)
	}
	if from := post(map[string]string{"user_id": "bob", "name": strings.Repeat("b", 30)}); from.Name != "Bob" {
		t.Fatalf("a refused name: %+v", from)
	}
	// An explicit me wins over ext.remote.name.
	if _, err := link.Call(wait(t), "me", map[string]any{"name": "Robert", "ext": map[string]any{"remote": map[string]string{"user_id": "bob", "name": "Bob"}}}); err != nil {
		t.Fatal(err)
	}
	if from := post(map[string]string{"user_id": "bob"}); from.Name != "Robert" {
		t.Fatalf("after me: %+v", from)
	}
	// A user made again takes the name from its next request.
	for _, c := range s.Conns() {
		if c.Local() && c.UserID() == "bob@mirror.example" {
			c.Close()
		}
	}
	waitFor(t, func() bool { return !slices.Contains(b.memberIDs(), "bob@mirror.example") })
	if from := post(map[string]string{"user_id": "bob", "name": "Bob"}); from.Name != "Bob" {
		t.Fatalf("made again: %+v", from)
	}
}

// A link's member that ends, such as one the backend removed, ends the
// link, and its remote users leave with it.
func TestLinkMemberEnds(t *testing.T) {
	b, s := newLinkRoom(t)
	link := aprontest.Connect(t, s)
	if _, err := link.Auth(wait(t), map[string]string{"scheme": "token", "token": "secret"}); err != nil {
		t.Fatal(err)
	}
	if _, err := link.Call(wait(t), "me", map[string]any{"ext": map[string]any{"remote": map[string]string{"user_id": "bob"}}}); err != nil {
		t.Fatal(err)
	}
	if got, want := b.memberIDs(), []string{"bob@mirror.example", "mirror.example"}; !slices.Equal(got, want) {
		t.Fatalf("members %v, want %v", got, want)
	}
	for _, c := range s.Conns() {
		if c.Local() && c.UserID() == "mirror.example" {
			c.Close()
		}
	}
	waitFor(t, func() bool { return len(b.memberIDs()) == 0 })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		if _, err := link.Next(ctx); err != nil {
			return
		}
	}
}

// On a server with one room, the link's own room_leave, as a mirror that
// revokes sends, ends the link, and its remote users leave with it.
func TestLinkLeaves(t *testing.T) {
	b, s := newLinkRoom(t)
	link := aprontest.Connect(t, s)
	if _, err := link.Auth(wait(t), map[string]string{"scheme": "token", "token": "secret"}); err != nil {
		t.Fatal(err)
	}
	if _, err := link.Call(wait(t), "me", map[string]any{"ext": map[string]any{"remote": map[string]string{"user_id": "bob"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := link.Call(wait(t), "room_leave", map[string]any{"room_id": "general"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(b.memberIDs()) == 0 })
}

// A link's request's records reach the link before its result, as the
// recipe's Order asks, though they go through its member's queue, and the
// result straight back.
func TestLinkOrder(t *testing.T) {
	_, s := newLinkRoom(t)
	link := aprontest.Connect(t, s)
	if _, err := link.Auth(wait(t), map[string]string{"scheme": "token", "token": "secret"}); err != nil {
		t.Fatal(err)
	}
	for i := range 300 {
		raw, before, err := link.CallFrames(wait(t), "message", map[string]any{
			"room_id": "general", "body": map[string]string{"text": "hi"},
			"ext": map[string]any{"remote": map[string]string{"user_id": "bob"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		var result apron.MessageResult
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, f := range before {
			var m apron.Message
			if f.Method == "message" && f.Decode(&m) == nil && m.MessageID == result.MessageID {
				found = true
			}
		}
		if !found {
			t.Fatalf("request %d: the result of message %v came before its record", i, result.MessageID)
		}
	}
}

// A link's resend of a request, by its id, is a duplicate (§1.2), as the
// remote user's or as the link, also on another connection of the link,
// and whatever its ext.remote.name; another remote user's request of the
// same id is another request.
func TestLinkDedup(t *testing.T) {
	b, s := newLinkRoom(t)
	link := signInLink(t, s, "secret")
	messages := func() int {
		b.mu.Lock()
		defer b.mu.Unlock()
		return len(b.exts)
	}
	send(t, link, `{"method":"message","id":"m","params":{"body":{"text":"hi"},"ext":{"remote":{"user_id":"bob","name":"Bob"}}}}`)
	first := reply(t, link, "m")
	again := signInLink(t, s, "secret")
	send(t, again, `{"method":"message","id":"m","params":{"body":{"text":"hi"},"ext":{"remote":{"user_id":"bob","name":"Robert"}}}}`)
	if second := reply(t, again, "m"); string(second.Raw) != string(first.Raw) {
		t.Errorf("a resend got %s, the original %s", second.Raw, first.Raw)
	}
	if n := messages(); n != 1 {
		t.Errorf("the backend saw %d messages, want 1", n)
	}
	send(t, again, `{"method":"message","id":"m","params":{"body":{"text":"hi"},"ext":{"remote":{"user_id":"carol"}}}}`)
	if f := reply(t, again, "m"); fields(f)["message_id"] == nil || fields(f)["message_id"] == fields(first)["message_id"] {
		t.Errorf("another user's request got %s, the first's %s", f.Raw, first.Raw)
	}
	send(t, again, `{"method":"message","id":"m","params":{"body":{"text":"other"},"ext":{"remote":{"user_id":"bob"}}}}`)
	if f := reply(t, again, "m"); code(f) != apron.CodeInvalidParams {
		t.Errorf("a reused id got %s, want invalid_params", f.Raw)
	}
}

// A remote user whose exact ID a user_id does not hold as it is, such as
// IRC's foo[bar, acts through the link with the user_id every server
// derives for it, with a hash; one past 256 bytes is no remote user's.
func TestLinkSuffixedUserID(t *testing.T) {
	_, s := newLinkRoom(t)
	link := signInLink(t, s, "secret")
	if _, err := link.Call(wait(t), "message", map[string]any{"body": map[string]string{"text": "hi"}, "ext": map[string]any{"remote": map[string]string{"user_id": "foo[bar"}}}); err != nil {
		t.Fatal(err)
	}
	from := messageFrom(t, link)
	if r, _ := remote.Of(from.Ext); from.UserID != "foo_bar-aahtrx@mirror.example" || from.Name != "foo[bar" || r.UserID != "foo[bar" {
		t.Errorf("message from %+v, want foo_bar-aahtrx@mirror.example, foo[bar, ext.remote.user_id foo[bar", from)
	}
	_, err := link.Call(wait(t), "message", map[string]any{"body": map[string]string{"text": "hi"}, "ext": map[string]any{"remote": map[string]string{"user_id": strings.Repeat("a", 257)}}})
	if e, ok := errors.AsType[*apron.Error](err); !ok || e.Code != apron.CodeInvalidParams {
		t.Errorf("an ID of 257 bytes: %v, want invalid_params", err)
	}
}

// A link's request is served once, on the connection it acts on, as that
// connection's own requests are, and its resend is a duplicate there: one
// request and one duplicate, not one of the link's and another of the
// connection's, nor two requests.
func TestLinkOnePipeline(t *testing.T) {
	_, s := newLinkRoom(t)
	link := signInLink(t, s, "secret")
	before := s.Stats()
	for range 2 {
		send(t, link, `{"method":"message","id":"m","params":{"body":{"text":"hi"},"ext":{"remote":{"user_id":"bob"}}}}`)
		if f := reply(t, link, "m"); fields(f)["message_id"] == nil {
			t.Fatalf("a link's message got %s", f.Raw)
		}
	}
	after := s.Stats()
	if requests, duplicates := after.Requests-before.Requests, after.Duplicates-before.Duplicates; requests != 1 || duplicates != 1 {
		t.Errorf("a link's request and its resend: %d requests and %d duplicates, want 1 and 1", requests, duplicates)
	}
}

// A link acts as itself only in the reads a mirror makes and its own
// room_leave: it neither posts, nor runs commands, nor renames as
// itself, which would pass it off as a user of this server.
func TestLinkActsAsItself(t *testing.T) {
	b, s := newLinkRoom(t)
	link := signInLink(t, s, "secret")
	for method, params := range map[string]map[string]any{
		"message": {"body": map[string]string{"text": "hi"}},
		"command": {"body": map[string]string{"text": "/nick ada"}},
		"me":      {"name": "ada"},
	} {
		_, err := link.Call(wait(t), method, params)
		if e, ok := errors.AsType[*apron.Error](err); !ok || e.Code != apron.CodeDenied {
			t.Errorf("%s as the link: %v, want denied", method, err)
		}
	}
	if _, err := link.Call(wait(t), "me", map[string]any{}); err != nil {
		t.Errorf("me as the link: %v", err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.exts) != 0 || b.renames != 0 {
		t.Errorf("the backend saw %d messages and %d renames", len(b.exts), b.renames)
	}
}

// A remote user whose connection opens as the link ends goes with the
// link, though the backend's OnConnect took a while.
func TestLinkEndsAsUserOpens(t *testing.T) {
	b, s := newLinkRoom(t)
	link := signInLink(t, s, "secret")
	b.hold, b.holding, b.opened = make(chan struct{}), make(chan struct{}), make(chan struct{})
	send(t, link, `{"method":"me","id":"bob","params":{"ext":{"remote":{"user_id":"bob"}}}}`)
	<-b.holding
	for _, c := range s.Conns() {
		if c.Local() && c.UserID() == "mirror.example" {
			c.Close()
		}
	}
	waitFor(t, func() bool { return !slices.Contains(b.memberIDs(), "mirror.example") })
	close(b.hold)
	<-b.opened
	waitFor(t, func() bool { return len(b.memberIDs()) == 0 })
}

// Two mirrors of one host, whose users' user_ids would be the same, are
// not linked at once, even as they sign in at once; once the one link
// ends, the other is.
func TestLinksOfOneHost(t *testing.T) {
	b, s := newLinks(t, map[string]string{"a": "wss://mirror.example/a", "b": "wss://mirror.example/b"})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, token := range []string{"a", "b"} {
		wg.Go(func() {
			_, errs[i] = aprontest.Connect(t, s).Auth(wait(t), map[string]string{"scheme": "token", "token": token})
		})
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("two mirrors of one host at once: %v, %v; want one denied", errs[0], errs[1])
	}
	denied := errs[0]
	if denied == nil {
		denied = errs[1]
	}
	if e, ok := errors.AsType[*apron.Error](denied); !ok || e.Code != apron.CodeDenied {
		t.Errorf("the second mirror of the host: %v, want denied", denied)
	}
	for _, c := range s.Conns() {
		if c.Local() && c.UserID() == "mirror.example" {
			c.Close()
		}
	}
	waitFor(t, func() bool {
		_, err := aprontest.Connect(t, s).Auth(wait(t), map[string]string{"scheme": "token", "token": "b"})
		return err == nil
	})
	if got, want := b.memberIDs(), []string{"mirror.example"}; !slices.Equal(got, want) {
		t.Errorf("members %v, want %v", got, want)
	}
}
