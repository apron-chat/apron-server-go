# Agent tooling: design

Status: proposal. Nothing here is implemented yet. This is the public API that
apron-server-go should end up with, so that agents and the tools around them,
such as a CLI with state, an MCP server, and bots owned by people, can be
built on it. The end-user tools at the bottom (`aproncli inbox`, `wait`,
`mcp`) show what the API is for. They come after it.

## Scenarios

| ID | Scenario | Built on |
|----|----------|----------|
| S1 | A program resumes where its last run left off, across every room it joined, with nothing skipped or delivered twice. | `apron/feed` |
| S2 | A program blocks until something needs it, such as a mention, a reply, or any message in one thread. | `apron/feed` |
| S3 | A bot catches up on what it missed while disconnected, and tells catch-up from live messages. | `apron/bot` + `apron/feed` |
| S4 | An agent streams output, such as text or a terminal, into a message as it is produced. | `apron/client` |
| S5 | An agent acknowledges with reactions, typing, and read cursors. | `apron/client`, `apron/bot` |
| S6 | An agent asks a person a question and waits for the answer. | `apron/bot` |
| S7 | Any MCP client uses an Apron server: over stdio through any client, or over HTTP served by aprond itself. | `apron/mcp`, `aprond/mcp` |
| S8 | A person creates an agent account they own, limited to some rooms, and issues or revokes its tokens. | `aprond`, draft `ext:bots` |

## Package layout

```
apron/          the protocol's vocabulary (unchanged)
apron/client    one network connection        + React, Activity, MarkRead, Typing, StreamAppend, StreamTerminal
apron/feed      NEW: the log of every joined room, resumable and gap-free across reconnects; Cursor
apron/bot       handlers on a reconnecting connection   + Options.Cursor (runs on a feed), Live, React, MarkRead, Ask
apron/mcp       NEW: MCP tools that act on any Apron connection; stdio and single-user HTTP
aprond          + Registrar.Resource (OAuth-protected HTTP), Caller.Conn, owned bots (Server.CreateBot)
aprond/mcp      NEW: an extension that serves apron/mcp at /mcp, signed in with aprond's own OAuth
```

The dependencies go one way: `apron` ← `feed` ← `bot` ← `mcp`, with
`client` beside them. `feed`, `bot`, and `mcp` depend only on the `bot.Conn`
interface, which moves down to `feed.Conn` (`bot.Conn` stays as an alias), and
never on `client`. So they work both on a network connection and on an
in-process `server.Local`, and `bot` keeps importing no transport.

---

## `apron/client`: typed helpers and streaming (S4, S5)

Pure additions. Each one wraps a request that `Call` or `Notify` can already
send.

```go
// Reactions replace the caller's whole set of emoji on a message (§4.7).
func (c *Conn) React(ctx context.Context, p apron.ReactionsParams) error

// Activity sends an activity notification (§4.6): typing, a read cursor, or both.
func (c *Conn) Activity(ctx context.Context, p apron.ActivityParams) error

// MarkRead moves the caller's read cursor in roomID forward to id.
func (c *Conn) MarkRead(ctx context.Context, roomID string, id apron.LogID) error

// Typing shows the caller as typing in roomID for d; 0 stops.
func (c *Conn) Typing(ctx context.Context, roomID string, d time.Duration) error
```

Streaming posts a message with an `append` or `terminal` embed, then `PUT`s the
content to the `write_url` the result returns (§4.8.3, §4.8.5). It uses the
`HTTPClient` option's client, and it mirrors `aprond.LiveWriter`:

```go
// StreamAppend posts p with an append embed after its text, and returns
// a writer whose bytes the server appends to the message as they arrive.
func (c *Conn) StreamAppend(ctx context.Context, p apron.MessageParams) (*LiveWriter, error)

// StreamTerminal posts p with a terminal embed titled title.
func (c *Conn) StreamTerminal(ctx context.Context, p apron.MessageParams, title string) (*LiveWriter, error)

type LiveWriter struct{ /* … */ }
func (w *LiveWriter) MessageID() apron.LogID
func (w *LiveWriter) Write(p []byte) (int, error) // ErrLiveTextEnded once the server ended it
func (w *LiveWriter) Close() error                // finishes the message
```

```go
w, err := conn.StreamAppend(ctx, apron.MessageParams{
	RoomID:  roomID,
	ReplyTo: m.Ref(),
	Body:    apron.Body{Text: "Thinking…", Format: apron.Markdown},
})
if err != nil {
	return err
}
defer w.Close()
for chunk := range model.Stream(ctx, prompt) {
	io.WriteString(w, chunk)
}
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

// Conn is a connection a Feed reads (formerly bot.Conn).
type Conn interface {
	Call(ctx context.Context, method string, params any) (jsontext.Value, error)
	Identity() apron.User
	UserID() string
	Done() <-chan struct{}
	Close() error
}

// Dialer opens a connection, handing what the server sends to onFrame
// (formerly bot.Dialer).
type Dialer func(ctx context.Context, onFrame func(apron.Frame)) (Conn, error)

// Cursor keeps a Feed's place: the log_id of the last record its reader
// acknowledged. A Feed loads it once, when it opens, and saves it on Ack.
type Cursor interface {
	Load(ctx context.Context) (apron.LogID, error) // 0: start from now
	Save(ctx context.Context, id apron.LogID) error
}

func File(path string) Cursor // atomic rename, mode 0600, makes the directory
type Memory struct{ /* … */ } // the zero Memory starts from now

type Options struct {
	// Cursor is where the Feed starts, and what Ack saves. Nil is a Memory.
	Cursor Cursor
	// From, when Cursor holds nothing yet: Now (the default) starts at the
	// latest log_id, so only what comes after; Beginning reads everything
	// retained.
	From Start
	// OnFrame gets every frame that is not a record, such as activity or
	// status, as client.OnFrame does.
	OnFrame func(apron.Frame)
}

func Open(ctx context.Context, dial Dialer, o Options) (*Feed, error)

// Event is one logged record, or a gap the Feed cannot fill.
type Event struct {
	apron.Record       // LogID, and one of Room, Message, Membership, Reactions
	// Live is false for a record read from history during a catch-up, at
	// open or after a reconnect, and true for one that arrived as it happened.
	Live bool
	// Gap, when set, says that records from Gap.From to Gap.To are gone:
	// retention discarded them before the Feed could read them (§4.3.5).
	Gap *Gap
}

// Events yields each record once, in log_id order, catching up first and
// then live, across reconnects, until ctx is done or the Feed cannot go on:
// the server denies auth, or is shut down.
func (f *Feed) Events(ctx context.Context) iter.Seq2[Event, error]

// Next is Events one at a time, for a caller that polls with a deadline,
// such as an MCP tool. It returns ctx's error when nothing came in time.
func (f *Feed) Next(ctx context.Context) (Event, error)

// Ack saves id as the place to start from next time: the reader has
// handled everything up to it. An id at or below the saved one is a no-op.
// A Feed never acks on its own, so a crash delivers again rather than drops.
func (f *Feed) Ack(ctx context.Context, id apron.LogID) error

func (f *Feed) Conn() (Conn, error) // the current connection, to post replies on
func (f *Feed) Close() error
```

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

With `Options.Cursor` set, a Bot runs on a Feed. `OnMessage` then also gets the
messages it missed, and the Bot acks each one after `OnMessage` returns, which
makes delivery at least once. Without a Cursor, a Bot behaves as it does today.

```go
type Options struct {
	OnMessage func(ctx context.Context, b *Bot, m apron.Message)
	OnFrame   func(ctx context.Context, b *Bot, f apron.Frame)
	// Cursor, if set, makes the Bot resume: it catches up from the
	// Cursor's place each time its connection opens.
	Cursor feed.Cursor
}

// Live reports whether m arrived as it happened, not from a catch-up:
// a bot reacts with 👀, or types, only to live messages (bot recipe, step 3).
func (b *Bot) Live(m apron.Message) bool

func (b *Bot) React(ctx context.Context, m apron.Message, emojis ...string) error
func (b *Bot) MarkRead(ctx context.Context, m apron.Message) error
func (b *Bot) Typing(ctx context.Context, roomID string, d time.Duration) error
// LiveWriter is what StreamAppend returns: a *client.LiveWriter on a
// network connection, an aprond one in process.
type LiveWriter interface {
	io.WriteCloser
	MessageID() apron.LogID
}
// StreamAppend and StreamTerminal work when the Conn can stream, as
// *client.Conn and aprond's connections can; otherwise ErrUnsupported.
func (b *Bot) StreamAppend(ctx context.Context, p apron.MessageParams) (LiveWriter, error)
```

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
		go answer(b, m) // slow work off the frame goroutine, as today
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
	Message apron.Message // the reply, when the answer is one
	From    apron.User
}

// Ask posts p, and waits until someone answers it, or ctx is done.
func (b *Bot) Ask(ctx context.Context, p apron.MessageParams, o AskOptions) (Answer, error)
```

```go
ans, err := b.Ask(ctx, apron.MessageParams{RoomID: "ops", Body: apron.Body{Text: "Deploy v1.2 to prod?"}},
	bot.AskOptions{Choices: []string{"yes", "no"}, From: []string{"alice"}})
```

---

## `apron/mcp`: MCP tools on any connection (S7)

One set of tools serves every transport. The tools act through a Bot, so a
connection that ends is opened again, and through its Feed when a Cursor is
given.

```go
package mcp

type Options struct {
	Dial   feed.Dialer
	Cursor feed.Cursor // nil: inbox and ack are not offered
	// Tools are the tools to offer; nil is DefaultTools. ReadOnlyTools
	// offers none that write.
	Tools []Tool
	// Name and Version describe the server to MCP clients.
	Name, Version string
}

type Tool string

const (
	ToolRooms    Tool = "rooms"     // list rooms: joined, or all visible
	ToolHistory  Tool = "history"   // a room's latest messages, or before a message_id
	ToolInbox    Tool = "inbox"     // what is new since the cursor, up to a limit, without acking
	ToolAck      Tool = "ack"       // move the cursor to a log_id the inbox returned
	ToolWait     Tool = "wait"      // block up to a timeout for a mention, reply, room, or thread
	ToolPost     Tool = "post"      // post (markdown, reply_to)
	ToolReact    Tool = "react"
	ToolMarkRead Tool = "mark_read"
	ToolJoin     Tool = "join"
	ToolLeave    Tool = "leave"
)

var DefaultTools, ReadOnlyTools []Tool

func New(o Options) (*Server, error)
func (s *Server) ServeStdio(ctx context.Context, in io.Reader, out io.Writer) error
func (s *Server) Handler() http.Handler // streamable HTTP, one user: the Dial's
func (s *Server) Close() error
```

```go
srv, err := mcp.New(mcp.Options{
	Dial: func(ctx context.Context, onFrame func(apron.Frame)) (feed.Conn, error) {
		return client.Dial(ctx, url, apron.AuthParams{Scheme: "token", Token: token}, client.OnFrame(onFrame))
	},
	Cursor: feed.File(statePath),
})
if err != nil {
	return err
}
return srv.ServeStdio(ctx, os.Stdin, os.Stdout)
```

Tool results are JSON, with stable fields that do not depend on rendering:
messages carry `message_id`, `log_id`, `room_id`, `from`, `text`, and
`reply_to`. `inbox` returns `{events, next_log_id}`, and `ack` takes that
`next_log_id`.

---

## `aprond`: OAuth-protected routes and owned bots (S7, S8)

### Protected resources

`Registrar.Handle` serves plain HTTP. `Registrar.Resource` serves a route that
MCP-style clients reach with aprond's own OAuth tokens:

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

The authorization server's metadata also gains what MCP clients look for:
`client_id_metadata_document_supported: true` (aprond already accepts any
`client_id`), and, with `Config.OAuth.Registration`, a `registration_endpoint`
that registers public clients (RFC 7591) by echoing them back, since no client
secret is ever kept.

### `aprond/mcp`

```go
// Extension serves apron/mcp at Path ("/mcp" by default) to anyone who signs
// in to this server through its OAuth. Each MCP session acts as its caller,
// through Caller.Conn, and keeps the inbox's cursor in the extension's Store,
// by user.
type Extension struct {
	Path  string
	Tools []mcp.Tool
}
```

```go
func main() { aproncmd.Main(&aprondmcp.Extension{}) }
```

Adding the server in an MCP client, such as `https://chat.example/mcp`, then
goes through aprond's sign-in page, with a passkey, email, or external sign-in.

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
aproncli message --stream < build.log      # Conn.StreamAppend
aproncli mcp                          # mcp.New(...).ServeStdio
```

```json
{"mcpServers": {"apron": {"command": "aproncli", "args": ["mcp"], "env": {"APRON_URL": "wss://chat.example/ws", "APRON_TOKEN": "apron_service_…"}}}}
```

## Protocol questions that stay upstream

- **Buttons** (Appendix C.3). `Bot.Ask` uses replies and reactions until the
  `actions` embed lands.
- **Mentions in rooms not joined** (bot recipe, open question 1). A Feed
  cannot see them.
- **Stopping a long answer** (bot recipe, open question 12). `LiveWriter`
  would gain `Stopped() <-chan struct{}`.
- **Bot state on the server** (bot recipe, open question 7). `aprond/mcp`
  uses the extension Store. A network client keeps a `feed.File`.
