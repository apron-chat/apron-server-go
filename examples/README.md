# Examples

## Servers

Most directories are an Apron server of its own: a `main` package that runs
[`aproncmd.Main`](../aproncmd) with an extension built on package
[`aprond`](../aprond), beside aprond's defaults
([`ext.Defaults`](../aprond/ext)), and a test that runs it. They take every `aprond` flag,
plus their own, named after the extension (`--sso.org`), which a config
file sets in a table of that name (`[sso]`). Run one with
`go run ./examples/<name> --help`.

| Example | What it shows |
|---------|---------------|
| [`sso`](sso) | External sign-in with GitHub for the members of one organization, with admins by login, behind the server's own OAuth sign-in page: `ExternalSignIn`, `Complete`, `Cancel`, `Handle`. |
| [`moderation`](moderation) | No links from new accounts or guests, masked words, and a moderators' `/slowmode` of two forms: `FilterMessage`, `OnEvent`, `Command` and `Form`, `Store`, `RoomNotice`. |
| [`assistant`](assistant) | A bot that answers its mentions, streaming the reply from a command such as a local model: `Bot`, `OnEvent`, `Visible`, `History`, `StreamAppend`, `Go`. |
| [`ops`](ops) | Signed GitHub webhooks posted to a room, and `/deploy` streaming a terminal for people with the `deployer` role: `Handle`, `Bot.Post`, `StreamTerminal`. |
| [`irc-bridge`](irc-bridge) | A room bridged to an IRC channel both ways, as a link to the network, relaying what it missed while down, each speaker posting as a remote user of the account they are signed in to (IRCv3 `account-tag`), named as their nick (`alice@libera.chat`), or of their nick when they have none, which no one can claim, or, once someone proves an account theirs with `/irc claim` and lets the link act as them with `/delegate`, as their own account, each remote user's first message joining it to the room; nothing it posted goes back, by `Event.Link`; lines out within the flood limit, as `RELAYMSG` nicks where the server has `draft/relaymsg`, replies quoting, edits as lines of their own, and the `@id`s of people who spoke lately as their nicks, read by the text's origin, while a line in stays as said and mentions no one: `Remote` with `LinkOptions`, `Link.User`, `WithRemote`, `FollowBy` with `Link.Outbound`, `remote.Mentioned`, and [`aprond/bridge`](../aprond/bridge)'s `Claims`, `Outbox`, `Reconnect`, `Identities`, `Split`, `Quote`, `EditSuffix`, and `MapMentions`. |
| [`webhook-bridge`](webhook-bridge) | A room bridged to a network of webhooks both ways: signed JSON `POST`s in, as remote users or as the people who claimed them and granted the link, each sent once however often it comes, edited and deleted by its id, its text as sent, in the network's IDs, mentioning the network's users it names, and each message of the room, its edits, and its deletions `POST`ed out, its `@id`s of the network's users as their IDs there, but those from the network, each new one once, after a 429's `Retry-After` too: `Remote`, `Handle`, `Link.Actor`, `Link.Find`, `Actor.Edit` and `Delete`, `RequestDelegation` through `Claims`, `FollowBy` with `Link.Outbound` and `Moved`, `remote.Mentioned`, and [`aprond/bridge`](../aprond/bridge)'s `Outbox`, `MapMentions`, and `AtMentions`, a `Mentioner`. |
| [`slack-bridge`](slack-bridge) | A room bridged to a Slack channel both ways, with one link for the Slack app (`https://slack.com`): signed Events API callbacks kept and answered at once, each Slack user a remote user (`ext.remote.user_id` `T0123:U0456`, the exact ID, from which the server derives `T0123:U0456@slack.com`) named by `users.info`, mentions written in the IDs of their author's origin, `@T0123:U0456` for a Slack user's, with `mentions`, Slack's resends posted once, threads as replies, edits (but previews), deletions, and reactions; out, `chat.postMessage` as each author by name and avatar, `@id`s of people on Slack as `<@U0456>`, read by the text's origin, in threads, in parts, edits, deletions, and reactions, all throttled and recorded; Sign in with Slack to claim a Slack user and `/delegate` to post as them, which a revocation ends; `/slack connect`, an OAuth v2 user token sealed in `Host.Secrets`, to post on Slack as the person, their edits, deletions, and reactions too, its echoes dropped by message metadata and the index, refreshed when it rotates, dropped with a `Host.Notice` when Slack refuses it, and revoked by `/slack disconnect` or the grant's revocation: `Link.Find`, `Record`, `Remotes`, `Message`, `Moved`, `OnRevoke`, `Host.Secrets`, `Notice`, `remote.Mentioned`, and [`aprond/bridge`](../aprond/bridge)'s `Claims.Begin` and `Complete`, `Outbox`, `Identities`, `Split`, `Quote`, `Unchanged`, `MapMentions`; tested against a fake Slack API. |
| [`private`](private) | Only invited people may sign in, and nothing is visible to anyone else; admins manage the list with `/allow` and `/disallow`, which signs people out: `RestrictSignIn`, `Allowlist`, `ParsePrincipal`, `Store`. |
| [`search`](search) | Full-text search as a request and a command, limited to rooms the person may see, and a web archive of public rooms: `Method`, `Advertise`, `OnEventFrom`, `Visible`, `Public`. |
| [`ext-tz`](ext-tz) | A custom extension end to end, `ext:tz`: its package [`tz`](ext-tz/tz), by the extensions' convention (below), and a server that offers it, on which people set their time zone, an IANA name such as `Europe/Oslo`, in their profile's ext with `me`, which the server refuses for a name that is no zone, and everyone reads it on their user objects, and shows their local time: `Advertise`, `FilterProfile`, `apron.Ext.With`, `tz.Of` on `apron.Ext.Get`, `tz.Ext.Location`. |

Extensions sit in packages of their own, as those under
[`apron/ext`](../apron/ext) do, such as
[`apron/ext/remote`](../apron/ext/remote): each exports `Key`, its ext key,
whose capability is `ext:` + `Key`; `Ext`, the object under it; and `Of`,
its reader, while writers use `apron.Ext.With`. It imports
[`apron`](../apron), never `apron/server`, so that clients use it too.
`ext-tz` makes one of its own, and [`tail`](tail) reads
`ext:remote`'s.

[`federation`](federation) is a demo of trusted federation, which aprond
does itself ([`aprond/federation`](../aprond/federation)), on links with
accounts, hosted rooms, `TakeOver`, and `OnProfile`: it runs two aprond
servers in one process, on package [`aprond`](../aprond), shares a room
of one with the other, has a person on each side write in it through
client connections, and prints what each server shows. Its README says
how to run two `aprond`s that do the same, and what became of the gaps
of the prototype that was here before.

[`minimal`](minimal) is the other kind: a whole server in under two hundred
lines on package [`apron/server`](../apron/server), which speaks the
protocol for a program that keeps its own state, such as a gateway in front
of another chat system. Its commands are an
[`apron/server/commands`](../apron/server/commands) Router, which answers
`/help` and lists them (`ext:command_list`, whose vocabulary is
[`apron/ext/commandlist`](../apron/ext/commandlist)), and its bot, which answers when someone mentions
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
| [`tail`](tail) | A room's recent history, then its new messages as they come, without gaps or repeats, until interrupted, a remote author with where they are from (`alice · b.example`): `OnFrame`, `History`, `Done`, and [`apron/ext/remote`](../apron/ext/remote)'s `Of` and `DisplayHost`. |
| [`remote-bot`](remote-bot) | An echo bot on package [`apron/bot`](../apron/bot), whose Dialer is `client.Dial`, which the bot calls again whenever the server ends its connection. |
| [`aproncli`](aproncli) | A command-line client: `info`, `message` (markdown, replies, stdin), `rooms`, `join`, `leave`, `history` and `tail` (recovering the gap per §4.3.5), `export` of rooms as an archive (ARCHIVE.md) with `--resume`, and raw `call`: `Connect` and `Auth`, `HistoryPages`, `RoomList`, `HoldBack`, `apron.Replay`, [`apron/archive`](../apron/archive), and the server's media origins by [`apron/ext/media`](../apron/ext/media)'s `Of`. |
