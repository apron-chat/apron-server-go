// Package bot runs bots: users of a server's that read what it sends them
// and answer, such as a bot that replies when someone mentions it, or an
// agent that picks up where it left off. A bot works on any connection an
// [apron.Dialer] opens, and imports only packages apron and apron/feed: in
// the same program as a server, on an in-process connection
// (server.Server.Local), signed in from the start, whose requests take a
// network client's path, so the backend checks, delivers, and limits them
// as anyone's; or on a network connection to any Apron server.
//
// A [Bot] reads the log of every room it joined with a [feed.Feed], so
// that it misses nothing while its connection opens again, and, with a
// Cursor, nothing between runs either. It makes typed requests
// ([Bot.Post], [Bot.Reply], [Bot.React], [Bot.MarkRead], [Bot.Typing],
// [Bot.Command], [Bot.Join], [Bot.History], [Bot.Ask], and the raw
// [Bot.Call]), and hands what it receives to its handlers. On a server in
// the same program:
//
//	echo, err := bot.Start(func(_ context.Context, onFrame func(apron.Frame)) (apron.Conn, error) {
//		return srv.Local(server.LocalOptions{User: apron.User{UserID: "echo", Name: "Echo"}, OnFrame: onFrame})
//	}, bot.Options{
//		OnMessage: func(ctx context.Context, b *bot.Bot, m apron.Message) {
//			if b.Mentioned(m) {
//				b.Reply(ctx, m, "You said: "+m.Body.Text)
//			}
//		},
//	})
//
// The Dialer says who the bot asks to be, and the server may make it
// another user as its connection opens, such as one with a user_id of the
// backend's own, or the name it asked for normalized (server.Local):
// [Bot.User] is who it is, and what tells its own messages from others'
// and its mentions. A message that names the bot only in its text, as
// people who type @echo or "echo:" on a client that sends no mentions do,
// is [Bot.Addressed].
//
// A handler may make requests, such as a reply, and wait for their
// results, which never wait behind the frames it has yet to handle; see
// Options.OnMessage.
package bot

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/feed"
)

// call sends a request on conn, and decodes its result.
func call[T any](ctx context.Context, conn apron.Conn, method string, params any) (T, error) {
	var result T
	raw, err := conn.Call(ctx, method, params)
	if err != nil {
		return result, err
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return result, err
	}
	return result, nil
}

// Options configure a Bot.
type Options struct {
	// OnMessage, if set, gets each message the bot receives that is not
	// its own (§3.5): new messages, their edits and deletions, and
	// notices, one at a time, on a goroutine of the Bot's own, with a
	// context that Close cancels. Those it missed while its connection
	// opened again, or, with a Cursor, since its last run, come first, in
	// log order; Live tells them from those that arrive as it runs.
	//
	// Every handler gets what the bot reads in one order: the records it
	// catches up on, then the live records and the frames as they
	// arrived among them.
	//
	// It may make requests, such as Reply, and wait for their results.
	// What arrives meanwhile waits for it to return, which keeps it in
	// order: a handler that waits so long that more piles up than the Bot
	// holds has the Bot open its connection again, and catch up on the
	// records from history, though not on notices and other frames. So a
	// handler waits only for what the server answers promptly, such as a
	// reply; one that waits on anything else, such as another service, a
	// person (Ask), or a server that answers later (server.Reply.Later)
	// after a slow upstream, does it on a goroutine of its own, and gives
	// up the order of what it sends after.
	OnMessage func(ctx context.Context, b *Bot, m apron.Message)
	// OnEvent, if set, gets every other record the bot reads, as
	// OnMessage does: rooms, memberships, and reactions, and the gaps
	// that history no longer covers (feed.Event.Gap).
	OnEvent func(ctx context.Context, b *Bot, ev feed.Event)
	// OnFrame, if set, gets every frame the bot receives that is neither
	// a record nor a notice, as OnMessage does: the server frame of each
	// connection, and notifications, such as room_update, activity, and
	// errors about the connection.
	OnFrame func(ctx context.Context, b *Bot, f apron.Frame)
	// OnError, if set, gets each error the bot recovers from, as the
	// other handlers get what they do: a connection that failed to open,
	// which it opens again, waiting longer each time; a page of history
	// that failed, which it reads again; and a Cursor that failed to
	// save, which it tries again with the next record it handles. Last, it gets the
	// error that stops the bot, if one does (Err).
	OnError func(ctx context.Context, b *Bot, err error)
	// Cursor is where the bot starts, and where it saves how far it has
	// handled the log, as each handler returns: with one that lasts, such
	// as a feed.File, a bot picks up after a restart where it left off.
	// Nil starts from now, and keeps its place only for as long as it
	// runs.
	Cursor feed.Cursor
}

// Bot is a bot: a user of the server's, on a connection the Bot keeps
// open, which it opens again when the server ends it, such as after a
// sign-out or when a handler falls behind. It runs until Close, or until
// the server will not have it again (Done, Err). Its methods are safe for
// concurrent use.
type Bot struct {
	options Options
	feed    *feed.Feed
	ctx     context.Context
	cancel  context.CancelFunc

	// mu guards conn, the connection last opened.
	mu   sync.Mutex
	conn apron.Conn

	// queue takes what the feed reads to the goroutine that hands it to
	// the handlers.
	queue chan item
	// stopped is closed once the Bot stopped, with err set: nil after
	// Close.
	stopping sync.Once
	stopped  chan struct{}
	err      error
	// caughtUp is the log_id of the last record from history the
	// handlers got, which tells Live.
	caughtUp atomic.Int64

	asking  sync.Mutex
	waiters map[*waiter]struct{}
}

// item is an event the feed read, or an error: one it recovered from, or,
// fatal, the one that stops the Bot.
type item struct {
	ev    feed.Event
	err   error
	fatal bool
}

// queueSize is how many events wait for the handlers before the bot falls
// behind.
const queueSize = 1024

// ackEvery is how many records the handlers get between saves of the
// Cursor, at most.
const ackEvery = 100

// Start starts a bot on the connections dial opens, and returns once its
// first connection is open, or the error of opening it, or the Cursor's.
func Start(dial apron.Dialer, options Options) (*Bot, error) {
	b := &Bot{
		options: options,
		queue:   make(chan item, queueSize),
		stopped: make(chan struct{}),
		waiters: map[*waiter]struct{}{},
	}
	b.ctx, b.cancel = context.WithCancel(context.Background())
	f, err := feed.Open(b.ctx, func(ctx context.Context, onFrame func(apron.Frame)) (apron.Conn, error) {
		conn, err := dial(ctx, onFrame)
		if err == nil {
			b.mu.Lock()
			b.conn = conn
			b.mu.Unlock()
		}
		return conn, err
	}, feed.Options{Cursor: options.Cursor, Frames: true, OnError: func(err error) { b.push(item{err: err}) }})
	if err != nil {
		b.cancel()
		return nil, err
	}
	b.feed = f
	go b.read()
	go b.dispatch()
	return b, nil
}

// push takes it to the handlers.
func (b *Bot) push(it item) bool {
	select {
	case b.queue <- it:
		return true
	case <-b.ctx.Done():
		return false
	}
}

// read takes what the feed reads to the handlers, and to Ask.
func (b *Bot) read() {
	for {
		ev, err := b.feed.Next(b.ctx)
		if err != nil {
			if b.ctx.Err() == nil {
				// The server will not have the bot again.
				b.push(item{err: err, fatal: true})
			}
			return
		}
		b.offer(ev)
		if !b.push(item{ev: ev}) {
			return
		}
	}
}

// dispatch hands what the feed reads to the handlers, one at a time, and
// saves the Cursor once they handled it.
func (b *Bot) dispatch() {
	var handled apron.LogID
	since := 0
	for {
		var it item
		select {
		case it = <-b.queue:
		case <-b.ctx.Done():
			return
		}
		switch {
		case it.err != nil:
			b.handleError(it.err)
			if it.fatal {
				b.stop(it.err)
				return
			}
		case it.ev.Frame != nil:
			b.handleFrame(it.ev.Frame)
		default:
			if b.ctx.Err() != nil {
				// Closed: what the handlers did not see, or saw with a
				// canceled context, is not saved as handled.
				return
			}
			b.handleEvent(it.ev)
			if b.ctx.Err() != nil {
				return
			}
			handled = it.ev.LogID
			if since++; since >= ackEvery || len(b.queue) == 0 {
				since = 0
				if err := b.feed.Ack(b.ctx, handled); err != nil {
					b.handleError(err)
				}
			}
		}
	}
}

func (b *Bot) handleError(err error) {
	if b.ctx.Err() == nil && b.options.OnError != nil {
		b.options.OnError(b.ctx, b, err)
	}
}

func (b *Bot) handleFrame(frame apron.Frame) {
	if b.ctx.Err() != nil {
		return
	}
	// Only the head is read of every frame, and the params only of
	// notices, in place.
	if head, err := frame.Head(); err == nil && head.ID == nil && head.Method == "message" && b.options.OnMessage != nil {
		var m apron.Message
		if json.Unmarshal(head.Params, &m) == nil {
			if m.From.UserID != b.UserID() {
				b.options.OnMessage(b.ctx, b, m)
			}
			return
		}
	}
	if b.options.OnFrame != nil {
		b.options.OnFrame(b.ctx, b, frame)
	}
}

func (b *Bot) handleEvent(ev feed.Event) {
	if !ev.Live && ev.Gap == nil {
		b.caughtUp.Store(int64(ev.LogID))
	}
	if b.ctx.Err() != nil {
		return
	}
	if m := ev.Message; m != nil {
		if b.options.OnMessage != nil && m.From.UserID != b.UserID() {
			b.options.OnMessage(b.ctx, b, *m)
		}
		return
	}
	if b.options.OnEvent != nil {
		b.options.OnEvent(b.ctx, b, ev)
	}
}

// Live reports whether m arrived as the bot ran, rather than from history
// as it caught up on what it missed: such as one a bot started with a
// Cursor answers, though not one from before it stopped. A notice is
// always live.
func (b *Bot) Live(m apron.Message) bool {
	return m.LogID == 0 || int64(m.LogID) > b.caughtUp.Load()
}

// Identity is who the bot is: its connection's user (Conn.Identity),
// which the server may have made another than the Dialer asked for as it
// opened, such as one with a user_id of its own, or the name normalized,
// and which a rename changes. While the bot opens its connection again,
// it is who the last one was. It is shared, and read only, as
// server.Conn.Identity's is: Clone it to change it.
func (b *Bot) Identity() apron.User {
	b.mu.Lock()
	conn := b.conn
	b.mu.Unlock()
	if conn == nil {
		return apron.User{}
	}
	return conn.Identity()
}

// UserID is the bot's user_id, its Identity's.
func (b *Bot) UserID() string { return b.Identity().UserID }

// Conn returns the bot's connection, opened again if it has ended. Once
// the Bot is closed, its error is apron.ErrClosed.
func (b *Bot) Conn() (apron.Conn, error) {
	return b.feed.Conn()
}

// Mentioned reports whether m is a new message from someone else that
// mentions the bot (§3.5.5): not an edit, a deletion, or a notice. Only
// body.mentions count; Addressed also takes the bot's name in the text.
func (b *Bot) Mentioned(m apron.Message) bool {
	self := b.UserID()
	return fresh(m, self) && m.Mentions(self)
}

// Addressed reports whether m is a new message from someone else meant
// for the bot: one that mentions it (Mentioned), or whose text addresses
// its name or its user_id as people do in plain text (Addresses), such as
// one from a client that sends no mentions, as a gateway's SSH or IRC
// users do. Not an edit, a deletion, or a notice.
func (b *Bot) Addressed(m apron.Message) bool {
	self := b.Identity()
	return fresh(m, self.UserID) && (slices.Contains(m.Body.Mentions, self.UserID) ||
		Addresses(m.Body.Text, self.Name) || Addresses(m.Body.Text, self.UserID))
}

// fresh reports whether m is a new message, with a body, from another
// than self.
func fresh(m apron.Message, self string) bool {
	return m.IsNew() && m.From.UserID != self && !m.Body.IsZero()
}

// Addresses reports whether text addresses name as people do in plain
// text: @name anywhere, not inside a word, as in "thanks @echo!" but not
// "me@echo"; or name followed by a colon or a comma at the start of the
// text, its leading whitespace aside, as in "echo: hi" or "Echo, hi". The
// name matches whatever its case, and whole: "@echoes" and "@echo-1" do
// not address echo, and neither does "@echo.org", though "ask @echo." does:
// a name followed by a period is whole when the period is not followed by
// what may be part of a name. An empty name is addressed by nothing.
func Addresses(text, name string) bool {
	if name == "" {
		return false
	}
	if rest, ok := cutPrefixFold(strings.TrimLeftFunc(text, unicode.IsSpace), name); ok && (strings.HasPrefix(rest, ":") || strings.HasPrefix(rest, ",")) {
		return true
	}
	for i := 0; i < len(text); i++ {
		if text[i] != '@' {
			continue
		}
		if before, _ := utf8.DecodeLastRuneInString(text[:i]); i > 0 && (inName(before) || before == '.' || before == '@') {
			continue
		}
		if rest, ok := cutPrefixFold(text[i+1:], name); ok && whole(rest) {
			return true
		}
	}
	return false
}

// inName reports whether r may be part of a name, so that a name followed
// by it goes on: a letter, a digit, '_', or '-'.
func inName(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-'
}

// whole reports whether a name followed by rest is whole: rest is empty,
// or starts with a rune that is not part of a name, a period too unless
// one is after it.
func whole(rest string) bool {
	if rest == "" {
		return true
	}
	next, size := utf8.DecodeRuneInString(rest)
	if next == '.' {
		after, _ := utf8.DecodeRuneInString(rest[size:])
		return rest[size:] == "" || !inName(after)
	}
	return !inName(next)
}

// cutPrefixFold returns s without prefix, matched whatever its case, and
// whether s starts with it.
func cutPrefixFold(s, prefix string) (string, bool) {
	for _, want := range prefix {
		got, size := utf8.DecodeRuneInString(s)
		if s == "" || !strings.EqualFold(string(got), string(want)) {
			return "", false
		}
		s = s[size:]
	}
	return s, true
}

// Call sends a request on the bot's connection (Conn.Call).
func (b *Bot) Call(ctx context.Context, method string, params any) (jsontext.Value, error) {
	conn, err := b.Conn()
	if err != nil {
		return nil, err
	}
	return conn.Call(ctx, method, params)
}

// Post posts a message (§3.5.1), and returns its result: the new
// message's message_id, unless the body was empty.
func (b *Bot) Post(ctx context.Context, p apron.MessageParams) (apron.MessageResult, error) {
	conn, err := b.Conn()
	if err != nil {
		return apron.MessageResult{}, err
	}
	return call[apron.MessageResult](ctx, conn, "message", p)
}

// Reply posts text in the room of the message to, as a reply to it
// (§3.5.4), or, for a notice, which has no message_id, after it.
func (b *Bot) Reply(ctx context.Context, to apron.Message, text string) (apron.MessageResult, error) {
	p := apron.MessageParams{RoomID: to.RoomID, Body: apron.Body{Text: text}}
	if to.MessageID != 0 {
		p.ReplyTo = to.Ref()
	}
	return b.Post(ctx, p)
}

// React sets the bot's emoji on m (§4.7), replacing those it set before:
// none clears them.
func (b *Bot) React(ctx context.Context, m apron.Message, emojis ...string) error {
	_, err := b.Call(ctx, "reactions", &apron.ReactionsParams{MessageID: m.MessageID, Emojis: emojis})
	return err
}

// MarkRead tells the server the bot has read m's room up to m (§4.6),
// which the server keeps across the bot's connections and runs.
func (b *Bot) MarkRead(ctx context.Context, m apron.Message) error {
	return b.notify(ctx, &apron.ActivityParams{RoomID: m.RoomID, ReadMessageID: m.MessageID})
}

// Typing shows the bot as typing in the room for d (§4.6), rounded up to
// whole seconds; 0 stops it.
func (b *Bot) Typing(ctx context.Context, roomID string, d time.Duration) error {
	return b.notify(ctx, &apron.ActivityParams{RoomID: roomID, Typing: apron.TypingFor(d)})
}

func (b *Bot) notify(ctx context.Context, p *apron.ActivityParams) error {
	conn, err := b.Conn()
	if err != nil {
		return err
	}
	return conn.Notify(ctx, "activity", p)
}

// Command runs a command (§4.1), whose body.text is the command line. Its
// replies come before its result, as notifications.
func (b *Bot) Command(ctx context.Context, p apron.CommandParams) (apron.CommandResult, error) {
	conn, err := b.Conn()
	if err != nil {
		return apron.CommandResult{}, err
	}
	return call[apron.CommandResult](ctx, conn, "command", p)
}

// Join joins the room (§4.2.2).
func (b *Bot) Join(ctx context.Context, roomID string) error {
	_, err := b.Call(ctx, "room_join", apron.RoomJoinParams{RoomID: roomID})
	return err
}

// History reads a page of a room's log, or of every room the connection
// receives (§4.3).
func (b *Bot) History(ctx context.Context, p apron.HistoryParams) (apron.HistoryResult, error) {
	conn, err := b.Conn()
	if err != nil {
		return apron.HistoryResult{}, err
	}
	return call[apron.HistoryResult](ctx, conn, "history", p)
}

// Close ends the bot's connection, and opens no other: the handlers get
// nothing more, and their context is canceled. It saves nothing more with
// the Cursor, and does not wait for a handler to return.
func (b *Bot) Close() error {
	b.stop(nil)
	return nil
}

// stop stops the Bot, the first time, for err.
func (b *Bot) stop(err error) {
	b.stopping.Do(func() {
		b.cancel()
		b.feed.Close()
		b.err = err
		close(b.stopped)
	})
}

// Done is closed once the Bot has stopped: by Close, or because the server
// will not have it again, as Err tells.
func (b *Bot) Done() <-chan struct{} { return b.stopped }

// Err is why the Bot stopped, once Done is closed: nil after Close, or
// the error that stopped it, such as a Dialer's that wraps
// apron.ErrClosed, or an error reply to signing in, such as error/denied
// for a revoked token. Before Done is closed, it is nil.
func (b *Bot) Err() error {
	select {
	case <-b.stopped:
		return b.err
	default:
		return nil
	}
}
