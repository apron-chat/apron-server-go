# Agent tooling: design

Status: proposal. Phase 1 is implemented: `apron.Conn` and `apron.Dialer`,
`apron/feed`, the `apron/client` helpers and streaming, a `Bot` that runs on a
Feed (`Cursor`, `OnEvent`, `Live`, `React`, `MarkRead`, `Typing`, `Ask`), and
`apron.Message.IsNew`, `Mentions`, and `RepliesTo`. The rest is not implemented
yet. This is the public API that
apron-server-go should end up with, so that agents and the tools around them,
such as a CLI with state, an MCP server, and bots owned by people, can be
built on it. The end-user tools at the bottom (`aproncli inbox`, `wait`) show
what the API is for. They come after it.

Breaking changes are fine when they improve the public API: this design
prefers one clear way to do each thing over keeping old names as aliases.

MCP is not part of the library or of aprond: no importable package imports an
MCP SDK, and aprond does not serve MCP. The library offers what an MCP server is made of instead: a
transport-neutral set of tools with JSON Schemas (`apron/tools`), and
OAuth-protected HTTP routes in aprond (`Registrar.Resource`). Anyone can then
wrap these in the MCP SDK they choose, or hand them to a model's tool use
directly, in a few dozen lines ([Building an MCP server](#building-an-mcp-server)).
`examples/mcp` is the tested reference: a `main` package on the official Go MCP
SDK, which only that example imports.

## Scenarios

| ID | Scenario | Built on |
|----|----------|----------|
| S1 | A program resumes where its last run left off, across every room it joined, with nothing skipped or delivered twice. | `apron/feed` |
| S2 | A program blocks until something needs it, such as a mention, a reply, or any message in one thread. | `apron/feed` |
| S3 | A bot catches up on what it missed while disconnected, and tells catch-up from live messages. | `apron/bot` + `apron/feed` |
| S4 | An agent streams output, such as text or a terminal, into a message as it is produced. | `apron/client` |
| S5 | An agent acknowledges with reactions, typing, and read cursors. | `apron/client`, `apron/bot` |
| S6 | An agent asks a person a question and waits for the answer. | `apron/bot` |
| S7 | Someone builds an MCP server, or gives a model tools, that act on an Apron server: over stdio through any client, or over HTTP in their own aprond, signed in with aprond's OAuth. | `apron/tools`, `aprond` |
| S8 | A person creates an agent account they own, limited to some rooms, and issues or revokes its tokens. | `aprond`, draft `ext:bots` |

## Package layout

```
apron/          the protocol's vocabulary   + Conn and Dialer (was bot.Conn, bot.Dialer); Message.IsNew, Mentions, RepliesTo
apron/client    one network connection      + React, Activity; StreamAppend, StreamTerminal on any apron.Conn
apron/feed      NEW: the log of every joined room, resumable and gap-free across reconnects; Cursor
apron/bot       handlers, now on a Feed     + Options.Cursor, OnEvent, Live, React, MarkRead, Typing, Ask
apron/tools     NEW: tools for agents (rooms, history, inbox, ack, wait, post, …) with JSON Schemas; no transport
aprond          + Registrar.Resource (OAuth-protected HTTP), Caller.Conn, KV.Cursor, owned bots (Server.CreateBot)
```

No package imports an MCP SDK, or any model's SDK.

The dependencies go one way: `apron` ← `feed` ← `bot`, and `feed` ← `tools`,
with `client` beside them. `feed`, `bot`, and `tools` depend only on the
`apron.Conn` interface, opened by an `apron.Dialer`, and never on `client`. So
they work both on a network connection and on an in-process `server.Local`, and
`bot` keeps importing no transport. One dialer serves them all:

```go
// in package apron
type Conn interface {
	Call(ctx context.Context, method string, params any) (jsontext.Value, error)
	Notify(ctx context.Context, method string, params any) error
	Identity() User
	UserID() string
	Done() <-chan struct{}
	Close() error
}
type Dialer func(ctx context.Context, onFrame func(Frame)) (Conn, error)
```

```go
dial := func(ctx context.Context, onFrame func(apron.Frame)) (apron.Conn, error) {
	return client.Dial(ctx, url, auth, client.OnFrame(onFrame))
}
b, err := bot.Start(dial, bot.Options{ /* … */ })
f, err := feed.Open(ctx, dial, feed.Options{ /* … */ })
```

---

## `apron/client`: typed helpers and streaming (S4, S5)

Each helper wraps a request that `Call` or `Notify` can already send. They
follow the package's one-method-per-request style; the conveniences that take a
message (`MarkRead(m)`, `Typing(room, d)`) are on `bot.Bot`.

```go
// React replaces the caller's whole set of emoji on a message (§4.7).
func (c *Conn) React(ctx context.Context, p apron.ReactionsParams) error

// Activity sends an activity notification (§4.6): typing, a read cursor, or both.
func (c *Conn) Activity(ctx context.Context, p apron.ActivityParams) error
```

Streaming posts a message with an `append` or `terminal` embed, then `PUT`s the
content to the `write_url` the result returns (§4.8.3, §4.8.5, §4.8.6). The
functions take any `apron.Conn`, so a bot streams on an in-process connection
too. A `*client.Conn` writes with its `HTTPClient` option's client, and any
other connection with `http.DefaultClient`. `ctx` bounds the whole write, up to
and including `Close`.

```go
func StreamAppend(ctx context.Context, conn apron.Conn, p apron.MessageParams) (*LiveWriter, error)
func StreamTerminal(ctx context.Context, conn apron.Conn, p apron.MessageParams, title string) (*LiveWriter, error)

type LiveWriter struct {
	MessageID apron.LogID
	EmbedID   string
	// …
}
func (w *LiveWriter) Write(p []byte) (int, error) // fails once the server ended the write
func (w *LiveWriter) Close() error                // ends the text; the server's reason if the write failed

var ErrNoEmbed error // the server reserved no write: it lacks embed:append or embed:terminal
```

```go
conn, err := b.Conn() // or a *client.Conn
if err != nil {
	return err
}
w, err := client.StreamAppend(ctx, conn, apron.MessageParams{
	RoomID:  m.RoomID,
	ReplyTo: m.Ref(),
	Body:    apron.Body{Text: "Thinking…\n\n", Format: apron.Markdown},
})
if err != nil {
	return err
}
for chunk := range model.Stream(ctx, prompt) {
	io.WriteString(w, chunk)
}
return w.Close()
```

---

## `apron/feed`: resumable, gap-free log (S1, S2)

A Feed reads the log of every room the user joined: `history` with no
`room_id`, from `after` the Cursor's place, then live records as they arrive.
It holds back the live ones while it reads, as §4.3.5 says, and opens its
connection again when it ends, picking up from the last record it yielded. This
generalizes what `aproncli tail` does today for one room.

```go
package feed

// Cursor keeps a Feed's place: the log_id of the last record its reader
// acknowledged. A Feed loads it once, when it opens, and saves it on Ack.
type Cursor interface {
	Load(ctx context.Context) (apron.LogID, error) // 0: none saved yet
	Save(ctx context.Context, id apron.LogID) error
}

func File(path string) Cursor // atomic rename, mode 0600, makes the directory
type Memory struct{ /* … */ } // in memory; the zero Memory holds no place

type Start int

const (
	Now       Start = iota // after the latest record as the Feed connects
	Beginning              // the oldest record the server retains
)

type Options struct {
	Cursor   Cursor      // where the Feed starts, and what Ack saves; nil is a new Memory
	From     Start       // where it starts when Cursor holds no place yet
	Frames   bool        // also yield frames with no record (notices, activity, status, …) and every room_update
	OnError  func(error) // errors the Feed recovers from and retries: failed dials, failed history pages
	PageSize int         // records per history request; 0 is the server's default
}

func Open(ctx context.Context, dial apron.Dialer, o Options) (*Feed, error)

// Event is one logged record, a gap the Feed cannot fill, or (with
// Options.Frames) a frame that carries no record.
type Event struct {
	apron.Record       // LogID, and one of Room, Message, Membership, Reactions
	// Live is false for a record read from history during a catch-up, at
	// open or after a reconnect, and true for one that arrived as it happened.
	Live bool
	// Gap, when set, says that records from Gap.From to Gap.To are gone:
	// retention discarded them before the Feed could read them (§4.3.5).
	// Its LogID is Gap.To, so that Ack moves past it.
	Gap *Gap
	// Frame, when set, is a live frame with no record; its LogID is 0.
	Frame apron.Frame
}

// Events yields each record once, in log_id order, catching up first and
// then live, across reconnects, until ctx is done or the Feed cannot go on.
func (f *Feed) Events(ctx context.Context) iter.Seq2[Event, error]

// Next is Events one at a time, for a caller that polls with a deadline,
// such as a tool that waits. Its error is ctx's, apron.ErrClosed once the
// Feed is closed, or why it cannot go on: a Dialer's that wraps
// apron.ErrClosed, or an error reply to signing in other than
// retry_after, such as denied. When the server ends a connection, it
// waits a second before opening another; other failures to connect, and
// failed history pages, go to OnError and are retried, waiting from one
// second up to a minute, or as long as a retry_after asks.
func (f *Feed) Next(ctx context.Context) (Event, error)

// Ack saves id as the place to start from next time: the reader has
// handled everything up to it. An id at or below the saved one is a no-op.
// A Feed never acks on its own, so a crash delivers again rather than drops.
func (f *Feed) Ack(ctx context.Context, id apron.LogID) error

func (f *Feed) Conn() (apron.Conn, error) // the current connection, to post replies on
func (f *Feed) Close() error
```

How it reads: as each connection opens, the Feed takes the latest `log_id` of
the user's rooms (H) from a one-record `history` page, and holds back the live
records that arrive. It then pages forward from its place to H, and after that
yields the held-back records above H, as §4.3.5 recovers a room. A reader that
falls more than 4096 live records behind has its connection closed, and the
next one catches up from history.

S1: everything since the last run.

```go
f, err := feed.Open(ctx, dial, feed.Options{Cursor: feed.File(statePath)})
if err != nil {
	return err
}
defer f.Close()
for ev, err := range f.Events(ctx) {
	if err != nil {
		return err
	}
	if m := ev.Message; m != nil && m.IsNew() {
		handle(m)
	}
	f.Ack(ctx, ev.LogID)
}
```

S2: block until something mentions me. The pieces are `feed.Next` and a
predicate. The predicates live in package `apron` because every layer needs
them:

```go
// in package apron
func (m Message) IsNew() bool                    // first snapshot, not deleted, not a notice
func (m Message) Mentions(userID string) bool    // in body.mentions
func (m Message) RepliesTo(ids ...LogID) bool    // reply_to among ids
```

```go
wait, cancel := context.WithTimeout(ctx, 10*time.Minute)
defer cancel()
for {
	ev, err := f.Next(wait)
	if err != nil {
		return err // context.DeadlineExceeded on timeout
	}
	if m := ev.Message; m != nil && m.IsNew() && m.Mentions(me) {
		return emit(m)
	}
}
```

What a Feed does not see: rooms the user has not joined. A mention in a public
room the agent never joined reaches it only through a webhook with the
`mentions` trigger (bot recipe, open question 1).

---

## `apron/bot`: a Bot on a Feed (S3, S5, S6)

A Bot always runs on a Feed. When its connection opens again, `OnMessage` first
gets the messages it missed, from history, then the live ones; before, a Bot
dropped what arrived while it was away. With a `Cursor` that lasts, such as a
`feed.File`, it also picks up after a restart. Without one it starts from now
and keeps its place in memory. The Bot saves the Cursor as its handlers return,
at most every 100 records and whenever it has nothing left to handle, so
delivery is at least once.

```go
type Options struct {
	OnMessage func(ctx context.Context, b *Bot, m apron.Message) // messages and notices, not its own
	OnEvent   func(ctx context.Context, b *Bot, ev feed.Event)   // the other records: rooms, memberships, reactions, gaps
	OnFrame   func(ctx context.Context, b *Bot, f apron.Frame)   // frames that are neither, such as room_update and activity
	OnError   func(ctx context.Context, b *Bot, err error)       // errors it recovers from (dials, history, Cursor saves), then the one that stops it
	Cursor    feed.Cursor                                        // where it starts, and where it saves its place; nil starts from now
}

// Done is closed once the Bot has stopped: by Close, or because the server
// will not have it again. Err is then why: nil after Close.
func (b *Bot) Done() <-chan struct{}
func (b *Bot) Err() error

// Live reports whether m arrived as the bot ran, not from a catch-up:
// a bot reacts with 👀, or types, only to live messages (bot recipe, step 3).
func (b *Bot) Live(m apron.Message) bool

func (b *Bot) React(ctx context.Context, m apron.Message, emojis ...string) error
func (b *Bot) MarkRead(ctx context.Context, m apron.Message) error
func (b *Bot) Typing(ctx context.Context, roomID string, d time.Duration) error
```

All handlers run one at a time on one goroutine, in one order: the records the
Bot catches up on, then live records and frames in the order they arrived. The
Bot reads frames through its Feed (`Options.Frames`), and a connection's last
frames, such as the error that ended it, come before the next connection's,
unless they arrive only after the next one opened (as when a request reopens it
at once). A
handler that blocks for a long time makes the Bot fall behind. It then opens
its connection again and catches up on the records it missed, but not on
notices or other frames. So slow work, `Ask` included, belongs on a goroutine
of its own.

A program that runs a bot until it fails waits on `Done`:

```go
<-b.Done()
if err := b.Err(); err != nil {
	log.Fatal(err) // such as a revoked token
}
```

Bot has no streaming methods of its own, since `bot` must not import `client`.
It streams with `client.StreamAppend(ctx, conn, …)` on `b.Conn()`.

```go
b, err := bot.Start(dial, bot.Options{
	Cursor: feed.File(statePath),
	OnMessage: func(ctx context.Context, b *bot.Bot, m apron.Message) {
		if !b.Mentioned(m) {
			return
		}
		if b.Live(m) {
			b.React(ctx, m, "👀")
		}
		go answer(b, m) // slow work off the handler goroutine
	},
})
```

Asking a person (S6). The API does not change when the protocol's `actions`
embed (Appendix C.3) lands. Until then, `Ask` posts the question with the
choices spelled out, and takes the first reply to it, or a reaction whose emoji
is a choice, from someone in `From`:

```go
type AskOptions struct {
	Choices []string // such as "yes", "no"; empty takes any reply as the answer
	From    []string // user_ids allowed to answer; empty is anyone but bots
}
type Answer struct {
	Choice  string        // one of Choices, or "" for free text
	Message apron.Message // the reply; the zero Message for a reaction
	From    apron.User
}

// Ask posts p, with "Reply with one of: …" appended when there are
// choices, and waits until someone answers it, or ctx is done. A reply
// matches a choice whatever its case and surrounding space. Only what
// arrives after the question counts.
func (b *Bot) Ask(ctx context.Context, p apron.MessageParams, o AskOptions) (Answer, error)
```

```go
ans, err := b.Ask(ctx, apron.MessageParams{RoomID: "ops", Body: apron.Body{Text: "Deploy v1.2 to prod?"}},
	bot.AskOptions{Choices: []string{"yes", "no"}, From: []string{"alice"}})
```

---

## `apron/tools`: tools for agents (S7)

A set of tools that act on an Apron server through a Feed: its connection for
actions, and the Feed itself for `inbox`, `ack`, and `wait`. Each tool has a
name, a description written for a model, and a JSON Schema of its input, which
is what MCP, Claude's tool use, and other function-calling APIs all take. The
package knows no transport: a program wraps a Set in whatever serves it.

```go
package tools

// Names of the tools a Set offers.
const (
	Rooms    = "rooms"     // list rooms: joined, or all visible
	History  = "history"   // a room's latest messages, or those before a message_id
	Inbox    = "inbox"     // what is new since the Feed's place, up to a limit
	Ack      = "ack"       // save the place an inbox returned (Feed.Ack)
	Wait     = "wait"      // block up to a timeout for a mention, a reply, a room, or a thread
	Post     = "post"      // post: markdown, reply_to
	React    = "react"
	MarkRead = "mark_read"
	Join     = "join"
	Leave    = "leave"
)

type Tool struct {
	Name        string
	Description string         // for a model: what it does, and when to use it
	InputSchema jsontext.Value // JSON Schema (2020-12) of its input, an object
	ReadOnly    bool           // changes nothing on the server
}

type Options struct {
	// Only offers just these tools, by name; nil offers them all.
	Only []string
	// ReadOnly offers only the tools that change nothing.
	ReadOnly bool
	// MaxWait bounds wait's timeout; zero is 10 minutes.
	MaxWait time.Duration
}

// New returns the tools that act on f.
func New(f *feed.Feed, o Options) *Set

func (s *Set) Tools() []Tool

// Call runs the tool named name on input, a JSON object that its
// InputSchema accepts, and returns its output, a JSON object. An *Error is
// the tool's failure, for the model to read and act on, such as a room it
// cannot post to. Any other error is the program's, such as a closed Feed.
func (s *Set) Call(ctx context.Context, name string, input jsontext.Value) (jsontext.Value, error)

// Error is a tool's failure. Its Message is written for a model.
type Error struct {
	Code    string // the protocol's error code, such as "denied", or "invalid_input"
	Message string
}
```

Outputs are JSON whose fields do not depend on how a client renders them:
messages carry `message_id`, `log_id`, `room_id`, `from`, `text`, and
`reply_to`. `inbox` returns `{events, next_log_id}`, and `ack` takes that
`next_log_id`.

```go
f, err := feed.Open(ctx, dial, feed.Options{Cursor: feed.File(statePath)})
if err != nil {
	return err
}
defer f.Close()
set := tools.New(f, tools.Options{ReadOnly: true})
out, err := set.Call(ctx, tools.History, jsontext.Value(`{"room_id":"ops","limit":20}`))
```

---

## `aprond`: OAuth-protected routes and owned bots (S7, S8)

### Protected resources

`Registrar.Handle` serves plain HTTP. `Registrar.Resource` serves a route that
clients reach with aprond's own OAuth tokens, such as an HTTP API of an
extension's, or an MCP endpoint that someone builds:

```go
// Resource serves handler at path as an OAuth protected resource (RFC
// 9728): aprond serves its metadata at
// /.well-known/oauth-protected-resource<path>, takes <origin><path> as a
// `resource` at /oauth/authorize and /oauth/token, and calls handler only
// for a request with a valid `Authorization: Bearer` token issued for it.
// Any other request gets 401 with WWW-Authenticate naming the metadata.
func (r *Registrar) Resource(path string, handler func(w http.ResponseWriter, r *http.Request, c *Caller))

// Caller is who presented the token.
type Caller struct{ /* … */ }
func (c *Caller) User() User
// Conn opens an in-process connection signed in as the caller, on the
// session that the token signs in: it ends when the token does, and the
// caller's scope and roles apply. It is the only way an extension acts as
// a person, and only with that person's token.
func (c *Caller) Conn(ctx context.Context, onFrame func(apron.Frame)) (*server.Local, error)
```

```go
// Cursor is a feed.Cursor kept in the extension's Store under key, such as
// one per user, for a Feed that an extension keeps for someone.
func (kv KV) Cursor(key string) feed.Cursor
```

The authorization server's metadata can also offer what OAuth clients that
register themselves look for, MCP clients among them. All of this is opt-in,
and aprond's defaults are unchanged:

- `client_id_metadata_document_supported: true`. aprond already accepts any
  `client_id`, so this only says so.
- With `Config.OAuth.Registration`, a `registration_endpoint` that registers
  public clients (RFC 7591) by echoing them back, since no client secret is
  ever kept.

### Owned bots

Today every bot belongs to an extension and is made in `Init`. An owned bot
belongs to a person instead: they make it, scope it, and hold its tokens. The
user object shows its owner, so that clients can say "Alice's agent".

```go
// CreateBot makes a bot that the person owner owns. It is refused unless
// owner may own another (Config.Bots).
func (s *Server) CreateBot(ctx context.Context, owner, userID string, o BotOptions) (*Bot, error)
func (s *Server) OwnedBots(owner string) []User
func (s *Server) DeleteBot(ctx context.Context, userID string) error // revokes its tokens

type BotsConfig struct {
	MaxPerOwner int           // 0: people may not own bots (the default)
	Role        string        // the role that may, such as "member"; "" is any account but guests
	MaxLifetime time.Duration // bounds IssueToken's Lifetime for owned bots
}
```

Clients reach it through a draft extension, `ext:bots`, which the protocol
repository should take up first (see the decision on L4 in the PR):

```jsonc
// ->
{"method": "bots.create", "id": "c1", "params": {"user_id": "alice-agent", "name": "Alice's agent", "scope": {"rooms": ["ops"], "threads": true}}}
// <-
{"id": "c1", "result": {"bot": {"user_id": "alice-agent", "name": "Alice's agent", "roles": ["bot"], "ext": {"owner": "alice"}}}}

// ->
{"method": "bots.issue_token", "id": "c2", "params": {"user_id": "alice-agent", "name": "laptop", "lifetime": 2592000}}
// <-
{"id": "c2", "result": {"token_id": "st_…", "token": "apron_service_…", "expires": "2027-01-08T00:00:00Z"}}
```

The other methods are `bots.list`, `bots.revoke_token`, `bots.set_scope`, and
`bots.delete`. They come with commands too: `/bot new`, `/bot token`, `/bot
revoke`, `/bot scope`, `/bot delete`.

---

## End-user tools (later)

These are not part of this refactor. They show how the API composes.

```sh
aproncli inbox --json                 # feed.File($XDG_STATE_HOME/aproncli/<server>-<user>.cursor), Next until caught up
aproncli ack 1733750400123            # Feed.Ack
aproncli wait --mention-me --timeout 10m   # Feed.Next + Message.Mentions; exit 0, or 3 on timeout
aproncli message --stream < build.log      # client.StreamAppend
```

## Building an MCP server

These are sketches of what someone writes in their own program, with the
official Go MCP SDK (`github.com/modelcontextprotocol/go-sdk`).

`examples/mcp` will be the tested reference for the stdio one, once
`apron/tools` exists. It is a `main` package like every example, so the SDK
joins `go.mod` as a requirement, but no importable package imports it, and
a program that imports the library builds none of it. `TestBoundary` keeps
it out of `apron/`. Its test runs it against `aprondtest`, through an
`initialize`, `tools/list`, and a `tools/call`.

Over stdio, against any Apron server:

```go
set := tools.New(f, tools.Options{})
srv := mcp.NewServer(&mcp.Implementation{Name: "apron", Version: "v1"}, nil)
for _, t := range set.Tools() {
	srv.AddTool(&mcp.Tool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			out, err := set.Call(ctx, t.Name, jsontext.Value(req.Params.Arguments))
			if e, ok := errors.AsType[*tools.Error](err); ok {
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: e.Message}}}, nil
			}
			if err != nil {
				return nil, err
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(out)}}}, nil
		})
}
return srv.Run(ctx, &mcp.StdioTransport{})
```

Over HTTP, in their own aprond, where each MCP client signs in through aprond's
OAuth and acts as that person:

```go
func (x *MCP) Init(r *aprond.Registrar) error {
	r.Resource("/mcp", func(w http.ResponseWriter, req *http.Request, c *aprond.Caller) {
		f, err := feed.Open(req.Context(), func(ctx context.Context, onFrame func(apron.Frame)) (apron.Conn, error) {
			return c.Conn(ctx, onFrame)
		}, feed.Options{Cursor: r.Store().Cursor("mcp/" + c.User().ID)})
		// …
		mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return newServer(tools.New(f, tools.Options{})) }, nil).ServeHTTP(w, req)
	})
	return nil
}
```

The same Set serves a model's tool use directly, with no MCP in between: pass
each `Tool`'s name, description, and `InputSchema` as a tool definition, and
answer each tool call with `Set.Call`.

## Protocol questions that stay upstream

- **Buttons** (Appendix C.3). `Bot.Ask` uses replies and reactions until the
  `actions` embed lands.
- **Mentions in rooms not joined** (bot recipe, open question 1). A Feed
  cannot see them.
- **Stopping a long answer** (bot recipe, open question 12). `LiveWriter`
  would gain `Stopped() <-chan struct{}`.
- **Bot state on the server** (bot recipe, open question 7). An extension
  keeps a cursor in its Store (`KV.Cursor`). A network client keeps a
  `feed.File`.
