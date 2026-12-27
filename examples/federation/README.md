# federation: two servers sharing a room

A small, runnable demo of trusted federation as `aprond` implements it:
the protocol's
[trusted federation recipe](https://github.com/shazow/apron/blob/main/recipes/trusted_federation.md)
with the draft extension `ext:remote`, in package
[`aprond/federation`](../../aprond/federation) and the parts of `aprond`
it stands on. [SERVER.md](../../SERVER.md#trusted-federation) is the
reference. This example uses the library; it implements nothing of
federation itself.

`main.go` runs two `aprond` servers in one process, A and B, each on a
loopback port with a SQLite store in a temporary directory, and with
trusted federation on (`--remote.self`, set as `federation.Settings.Self`).
Then, through client connections, as people would in an app:

1. A's admin makes a room, Ops, and an invite to share it: `/remote
   invite`. The reply is an invite: a link that carries a new token.
2. B's admin runs `/remote connect <invite>`. B signs in to A with it,
   stating its own address, which binds A's link to B, and makes a
   mirror room of Ops.
3. Carol signs in to A with email, which makes her account, `carol`, and
   posts in Ops. B copies it into the mirror room, from
   `carol@localhost:8401`.
4. Bob signs in to B with email, joins the mirror room, replies, and
   mentions her. B sends his message to A, which writes it as
   `bob@localhost:8402`. B answers Bob with the copy of A's record.

It prints what each server shows. Each admin is a bot with a token,
which `Config.Roles` makes an admin: `aproncmd.AdminToken`, the extension
behind `aprond --admin-token-file`, makes both.

Carol and Bob sign in as people with accounts would, with email
(PROTOCOL.md §4.11): `apron/client`'s `Conn.AuthEmail` proposes signing
in as the address, and approves with the code the server emails. Each
server's `Config.EmailSender` is a mailbox of the demo's, which hands
the code to the sign-in that waits for it. Accounts, unlike guests, stay
when their connections close, so with `--keep` both stay members of the
rooms, and sign in again in an app.

## Running it

```sh
go run ./examples/federation --a localhost:8401 --b localhost:8402
```

Without `--a` and `--b`, each server takes a free port. The output, with
the invite's token cut short:

```text
A is ws://localhost:8401/ws
B is ws://localhost:8402/ws

A's admin, in Ops: /remote invite
  > An admin of the server to share this room with runs `/remote connect` with this invite there. The first server that connects with it signs in as this server's link for that server: keep it secret, and give it only to the server it is for.
  >
  > `apron:?server=ws://localhost:8401/ws&room=1796254542274&token=apron_link_rlNV…`

B's admin: /remote connect <the invite>
  > Connected: room `1796254542277` mirrors Ops of localhost:8401 from now on.

Carol, signed in to A with email (carol@example.com), in Ops: The deploy is out.
Bob, signed in to B with email (bob@example.com), in the mirror room, replying: Thanks @carol@localhost:8401, it looks good here.

On A, room 1796254542274 ("Ops"), as carol sees it:
  ext.remote {"links":["ws://localhost:8402/ws"]}: Shared host · with localhost:8402
  carol                    The deploy is out.
  bob@localhost:8402       Thanks @carol@localhost:8401, it looks good here.
                           mentions ["carol"]
                           ext.remote {"server":"ws://localhost:8402/ws","user_id":"bob"}

On B, room 1796254542277 ("Ops"), as bob sees it:
  ext.remote {"server":"ws://localhost:8401/ws","room_id":"1796254542274"}: Shared remote · hosted by localhost:8401
  carol@localhost:8401     The deploy is out.
                           ext.remote {"server":"ws://localhost:8401/ws","user_id":"carol","room_id":"1796254542274","message_id":"1796254542283","at":"1796254542283"}
  bob                      Thanks @carol@localhost:8401, it looks good here.
                           mentions ["carol@localhost:8401"]
                           ext.remote {"server":"ws://localhost:8401/ws","room_id":"1796254542274","message_id":"1796254542286","at":"1796254542286"}

A's admin: /remote list
  > - Shared with localhost:8402 (ws://localhost:8402/ws): Ops (`1796254542274`); connected
B's admin: /remote list
  > - Ops (`1796254542277`) mirrors room `1796254542274` of localhost:8401: mirroring, connected
```

What to read in it:

- **The rooms.** A's room carries `ext.remote.links`, the servers it is
  shared with, which a client shows as "Shared with" their hosts. B's
  mirror room carries `server` and `room_id`, the owner and its room,
  which a client shows as hosted there.
- **The users.** A server's address names it for good: its users are
  `<user_id>@<host and port>` on the other server. Bob is
  `bob@localhost:8402` on A, and Carol `carol@localhost:8401` on B. Their
  `ext.remote` gives the server and the exact ID there.
- **The messages.** On A, Bob's message is his remote user's, with
  `ext.remote` `{server, user_id}`. On B, both messages are copies of A's:
  `ext.remote` names A's room and message, and `at` is when it was
  posted on A. Bob's own message is his, as he sent it, and still a copy
  of A's record.
- **Mentions and replies.** Bob mentioned `carol@localhost:8401`; A's
  `mentions` has `carol`, and its message replies to Carol's original.
  The text stays as Bob wrote it on both: a client reads its IDs
  relative to its author's server, B, where Carol is
  `carol@localhost:8401`.
- **The link.** `/remote list` shows what each server shares and
  mirrors, and whether B is connected to A. After the linger, both say
  it is asleep, until A wakes it; a Go program reads B's side with
  `Federation.Mirroring`, and A's with `Link.AccountConnected`.

Flags: `--linger` (default 30s) is `--remote.linger`, how long B's
connection to A stays open with nothing to do, before A's webhook wakes
it; `-v` prints the servers' logs; and `--keep` keeps both servers
running until interrupted.

### With apron-web

```sh
go run ./examples/federation --keep --a localhost:8401 --b localhost:8402
```

With `--keep`, it also prints a link for each server, such as
`https://link.apron.chat/#server=ws://localhost:8401/ws&room=…&token=…`.
It opens the room in an Apron app, such as the hosted web client at
`https://web.apron.chat`, signed in as that server's admin. Open both,
in two browser profiles or windows, and write on either side. To sign
in as someone else, open `http://localhost:8401/` or
`http://localhost:8402/`, which send the browser to link.apron.chat to
choose an app, and sign in as a guest, or with email, such as
`carol@example.com` on A or `bob@example.com` on B: the demo prints the
codes the servers email, as `A emails carol@example.com: 418092`. The hosted
client may connect by default (`--client-origin`), and most browsers
let an https page open `ws://localhost`. A local client (`make dev-web`) works
too.

## Two real servers

The same, with two `aprond` processes, each with its own store and
upload directory (two servers that share either lose data):

```sh
go run ./cmd/aprond --addr localhost:8401 --store sqlite:a.db --upload.dir a-uploads \
  --remote.self ws://localhost:8401/ws --admin-token-file a.token
go run ./cmd/aprond --addr localhost:8402 --store sqlite:b.db --upload.dir b-uploads \
  --remote.self ws://localhost:8402/ws --admin-token-file b.token
```

`--remote.self` turns federation on: it is the address the other server
dials, and what its users' IDs end with there. Sign in to each as its
admin, with the token in its file, such as with apron-web's token
sign-in, or a link that carries it:
`https://link.apron.chat/#server=ws://localhost:8401/ws&token=$(cat a.token)`.
Then, as above:

1. On A, in a room: `/remote invite`.
2. On B, in any room: `/remote connect <the invite>`.
3. On B, add people to the new mirror room, as to any room.

Or the other way around, when A is to connect to B, such as when A
cannot be reached from B:

1. On B, in any room: `/remote accept`.
2. On A, in each room to share: `/remote connect <the invite>`. A
   connects to B, and stays connected; B makes a mirror room of each,
   with B's admin in it.

`/remote list` shows what each server shares and mirrors, and whether
the mirror is connected, asleep, or refused; `/remote unshare` and
`/remote revoke <address>` stop it. People sign in to each as guests,
or, with `--email.enable --email.sender log`, with email, whose codes
each server logs. For a real deployment, use `wss://` addresses, which
are what the users' IDs keep: `--remote.self wss://chat.example/ws`.
`--remote.dial` dials a server somewhere else than its address, such as
behind a proxy.

## How it works

Everything here is `aprond`'s and `aprond/federation`'s; the demo only
drives it.

**Link accounts.** For each mirror server, the owner binds a link to its
address, the one its invite's first sign-in states (`Host.Remote`), and
makes the link's account (`Link.Account`), `link-<host>`: a bot whose
user object carries `ext.remote.server`, the mirror's address. The
token then signs in for that address alone. The rooms the
account has joined (`Link.Share`) are the link's rooms. It joins their
threads that every member sees, and removing it, or `Link.Unshare`,
stops the share. The invite's token is a service token of the account's,
which lasts ten years; the account keeps its four newest.
`aprond/linkaccount.go`.

**Act-as.** B signs in to A as the account, and sends its users' writes
there with `ext.remote.user_id`: `message`, `reactions`, `me`,
`room_join`, `room_leave`, and `room_set`. A writes each as the remote
user, `bob@localhost:8402`, made at its first request, and only in the
link's rooms: elsewhere it is `denied` with `not_joined`. A removed user
gets `removed`. The requests are served on the account's own connection,
so a request's records reach B before its result.

**Hosted rooms and mirrors.** B's mirror rooms are hosted rooms of its
link to A (`LinkRoom.Hosted`): A is their authority. B made them with
`Link.CreateRoom`, with A's title, description, and privacy, and their
records carry `ext.remote` naming A and its room. B reads A's log, every
shared room at once, from its place, and writes each record there
through the link: A's users as remote users, and B's own users as
themselves (`Link.ApplyAs`), but only what they sent through it.

**`TakeOver`.** B commits nothing of its users' writes in a mirror room
first. `Registrar.TakeOver` hands B each `message`, `reactions`, and
`room_set` before the server saves it. B sends it to A as the link, with
the request id `<user_id>:<id>`, and answers its user with the copy of
A's record, or with A's error as it is, such as `removed`. So both rooms
keep A's order. When A cannot be reached, the user gets `retry_after`.

**`CallOrdered`.** `apron/client`'s `Conn.CallOrdered` returns a result
only once the connection's `OnFrame` has handled every frame that came
before it. B applies A's records in `OnFrame`, so by the result it has
the copy to answer with. The demo uses it too, so that a command's
notices have arrived when it returns.

**`OnProfile`.** B sends each of its users' names to A as a `me` request,
before the user's first write and after each change, which
`Registrar.OnProfile` tells it of. Avatars are not sent.

**Webhook wakes.** With a linger, B registers a webhook on A on each
connection (§4.9.4, trigger `records`, mode `thin`), at
`/remote/wake/<key>` on its own address. It closes the connection once it
has had nothing to do for the linger. A calls the webhook when a shared
room changes, and B connects and reads on. A link's webhook may only be
on its own server's host and port, `https`, or `http` on a loopback host,
as here. B also connects for its users' writes, and every ten minutes.

**Restarts.** Either server may restart, or the connection drop, at any
point. B keeps its place in A's log, and a record read again changes
nothing: the link's index keys each copy by A's message, and B skips a
snapshot older than the one it applied. A keeps the results of the link
account's latest 1024 writes in its store, so that a resend after
either end restarted, with the same id, is answered as the first was,
and writes nothing again (`aprond/sent.go`, and `apron/server`'s
`Request.Result`, `Replay`, and `Fingerprint`). B keeps the joins and
leaves it has yet to send, and what its users sent through the link,
which `ApplyAs` lets it write as them, in its store too.

**Retention.** B keeps a few store keys for each copy. When B's history
retention lets a copy go, the link's index forgets it, and B's
`Registrar.OnHistory` function deletes its keys. When A's history no
longer reaches B's place, B reads from A's lower bound, and logs the gap.

## The prototype's gaps, now

An earlier `examples/federation` prototyped federation on the bridge API
alone, with an extension method of its own for act-as, and B committing
its users' writes first. Its README listed what a real implementation
needed. Where each stands now:

| # | Gap | Now |
|---|---|---|
| 1 | Link accounts on the network | Done: `Link.Account`, `Share`, `Unshare`, `Shared`, and act-as with `ext.remote.user_id`, as above. The account is a member of the rooms it shares, as the recipe's link is. Its invite tokens are not exchanged or rotated. |
| 2 | Taking over the mirror users' writes | Done: `Registrar.TakeOver`. The owner's order holds, and refusals are the writer's errors. |
| 3 | Moderators deleting others' messages | Done: an admin or a moderator deletes any message they see. |
| 4 | Applying the owner's changes to the mirror users' messages | Done: `LinkRoom.Hosted` and `Link.ApplyAs`, without `/delegate` or `--delegation`. A mirror user's message or reaction set is written only once they sent it through the link, a grant kept for seven days, 64 a user. Their copies change only as their author. |
| 5 | Mirror-side hides | Done: a mirror admin's or moderator's delete of another's copy is a hide. It is not sent, and A's later snapshots leave it hidden. |
| 6 | Restores | Done: A's snapshot that restores a deleted message restores its copy, unless the copy is hidden. |
| 7 | Rooms an extension makes | Done: `Link.CreateRoom` and `Link.UpdateRoom`. Mirror rooms take A's title, description, and privacy, then keep their own title and description; mirror threads follow A's. A private room is shared with `/remote invite`, no join first. |
| 8 | Threads | Done: a mirror thread for each thread the link joins, and B's users' new threads and titles go to A as `room_set`. |
| 9 | Memberships | Done: A's members join the mirror room at connect, A's membership records are copied, and B's users' joins and leaves go to A. |
| 10 | Profile changes of local users | Done: `Registrar.OnProfile`. Names only. |
| 11 | Users of third servers | A to B, done: users A relays are relayed users on B (`via`). B to A, open: B's remote users of its other links, such as IRC, are not sent to A, as a link's writes are never taken over. |
| 12 | Mentions and links in text | Done: `mentions` map both ways, like every ID. Text is never rewritten: clients read its IDs and links relative to its author's server. |
| 13 | Uploads and embeds | A to B, done: A's embeds are embeds of B's copies, never text, as A sent them, `og` included, with B's own `embed_id`s, mapped from A's so that A's saves keep and remove the same ones. An upload is A's file, not re-hosted, and live text is carried once it ends. B to A, open: B refuses its users' messages with uploads or live text, so they post a link. |
| 14 | Webhooks and sleeping mirrors | Done: `--remote.linger` and link webhooks, as above. `/remote list` says whether a mirror is connected or asleep, on both sides. |
| 15 | An outbox for networks that deduplicate | Not needed: B keeps no outbox of its users' writes. A write that cannot reach A gets `retry_after`, and the client sends it again with the same id, which A takes as the same request. |
| 16 | Waiting and failing visibly | Done: the writer waits for A, and gets A's error, or `retry_after`, as the request's reply. |
| 17 | History retention gaps | Open: a gap past A's lower bound is logged, not shown in the room. |
| 18 | A version in the message index | In the extension, not the index: B keeps the latest snapshot and reactions record applied to each copy, skips older ones, and forgets them with the copy. |
| 19 | `apron/client` ordering | Done: `Conn.CallOrdered`. |

The prototype's other departures from the recipe are gone too. The wire
is the recipe's, so `aprond` federates with other servers that follow
it. A resend is deduplicated past restarts, not only within A's memory.
A's records reach B before their results. B maps its users' messages by
A's records, not by naming its own messages to A. The invite carries the
link's token itself.

What `aprond` does not do yet, from SERVER.md: a copy's uploads and `og`
media are A's, not re-hosted or proxied on B, and B's users' uploads and
live text are not sent to A.

## Test

`main_test.go` runs the demo's flow and checks that both rooms converge:
the same messages, in the same order, with the same text, each server's
IDs, mentions, replies, and `ext.remote`, and the rooms' `ext.remote`.
With a short linger, it then waits for B's mirror to sleep, as
`Federation.Mirroring` and `/remote list` say, posts on A, and checks
that A's webhook woke B for it. It takes about a second.
