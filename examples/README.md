# Examples

## Servers

Most directories are an Apron server of its own: a `main` package that runs
[`aproncmd.Main`](../aproncmd) with an extension built on package
[`aprond`](../aprond), and a test that runs it. They take every `aprond` flag,
plus their own, named after the extension (`--sso.org`), which a config
file sets in a table of that name (`[sso]`). Run one with
`go run ./examples/<name> --help`.

| Example | What it shows |
|---------|---------------|
| [`sso`](sso) | External sign-in with GitHub for the members of one organization, with admins by login, behind the server's own OAuth sign-in page: `ExternalSignIn`, `Complete`, `Cancel`, `Handle`. |
| [`moderation`](moderation) | No links from new accounts or guests, masked words, and a moderators' `/slowmode` of two forms: `FilterMessage`, `OnEvent`, `Command` and `Form`, `Store`, `RoomNotice`. |
| [`assistant`](assistant) | A bot that answers its mentions, streaming the reply from a command such as a local model: `Bot`, `OnEvent`, `Visible`, `History`, `StreamAppend`, `Go`. |
| [`ops`](ops) | Signed GitHub webhooks posted to a room, and `/deploy` streaming a terminal for people with the `deployer` role: `Handle`, `Bot.Post`, `StreamTerminal`. |
| [`irc-bridge`](irc-bridge) | A room bridged to an IRC channel both ways, as a link to the network, relaying what it missed while down, each speaker posting as a remote user of the account they are signed in to (IRCv3 `account-tag`), named as their nick (`alice@libera.chat`), or of their nick when they have none, which no one can claim, or, once someone proves an account theirs with `/irc claim` and lets the link act as them with `/delegate`, as their own account, each remote user's first message joining it to the room; nothing it posted goes back, by `Event.Link`; lines out within the flood limit, as `RELAYMSG` nicks where the server has `draft/relaymsg`, replies quoting, and edits as lines of their own: `Remote` with `LinkOptions`, `Link.User`, `WithRemote`, `FollowBy` with `Link.Outbound`, and [`aprond/bridge`](../aprond/bridge)'s `Claims`, `Outbox`, `Reconnect`, `Identities`, `Split`, `Quote`, and `EditSuffix`. |
| [`webhook-bridge`](webhook-bridge) | A room bridged to a network of webhooks both ways: signed JSON `POST`s in, as remote users or as the people who claimed them and granted the link, each sent once however often it comes, edited and deleted by its id, and each message of the room, its edits, and its deletions `POST`ed out, but those from the network, each new one once, after a 429's `Retry-After` too: `Remote`, `Handle`, `Link.Actor`, `Link.Find`, `Actor.Edit` and `Delete`, `RequestDelegation` through `Claims`, `FollowBy` with `Link.Outbound` and `Moved`, and [`aprond/bridge`](../aprond/bridge)'s `Outbox`. |
| [`slack-bridge`](slack-bridge) | A room bridged to a Slack channel both ways, with one link for the Slack app (`https://slack.com`): signed Events API callbacks kept and answered at once, each Slack user a remote user (`ext.remote.user_id` `T0123:U0456`, the exact ID, from which the server derives `T0123:U0456@slack.com`) named by `users.info`, Slack's resends posted once, threads as replies, edits (but previews), deletions, and reactions; out, `chat.postMessage` as each author by name and avatar, in threads, in parts, edits, deletions, and reactions, all throttled and recorded; Sign in with Slack to claim a Slack user and `/delegate` to post as them, which a revocation ends; `/slack connect`, an OAuth v2 user token sealed in `Host.Secrets`, to post on Slack as the person, their edits, deletions, and reactions too, its echoes dropped by message metadata and the index, refreshed when it rotates, dropped with a `Host.Notice` when Slack refuses it, and revoked by `/slack disconnect` or the grant's revocation: `Link.Find`, `Record`, `Remotes`, `Message`, `Moved`, `OnRevoke`, `Host.Secrets`, `Notice`, and [`aprond/bridge`](../aprond/bridge)'s `Claims.Begin` and `Complete`, `Outbox`, `Identities`, `Split`, `Quote`, `Unchanged`; tested against a fake Slack API. |
| [`federation`](federation) | A prototype of the trusted federation recipe on the bridge API, which shares a room of one server with another over the network, as owner and mirror: the owner's link account is a bot with a service token, whose `federation.act` acts as the mirror's users through a link to the mirror's address; the mirror reads the owner's room with `history` and live frames and writes copies as remote users, idempotent by the index, and sends its users' writes back with `<user_id>:<id>` request ids; with a list of what a real implementation needs: `Remote`, `Link.User`, `Link.Actor`, `WithRemote`, `Link.Find`, `Record`, `Remotes`, `FollowBy` with `Link.Outbound`, `Method`, `Bot.IssueToken`, `SetScope`, `apron/client`'s `CallID`, and [`aprond/bridge`](../aprond/bridge)'s `Reconnect`. |
| [`private`](private) | Only invited people may sign in, and nothing is visible to anyone else; admins manage the list with `/allow` and `/disallow`, which signs people out: `RestrictSignIn`, `Allowlist`, `ParsePrincipal`, `Store`. |
| [`search`](search) | Full-text search as a request and a command, limited to rooms the person may see, and a web archive of public rooms: `Method`, `Advertise`, `OnEventFrom`, `Visible`, `Public`. |

[`minimal`](minimal) is the other kind: a whole server in under two hundred
lines on package [`apron/server`](../apron/server), which speaks the
protocol for a program that keeps its own state, such as a gateway in front
of another chat system. Its commands are an
[`apron/server/commands`](../apron/server/commands) Router, which answers
`/help` and lists them, and its bot, which answers when someone mentions
`@echo`, an [`apron/bot`](../apron/bot) Bot. It takes only `--addr`. Its
tests use package [`aprontest`](../apron/aprontest), and run the protocol's
core conformance checks in process
([`apron/conformance`](../apron/conformance)); run the whole
suite against it with `conform.py ws://127.0.0.1:8080/ws`.

## Clients

The other examples are clients of any Apron server, over the network, on
package [`apron/client`](../apron/client): `client.Dial` signs in, and its
connection makes requests and hands on what the server sends. They sign in
with the token in `$APRON_TOKEN`, such as a bot account's, or else as a
guest, and take the server's address from `--url` or `$APRON_URL`. Each
has a test that runs it against a reference server
([`aprondtest`](../aprond/aprondtest)).

| Example | What it shows |
|---------|---------------|
| [`notify`](notify) | Post one message to a room and exit, such as a notice from CI, its text from the arguments or stdin: `Dial`, `Post`. |
| [`tail`](tail) | A room's recent history, then its new messages as they come, without gaps or repeats, until interrupted: `OnFrame`, `History`, `Done`. |
| [`remote-bot`](remote-bot) | An echo bot on package [`apron/bot`](../apron/bot), whose Dialer is `client.Dial`, which the bot calls again whenever the server ends its connection. |
| [`aproncli`](aproncli) | A command-line client: `info`, `message` (markdown, replies, stdin), `rooms`, `join`, `leave`, `history` and `tail` (recovering the gap per §4.3.5), `export` of rooms as an archive (ARCHIVE.md) with `--resume`, and raw `call`: `Connect` and `Auth`, `HistoryPages`, `RoomList`, `HoldBack`, `apron.Replay`, [`apron/archive`](../apron/archive). |
