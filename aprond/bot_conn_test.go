package aprond

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
)

// A bot's connection in package apron/server's terms makes requests with
// package apron's params and results, as the bot, and stays signed in as
// it.
func TestBotConn(t *testing.T) {
	var bot *Bot
	_, httpServer := newTestServer(t, extensionConfig(testExtension{"helper", func(r *Registrar) error {
		var err error
		bot, err = r.Bot("helper", BotOptions{Name: "Helper"})
		return err
	}}))
	c := dialTestClient(t, httpServer)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, err := bot.Conn()
	if err != nil {
		t.Fatal(err)
	}
	if conn.Identity().UserID != "helper" {
		t.Fatalf("Conn signed in as %q", conn.Identity().UserID)
	}
	posted, err := callResult[apron.MessageResult](ctx, conn.Call, "message", apron.MessageParams{
		RoomID: "general",
		Body:   apron.Body{Text: "**hi** @" + c.userID, Format: apron.Markdown, Mentions: []string{c.userID}},
		Ext:    apron.Ext{}.With("helper", map[string]any{"n": 1}),
	})
	if err != nil || posted.MessageID == 0 {
		t.Fatalf("Post = %+v, %v", posted, err)
	}
	if got := notificationParams(t, c.read(t), "message"); got["message_id"] != posted.MessageID.String() {
		t.Fatalf("guest got %#v", got)
	}
	if _, err := conn.Call(ctx, "message", apron.MessageParams{RoomID: "nowhere", Body: apron.Body{Text: "x"}}); !errors.Is(err, ErrInvalidParams) {
		t.Fatalf("Post to no room: %v", err)
	}
	if _, err := conn.Call(ctx, "auth", map[string]any{"scheme": "guest"}); !errors.Is(err, ErrDenied) {
		t.Fatalf("auth on a bot's connection: %v", err)
	}
	if _, err := conn.Call(ctx, "command", apron.CommandParams{RoomID: "general", Body: apron.Body{Text: "/help"}}); err != nil {
		t.Fatalf("/help: %v", err)
	}

	page, err := callResult[apron.HistoryResult](ctx, conn.Call, "history", apron.HistoryParams{RoomID: "general", Limit: 10})
	if err != nil || len(page.Messages) != 1 {
		t.Fatalf("History = %+v, %v", page, err)
	}
	history, err := bot.History(ctx, "general", HistoryOptions{Limit: 10})
	if err != nil || len(history) != 1 {
		t.Fatalf("bot.History = %+v, %v", history, err)
	}
	m := history[0]
	if !reflect.DeepEqual(m, page.Messages[0]) || m.MessageID != posted.MessageID || m.Body.Text != "**hi** @"+c.userID ||
		m.Body.Format != apron.Markdown || !slices.Contains(m.Body.Mentions, c.userID) || string(m.Ext["helper"]) != `{"n":1}` {
		t.Fatalf("History has %#v, the page %#v", m, page.Messages[0])
	}
}
