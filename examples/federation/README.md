# federation: a prototype of trusted federation

**This is a feasibility prototype**, not an implementation of the
[trusted federation recipe](../../testdata/apron/recipes/trusted_federation.md).
It asks one question: is the bridge API (links, remote users, copies,
delegation, the message index, `Actor`, `FollowBy`, and
[`aprond/bridge`](../../aprond/bridge)) enough to share a room between two
Apron servers, with no change to `aprond`?

For the data path, it is. One room's messages, edits, deletions, moves,
reactions, and names go both ways, across restarts and reconnects, and a
share stops cleanly from either side. Behaving as the recipe says is
another matter, and needs core work: the recipe's wire, the owner's
order, refusals answered as errors, and moderation (gaps 1 to 4 below).
What the prototype does differently from the recipe, and what a real
implementation needs, is below.

## How it works

One extension, `federation`, plays both roles. Each server runs it with
its own address, `--federation.self`.

**Owner (A).** `--federation.mirror wss://b.example/ws` names a mirror the
owner trusts. For it, the extension makes a bot, `link-b.example`, which
stands in for the recipe's link account, and binds a link
(`Host.Remote("wss://b.example/ws", ...)`), whose remote users are the
mirror's users, such as `bob@b.example`. An admin's
`/federation invite wss://b.example/ws` in a room shares it: the room
becomes one of the link's rooms (`LinkIn`), the bot's scope and
membership take it in, and the admin gets an invite, an Appendix A.4 link
(`server`, `room`, and, for a mirror that has no link token yet, `token`)
in a code span.

An invite's token lasts a week, and only lets the mirror connect: the
mirror then exchanges it for the link token (`federation.token`), the one
the owner keeps for each mirror, which it rotates (`Bot.RotateToken`)
when the mirror asks again, past half its year. Later invites carry no
token, as the mirror connects to their rooms with the link token. So the
bot holds few tokens, of the 10 a bot may.

To stop sharing a room, the owner's admin runs `/federation unshare` in
it, or removes the link's bot from it, as the recipe has it: the room
leaves the link's rooms (its remote users leave it, not as removals) and
the bot's scope, and the bot leaves it, which tells the mirror.

The recipe's link sends `message`, `reactions`, and `me` with
`ext.remote.user_id`. Here it sends one method of the extension's,
`federation.act`, which only the mirror's bot may call:

```jsonc
// -> on the bot's connection to A, id <user_id>:<id>
{"method": "federation.act", "id": "bob:1724803600000", "params": {
  "user_id": "bob", "name": "Bob", "method": "message",
  "params": {"room_id": "ops", "body": {"text": "The deploy is done."},
             "ext": {"remote": {"room_id": "<mirror room>", "message_id": "1724803600000", "at": "1724803600000"}}}}}
// <-
{"id": "bob:1724803600000", "result": {"message_id": "1724803600042"}}
```

The owner carries it out as `Link.User(ctx, RemoteUserKey{ID: "bob"}, ...)` and then
`Actor.Call(method, params)`: so the link's scope (`not_joined` outside
the shared rooms), the remote user's joining on its first write, its
`removed` state, the author's rules, its limits, and the index of the
messages it posts all hold as for any bridged network.

**Mirror (B).** An admin's `/federation connect <invite>` in a room of B's
makes it the mirror room (refused in a public room for a private owner
room). B signs in to A, keeps the owner room's `latest_log_id` as the
share's start, and binds a link to A's address with the mirror room
(`LinkBoth`, `CapEdits | CapDeletes | CapReactions`). A session per owner
(`bridge.Reconnect`) lists the link's rooms (`room_list`), and stops the
mirror rooms whose room the link is no longer in, or that are public for
a now private room. It then reads the owner's log from its one cursor,
every shared room as one, with `history` without `room_id`, as the
recipe says, and then applies the frames that arrived live (queued from
the dial on, so that none is lost between the two, nor applied twice). A
room shared while the session runs rewinds the read to that room's start:
the other rooms' records, read again, change nothing.

- a message of A's user: `Link.User(ctx, {ID: "carol"}, {Name})`, then
  `Post` with `WithRemote{RoomID: <owner room>, MessageID: <A's id>, At}`
  (and `WithoutPush` during catch-up): `carol@a.example`'s copy carries
  `ext.remote {server, user_id, room_id, message_id, at}`. A post read
  again posts nothing (the index). Edits and deletions find the copy with
  `Link.Find` and `Edit` or `Delete` it as its author (`Link.Actor`);
  replies map through the index;
- a message of a user A relays from a third server, such as a user of an
  IRC network A bridges, whose `ext.remote` names that server: the same,
  as a relayed user of B's link to A (`Link.User(ctx, {Server: "ircs://irc.example",
  ID: "alice"}, {Name})`), `alice@irc.example`, whose user
  objects and copies carry `ext.remote {server: "ircs://irc.example", via:
  "wss://a.example/ws", user_id: "alice"}` (`TestThirdServerUsers`); a
  user of a network B links to itself is its own link's, which no other
  link relays, and one that B's own link takes over is no longer the
  mirror's (`ErrRemoteUserTaken`): the mirror logs it and skips its
  records, so that B's own bridge posts that network's users
  (`TestBridgedOnBoth`);
- a record of B's own user, `bob@b.example` on A (`ext.remote.server` is
  B's address): B already has that message (below), whose ID the owner's
  record carries in `ext.remote.message_id`, so B only `Link.Record`s
  which message it is;
- a reactions record: each set of an A user replaces that remote user's
  set, with a `reactions` request through `Actor.Call`;
- a reactions record: each set of an A user replaces that remote user's
  set, with a `reactions` request through `Actor.Call`; a set with a key
  B refuses, such as a custom emoji B does not have, leaves out only that
  key, and the other sets are applied all the same;
- a snapshot that moved a message out of the shared room deletes its
  copy, as the recipe says; one that moved a message in is copied;
- a room record of the owner's room that is private now: a public mirror
  room stops;
- the link's own leave of the room (a membership record, a `room_update`
  `left`, or `not_joined` for a write): the mirror room stops, and keeps
  its copies, as does `/federation unshare` in the mirror room, which
  makes the link leave the owner's room;
- a `user` notification: the remote user's name (`SetProfile`).

B's users' writes in the mirror room are committed on B first: aprond has
no way for an extension to take over a request. `FollowBy`, partitioned
by the owner's address and `link.Outbound`, the owner's room, hands each
one (but those of the link's own acts, so nothing echoes) to the mirror, which sends it as `federation.act` with the
request id `<user_id>:<message_id or log_id>` (a SHA-256 past 128 bytes)
and `Link.Record`s the owner's message_id from the result. Whichever of the
result and the owner's record comes first records it; both are
idempotent. A write that can never go out, such as one whose message
moved out of the mirror room before it was sent, or one the owner fails
with `internal_error` five times, is skipped (`SkipEvent`), so that it does
not hold up the room's later writes. Reactions go out as the sets of the
users whose set changed since the mirror last sent them.

## Tests

`main_test.go` serves both servers in process (`aprondtest`), with real
WebSockets between them; B dials A at its test URL (`--federation.dial`).

| Test | What it shows |
|---|---|
| `TestOwnerToMirror` | Carol's post on A is `carol@a.example`'s copy on B with `ext.remote {server, user_id, room_id, message_id, at}`, Markdown kept; a reply replies to the copy; her edit, reactions (added and taken away), rename, and deletion reach B; a message from before the share is not copied. |
| `TestMirrorToOwner` | Bob's post on B is `bob@b.example`'s on A, with `ext.remote` naming B's room and message; B's index links the two, and B shows it once, as Bob's; his edit, deletion, and reaction to a copy reach A; neither room has an echo. |
| `TestMirrorRestart` | B stops with its cursor set back to the share's start (a crash that lost the cursor, not the writes); A's room changes meanwhile; B starts again, catches up, and every message, edit, and reaction is there once. Bob writes after the restart, once on A. |
| `TestReconnect` | The connection ends and stays down: neither side's message reaches the other meanwhile. Once it is back, A's message arrives by history and Bob's waiting write reaches A; B shows Bob's first and A shows Carol's first (the order differs, below). |
| `TestLinkWire` | The same request id again, and the same mirror message in another request, are the same message on A; a write outside the shared room is `denied` with `{"ext": {"remote": "not_joined"}}`. |
| `TestRemovedOnOwner` | A removes `bob@b.example`; Bob's next message is refused by A with `{"ext": {"remote": "removed"}}`, which B's notice to Bob says, and the message stays on B only. |
| `TestRename` | Bob's new name reaches A with his next write. |
| `TestRefusals` | `federation.act` is the bot's alone; only admins share, and only with trusted mirrors; a wrong token does not connect; a private room is shared once its admin adds the link's bot, and mirrored only in a private room, as a second share of the same owner, on the running connection. |
| `TestUnshareOnOwner` | `/federation unshare` on A: B's mirror room says it stopped, keeps its copies, and the two rooms no longer share later messages, either way. |
| `TestLinkRemovedOnOwner` | Removing the link's bot from A's room does the same, and A no longer shares the room. |
| `TestUnshareOnMirror` | `/federation unshare` on B: the link leaves A's room, which A then no longer shares. |
| `TestOwnerRoomBecomesPrivate` | A room record of the owner's room that is private stops B's public mirror room. aprond fixes `private` at a room's creation, so the record is handed to the mirror as another owner's. |
| `TestMoves` | A message moved out of A's room is deleted on B; one moved into it is copied. |
| `TestManyInvites` | Twelve rooms shared one after another, each mirrored; later invites carry no token, and the bot holds at most 3. |
| `TestSecondShare` | A room shared while the mirror runs is mirrored from its connect on, not before, and the first room goes on. |
| `TestRecordRefused` | Bob's message moves out of the mirror room while A is unreachable; once A posts it, B may not record it, skips it, and Bob's later message still reaches A. |
| `TestReactionsRefusedKey` | A reactions record with a key B refuses leaves out only that key, for that user, and applies the next user's set. |
| `TestReactionRefusedAlone` | A set of only a key B refuses clears the remote user's set, rather than leaving the one before. |
| `TestRewindKeepsShareStarts` | A room shared while the mirror runs rewinds the read; the first room's messages from before its own share are not copied. |
| `TestLinkTokenRevoked` | A revokes the link token: B stops connecting, the next invite carries a token again, and connecting it starts B again, for every room. |

`chaos_test.go` goes further, through a relay between the servers that
can cut, refuse, or silence the connection: A restarting mid-traffic and
while acting, B stopping before it sends and after A's lost result, the
record-and-result race (with and without delegation), conflicting writes
on both sides, two mirrors of one owner, a server in both roles, long
catch-ups past FollowBy's backlog bound and the reaction limit, history
retention, and a misbehaving mirror (user_ids that are malformed, taken,
or huge; writes outside the shared rooms; spoofed `ext.remote`; a flood of
new remote users). These found the shutdown, resent-edit, delegated-edit,
retention, user_id-length, and link-limit fixes in this PR.

Running these under `-race` found two bugs in `aprond`, fixed in this PR:
`Link.Find` raced with itself, and `FollowBy`'s place could go back, so
that a test's `Settle` waited for good. `Link.User` now also bounds a
remote user's id (256 bytes).

## Where it differs from the recipe

These would matter in a real deployment:

- **The wire.** `federation.act {user_id, name, id, method, params}` on a bot's
  connection, not `message`/`reactions`/`me` with `ext.remote.user_id` on
  a link account's, so no server that follows the recipe can talk to it.
  The errors pass through as the recipe has them (`not_joined`,
  `removed`); while A shuts down it answers `retry_after`. Deduplication
  is the bot's: its latest 1,024 request ids (§1.2) for every remote user
  together, in memory, so A also keeps the latest 1,024 edits and
  deletions it carried out by the mirror's `id`, which a resend after A
  restarts would otherwise save twice. A's link takes 600 messages a
  minute (`--federation.link-messages-per-minute`), user_ids of at most 64
  bytes, and 60 new remote users a minute. The owner's record of an act is
  broadcast from another connection (the link's pool), so it does **not**
  reliably reach the bot's connection before the result: in a probe, the
  result came first 19 times out of 20. The recipe relies on
  record-before-result (a `reactions` result has no ID). Here both orders
  work, as either one records the message.
- **The mirror's writes.** The recipe writes B's copy when A's record
  arrives, answering the user with the copy, or with A's error. Here B's
  message is committed first, in B's order and at B's time, has no
  `ext.remote`, and stays when A refuses it, shown as sent (the user gets a
  notice). So the two rooms' orders differ for good (`TestReconnect`).
- **The link account** is a bot, limited by its room scope; it is a member
  of the room that clients see, with the role `bot`, and its tokens
  expire, rotated by the mirror (above).

These are harmless:

- **Mapping without the copy.** To tell which B message an A record is, the
  mirror names its own room and message in the act's `ext.remote`, which
  #61 lets a remote user's message carry (the bridge's stretch of the
  draft). So A's record of Bob's message carries
  `{server: b, user_id: bob, room_id: <mirror room>, message_id: <B id>}`;
  the recipe's carries only `server` and `user_id`. It also makes A's index
  deduplicate Bob's resends, whatever their request ids. It shows B's IDs
  to A's users, nothing more.
- **Invites and tokens.** The recipe's invite carries the link's token;
  here only a mirror's first invite carries a token, which the mirror
  exchanges for the link token (`federation.token`, an extension method).

## What a real implementation needs

Sizes: **S** a day or so, **M** a few days, **L** a week or more. "Core" is
package `aprond` (or `apron/...`); "toolkit" is `aprond/bridge`; "example"
is this extension.

1. **Link accounts on the network** (core, L). Rather than a new kind of
   account, the existing `Link` principal, reachable over the network:
   - `Link.IssueToken`/`RotateToken`, tokens of the link's, not a user's;
   - a session signed in with one is the link: its `you` is a user object
     carrying `ext.remote.server` (so a mirror can check the binding at
     connect, which the prototype cannot), and what it has joined is
     exactly `LinkOptions.Rooms`, with no membership and no visible bot;
   - its `history`, `room_list`, and live frames are those of its `LinkOut`
     rooms, with larger allowances than a person's;
   - its `message`, `reactions`, `me`, `room_join`, `room_leave`, and
     `room_set` with `ext.remote.user_id` go through the acting seam
     (`CallAs` with `Link.User`) on that same connection, so the record
     comes before the result, with a deduplication scope for each remote
     user;
   - its `room_leave` calls a hook (`Link.OnLeave`), so that unsharing is
     the link's own leave, as the recipe has it.

   Policy (invites, which rooms) stays the extension's. `federation.act`,
   `federation.token`, and the bot are the stand-in.
2. **Taking over local users' requests in mirror rooms** (core, L). An
   upstream mode of a link's room, `LinkRoom{Upstream: true}`, with
   `Link.OnWrite(func(ctx, *Write) error)`: a `Write` is a held request of a
   known kind (message, edit, delete, reactions, `room_set`, join, leave),
   its IDs mapped to the remote side's. The extension sends it on, and
   calls `w.Refuse(err)` with the owner's error (its code, message, and
   data, passed on as they are), or `w.Complete(remote)` once the owner's
   record arrives. The server then commits the user's own request as the
   user, marks it with `Event.Link`, indexes it, and answers with the copy;
   past a time-out, it answers `retry_after`. This keeps the owner's order,
   answers refusals as errors (`TestRemovedOnOwner`), and makes 19
   unnecessary. A step on the way: `Registrar.FilterMessage` already sits
   in the request path and can refuse a message or an edit with the
   owner's error, if it could wait on the owner, and cover deletes and
   reactions too.
3. **Moderators deleting others' messages** (core, M). aprond lets only a
   message's author edit or delete it. The recipe needs the owner's
   moderators to delete any message in a shared room (the only delete
   that reaches every mirror).
4. **Applying the owner's changes to the mirror users' messages** (core,
   S). With 2, a mirror user's own writes need no grant. What is left is
   the owner's deletes (3) and changes of `bob@b.example`'s messages,
   which B applies as Bob, today only with his own `/delegate`
   (`Link.Actor`). Proposal: `Link.ApplyAs`, limited to the messages
   indexed to that link, rather than an operator grant to act as every
   member.
5. **Mirror-side hides** (example, S, after 3). A mirror's admin who
   deletes a copy hides it for the mirror alone; the mirror keeps its
   hides apart from the owner's deletes.
6. **Restores** (core and example, S). aprond has no restore of a deleted
   message, and a deleted copy stays deleted here, so another owner's
   restore does not reach it; the recipe has it reach the copy (and 5
   keeps hides apart so that it can).
7. **Rooms an extension makes** (core, M). `Host.CreateRoom` and
   `UpdateRoom` with title, description, `private`, a parent (threads),
   and the room's `ext.remote {server, room_id}`, without the bot as a
   member, and a way to add the extension's bot to a private room (here
   the owner's admin adds the link's bot with a `room_join` before
   `/federation invite`). Here an admin makes the mirror room by hand, and
   the owner room's title and description are not followed; that it
   becomes private is.
8. **Threads** (example, L, after 7 and 1). Mirror threads for the owner
   room's threads, thread records in order, remote users' `room_set` on
   the owner, and the link joined to new threads.
9. **Memberships** (example, M). Seeding the mirror room with the owner's
   members (`Actor.Join` exists for remote users), copying membership
   records, and sending B's joins and leaves as `room_join`/`room_leave`
   acts (`CapMemberships` events exist). Today remote users join on their
   first write only.
10. **Profile changes of local users** (core, S). No event tells an
    extension that a user's name changed: the prototype sends the name with
    each act, so a rename reaches the owner with the next write
    (`TestRename`). `Registrar.OnProfile`, or `user` records in `Follow`.
11. **Users of third servers, B to A** (example, S). A's users of third
    servers (another mirror, an IRC network A bridges) are relayed users
    on B (`RemoteUserKey.Server`, `ext.remote.via`); a user of A's
    whose user object names no server, only a user_id of another host, is
    still skipped. B's remote users of its other links (IRC, Slack) who
    write in the mirror room are not sent to A yet: `federation.act` would
    carry their server and exact ID, which A makes relayed users of its
    link to B, refusing its own address as their server; B would then
    know the owner's records of them by `via` being its own address, as
    it knows its own users' by `server`.
12. **Mentions, replies across rooms, and links in text** (toolkit, M).
    Mentions are dropped both ways; `@id` and `apron:` links in text are
    not rewritten. The toolkit needs a Markdown scanner that skips code
    spans and fences, and a mapper of user IDs both ways. Replies within
    the room are mapped.
13. **Uploads and embeds** (example, M). Copies drop embeds (an upload-only
    message becomes a note). The mirror could fetch each upload with the
    link's token and re-host it with `WithUpload`; B's uploads would go to
    A as links.
14. **Webhooks for links and sleeping mirrors** (core, L). Not attempted:
    the mirror stays connected.
15. **An outbox for networks that deduplicate** (toolkit, S).
    `bridge.Outbox.Post` drops a part after a crash mid-send ("lost rather
    than twice"), which is wrong where resends are safe, as here (request
    ids and the index): the prototype does not use it.
16. **Waiting and failing visibly** (example, S). While the owner is
    unreachable, B's writes wait in `FollowBy` (retrying up to once a
    minute) with nothing shown to the writer; a refusal is a `~private`
    notice that is lost if the writer is offline (`Host.Notice` reports
    it, and the prototype ignores that).
17. **History retention gaps** (example, S). A gap past the owner's lower
    bound is logged, not shown.
18. **A version in the message index** (core, S, optional). Reading the log
    again hands older snapshots; to not apply them over newer ones, the
    mirror keeps the latest log_id applied of each copy, and of its
    reactions, in its own store, a key each, which it lets go of once
    history retention discards the copy (`OnHistory`). `Linked` could carry the remote `at`/log_id of the snapshot last
    written, and `Edit` with an older one could do nothing.
19. **`apron/client` ordering** (core, S; not needed with 2's shape).
    Replies bypass the `OnFrame` queue, so a mirror that waits for the
    record before answering its user needs a barrier
    (`Conn.CallOrdered`, or a sequence number on frames).

## Verdict

The data path is feasible on the bridge API: with the bridge API as the
mirror's half and an extension method as the owner's, the index,
`WithRemote`, `Event.Link`/`Outbound`, the link scope, and
`removed`/`not_joined` carried the hard parts (idempotent copies, no
echoes, restarts, moves, unsharing) with no change to `aprond` but two
race fixes. Conformance to the recipe needs core work: the network link
account (1) and request takeover (2), without which a server that follows
the recipe cannot talk to it, and a mirror cannot keep the owner's order or
answer refusals as errors; and moderation (3, 4), without which the
owner's deletes of the mirror's users' messages cannot be applied.
