# federation: a prototype of trusted federation

**This is a feasibility prototype**, not an implementation of the
[trusted federation recipe](../../testdata/apron/recipes/trusted_federation.md).
It asks one question: is the bridge API (links, remote users, copies,
delegation, the message index, `Actor`, `FollowBy`, and
[`aprond/bridge`](../../aprond/bridge)) enough to share a room between two
Apron servers, with no change to `aprond`? It is, for one room's messages,
edits, deletions, reactions, and names, both ways, across restarts and
reconnects. What it does differently from the recipe, and what a real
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
(`server`, `room`, `token`) in a code span, whose token is a service token
of the bot's.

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

The owner carries it out as `Link.User(ctx, "bob", ...)` and then
`Actor.Call(method, params)`: so the link's scope (`not_joined` outside
the shared rooms), the remote user's joining on its first write, its
`removed` state, the author's rules, its limits, and the index of the
messages it posts all hold as for any bridged network.

**Mirror (B).** An admin's `/federation connect <invite>` in a room of B's
makes it the mirror room (refused in a public room for a private owner
room). B signs in to A with the token, keeps the owner room's
`latest_log_id` as the room's start, and binds a link to A's address with
the mirror room (`LinkBoth`, `CapEdits | CapReactions`). A session per
owner (`bridge.Reconnect`) catches up on each room with `history` from its
cursor, then applies the frames that arrived live (queued from the dial
on, so that none is lost between the two, nor applied twice):

- a message of A's user: `Link.User(ctx, "carol", {Name, RemoteID})`, then
  `Post` with `WithRemote{RoomID: <owner room>, MessageID: <A's id>, At}`
  (and `WithoutPush` during catch-up): `carol@a.example`'s copy carries
  `ext.remote {server, user_id, room_id, message_id, at}`. A post read
  again posts nothing (the index). Edits and deletions find the copy with
  `Link.Find` and `Edit` or `Delete` it as its author (`Link.Actor`);
  replies map through the index;
- a record of B's own user, `bob@b.example` on A (`ext.remote.server` is
  B's address): B already has that message (below), whose ID the owner's
  record carries in `ext.remote.message_id`, so B only `Link.Record`s
  which message it is;
- a reactions record: each set of an A user replaces that remote user's
  set, with a `reactions` request through `Actor.Call`;
- a `user` notification: the remote user's name (`SetProfile`).

B's users' writes in the mirror room are committed on B first: aprond has
no way for an extension to take over a request. `FollowBy(link.Outbound,
...)` hands each one (but those of the link's own acts, so nothing
echoes) to the mirror, which sends it as `federation.act` with the
request id `<user_id>:<message_id or log_id>` (a SHA-256 past 128 bytes)
and `Link.Record`s the owner's message_id from the result. Whichever of the
result and the owner's record comes first records it; both are
idempotent.

## Tests

`main_test.go` serves both servers in process (`aprondtest`), with real
WebSockets between them; B dials A at its test URL (`--federation.dial`).

| Test | What it shows |
|---|---|
| `TestOwnerToMirror` | Carol's post on A is `carol@a.example`'s copy on B with `ext.remote {server, user_id, room_id, message_id, at}`, Markdown kept; a reply replies to the copy; her edit, reactions (added and taken away), rename, and deletion reach B; a message from before the share is not copied. |
| `TestMirrorToOwner` | Bob's post on B is `bob@b.example`'s on A, with `ext.remote` naming B's room and message; B's index links the two, and B shows it once, as Bob's; his edit, deletion, and reaction to a copy reach A; neither room has an echo. |
| `TestMirrorRestart` | B stops with its cursor set back to the share's start (a crash that lost the cursor, not the writes); A's room changes meanwhile; B starts again, catches up, and every message, edit, and reaction is there once. Bob writes after the restart, once on A. |
| `TestReconnect` | The connection ends; A's message meanwhile arrives by history, and Bob's write waits for the connection. |
| `TestLinkWire` | The same request id again, and the same mirror message in another request, are the same message on A; a write outside the shared room is `denied` with `{"ext": {"remote": "not_joined"}}`. |
| `TestRemovedOnOwner` | A removes `bob@b.example`; Bob's next message is refused by A (`removed`), Bob gets a `~private` notice, and the message stays on B only. |
| `TestRename` | Bob's new name reaches A with his next write. |
| `TestRefusals` | `federation.act` is the bot's alone; only admins share, and only with trusted mirrors; a wrong token does not connect; a private room is shared once its admin adds the link's bot, and mirrored only in a private room, as a second share of the same owner, on the running connection. |

## Where it differs from the recipe

- **The wire.** `federation.act {user_id, name, method, params}` on a bot's
  connection, not `message`/`reactions`/`me` with `ext.remote.user_id` on
  a link account's. The errors pass through as the recipe has them
  (`not_joined`, `removed`). Deduplication is the bot's: its latest 1,024
  request ids (§1.2) for every remote user together. The owner's record of
  an act is broadcast from another connection (the link's pool), so it
  does **not** reliably reach the bot's connection before the result: in a
  probe, the result came first 19 times out of 20. The recipe relies on
  record-before-result (a `reactions` result has no ID).
- **The mirror's writes.** The recipe writes B's copy when A's record
  arrives, answering the user with the copy, or with A's error. Here B's
  message is committed first, in B's order and at B's time, has no
  `ext.remote`, and stays when A refuses it (the user gets a notice).
- **Mapping without the copy.** To tell which B message an A record is, the
  mirror names its own room and message in the act's `ext.remote`, which
  #61 lets a remote user's message carry (the bridge's stretch of the
  draft). So A's record of Bob's message carries
  `{server: b, user_id: bob, room_id: <mirror room>, message_id: <B id>}`;
  the recipe's carries only `server` and `user_id`. It also makes A's index
  deduplicate Bob's resends, whatever their request ids.
- **One cursor per room**, read with `history` for that room, where the
  recipe keeps one place for the owner and reads `history` without
  `room_id`. Simpler; one request per room per connection.
- **The link account** is a bot with a service token (expiring, at most 10
  per bot, each invite issuing one), limited by its room scope; it is a
  member of the room that clients see, with the role `bot`.

## What a real implementation needs

Sizes: **S** a day or so, **M** a few days, **L** a week or more. "Core" is
package `aprond` (or `apron/...`); "toolkit" is `aprond/bridge`; "example"
is this extension.

1. **Link accounts on the network** (core, L). An account kind bound to a
   remote address, that a remote server signs in as, whose `message`,
   `reactions`, `me`, `room_join`, `room_leave`, and `room_set` with
   `ext.remote.user_id` are resolved to its remote users at the acting
   seam SERVER.md names; served on the link's own connection, so that the
   record comes before the result; a deduplication scope for each remote
   user; a user object with `ext.remote.server` (so a mirror can check the
   binding at connect, which the prototype cannot); tokens that do not
   expire or rotate, several valid at once; not a visible bot member;
   larger allowances (history, `room_list`, frames) than a person's.
   `federation.act` and the bot are the stand-in.
2. **Taking over local users' requests in mirror rooms** (core, L). A hook
   that lets an extension answer `message`, `reactions`, `room_set`, and
   `me` in a link's rooms later, with its own result or error
   (`Reply.Later` inside aprond), for example `Link.Intercept(func(ctx,
   *Call) (result, error))`, bounded by a time-out that answers
   `retry_after`. Without it the mirror's order, times, and refusals
   differ from the owner's (`TestRemovedOnOwner`).
3. **Moderators deleting others' messages** (core, M). aprond lets only a
   message's author edit or delete it. The recipe needs the owner's
   moderators to delete any message in a shared room (the only delete
   that reaches every mirror), and a mirror's admins to hide copies there,
   kept apart from the owner's deletes (example, S, on top).
4. **Acting as the mirror's own users without a personal grant** (core,
   M). Writing an owner's record of `bob@b.example` as B's `bob` (the
   recipe's mapping) takes `Link.Actor`, which needs Bob's own
   `/delegate` and `--delegation`: a consent that makes no sense for the
   operator's own federation. Needed for owner-side deletes and edits of
   Bob's messages, and for the recipe's copy-on-record model (2). Proposal:
   `LinkOptions.ActAsMembers`, an operator grant limited to the link's
   rooms.
5. **A version in the message index** (core, S). Reading a room again
   hands older snapshots; to not apply them over newer ones the mirror
   keeps the latest log_id applied of each copy, and of its reactions, in
   its own store, two keys per message that history retention never
   frees. `Linked` could carry the remote `at`/log_id of the snapshot
   last written, and `Edit` with an older one could do nothing.
6. **Rooms an extension makes** (core, M). `Host.CreateRoom` and
   `UpdateRoom` with title, description, `private`, a parent (threads),
   and the room's `ext.remote {server, room_id}`, without the bot as a
   member, and a way to add the extension's bot to a private room (the
   owner's admin adds the link's bot with a `room_join` before
   `/federation invite`). Here an admin makes the mirror room by hand,
   and its title, description, and later privacy changes are not
   followed.
7. **Threads** (example, L, after 6 and 1). Mirror threads for the owner
   room's threads, thread records in order, remote users' `room_set` on
   the owner, and the link joined to new threads.
8. **Memberships** (example, M). Seeding the mirror room with the owner's
   members (`Actor.Join` exists for remote users), copying membership
   records, and sending B's joins and leaves as `room_join`/`room_leave`
   acts (`CapMemberships` events exist). Today remote users join on their
   first write only.
9. **Profile changes of local users** (core, S). No event tells an
   extension that a user's name changed: the prototype sends the name with
   each act, so a rename reaches the owner with the next write
   (`TestRename`). `Registrar.OnProfile`, or `user` records in `Follow`.
10. **Users of third servers** (core, M). Records of the owner's remote
    users from elsewhere (another mirror, an IRC network the owner
    bridges) are skipped: B's link to A makes only `id@a.example`, and
    `Link.User` refuses an ID with `@`. Needs remote users made through a
    trusted relay, such as `RemoteUserOptions.Server`, with
    `ext.remote.server` of the third server.
11. **Mentions, replies across rooms, and links in text** (toolkit, M).
    Mentions are dropped both ways; `@id` and `apron:` links in text are
    not rewritten. The toolkit needs a Markdown scanner that skips code
    spans and fences, and a mapper of user IDs both ways. Replies within
    the room are mapped.
12. **Uploads and embeds** (example, M). Copies drop embeds (an upload-only
    message becomes a note). The mirror could fetch each upload with the
    link's token and re-host it with `WithUpload`; B's uploads would go to
    A as links.
13. **Webhooks for links and sleeping mirrors** (core, L). Not attempted:
    the mirror stays connected.
14. **An outbox for networks that deduplicate** (toolkit, S).
    `bridge.Outbox.Post` drops a part after a crash mid-send ("lost rather
    than twice"), which is wrong where resends are safe, as here (request
    ids and the index): the prototype does not use it.
15. **Waiting and failing visibly** (example, S). While the owner is
    unreachable, B's writes wait in `FollowBy` (retrying up to once a
    minute) with nothing shown to the writer; a refusal is a `~private`
    notice that is lost if the writer is offline (`Host.Notice` reports
    it, and the prototype ignores that).
16. **History retention gaps** (example, S). A gap past the owner's lower
    bound is logged, not shown.
17. **Reactions with emoji the mirror refuses** (example, S). A set with an
    unknown key is refused whole, where the recipe leaves out only that
    key.
18. **Binding a link for two roles** (core, S). One link per address, so a
    server that both owns rooms shared with B and mirrors B's must merge
    both roles' rooms into one `LinkOptions` (the prototype does);
    `Link.AddRoom`/`RemoveRoom` would be simpler than rebinding the whole
    set, which also makes remote users leave rooms missing from it.
19. **`apron/client` ordering** (core, S, with 2). Replies bypass the
    `OnFrame` queue, so a mirror that waits for the record before
    answering its user needs a barrier (`Conn.CallOrdered`, or a sequence
    number on frames). Not needed here, as the mirror never waits.

## Verdict

Feasible, with the bridge API as the mirror's half and an extension method
as the owner's: the index, `WithRemote`, `Event.Link`/`Outbound`, the link
scope, and `removed`/`not_joined` carried the hard parts (idempotent
copies, no echoes, restarts) with no core change. What is missing is the
recipe's network link account (1) and request takeover (2), without which
a mirror cannot keep the owner's order or show its refusals as errors; and
moderation (3) and personal-grant-free acting (4), without which the
owner's deletes of the mirror's users' messages cannot be applied.
