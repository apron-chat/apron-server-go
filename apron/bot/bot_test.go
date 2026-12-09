package bot_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/aprontest"
	"github.com/apron-chat/apron-server-go/apron/bot"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/apron/server/commands"
)

// identity is a connection's identity, its user once signed in.
func identity(c *server.Conn) apron.User {
	u := c.Identity()
	return u
}

// chat is a test backend: guests, one room whose messages everyone gets,
// history, a /ping command, and no room requests.
type chat struct {
	server.ReadOnlyRooms
	server   *server.Server
	clock    server.Clock
	commands commands.Router

	// rename, if set, is who OnConnect makes a Local connection.
	rename func(apron.User) apron.User

	mu        sync.Mutex
	guests    int
	records   []apron.Record
	connected []string
	// activity are the activity notifications the server got.
	activity []apron.ActivityParams
}

func newChat() *chat {
	c := &chat{}
	c.commands.MustAdd(commands.Command{Name: "ping", Run: func(_ context.Context, call *commands.Call) error {
		call.Notice("pong " + call.Conn.UserID())
		return call.Done()
	}})
	c.server = server.New(c, server.Config{
		Messages: c, History: c, Commands: &c.commands, Rooms: c, Reactions: c, Activity: c,
		OnConnect: func(_ context.Context, conn *server.Conn) error {
			c.mu.Lock()
			defer c.mu.Unlock()
			if data, ok := conn.Data().(string); ok {
				c.connected = append(c.connected, data)
			}
			if c.rename != nil && conn.Local() {
				conn.SetIdentity(c.rename(identity(conn)))
			}
			return nil
		},
	})
	return c
}

func (*chat) ServerInfo(context.Context, *server.Conn) apron.ServerInfo {
	return apron.ServerInfo{Auth: []string{"guest"}}
}

func (c *chat) Auth(_ context.Context, _ *server.Conn, _ apron.AuthParams, reply server.Reply[apron.AuthResult]) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.guests++
	return reply.Send(apron.AuthResult{You: apron.CurrentUser{UserID: fmt.Sprintf("guest_%d", c.guests)}})
}

func (c *chat) Message(_ context.Context, conn *server.Conn, p apron.MessageParams, reply server.Reply[apron.MessageResult]) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := c.clock.Next()
	m := apron.Message{MessageID: id, LogID: id, RoomID: "general", From: identity(conn), Body: p.Body, ReplyTo: p.ReplyTo}
	frame, err := apron.Encode(m)
	if err != nil {
		return err
	}
	c.records = append(c.records, apron.Record{LogID: id, Message: &m})
	c.server.Broadcast(frame, nil)
	return reply.Send(apron.MessageResult{MessageID: id})
}

func (c *chat) Reactions(_ context.Context, conn *server.Conn, p apron.ReactionsParams, reply server.Reply[apron.OK]) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := c.clock.Next()
	r := apron.Reactions{LogID: id, MessageID: p.MessageID, RoomID: "general", Reactions: []apron.Reaction{{From: identity(conn), Emojis: p.Emojis}}}
	frame, err := apron.Encode(r)
	if err != nil {
		return err
	}
	c.records = append(c.records, apron.Record{LogID: id, Reactions: &r})
	c.server.Broadcast(frame, nil)
	return reply.Send(apron.OK{})
}

// Activity keeps p, and relays typing to everyone else.
func (c *chat) Activity(_ context.Context, conn *server.Conn, p apron.ActivityParams) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.activity = append(c.activity, p)
	if p.Typing.Set {
		if frame, err := apron.Encode(apron.Activity{From: identity(conn), RoomID: "general", Typing: p.Typing}); err == nil {
			c.server.Broadcast(frame, func(other *server.Conn) bool { return other != conn })
		}
	}
}

func (c *chat) History(_ context.Context, _ *server.Conn, p apron.HistoryParams, reply server.Reply[apron.HistoryResult]) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	log := server.Log{Records: c.records, Latest: c.clock.Last()}
	if len(c.records) > 0 {
		log.Lower = c.records[0].LogID
	}
	return reply.Send(server.Page(log, p, 50))
}

func (c *chat) RoomList(context.Context, *server.Conn, apron.RoomListParams, server.Reply[apron.RoomListResult]) error {
	return apron.Unsupported("No rooms")
}

// *server.Local is the in-process apron.Conn.
var _ apron.Conn = (*server.Local)(nil)

// local dials Local connections on s with options, as a bot's.
func local(s *server.Server, options server.LocalOptions) apron.Dialer {
	return func(_ context.Context, onFrame func(apron.Frame)) (apron.Conn, error) {
		options.OnFrame = onFrame
		return s.Local(options)
	}
}

func timeout(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// A bot answers a mention with a reply, and only a mention: not its own
// messages, not others'.
func TestMentions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newChat()
		other := make(chan apron.Message, 8)
		echo, err := bot.Start(local(c.server, server.LocalOptions{User: apron.User{UserID: "echo", Name: "Echo"}, Data: "echo's"}), bot.Options{
			OnMessage: func(ctx context.Context, b *bot.Bot, m apron.Message) {
				if !b.Mentioned(m) {
					other <- m
					return
				}
				if _, err := b.Reply(ctx, m, "You said: "+m.Body.Text); err != nil {
					t.Error(err)
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { echo.Close() })
		ctx := timeout(t)
		client, _ := aprontest.SignIn(t, c.server, map[string]any{"scheme": "guest"})
		if _, err := client.Post(ctx, apron.MessageParams{Body: apron.Body{Text: "hi all"}}); err != nil {
			t.Fatal(err)
		}
		asked, err := client.Post(ctx, apron.MessageParams{Body: apron.Body{Text: "@echo hello", Mentions: []string{"echo"}}})
		if err != nil {
			t.Fatal(err)
		}
		reply, err := aprontest.Expect(ctx, client, func(m apron.Message) bool { return m.From.UserID == "echo" })
		if err != nil || reply.Body.Text != "You said: @echo hello" || reply.ReplyTo.MessageID != asked.MessageID {
			t.Fatalf("reply %+v: %v", reply, err)
		}
		// The bot was told of the message that did not mention it, not of
		// its own reply.
		if m := <-other; m.Body.Text != "hi all" {
			t.Fatalf("other: %+v", m)
		}
		synctest.Wait()
		select {
		case m := <-other:
			t.Fatalf("other: %+v", m)
		default:
		}
		if c.mu.Lock(); !slices.Equal(c.connected, []string{"echo's"}) {
			t.Errorf("OnConnect saw %q", c.connected)
		}
		c.mu.Unlock()
	})
}

// A Bot's typed requests answer with package apron's results and errors.
func TestRequests(t *testing.T) {
	c := newChat()
	ctx := timeout(t)
	conn, err := bot.Start(local(c.server, server.LocalOptions{User: apron.User{UserID: "helper"}}), bot.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if conn.UserID() != "helper" {
		t.Errorf("UserID %q", conn.UserID())
	}
	posted, err := conn.Post(ctx, apron.MessageParams{Body: apron.Body{Text: "one", Format: apron.Markdown}})
	if err != nil || posted.MessageID == 0 {
		t.Fatalf("Post: %+v %v", posted, err)
	}
	if _, err := conn.Command(ctx, apron.CommandParams{Body: apron.Body{Text: "/ping"}}); err != nil {
		t.Fatalf("Command: %v", err)
	}
	if _, err := conn.Command(ctx, apron.CommandParams{Body: apron.Body{Text: "/pong"}}); !errors.Is(err, apron.ErrInvalidParams) {
		t.Fatalf("an unknown command: %v", err)
	}
	if err := conn.Join(ctx, "general"); !errors.Is(err, apron.ErrUnsupported) {
		t.Fatalf("Join: %v", err)
	}
	after := posted.MessageID
	page, err := conn.History(ctx, apron.HistoryParams{After: apron.At(after), Limit: 5})
	if err != nil || len(page.Messages) != 1 || page.Messages[0].Body.Text != "one" || page.Messages[0].Body.Format != apron.Markdown || page.Messages[0].From.UserID != "helper" {
		t.Fatalf("History: %+v %v", page, err)
	}
	conn.Close()
	if _, err := conn.Post(ctx, apron.MessageParams{Body: apron.Body{Text: "two"}}); !errors.Is(err, apron.ErrClosed) {
		t.Fatalf("Post after Close: %v", err)
	}
}

// A Bot opens its connection again when the server ends it, at once for
// a request, and by itself after a second, catching up on what it
// missed; not once it is closed.
func TestReopen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newChat()
		ctx := timeout(t)
		quiet, err := bot.Start(local(c.server, server.LocalOptions{User: apron.User{UserID: "quiet"}}), bot.Options{})
		if err != nil {
			t.Fatal(err)
		}
		first, _ := quiet.Conn()
		first.(*server.Local).Conn().Close()
		<-first.Done()
		if _, err := quiet.Post(ctx, apron.MessageParams{Body: apron.Body{Text: "back"}}); err != nil {
			t.Fatalf("Post after the server closed the connection: %v", err)
		}
		if second, _ := quiet.Conn(); second == first {
			t.Fatal("the connection was not opened again")
		}

		type heardMessage struct {
			text string
			live bool
		}
		heard := make(chan heardMessage, 8)
		listener, err := bot.Start(local(c.server, server.LocalOptions{User: apron.User{UserID: "listener"}}), bot.Options{
			OnMessage: func(_ context.Context, b *bot.Bot, m apron.Message) { heard <- heardMessage{m.Body.Text, b.Live(m)} },
		})
		if err != nil {
			t.Fatal(err)
		}
		conn, _ := listener.Conn()
		conn.(*server.Local).Conn().Close()
		<-conn.Done()
		// It opens again after a second (minReopen), by the bubble's clock:
		// not before.
		time.Sleep(time.Second - time.Nanosecond)
		if _, err := quiet.Post(ctx, apron.MessageParams{Body: apron.Body{Text: "early"}}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case h := <-heard:
			t.Fatalf("heard %q before the listener opened again", h.text)
		default:
		}
		// Then it catches up on what it missed, which is not live.
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if _, err := quiet.Post(ctx, apron.MessageParams{Body: apron.Body{Text: "anyone?"}}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		for _, want := range []heardMessage{{"early", false}, {"anyone?", true}} {
			select {
			case h := <-heard:
				if h != want {
					t.Fatalf("heard %+v, want %+v", h, want)
				}
			default:
				t.Fatalf("the listener did not hear %q", want.text)
			}
		}

		listener.Close()
		quiet.Close()
		if _, err := quiet.Post(ctx, apron.MessageParams{Body: apron.Body{Text: "gone"}}); !errors.Is(err, apron.ErrClosed) {
			t.Fatalf("Post after Close: %v", err)
		}
		if err := c.server.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
	})
}

// Close, and User, do not wait for a Dialer still opening the connection
// again, as one waiting on a server that never answers does: Close ends
// it.
func TestCloseWhileReopening(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newChat()
		first := local(c.server, server.LocalOptions{User: apron.User{UserID: "stuck"}})
		var dials atomic.Int32
		redialed := make(chan error, 1)
		dial := func(ctx context.Context, onFrame func(apron.Frame)) (apron.Conn, error) {
			if dials.Add(1) == 1 {
				return first(ctx, onFrame)
			}
			<-ctx.Done()
			redialed <- ctx.Err()
			return nil, ctx.Err()
		}
		b, err := bot.Start(dial, bot.Options{OnMessage: func(context.Context, *bot.Bot, apron.Message) {}})
		if err != nil {
			t.Fatal(err)
		}
		conn, _ := b.Conn()
		conn.(*server.Local).Conn().Close()
		<-conn.Done()
		time.Sleep(time.Second) // minReopen
		synctest.Wait()
		if dials.Load() != 2 {
			t.Fatalf("%d dials, want the second under way", dials.Load())
		}
		done := make(chan struct{})
		go func() {
			b.Identity()
			b.Close()
			close(done)
		}()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("Close waited for the Dialer")
		}
		if err := <-redialed; !errors.Is(err, context.Canceled) {
			t.Fatalf("the Dialer's context: %v", err)
		}
		if err := c.server.Shutdown(timeout(t)); err != nil {
			t.Fatal(err)
		}
	})
}

// say posts text as a new guest, with mentions, and returns its message.
func say(t *testing.T, c *chat, text string, mentions ...string) (*aprontest.Client, apron.LogID) {
	t.Helper()
	ctx := timeout(t)
	client, _ := aprontest.SignIn(t, c.server, map[string]any{"scheme": "guest"})
	result, err := client.Post(ctx, apron.MessageParams{Body: apron.Body{Text: text, Mentions: mentions}})
	if err != nil {
		t.Fatal(err)
	}
	return client, result.MessageID
}

// A bot the backend makes another user as it opens is that user: it is
// told so, User says so, its own messages are told by that user_id, and
// its mentions are of it.
func TestUserFromBackend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newChat()
		c.rename = func(u apron.User) apron.User {
			return apron.User{UserID: "b1", Name: strings.ToLower(u.Name)}
		}
		heard := make(chan apron.Message, 8)
		you := make(chan string, 8)
		echo, err := bot.Start(local(c.server, server.LocalOptions{User: apron.User{UserID: "echo", Name: "Echo"}}), bot.Options{
			OnMessage: func(ctx context.Context, b *bot.Bot, m apron.Message) {
				heard <- m
				if b.Mentioned(m) {
					if _, err := b.Reply(ctx, m, "hi"); err != nil {
						t.Error(err)
					}
				}
			},
			OnFrame: func(_ context.Context, _ *bot.Bot, f apron.Frame) {
				var n struct {
					Method string           `json:"method"`
					Params apron.UserUpdate `json:"params"`
				}
				if json.Unmarshal(f, &n) == nil && n.Method == "user" && n.Params.You.UserID != "" {
					you <- n.Params.You.UserID + " " + n.Params.You.Name
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { echo.Close() })
		if u := echo.Identity(); u.UserID != "b1" || u.Name != "echo" || echo.UserID() != "b1" {
			t.Fatalf("User %+v, UserID %s", u, echo.UserID())
		}
		if got := <-you; got != "b1 echo" {
			t.Fatalf("told %q", got)
		}
		// Mentions of the user_id it asked for are not of it.
		say(t, c, "@echo", "echo")
		if m := <-heard; m.Body.Text != "@echo" {
			t.Fatalf("heard %+v", m)
		}
		client, asked := say(t, c, "@b1", "b1")
		if _, err := client.Expect(timeout(t), func(f aprontest.Frame) bool {
			var m apron.Message
			return f.Method == "message" && f.Decode(&m) == nil && m.From.UserID == "b1" && m.ReplyTo.MessageID == asked
		}); err != nil {
			t.Fatal(err)
		}
		// It heard the mention, and not its own reply.
		if m := <-heard; m.Body.Text != "@b1" {
			t.Fatalf("heard %+v", m)
		}
		synctest.Wait()
		select {
		case m := <-heard:
			t.Fatalf("heard %+v", m)
		default:
		}
	})
}

// Addressed takes a message that names the bot in its text, as well as
// one that mentions it.
func TestAddressed(t *testing.T) {
	c := newChat()
	addressed := make(chan string, 8)
	echo, err := bot.Start(local(c.server, server.LocalOptions{User: apron.User{UserID: "echo_1", Name: "Echo"}}), bot.Options{
		OnMessage: func(_ context.Context, b *bot.Bot, m apron.Message) {
			if b.Addressed(m) {
				addressed <- m.Body.Text
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { echo.Close() })
	for _, text := range []string{"hello all", "echo: hi", "thanks @ECHO!", "ping @echo_1", "mail me@echo"} {
		say(t, c, text)
	}
	say(t, c, "you there?", "echo_1")
	for _, want := range []string{"echo: hi", "thanks @ECHO!", "ping @echo_1", "you there?"} {
		if got := <-addressed; got != want {
			t.Fatalf("addressed %q, want %q", got, want)
		}
	}
}

func TestAddresses(t *testing.T) {
	for _, test := range []struct {
		text, name string
		want       bool
	}{
		{"@echo", "echo", true},
		{"hi @Echo, how are you", "echo", true},
		{"ask @echo.", "echo", true},
		{"(@echo)", "echo", true},
		{"echo: hi", "echo", true},
		{"  Echo, hi", "echo", true},
		{"@echo bot hi", "echo bot", true},
		{"@écho", "ÉCHO", true},
		{"echo hi", "echo", false},
		{"hi echo: there", "echo", false},
		{"@echoes", "echo", false},
		{"@echo-1", "echo", false},
		{"@echo_1", "echo", false},
		{"@echo.org", "echo", false},
		{"me@echo", "echo", false},
		{"a.@echo", "echo", false},
		{"@@echo", "echo", false},
		{"@ech", "echo", false},
		{"@", "echo", false},
		{"@echo", "", false},
	} {
		if got := bot.Addresses(test.text, test.name); got != test.want {
			t.Errorf("Addresses(%q, %q) = %v", test.text, test.name, got)
		}
	}
}

// A handler may make requests and wait for their results, more of them
// than its queue holds frames: results do not wait behind the frames the
// handler has yet to take.
func TestRequestsFromHandler(t *testing.T) {
	c := newChat()
	done := make(chan error, 1)
	echo, err := bot.Start(local(c.server, server.LocalOptions{User: apron.User{UserID: "echo"}, Queue: 2}), bot.Options{
		OnMessage: func(ctx context.Context, b *bot.Bot, m apron.Message) {
			for range 10 {
				if _, err := b.History(ctx, apron.HistoryParams{Limit: 5}); err != nil {
					done <- err
					return
				}
			}
			_, err := b.Reply(ctx, m, "read it")
			done <- err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { echo.Close() })
	say(t, c, "hello")
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-timeout(t).Done():
		t.Fatal("the handler's requests got no results")
	}
}
