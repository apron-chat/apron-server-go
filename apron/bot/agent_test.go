package bot_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/bot"
	"github.com/apron-chat/apron-server-go/apron/feed"
	"github.com/apron-chat/apron-server-go/apron/server"
)

// post posts p as user, on a connection of its own.
func post(t *testing.T, c *chat, user string, p apron.MessageParams) apron.LogID {
	t.Helper()
	conn, err := c.server.Local(server.LocalOptions{User: apron.User{UserID: user}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	raw, err := conn.Call(t.Context(), "message", p)
	if err != nil {
		t.Fatal(err)
	}
	var result apron.MessageResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	return result.MessageID
}

// A bot started with a Cursor picks up where the last one left off, with
// what it missed not live, and saves its place as its handlers return.
func TestCursor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newChat()
		cursor := &feed.Memory{}
		heard := make(chan string, 8)
		start := func() *bot.Bot {
			b, err := bot.Start(local(c.server, server.LocalOptions{User: apron.User{UserID: "agent"}}), bot.Options{
				Cursor: cursor,
				OnMessage: func(_ context.Context, b *bot.Bot, m apron.Message) {
					heard <- m.Body.Text + map[bool]string{true: " (live)", false: ""}[b.Live(m)]
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			return b
		}
		post(t, c, "ada", apron.MessageParams{Body: apron.Body{Text: "before"}})
		agent := start()
		last := post(t, c, "ada", apron.MessageParams{Body: apron.Body{Text: "one"}})
		synctest.Wait()
		if got := <-heard; got != "one (live)" {
			t.Fatalf("heard %q; a new Cursor starts from now", got)
		}
		if saved, _ := cursor.Load(t.Context()); saved != last {
			t.Fatalf("saved %v, want %v", saved, last)
		}
		agent.Close()
		post(t, c, "ada", apron.MessageParams{Body: apron.Body{Text: "missed"}})

		agent = start()
		defer agent.Close()
		post(t, c, "ada", apron.MessageParams{Body: apron.Body{Text: "two"}})
		synctest.Wait()
		for _, want := range []string{"missed", "two (live)"} {
			if got := <-heard; got != want {
				t.Fatalf("heard %q, want %q", got, want)
			}
		}
	})
}

// React, MarkRead, and Typing reach the server; OnEvent gets the
// reactions record.
func TestActivity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newChat()
		events := make(chan feed.Event, 8)
		agent, err := bot.Start(local(c.server, server.LocalOptions{User: apron.User{UserID: "agent"}}), bot.Options{
			OnEvent: func(_ context.Context, _ *bot.Bot, ev feed.Event) { events <- ev },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer agent.Close()
		ctx := t.Context()
		id := post(t, c, "ada", apron.MessageParams{Body: apron.Body{Text: "hi"}})
		m := apron.Message{MessageID: id, RoomID: "general"}
		if err := agent.React(ctx, m, "👍"); err != nil {
			t.Fatal(err)
		}
		if err := agent.MarkRead(ctx, m); err != nil {
			t.Fatal(err)
		}
		if err := agent.Typing(ctx, "general", 1500*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		ev := <-events
		if r := ev.Reactions; r == nil || r.MessageID != id || !slices.Equal(r.Reactions[0].Emojis, []string{"👍"}) || r.Reactions[0].From.UserID != "agent" {
			t.Fatalf("OnEvent got %+v", ev)
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		want := []apron.ActivityParams{{RoomID: "general", ReadMessageID: id}, {RoomID: "general", Typing: apron.TypingFor(2 * time.Second)}}
		if !slices.Equal(c.activity, want) {
			t.Fatalf("activity %+v, want %+v", c.activity, want)
		}
	})
}

// Ask waits for an answer that counts: a reply with a choice, whatever its
// case, or a reaction with one, from whom it may come.
func TestAsk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newChat()
		agent, err := bot.Start(local(c.server, server.LocalOptions{User: apron.User{UserID: "agent"}}), bot.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer agent.Close()
		ctx := t.Context()
		question := func() apron.LogID {
			t.Helper()
			synctest.Wait()
			c.mu.Lock()
			defer c.mu.Unlock()
			last := c.records[len(c.records)-1].Message
			if last == nil || last.From.UserID != "agent" {
				t.Fatalf("no question: %+v", last)
			}
			return last.MessageID
		}
		ask := func(o bot.AskOptions) <-chan bot.Answer {
			answers := make(chan bot.Answer, 1)
			go func() {
				a, err := agent.Ask(ctx, apron.MessageParams{Body: apron.Body{Text: "Deploy?"}}, o)
				if err != nil {
					t.Error(err)
				}
				answers <- a
			}()
			return answers
		}

		answers := ask(bot.AskOptions{Choices: []string{"yes", "no"}, From: []string{"ada"}})
		q := question()
		c.mu.Lock()
		text := c.records[len(c.records)-1].Message.Body.Text
		c.mu.Unlock()
		if text != "Deploy?\n\nReply with one of: yes, no" {
			t.Fatalf("question %q", text)
		}
		post(t, c, "bob", apron.MessageParams{Body: apron.Body{Text: "yes"}, ReplyTo: apron.MessageRef{MessageID: q}})
		post(t, c, "ada", apron.MessageParams{Body: apron.Body{Text: "maybe"}, ReplyTo: apron.MessageRef{MessageID: q}})
		post(t, c, "ada", apron.MessageParams{Body: apron.Body{Text: "No "}})
		synctest.Wait()
		select {
		case a := <-answers:
			t.Fatalf("answered by %+v", a)
		default:
		}
		post(t, c, "ada", apron.MessageParams{Body: apron.Body{Text: " No"}, ReplyTo: apron.MessageRef{MessageID: q}})
		if a := <-answers; a.Choice != "no" || a.From.UserID != "ada" || a.Message.Body.Text != " No" {
			t.Fatalf("answer %+v", a)
		}

		answers = ask(bot.AskOptions{Choices: []string{"👍", "👎"}})
		q = question()
		conn, err := c.server.Local(server.LocalOptions{User: apron.User{UserID: "bob"}})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := conn.Call(ctx, "reactions", &apron.ReactionsParams{MessageID: q, Emojis: []string{"🎉", "👎"}}); err != nil {
			t.Fatal(err)
		}
		if a := <-answers; a.Choice != "👎" || a.From.UserID != "bob" || a.Message.MessageID != 0 {
			t.Fatalf("answer %+v", a)
		}

		answers = ask(bot.AskOptions{})
		q = question()
		post(t, c, "ada", apron.MessageParams{Body: apron.Body{Text: "whenever"}, ReplyTo: apron.MessageRef{MessageID: q}})
		if a := <-answers; a.Choice != "" || a.Message.Body.Text != "whenever" {
			t.Fatalf("answer %+v", a)
		}

		if _, err := agent.Ask(ctx, apron.MessageParams{}, bot.AskOptions{Choices: []string{""}}); !errors.Is(err, bot.ErrNoChoice) {
			t.Fatalf("an empty choice: %v", err)
		}
		short, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		if _, err := agent.Ask(short, apron.MessageParams{Body: apron.Body{Text: "Anyone?"}}, bot.AskOptions{}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Ask with no answer: %v", err)
		}
	})
}
