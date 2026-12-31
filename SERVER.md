# aprond

`cmd/aprond` serves the reference Apron backend: it implements protocol v11
as of apron [37d4040](https://github.com/shazow/apron/blob/37d4040114e0311459e275296dab81fd430cd232/PROTOCOL.md)
([PROTOCOL.md](https://github.com/shazow/apron/blob/main/PROTOCOL.md)),
with the changes of the draft
[shazow/apron#153](https://github.com/shazow/apron/pull/153): the push
trigger `reactions`, `"full"` webhook calls that carry the reacted message,
and the extension `ext:push_filters` ([Webhooks](#webhooks)), whose head,
[aea0b9e](https://github.com/shazow/apron/blob/aea0b9e497bfcbbf11c06c00e695b737fdbda446/PROTOCOL.md),
`testdata/apron` pins until it merges; every capability, private rooms,
roles, passkey and email sign-in, and liveness ping, but not the designs
under consideration in
[Appendix C](https://github.com/shazow/apron/blob/main/PROTOCOL.md#appendix-c--under-consideration):
WebRTC, multiplexing, and the actions embed. With `--remote.self`, it
implements the trusted federation recipe of the same commit, with the
changes of [shazow/apron#149](https://github.com/shazow/apron/pull/149),
and the draft extension `ext:remote`
([Trusted federation](#trusted-federation)).
State is kept in a store, by default a SQLite database in the user data
directory, so rooms, history, accounts, sessions, uploads, push
registrations, and the status users choose survive a restart; see
[Storage](#storage).

This document describes how the server is configured and how it behaves where
the protocol leaves room for choice. To work on the server itself, see
[DEVELOPMENT.md](DEVELOPMENT.md).

## Configuration

```sh
go run ./cmd/aprond
```

Defaults:

- HTTP and WebSocket listener: `127.0.0.1:8080` (`--addr`)
- WebSocket endpoint: `/ws`; health endpoint: `/healthz`; passkey related
  origins: `/.well-known/webauthn`; the [passkey page](#the-passkey-page):
  `/passkey`; with
  [external sign-in](#external-sign-in), its OAuth authorization server:
  `/.well-known/oauth-authorization-server`, `/oauth/authorize`, and
  `/oauth/token`, and its protected resource metadata:
  `/.well-known/oauth-protected-resource` (the only one of these with
  `--external.issuer`)
- embed endpoints: `/write/<token>`, `/files/<embed_id>/<secret>`,
  `/live/<embed_id>/<secret>`; custom emoji catalog:
  `/emoji/catalog-<hash>.json`
- WebSocket origins: any (`--client-origin '*'`), so web clients on other
  sites connect; see `--client-origin` and `--origin` to allow only some
- the root (`/`): a `302` to `https://link.apron.chat/#server=<WebSocket URL>`
  (`--client-url`); no frontend is served
- `server` frame: `apron: 11`, `agent: "apron-go/11"`, and
  `capabilities`: `history`, `edit`, `rooms`, `reactions`, `activity`,
  `embed:upload`, `embed:append`, `embed:terminal`, `command`, `status`,
  `ext`, `ext:editors` (see [Extension data](#extension-data)),
  `ext:command_list` (see [Commands](#commands)), `ext:oauth`
  while `server.auth` lists `external` (see [External sign-in](#external-sign-in)),
  `ext:emoji`,
  with `server.ext.emoji.catalog_url` (see [Custom emoji](#custom-emoji);
  not on a connection whose URLs would be plain `http:` on a host other than
  a loopback one), and, while `--max-private-rooms` bounds private rooms,
  `ext:settings`, with `server.ext.settings.private_rooms` the bound
  (below); `server.push`: kinds `webpush` (with the server's VAPID key as
  `vapid_key`, and `triggers`: `mentions`, `replies`, `private`, `joined`,
  `unread`) and `webhook` (with its `signature_keys`, `triggers`: the
  first four, `reactions`, and `records`, and `modes`: `full`, `thin`),
  and with `webhook`, `ext:push_filters`;
  `server.status`: `dnd`, `invisible`; `server.ping`: 30 seconds
- seeded default room: `general` (title `General`); in lobby mode also the
  Lobby, `lobby` (title `Public Lobby`; see [Access modes](#access-modes))
- access mode: `public` (`--access.mode`), which lets anyone in as a guest
- authentication (`server.auth`, in this order): WebAuthn passkeys, email
  codes with `--email.enable` (off by default), `external` while an
  [extension](#extensions) offers it or `--external.issuer` names an
  authorization server, bearer-token resume, and `guest`
  unless `--disable-guests`, or the [access mode](#access-modes) is
  `private`, or `lobby` with the Lobby closed; `server.signup` lists every one but `token`,
  which in public mode only resumes an account, or makes one with an
  [invitation](#invitations), a secret rather than what any client can
  do (lobby and private mode list it, below): a passkey registration on
  a connection that is not signed in creates one, as does an email or external sign-in
  with a new address or identity, and a guest who registers a passkey or
  adds an address becomes an account. Without guests (`--disable-guests`,
  private mode, or sign-in an extension restricts), `signup` leaves out
  `webauthn` too, since a passkey registration then makes an account only
  with an [invitation](#invitations); with no other scheme it is `[]`. So
  does `--webauthn.guest-first`, with which a registration makes an
  account only of a signed-in guest, or with an invitation. In private
  mode without an allowlist, and in lobby mode with the Lobby closed,
  `signup` is `["token"]` whatever the schemes, since none makes an
  account by itself there, and only an invitation's token does, as on
  apron-server-cloudflare ([Access modes](#access-modes)); with the Lobby
  open it lists `token` beside the rest, so it is absent when that is all
  of `auth`
- passkey RP ID: `localhost`; origins that run passkey ceremonies
  (`--webauthn.origin`): `http://localhost:5173` and `http://localhost:8080`,
  for development
- no `server.welcome`, `title`, or `avatar`, `description` the `general`
  room's (none at first; for newcomers in lobby mode, the Lobby's when it
  has one), and no roles

Flags (`aprond --help` lists them all):

- `--config aprond.toml` loads settings from a TOML file; flags given on the
  command line take precedence. Top-level keys are flag names, and each
  group is a table: `[upload] max-mb = 5` sets `--upload.max-mb 5`. A list
  in the file replaces the flag's default. `--print-config` prints the
  current settings, with descriptions, in that form, so
  `aprond --print-config > aprond.toml` starts a config file. Unknown keys
  are an error.
- `--store sqlite:<path>` keeps state in a SQLite database, by default
  `aprond/aprond.db` in the user data directory (`$XDG_DATA_HOME`, usually
  `~/.local/share`, on Linux); `--store memory` keeps nothing across
  restarts.
- `--static-dir <directory>` serves a built frontend from the same listener,
  such as a local apron-web build in development (`make run`): files, but
  never directory listings or names starting with `.`; a directory is
  served only through its `index.html`. A deployment doesn't need one:
  without it, the root sends visitors to `--client-url`.
- `--client-url <url>` (`https://link.apron.chat/`) is where a browser that
  opens the server's root, or its WebSocket address (`/ws`) as someone who
  pastes it into one does, goes when there is no `--static-dir`: a `302` to
  the page with `#server=<WebSocket URL>` in its fragment (from
  `--public-url`, else the request's host), where its visitor chooses an
  Apron app to open the server in. An empty value (`--client-url=`) answers
  the root with `404`, and `/ws` with `426`. Rather than deploy a frontend, a server can share
  `https://link.apron.chat/#server=wss://chat.example/ws`. A web app chosen
  there connects from its own origin, which `--client-origin` or `--origin`
  must allow; apps outside a browser send no origin. Behind a proxy that
  ends TLS or adds a path, set `--public-url`, or the link names the address
  aprond sees.
- `--client-origin <pattern>` (`*`; repeat for more) lets web clients on
  other sites connect, such as those `--client-url` offers, beside
  `--origin`. The default, `*`, allows any origin, so whichever app a
  visitor picks on link.apron.chat connects from its own site. That is safe
  because aprond keeps no ambient credentials: no cookie is set or read, and
  a page on any site still has to sign in like any other app. Listing
  patterns, such as `--client-origin https://web.apron.chat`, replaces the
  default and allows only those beside `--origin`; an empty value
  (`--client-origin=`) allows only `--origin`. Allowing any origin also lets a page a
  visitor opens connect to a server only that visitor can reach, such as one
  on `localhost` or an intranet, as a guest; list origins, or turn guests
  off, where that matters.
- `--origin <pattern>` (repeat for more) sets the deployment's own origins,
  in place of the defaults `localhost`, `127.0.0.1`, and `::1`;
  `--client-origin` applies beside it. `--allow-any-origin` skips the check
  whatever both say; with the default `--client-origin` it changes nothing. `--addr` changes the listener address;
  `--addr :8080` listens on every interface.
- `--public-url https://chat.example` sets the base of write, file, and
  live text URLs. Without it they use the host each WebSocket request arrived
  on (or `https://` and the first `--tls.domain`), which suits local
  development but lets a client choose the host in URLs others see; set it
  in any deployment. Behind a reverse proxy that terminates TLS, set it to
  the `https:` URL: the server sees plain HTTP from the proxy, and without
  it builds `http:` URLs, so it does not offer custom emoji and refuses
  `/emoji add` and `/server avatar` (clients ignore `http:` images and
  catalogs off a loopback host; see [Custom emoji](#custom-emoji)).
- `--max-connections <n>` refuses WebSockets beyond `n` with an error without
  `id` (`retry_after`), then closes them. `--max-listener-connections <n>`
  caps concurrent TCP connections on the listener, HTTP included; further
  connections wait to be accepted.
- `--messages-per-minute <n>` limits each user's new messages, `room_set`
  requests, and `/avatar`, `/emoji add`, `/embed-terminal`, and
  `/embed-append` commands together: a burst of `n`, refilled evenly
  over a minute. The excess gets `retry_after` with `data.retry_after` in
  seconds. Edits, reactions, and activity are not counted. Whatever the
  flag, each user may also make a burst of 120 other changes that others
  receive, refilled two a second: reaction sets that change, joins and
  leaves that change a membership, `me` requests that change a name,
  avatar, or `ext`, and `typing`. Past it a request is `retry_after`, and
  `typing` is dropped.
- `--max-listed-members <n>` (1000) bounds the `members` of one room in
  `room_list` and `room_update` `joined`, and so the statuses sent after a
  sign-in ([Status](#status)), `0` for no bound; see
  [Rooms](#rooms-threads-and-membership).
- `--max-private-rooms <n>` bounds the top-level private rooms one user is
  in at once, such as on a public deployment; `0`, the default, sets no
  bound; see
  [Rooms](#rooms-threads-and-membership).
- `--welcome <commonmark>` sets `server.welcome`, which clients show on their
  sign-in screen, such as "Chat as a guest, or sign in with email to keep
  your name. Codes expire after 10 minutes." Without it, lobby and private
  mode say how they take newcomers in ([Access modes](#access-modes)); a
  public server sends none.
- `--title <name>`, `--description <commonmark>`, and `--avatar <url>` set
  `server.title`, `server.description`, and `server.avatar`, which show
  people which server this is, such as in a list of servers: a plain name,
  a few words on what the server is about, and a square icon at least 256
  pixels wide. The avatar must be an `https:` URL or a `data:image` URL of
  at most 64 KiB, as for user avatars; the server refuses to start
  otherwise. An admin's `/server title`, `/server description`, and
  `/server avatar` override them, and clearing a value there falls back to
  its flag; see [Commands](#commands). Without a description from either
  (an empty one is none), `server.description` is the `general` room's
  `description`, left out rather than cut when it is over 500 bytes; while
  it is, a `room_set` that changes it sends every connection, signed in or
  not, a new `server` frame after the `room_update` and before the result.
- `--access.mode public|lobby|private` (default `public`) sets who may
  see what before being admitted, and `--access.lobby-room <room_id>`
  (`lobby`) the Lobby of lobby mode; see [Access modes](#access-modes).
  `lobby` and `private` set `Config.Access` to package `aprond/lobby`'s
  policy (`lobby.New`); `public` leaves it nil, which admits everyone
  with the default tiers ([Access policy](#access-policy)). An
  unknown mode, or a `room_id` that is not one, stops the server from
  starting. The config file's table is `[access]`.
- `--disable-guests` (`Config.DisableGuests`) offers no guests, so only
  accounts sign in: email and external sign-in still make new accounts,
  and so does an [invitation](#invitations). It is
  what it always was with `--access.mode public`, changes nothing with
  `private`, which has no guests and no sign-up, and stops the server from
  starting with `lobby`, which is for guests.
- `--client-ip-header <header>`, behind a reverse proxy, names the header
  that carries the client's address, such as `X-Forwarded-For` or
  `X-Real-IP`, for the per-client limits of email sign-in and the
  [passkey page](#the-passkey-page). The server takes
  the last entry across every line of the header, which the proxy in front
  added itself, and drops a port; a value that is not an IP address falls
  back to the connection's own. Set it only behind a proxy that adds that
  header, since clients can send it too; without it, everyone behind the
  proxy shares one client's limits.
- `--role <role>=<holder>` (repeat for more), with a `user_id`, an email
  address, or `scheme:subject`, grants a role, which
  is lowercased, to an account; see [Identity and profiles](#identity-and-profiles).
- `--admin-token-file <path>`, for development and test harnesses, makes
  the account `admin`, with the roles `admin` and `bot`, and writes a
  [service token](#service-accounts) that signs in as it
  (`{"scheme": "token", "token": ...}`) to the file at each start; a start
  replaces its oldest token once it holds nine. A program that runs
  `aprond` itself makes the same account with `aproncmd.AdminToken`, which
  keeps the token in memory, or writes it to a file.
- `--remote.self <address>`, `--remote.linger <duration>`,
  `--remote.dial <address>=<url>`, `--remote.mirror-messages <n>`, and
  `--remote.remote-users <n>` turn on and configure
  [trusted federation](#trusted-federation) with other Apron servers.
- `--delegation <extension>` (repeat for more) lets an extension's links,
  such as a bridge's, act as the people who grant them; none may by
  default. See [Links, remote users, and delegation](#links-remote-users-and-delegation).
- `--secret-key <key>` (repeat to rotate) seals what extensions keep as
  secrets (`Host.Secrets`), such as a bridge's tokens of people on its
  network: 32 random bytes in base64 (`openssl rand -base64 32`). The
  first seals, and each opens; see [Storage](#storage).
  Without one, extensions keep no secrets.
- `--email.enable` turns on [email sign-in](#email-sign-in), which is off
  by default. `--email.sender` chooses how its codes are delivered: `smtp`
  (the default) sends them through `--email.smtp-addr host:port` from `--email.from`, with
  `--email.smtp-user` and `--email.smtp-password` when the relay needs them,
  and requires STARTTLS unless `--email.smtp-insecure` (on port 465 it
  speaks TLS from the start); `log` writes them to
  the server log, for development, where anyone who reads the log can sign
  in as anyone, so it is refused with `--public-url` or `--tls.domain`.
  To try it locally, add `--email.enable --email.sender log`.
  `--email.link-url` is the page a code's link opens (default
  `--public-url`; without either, emails carry only the code).
- `--webauthn.rp-id <domain>` (`localhost`) and `--webauthn.origin <origin>`
  (repeat for more; `http://localhost:5173` and `http://localhost:8080`)
  configure passkeys; `--webauthn.rp-id ''` disables them. The origins are
  also served at `/.well-known/webauthn`, so a frontend on another domain
  can use passkeys; see [Passkeys](#passkeys).
  `--webauthn.add-without-reauth` lets a connection add a passkey to an
  account that has one without a recent passkey sign-in, which a stolen
  session token could then use to take the account over; see
  [Managing passkeys](#managing-passkeys).
  `--webauthn.guest-first` (`Config.GuestFirstPasskeys`, off by default)
  has a passkey registration make an account only of a signed-in guest, or
  with an invitation, and leaves `webauthn` out of `server.signup`, so
  clients sign in as a guest first. Off, where guests are allowed, a
  registration on a connection that is not signed in makes a new account
  itself, in the client or on the [passkey page](#the-passkey-page): anyone
  may make one as a guest anyway, so the guest step adds a round trip and
  no protection. See [Invitations](#invitations).
  `--webauthn.signal-unknown` (`Config.SignalUnknownPasskeys`, off by
  default) has the passkey page say a passkey is for no account here and
  ask the browser to hide it; off, that is the page's usual error, which
  tells no one whether a credential is registered. See
  [The passkey page](#the-passkey-page).
  Leave it off for now: on iOS and macOS 26, `signalUnknownCredential`
  can delete other accounts' passkeys
  ([WebKit bug 302624](https://bugs.webkit.org/show_bug.cgi?id=302624),
  [WebKit bug 322267](https://bugs.webkit.org/show_bug.cgi?id=322267));
  check again on 2027-02-16. Even then, turn it on only where this server
  is the sole user of its RP ID.
- `--upload.dir <directory>` holds uploaded files, by default
  `aprond/uploads` in the user data directory. At start the server removes
  files named `*.upload` there that the store does not refer to, and nothing
  else.
- `--upload.max-mb <n>` (20) bounds one upload, `--upload.max-message-mb <n>`
  (20) all of one message's uploads, and `--upload.max-storage-mb <n>`
  (1000) every hosted upload together, all in MiB. Past the storage bound the
  oldest message uploads are removed: their files are deleted and each
  affected message is republished without them. Avatars count toward the
  bound but are never removed; custom emoji have their own bounds, below.
- `--emoji.max-kb <n>` (256) bounds one custom emoji image, in KiB, and
  `--emoji.max-storage-mb <n>` (250, room for the 1000 emoji the server
  keeps at 256 KiB each) all of them together, in MiB. Custom emoji do not
  count toward `--upload.max-storage-mb`, and nothing is removed to make
  room for one: past the storage bound `/emoji add` is refused (see
  [Custom emoji](#custom-emoji)).
- `--live.max-minutes <n>` (60) and `--live.max-mb <n>` (16) end live text
  (`terminal` and `append` embeds) that has run that long, or whose writer
  has sent that much. `--live.terminal-keep-kb <n>` (64) is how much of a
  terminal's output is kept, its last part, and `--live.append-max-kb <n>`
  (64) how much text an append adds to its message, its first part; it is
  at most 256, what a request may carry, and the server refuses to start
  otherwise. A writer that disconnects before its body ends ends the text,
  which keeps what arrived; it cannot continue it. See
  [Embeds, uploads, and live text](#embeds-uploads-and-live-text).
- `--live.terminal-viewer <url>` (`https://terminal.apron.chat/`) is a page
  that shows a terminal's live text: a browser that opens a terminal's `url`
  goes there (see [Embeds, uploads, and live text](#embeds-uploads-and-live-text)). An empty
  value (`--live.terminal-viewer=`) serves browsers the plain text.
- `--push.disable` removes push. Stored registrations are kept but not
  loaded, and apply again once push is enabled. `--push.allow-insecure` is for tests only:
  it accepts `http` push endpoints and ones on internal addresses, so any
  client could make the server POST into its network; it is refused with
  `--public-url` or `--tls.domain`, and the server warns at start when it is
  set. The browser interop tests set it for their local capture endpoint.
  `--push.vapid-private-key`
  sets the Web Push VAPID key, the P-256 private scalar in base64url as
  `web-push generate-vapid-keys` prints it; without it the server generates
  one at its first start and keeps it in the store, so it lasts as long as
  the store (with `--store memory`, a restart makes a new key, and browsers
  subscribe again). `--push.vapid-subject` is the contact push services
  may use, a `mailto:` or `https:` URL (default `--public-url`; without
  either, VAPID tokens carry no `sub`, which some push services refuse).
  `--push.disable-webhooks` leaves the kind `webhook` out of `server.push`.
  The webhooks already registered stay in the store, but are neither
  called nor verified, and their call tokens do not sign in; without the
  flag again, their calls resume, the first without `since`, and those
  still `verifying` are verified.
  `--push.webhook-key` (repeat for more) is a key webhook calls are signed
  with, `whsk_` and the base64 of an Ed25519 seed, as Standard Webhooks
  serializes it: every call is signed with each, and `signature_keys` lists
  each public key, so to rotate, list the new key first and the old one
  until the bots trust the new one, then the new one alone. Without it the
  server generates one at its first start and keeps it in the store, as it
  does the VAPID key. See [Webhooks](#webhooks).
- `--tls.domain <domain>` (repeat for more) serves HTTPS itself, with
  certificates from Let's Encrypt, on `--tls.addr` (`:443`) in place of
  `--addr`, and answers ACME challenges and redirects to HTTPS on
  `--tls.http-addr` (`:80`). Certificates are cached in `--tls.cache-dir`
  (`aprond/autocert` in the user cache directory); `--tls.email` is the
  contact address given to Let's Encrypt. Behind a reverse proxy that
  terminates TLS, leave it unset.
- `--debug-addr 127.0.0.1:6060` serves `net/http/pprof` and `expvar` under
  `/debug/` on a separate listener; keep it off public interfaces (the server
  warns at start when it is not bound to loopback). Besides the runtime's,
  expvar has `aprond.retention` ([History retention](#history-retention)),
  `aprond.health` ([Storage](#storage)), and `aprond.stats`
  ([Connections and liveness](#connections-and-liveness)).
  [`cmd/apron-hammer`](cmd/apron-hammer/README.md) load-tests the server and
  reads it to report heap and goroutines.

The listeners run together: SIGINT or SIGTERM, or any listener failing,
shuts them all down, telling open WebSockets to reconnect shortly.

## Storage

The server keeps its working state in memory and writes every change
through to a store. Its history is the exception: the records of rooms'
logs, and the messages, live in the store, which the server reads when it
needs them, such as for a history page, an edit, or an extension's
follower, rather than holding all of them in memory. It holds only the
messages and records it changed until the store has them, those it read
for the request it is serving, and a message whose push waits for its live
text. Each request's changes, and each timer's or upload's,
form one batch that the store applies atomically; a single writer applies
batches in order, outside the server's lock, so a slow disk delays
persistence rather than requests. At start the server rebuilds its state,
but for the history, from the store.

Most answers do not wait for the store: a crash can lose the latest changes
the server had acknowledged. Those that must not, the answers that make an
account from an [invitation](#invitations), remove a passkey, or sign an
account out everywhere ([Passkeys](#managing-passkeys)), and revoke or
rotate a [service token](#service-accounts), wait until the batch holding
their change, and every batch before it, is applied: a successful answer
means the change is stored. If it cannot be, the connection closes with an
internal error instead. An embedding program does the same with
`Server.Sync`, and an extension with `Host.Sync`, after a change such as
`Host.Store().Put`.

An extension keeps what must not leak with the rest of its store, such as
a bridge's tokens of the people who signed in to its network, in
`Host.Secrets()` (`Get`, `Set`, `Delete`, `Keys`): sealed with AES-256-GCM
under a key the operator gives the server (`--secret-key`,
`Config.SecretKeys`), each value bound to its extension and its key, so
that the store, and each copy or backup of it, holds them sealed. The key
lives outside the store, in the server's configuration, and is the
operator's to keep; the server's own secrets, such as its VAPID key, stay
in the store, as the server's process reads both. To rotate, put a new key
first and keep the old one after it: each extension reseals its secrets
under the first key the first time it uses `Secrets` after a start, and
once each has started, the old key may go. A secret sealed with a key the
server no longer has is an error to read, and may be set again or
deleted. Without a key, `Secrets` refuses (`ErrNoSecretKey`), and an
extension decides whether to go without.

A store that fails to apply a batch stays failed: the server writes nothing
more, so the store holds a consistent state as of the batch before, logs
the error, calls `Config.OnStoreError` once, on a goroutine of its own so
that it may call `Shutdown`, answers `/healthz` with `503`
and `{"status":"store_failed"}`, and fails every later `Sync` and every
answer that waits for the store. It goes on serving what it holds in
memory, none of which survives a restart; aprond shuts down, and a program
embedding the server should stop it too, then fix the store and start it
again.

The store (`store.Store`) holds the state as opaque entries by kind and
ID, and the history as records and messages of its own, which it answers
history's questions about (`store.History`). They come in two parts, so
that a store of records alone, such as a read-only tier of older history,
answers only the first. `store.Log` reads the log: a slice of one or more
rooms' logs, or of the whole log with `AllRooms`, shaped as the protocol's
`history` request is (PROTOCOL.md §4.3); records by `log_id`; and a
message's records, its snapshots and reaction sets. `store.MessageState`
reads what changes: a message's state, and the messages that have a remote
ID (`ext.remote`). A read the store fails is an error, never a part of a
page that would pass for all of it: a `history` request replies with an
error, a follower reads again, and a retention pass stops where it is.
`Apply` writes a batch whole or not at all, by key, so one applied again
writes the same. What a read returns is the caller's. The server reads
history without its lock: what it has written that the store has not yet
applied, it keeps in a copy-on-write view, which a read takes before it
asks the store. `store.Open` opens a store to write, locked so that one
process at a time has it, and `store.OpenReader` one to read only, as it
is at one moment, without the lock (`store.Reader`):

- `sqlite:<path>` ([modernc.org/sqlite](https://modernc.org/sqlite), pure
  Go) keeps them in tables of a WAL-mode database file, indexed by room,
  by message, and by remote ID, created with mode `0600` because it holds
  passkey credentials and session hashes. It reads on a pool of
  connections of its own, beside the writer's.
- `memory` keeps them in the process; a new server starts empty, and a
  stopped one keeps nothing, which suits a quick test.

`store/storetest` checks that a backend answers as these do.

What survives a restart: rooms and threads with their complete logs (or
what [history retention](#history-retention) keeps of them), message
state and reactions, read cursors, accounts (passkey, email, and external
sign-in users) with their identities, passkey credentials, the roles
their external sign-in granted, and the apps they allowed on the external
sign-in page, profiles, memberships, push registrations
(with their keys, `push_id`, triggers and their filters, when they were last registered,
and whether they are failing, with the `reason`; and a webhook's mode,
`endpoint_id`, server address, and state: whether it passed a
verification, and whether its owner paused it or the server stopped its
failing calls; stored under their older names, `wake`, `format` with
`knock` for `thin`, and `error` for the reason, which older servers read),
when they were made, the status they choose with `me`, when they were last shown `offline`
(`seen`) and whether they are shown otherwise, so that after a crash those
who were get a `seen` at the next start (see Status), and their mutes and
room mutes, unexpired
sessions, device tokens, finished uploads and their files, the custom emoji
catalog, the title, description, and avatar set with `/server`, the VAPID key
and the webhook signing key the server made,
the values extensions keep (kind `ext/<name>`), and the
`log_id`, guest, account, and embed counters, so no `log_id` or `user_id`
is reused. What does not: connections and their `idle`, request
deduplication, email proposals, live text that had not ended, the unread counts kept per
room, which are counted again when needed, a webhook's `since`, so the
first call after a restart carries none, its queue of records, and its
retries, and the webhook call tokens, which stop signing in. A
verification that had not passed or failed starts again at start.
Registrations with no trigger this server supports for their kind are
dropped at start; a registration of a kind this server does not implement,
such as one a newer server stored, is not loaded, and stays in the store
as it is. Guests exist only while connected, so at start every guest
left in the store is retired as if its last connection had just closed,
logging its leaves; a write that had not finished fails, and its message is
republished without the embed.

Accounts keep their identities by scheme. Older servers kept an email
address, passkeys, and an external identity in fields of their own: those
accounts are converted when they load, and every account is still stored with
those fields too, so an older server can read what a newer one stored.

A store says which format its entries are in, with one entry (meta
`format`, `{"version": 5}`), written when the server first writes to a new
store, or opens one without it: every server before format versions wrote
format 1. Format 2 has
[owned users](#links-remote-users-and-delegation): a user a principal
manages names the principal's ID in `owner`, such as `~ext:irc-bridge`
for an extension, and an extension's bot has `bot: true`, where format 1
named a bot's extension in `bot`; a link's remote user has `remote`
(`{"server", "user_id"}`, with `bot: true` for one its network marks as
a bot), which a server of format 1 would take for a guest and retire,
and whose user_id it would keep as used, so that its link could not make
it again (`forgotten` marked one its link retired, which servers kept
until they kept nothing of such a user, and which today's deletes as it
starts);
and an account keeps the links it lets act as it in `delegations`, by the
remote server's address (`{"principal", "at"}`). The upgrade from format
1 moves each bot's extension to `owner`, as `~ext:<name>`, and stores
those users with the new format at once. Format 3 keeps each
entry of the links' message index, in a message's `remotes`, as an
object, `{"link", "room", "message"}` with `part` and `kind` when they
are not zero, where format 2 kept a `[link, room, message]` triple,
which a server of format 2 would fail to read. The upgrade from format 2
makes each triple an object, and takes a triple after the first of its
link and remote room in a message for the next part, as a message sent
in parts recorded them. Format 3 also has a remote user's `via`, the
address of the link that relays it from its server (`remote` `{"server",
"via", "user_id"}`), which a server of format 2 would take for a user of
a link to that server. Format 4 no longer lists the `log_id`s
of a message's snapshots in its entry (`records`), which grew with each
edit and was stored again whole with it: the record of each snapshot
after the first names the one before (`prev`, its `prev_log_id`), and
the server finds a message's snapshots back from the current one its
entry names, and a server of format 3 would drop a message whose entry
lists none. The upgrade from format 3 leaves message entries and records
as they are: the server reads an entry's `records` until it is stored
again without them, and finds the snapshots whose records name no
previous one by the `message_id` they carry. It deletes push
registrations of kind `relay`, which protocol version 11 retired.
Format 5, today's, keeps the history as the store's own records and
messages, which a server of format 4 would find none of, where format 4
kept them as entries of kinds `record` and `message`. The upgrade from
format 4 reads those entries as format 4 did, writes each record, naming
its message and the snapshot before it, and each message that kept a
snapshot, as the store's own, and deletes the entries, in one batch with
the format, before the server writes anything else: a large store takes
as long to upgrade as it took to load before. A server from before format versions does
not read the version, so open a store of format 2 or later with none of
those. aprond opens a store of its format, or of
an older one,
which it upgrades as it loads, a step for each version, and refuses one of
a newer format, naming both versions: run an aprond that knows it, as an
older one could misread what a newer one stored. Upgrades are one way;
roll forward, not back.

For contributors, the rule is that an entry's field that is absent reads
as its initial value, the zero value, as from a store an older server
wrote: so a field added to an entry, which an older server ignores, needs
no new version, as a room's `retained_id` (History retention) did not. A
change that an older server would misread, or that makes it lose what a
newer one keeps, takes one: the format version goes up (`storeFormat`), and
the upgrade from the previous version goes in `storeUpgrades`, tested with
a store of the previous version's shapes, as `testdata/stored-*.jsonl` are
of format 1. Servers from before format versions read no version, so a
change they would misread is to be avoided as long as they may open the
store.

What persists as wrong with the server is listed in `Server.Health`, as
its faults, and by `--debug-addr` in expvar as `aprond.health`: the store
failing (at once), an extension's follower of the log or its `OnHistory`
retrying what fails (after a minute), and the push endpoints of a host
answering 5xx, or nothing (after a minute). Each has a code, such as
`store`, `follower:search.OnEventFrom`, or `push:fcm.googleapis.com`, says
what its latest failure said, and since when; it is logged once as it
begins, and once as it is resolved. Health is about health alone: what the
server measures, such as its history retention, is reported apart
(`RetentionStatus`), so that a check that asks for health often takes no
lock but the faults' own.

## Export and import

`aprond export <file>` writes the history of the store `--store` names to
one archive (apron-web's ARCHIVE.md, version 1; `-` for stdout, and a name
ending in `.gz` compresses it with gzip), and `aprond import <file>...`
adds the rooms of archives to it, gzipped or not. An import needs a store
that no server has open: aprond keeps its state in memory and writes it
through, so it would not see what an import writes, and would write over
it. `store.Open` locks a store that another process could open, as aprond
and an import do: `sqlite:` locks a file beside the database,
`<path>.lock`, which the operating system releases when the process ends,
so a crash leaves no lock behind. An import into the store of a running
aprond fails (`store.ErrLocked`): stop aprond first. An export and the
source of a copy only read, opened with `store.OpenReader`, which reads one
state of the store, as `sqlite:` does with one read transaction, so they
run beside aprond. They move a history between
servers, and between aprond and apron-server-cloudflare, whose backups
are archives of the same layout: each imports the other's (aprond's
`TestArchiveFromCloudflare`, and apron-server-cloudflare's
store-restore test of an aprond export). `aprond store copy <store>`
copies the store, entries, records, and messages, to another one that
holds nothing, such as from `sqlite:old.db` to `sqlite:new.db`. An
embedding program calls `archive.Export` and `archive.Import`, of the
`aprond/archive` package, and `store.Copy`.

An export holds every room, as `not_joined`, with its members, at most
10,000 of them in user ID order (`member_count` keeps their number, as a
listing is one line), then each room's records from its `history_log_id`
on, a page at a time, each page after the users it names that no earlier
part did; a move, which both of its rooms' logs hold, is written once.
The users are as far as the store knows them: a guest who left keeps no
user, and is named only by their records.

An import reads the archive twice, first to plan and then to write:

- A room the store has is skipped, with its records, but the default room
  with nothing logged past its creation, which a new server seeds: the
  archive's replaces it. A room listed with no history (`history_log_id`
  null) is skipped too. A record of a room the archive does not list, or
  below its listing's `history_log_id`, is a reference (ARCHIVE.md §3.1),
  and is left out.
- Records keep their `log_id`s. One the store holds at the same `log_id`
  with the same content is a duplicate, written once; one it holds with
  other content moves to the next free `log_id`, and an imported record
  after it that the move reaches moves on past it, so the records keep
  their order (`ImportReport.Moved`), as apron-server-cloudflare's import
  does. Every ID that names a moved record follows it, from one table of
  fields as apron-server-cloudflare's: `prev_log_id`, `reply_to`, a
  message's `message_id`, and the `room_id` of a thread or another room
  made on a server, which are the `log_id`s of the records that made them.
  Rooms that the store has are skipped whole, so a record moved into one
  of them stays in its room there.
- Each user a new room lists, or an imported record names, who has no
  account here gets a placeholder of the same user ID: an account owned by
  `~import`, which keeps their name, avatar, and rooms, and which nobody
  signs in as. A placeholder holds its user ID while it exists, and new
  users are not given it, but it does not reserve the ID for good, as the
  IDs of real users are (`used_id`). A user ID that cannot be one here, a
  system identity under `~`, or one a user here holds or once held, gets a
  placeholder of another, `imported-` and the ID, as
  apron-server-cloudflare's (`ImportReport.Renamed`), and every record and
  listing that names the user names it.
- The import's plan is written first, as a meta entry (`import`): a hash
  of the archive, the rooms it adds, the default room it replaces, and
  where the records that collided move. Then the records are written in
  batches, and the rooms, users, and messages in a last one, which takes
  the plan away. An import that failed part of the way leaves the plan:
  aprond does not start on the store, nor does an export read it
  (`ErrImportUnfinished`), until an import of the same archive goes on
  with the plan, as what it wrote would change what it decides, and writes
  the same; one of another archive is refused.
- A record whose `log_id` is past 2^53, or more than a day past now, is not
  valid: it would hold the server's sequence of `log_id`s there, or stop
  it from starting.

## Connections and liveness

The server answers the liveness ping `{"method":"ping"}` with
`{"method":"pong"}`, before authentication too (§3.2); the exact bytes are answered
without parsing, and a `ping` notification with other spacing, or with an
`id`, or with invalid params, is answered as well, with `pong` alone. It also pings at the
WebSocket level every 30 seconds and closes a connection that does not
answer within ten. A connection that sent liveness pings and then sent
nothing for three ping intervals plus the timeout (100 seconds) is closed:
its page is frozen or gone.

`--debug-addr` shows how busy the server is in expvar, under
`aprond.stats` (`Server.Stats`): the users signed in now (`users`, each
once), the connections signed in and not (`signed_in`, `not_signed_in`),
the sessions the extensions opened as their users among them
(`sessions`: each bot's, and those an extension opens to see what a
user its link acts as sees), the remote users of the extensions' links,
connected or not, but those a link forgot (`remote_users`), the rooms,
and
the push deliveries answered since the server started, by kind, `sent`
(a 2xx) and `failed` (anything else, no answer, or dropped at a queue's
bound); a webhook's call counts once, as its last attempt is answered,
and its verifications and error calls not at all. Under `engine` are package `apron/server`'s counts
(`server.Stats`): the network connections open, as `--max-connections`
bounds them, and the Local ones (the extensions' sessions, and the connections that
each extension's and each link's Actors act through), then, since the
server started, the connections `opened`, `refused` at capacity, and
closed because they `fell_behind`, their queue full, and the
`requests` handlers served and `duplicates` answered from deduplication
(§1.2). Each count is kept as a connection opens or ends, or as a
request is handled, never for each frame, so a broadcast costs what it
did; reading them takes the server's lock for a moment.

## Log and history

Every change is a record in one append-only log with a single server-wide
`log_id` sequence (commit time in milliseconds, or the previous ID + 1) shared
by room records, message snapshots, reaction sets, and memberships across all
rooms. A message's `message_id` is its creation `log_id`, and a room created by
a client uses its creation `log_id` as its `room_id`. Room records and message
snapshots after the first for their key carry `prev_log_id`: an edit names the
previous snapshot and a room update the previous room record. A move snapshot
also carries `prev_room_id`, the source room, whose log holds the earlier
snapshots. Reaction sets and memberships carry neither. Nothing is compacted,
and unless [history retention](#history-retention) is on, nothing is
discarded: each room's `history_log_id` is then the `log_id` of its creation
record. `latest_log_id` is the newest record in that room's log, memberships
included.

`history` returns a window of one room's log, or without `room_id` of the
log of every room the user joined, private rooms included, as one log: its
`latest_log_id` is the newest of those rooms', and its `history_log_id` is
where the server's log starts (the default room's creation, or, with
history retention, past what it discarded) whichever rooms the user is in,
so it never moves back; a user in no rooms gets an empty log with
a null `history_log_id`, ending just before that. The rooms' windows merge by
`log_id` until the page is full, and a move snapshot in two of them comes
once. One request without `room_id` catches a client up on what its rooms
logged since a checkpoint; a room joined later still has its earlier history
in its own log. Either is
partitioned into `rooms`, `messages`, `reactions`, and `memberships`; an empty
array is omitted. `limit` (default 100, clamped to 1000) counts records of
every kind, and `first_log_id`/`last_log_id` span all of them; an empty window
has neither. A page also ends, with `more: true`, once its records reach
4 MiB, keeping at least one record, so continuing from `first_log_id` or
`last_log_id` pages through large records as usual. Records are stored as the
JSON they are sent as (without escaping `<`, `>`, and `&`), and a history
reply is assembled from them without decoding them. Records keep the user
objects they were logged with. A window bounded to one `log_id` (`after` equal to
`before`) returns exactly that record from the room's log, so a client walks a
message's edits back through `prev_log_id`, asking the room in `prev_room_id`
after a move. Any user may page the history of any room they can see,
joined or not: every room but [private](#rooms-threads-and-membership) rooms
they are not in.

## History retention

By default the server keeps every record in its store, so the store grows
with the history, about 700 bytes for each message of 200 bytes of text in
a SQLite store; its memory does not, as it reads the history from the
store (a SQLite store of 100,000 messages opens in about 3 ms, holding
about 0.2 MiB of it, where a server that kept history in memory took
680 ms and 74 MiB: `BenchmarkStoreOpen`). History retention bounds the
store, and is off unless one of these is set:

- `--history.records <n>` (TOML `[history] records`, `Config.HistoryRecords`)
  keeps each room's newest `n` records, of every kind;
- `--history.max-age-days <d>` (`[history] max-age-days`,
  `Config.HistoryMaxAge`) keeps each room's records of the last `d` days, by
  their `log_id`, the time they were logged.

With both, a record goes once either lets it go. The server discards as it
starts and then once a minute (a sweep), so a room holds up to a minute's
records past its limit. A sweep discards in passes of at most 5,000
records, the oldest rooms' first, each holding the server's lock and
writing one batch of the store by itself, and leaving the state, and the
store, consistent on its own; while records are still due, the next pass
comes 10 ms later, so turning retention on for a long history catches up
without holding up requests for long (`BenchmarkRetentionCatchUp`: a
SQLite store of 200,000 messages retained to 1,000 catches up in about 3
s, at most 21 to 37 ms a pass, while a post takes 0.3 ms; in one pass it
held the lock for 350 to 460 ms, and wrote 398,000 entries in one
transaction). Memory is then bounded by the rooms and their
limits, about 700 bytes a message times `records` for each room, or times
the messages a room gets in `max-age-days`; the largest rooms' are the
bound, as a quiet room keeps its few records. With `records` 10,000 a
server of 100 rooms keeps at most about 700 MB of history, and a SQLite
store about as much.

What retention discards, and what goes with it (PROTOCOL.md §4.3.3):

- **The start of each room's log.** A sweep discards a room's records
  before a `log_id`, and the room's `history_log_id` moves to that
  `log_id`, which `room_list`, `room_update`, and `history` report: the
  effective lower bound never moves back, and a client past it starts
  again from it (§4.3.5). A room's latest record is never discarded, so
  `history_log_id` is at most `latest_log_id` + 1, and an idle room older
  than `max-age-days` keeps nothing but goes on listing its room record in
  `room_list`, which comes from the room's state, not its log.
- **Memberships.** When the part discarded holds memberships, the room's
  log gets one membership record of every current member, each `joined:
  true`, newer than what goes, so that a client that replays the room from
  its `history_log_id` learns who is in it (§4.3.3). It is not sent live:
  it changes nothing a live client knows, and in a room of thousands it
  would be as large as the room for every member; a client that recovers
  from `latest_log_id` pages to it.
- **The log without `room_id`.** `history` without `room_id` pages the log
  of the user's rooms, which starts at the latest `history_log_id` of the
  rooms that discarded anything (the server's log), so that from there on
  every one of the rooms' records is there; records of rooms that kept
  more are left out of it, but are in their own rooms' history.
- **Messages.** A record that no room's log holds any more, a move
  snapshot only once both rooms let it go, is taken out of the server's
  log and deleted from the store. A message none of whose snapshots is
  left goes with them: its state, its store entry, and its reactions; its
  uploads are released, as a deletion releases them, and their files are
  removed. A message keeps its snapshots that are left, usually the
  newest of them, and history no longer has its older ones, so walking its
  edits back through `prev_log_id` stops at the first discarded one.
- **What is being written.** The records of a message whose embeds are not
  finished, an upload not yet written or live text still being written,
  and everything after them in their rooms, are kept until they are.
- **References.** A message that replied to a discarded one keeps its
  `reply_to`, which names a message history no longer has; a new reply to
  it is `invalid_params`, as to a message that never was, and it wakes
  nobody (§4.9). A read cursor that names a discarded message keeps its
  `log_id`, from which unread counts still count, and the unread counts
  kept for push are counted again from what is left. Reaction records go
  with their part of the log; a message's reactions stay with it.
- **Extensions.** Followers of the log (`OnEvent`, `OnEventFrom`, `Follow`)
  get the records that are left: one that starts from 0, such as
  `examples/search`, rebuilds from them, and a `Follow` behind what was
  discarded logs a warning once and goes on from what is left.
  An extension that keeps messages of its own lets go of older ones with
  `Registrar.OnHistory`, which is called with the rooms whose
  `history_log_id` moved, each at its latest, on a goroutine of its own,
  as `examples/search` does with its index; it is not ordered with the
  followers, so an event before its room's floor that comes after it is
  ignored. `Host.HistoryLogID` reads a room's `history_log_id` at any
  time.
- **The store.** Discarded records and messages are deleted in the
  sweep's batch, which counts and reads them from the store, without
  their bodies, with the rooms' new `history_log_id`s (kept in each
  room's entry as `retained_id`) and every entry that lagged behind its
  records (see Storage): a restart restores what was retained, and nothing
  else. SQLite reuses the space of deleted rows for new ones, but does not
  shrink the file: `sqlite3 aprond.db VACUUM` does, with the server stopped.
  A room that has held no more than `--history.records` since a pass
  last counted it is not counted again until it has a newer record.

`--debug-addr` shows what retention did in expvar, under
`aprond.retention` (`Server.RetentionStatus`): whether it is on, the floor
of the log without `room_id` (a `log_id`, a decimal string, and `null`
before anything was discarded), when the latest pass ran and how long it
held the lock, the passes, the records and messages discarded since the
server started, and the backlog, the records due past what a pass
discards.

What retention keeps true, which tests check after every pass (the
`invariants` helper of package aprond, run by the retention tests and a
randomized one of posts, edits, moves, deletions, reactions, joins,
leaves, and passes):

- each room's `history_log_id` never falls, and is at most its
  `latest_log_id`;
- the floor of the log without `room_id` never falls, and is the latest
  `history_log_id` of a room that discarded;
- no room's log holds a record before its `history_log_id`, nor is one
  served before it or the floor, and `room_list` says the same bound;
- the server's log is the rooms' logs together, in `log_id` order;
- every message has a snapshot, every snapshot of it is in the log, and
  every snapshot in the log is its message's;
- no embed outlives its message;
- a restart from the store restores the same rooms' logs, messages, and
  floor.

Retention does not compact (§4.3.4): the server keeps every record it
retains as it was logged. Nor does it load discarded history from the
store on demand: what is discarded is gone, unless an archive (below)
keeps it.

### Design: an archive below retention (not implemented)

A server that wants all of its history kept, but only the recent part in
its store, would give retention somewhere to put what it discards: an
archive sink, a tier of history below the store's, read on demand as the
store is.

- **Layout.** Chunks of the whole log, every room's records over a stretch
  of `log_id`s, about 10,000 records each, each one complete ARCHIVE.md v1
  file written with `apron/archive` (a header, then its records as
  history parts, with the rooms of a move's `log_id` in an extension line
  other readers ignore), gzipped, named by its first `log_id`
  zero-padded so that names sort as the log does:
  `<first log_id, 20 digits>.jsonl.gz`, in a directory or a bucket.
- **Copy before trim.** A pass copies what it would discard into the next
  chunk, and discards only what the sink holds: the sink's copy marker,
  the newest `log_id` it holds a copy of, kept in the store, bounds each
  room's discard as live writes do now. A sink that fails stalls the
  copy, and retention keeps the hot log as it is meanwhile (it grows past
  its limit rather than lose history), with the stall, when it began,
  and the step that failed in `RetentionStatus` and expvar, cleared by
  the next copy that succeeds.
- **Reads.** A history page whose window reaches below a room's hot floor
  reads the hot log, then the chunks below it for the rest of the
  window, outside the server's lock (with `Reply.Reserve`), and merges
  them by `log_id`; the hot log wins where both hold a record. A room's
  `history_log_id` is then the archive's floor, the oldest chunk's first
  record, and the hot floor only says what is in memory.
- **Interface.** A tier is append (a chunk of records, idempotent by its
  first `log_id`), scan (the chunks over a stretch, for a page), read
  (one record), floor (what it holds from), and trim (drop chunks below a
  floor); a link between the hot log and the sink holds the copy marker
  and the stall. Its invariants are the cloudflare server's I1 to I6:
  floors ordered and never falling, copy before trim, nothing served
  below a floor, every record at or above the published floor held by
  some tier, steps idempotent, and the published floor the deepest
  tier's.
- **What to leave out** of that design until it is needed: a middle tier
  (their D1), budgets for maintenance work, a single server-wide floor
  (rooms keep their own here), and the queue of rewrites delivered down
  the tiers, which only purging or renaming a user's records needs.

## Identity and profiles

An `auth` request's `agent`, the client's implementation string, is
accepted with any scheme, and kept on the connection only for
`/users online`. A scheme the server does not offer is
`unsupported` (§3.2): one it does not know, and `webauthn`, `email`, and
`token` while their sign-in is not configured.

Removing every sign-in scheme (passkeys, email, external) does not lock
out the sessions the server already issued: a server with no schemes still
accepts `token` for a session token it holds, and for a bot's service
token, so that accounts made in process, and those made before the schemes
were taken away, still sign in (device tokens do not). To lock accounts
out, revoke their sessions explicitly too: `Server.SignOut` (or
`Host.SignOut`) for an account, which ends its session and device tokens,
or the account's own `account.sign_out` ([Passkeys](#managing-passkeys)).

`auth` with scheme `guest` assigns `guest_<n>` from a server-wide counter
(`guest_1`, `guest_2`, …) and honors an optional requested `name`. A
`user_id` is never empty and has no whitespace or control characters
(§2.4), so requesting one that is (or one that is not a string) is
`invalid_params` with any scheme, and the `auth` changes nothing. A
requested `user_id` is honored when it follows the suggested convention for
user-chosen IDs (Appendix A.3): when it starts with a letter, uses only
`[A-Za-z0-9_.-]` (ending in a letter, digit, or `_`; at most 64 characters),
does not start with `guest_` or `user_` in any case, names no room (ignoring case), was never
assigned, ignoring case, and is not granted a role (`--role`); otherwise the
guest gets the next unused `guest_<n>`. So no user is ever given a
`user_id` starting with `~`, which are the system identities `~room` and
`~private` ([Commands](#commands)). The `guest_` namespace belongs to the
guest counter, and `user_` to that of accounts made without a guest (by
email, a passkey registration, an invitation, or external sign-in): a
request such as `guest_7`, `GUEST_7`, `guest_07` or `guest_x` is refused
rather than taking a number out of sequence or impersonating a
counter-assigned guest. Every guest `auth` takes exactly one counter value
unless its requested ID is honored, so the latest guest number is roughly
how many guests the server has admitted (the counter is kept in the store). No `user_id` is ever reissued.

Accounts are users who signed in with a passkey, an email address, or an
extension's external sign-in, and extensions' bots and links'
[remote users](#links-remote-users-and-delegation) ([Extensions](#extensions)); they
keep their profile, rooms, and push registrations across connections and
restarts. An account has at most one identity of each scheme (an email
address, its passkeys, an external sign-in), and an identity belongs to one
account. `--role` grants them roles, such as
`--role admin=ada --role moderator=bob@example.com`. A bare holder names the
account with that `user_id`, ignoring case, and, when it is an email
address, the account with that address; any other identity is named only as
`scheme:subject`, exactly, such as `external:github:583231`, or as
`email:<address>` or `user:<user_id>`. A holder that names nobody, or a kind
the server does not know, stops the
server from starting. Roles are sent in current user objects (below), sorted, and are
shown beside names; `admin` and `moderator` may also remove people from
rooms and delete any message they can see, and `admin` may replace and remove any
[custom emoji](#custom-emoji) and set the server's title, description, and
avatar with [`/server`](#commands). Role names are lowercased, so `--role Admin=ada` grants `admin`.
A role a user holds grants what it permits; the server's access policy
may also show roles beside a user's, labels that grant nothing, which no
`--role`, invitation, or external sign-in may grant: in lobby mode
([Access modes](#access-modes)) `guest` on every guest, so that a guest
that takes a member's name, or a `user_id` like one, does not pass for the
member, `guest` and `welcomed` on a welcomed guest, and `waiting` on a
waiting account. They are reserved while a policy shows them
([Access policy](#access-policy)), `guest` always:
`--role` naming one stops the server from starting, `Server.Invite`
refuses an invitation that names one, and an identity's proof, such as an
external sign-in's, grants the others it names.
Guests hold no roles, and in public mode show none. A `user_id` granted a role but never used is reserved:
no guest or new account is given it, so nobody can claim it and then add a
passkey or address to inherit the role. So a grant by `user_id` applies to
accounts that already exist; grant a new admin by email address. Roles
follow the configuration: they change with a restart, or when a guest
signs up.

`me` merges into the caller's profile: a given field replaces its value, an
omitted field is unchanged, and an empty value removes it. `roles` cannot be
set and, like other unknown fields, is ignored. `name` is cleaned
(`aprond/internal/names`), by the same rules as in apron-server-cloudflare:
characters that show nothing or may mislead are dropped, such as controls,
bidirectional overrides, unassigned characters, and Hangul fillers; joiners,
variation selectors and tags stay only where they change how the name reads,
as in ❤️, 👩‍💻, and Persian, Hindi and Japanese names; compatibility
characters are mapped (NFKC), runs of spaces folded, and the ends trimmed. It is
capped at 64 characters; `avatar` must be an `https:` URL or a
`data:image/{png,jpeg,gif,webp};base64,` URL of at most 64 KiB (a larger
one is `too_large`); `ext` merges into the profile's one level deep (§4.12):
each key it carries replaces that key's value whole, a key whose value is
empty (`""`, `[]`, `{}`) is removed, keys it leaves out stay, `null` is kept
as an ordinary value, and `"ext": {}` changes nothing. Values are kept byte
for byte, integers beyond 2^53 included. The merged `ext` is at most 16 KiB
of JSON, or the `me` is `too_large` and changes nothing. `status` sets the
user's status ([Status](#status)). The result's `you` is complete and
carries a removed `name` or `avatar` as `""`.
Current user objects (`you`, `new` in `user`, and `users` in `room_list` and
`room_update`) carry `avatar`, `ext`, and `roles`, an account's `roles` always,
`[]` when it holds none, so a role taken away clears it (§3.3), and
`status` ([Status](#status)): in `you`, the chosen status, and
elsewhere the shown status, with `seen` when it is `offline`. Recorded
objects (`from` in messages and reactions, `user` in memberships) carry
only `user_id` and `name` as they were when logged. Room `members` are bare
`{user_id, status}` objects, carrying the shown status like every current
object in `room_list` and `room_update`, `offline` and `""` included
(§4.5), and `seen` with `offline`, whose complete objects are in the
accompanying `users`.

`you` in `auth` and `me` results, and `users`, are complete (§3.3): they
carry every profile field the server publishes, and clients replace the
object they keep with them. A `user` notification carries `user_id` and at
least the fields that changed, and clients merge it into the object they
keep: a profile change sends the complete profile, with each field it
removed, and each `ext` key it removed, as its empty value; a status change
sends only `{user_id, status}`, and `seen` with `offline`
([Status](#status)).

`user` notifications carry profile and identity changes; joins and leaves
are memberships. A profile change sends
`user` with `you` to the user's other connections and with `new` to everyone
who shares a room with them. A guest whose last connection closes is
retired, with a logged leave for each room it had joined; its `user_id` is
never reissued, so its records stay consistent. Accounts are never retired.

A sign-in to an existing account on a guest's connection is the guest's
departure, not a `user_id` change (§3.3): when that was its last
connection, the guest is retired as above, its leaves reaching the rooms'
members, the signing-in connection among them after its `auth` result
(§3.2), and the account then shows through its own status as on any
connection ([Status](#status)), so an invisible account, or one without a status,
shows others nothing new. A guest becomes a new account in place, keeping
its `user_id`, with a passkey registration, an email addition, or an
external sign-in, so this server never sends `user` with `old`: what it
posted and the rooms it is in stay its own. Its tier changes from the
guest tier to the one the [access policy](#access-policy) admits it with,
by default the member tier. A change of the roles it shows, as in lobby
mode, where the role `guest` goes, reaches others with `user` `new` (its
own connection's `auth` result carries `you`), and it joins its new
tier's default room after the result if that is another, as a welcomed guest
of lobby mode joins `general` ([Access modes](#access-modes)).

## Rooms, threads, and membership

Every room is visible to every user, except private rooms (below), and in
lobby mode every room but the Lobby and its threads to guests and waiting
accounts ([Access modes](#access-modes)). The
server does not push a room list at
sign-in: after `auth` the client lists its rooms with `room_list`, and later
changes arrive as `room_update`. `auth` is a barrier: each
connection's frames are processed one at a time, so requests sent right
behind `auth`, such as `room_list` and `history`, run with the authentication
the `auth` left (§3.2). An `auth` that authenticates nothing, such as a
failure, a WebAuthn `begin` step, or an email proposal, leaves it unchanged:
requests behind it are `denied` on a connection not yet signed in, and run
as before on one that is.

A connection receives records only for the rooms its user has joined. A
thread is a room like any other: its messages, reactions, and memberships go
only to its members, while members of its parent room receive its room record
when it is created or edited, as `room_update` `updated`, unless the thread is
private.

A room created with `private: true` is private for good: its record carries
`private: true`, and it is visible only to its members. This server fixes
`private` at creation (§4.2.4 lets it), so an edit keeps it whether it names
it or not. A thread created without `private` takes its parent's, so a
thread of a private room is private unless created with `private: false`. A user sees a room
when they are a member of every private room among the room and the rooms
it is a thread of: so a thread of a private room is visible only to that
room's members, members of the thread included, and a private thread of a
private room only to members of both. Someone can be added to a thread of a
private room only once they are in that room. Leaving or being removed from
a private room loses its threads at every depth: the user leaves those they
joined, which stops their deliveries, and their connections receive
`room_update` `left`, once, for the others they could see, never for a
private thread they were not in. To anyone else
a private room, its threads, and their messages are unknown: every request
naming them (`history`, `room_list`, `room_join`, `room_leave`, `room_set`,
`message`, `command`, `activity`, `reactions`, and a `reply_to` or
`read_message_id` naming a message in one) is `invalid_params`, as for an
unknown ID, and `room_list` never lists them. An author removed from a
private room can no longer edit or delete their messages there. Mentions in
a private room wake only its members.

Private rooms are how people talk directly: a client starts one with
`room_set` and `private: true`, often untitled (this server titles only
threads, so clients name it after its members), and adds the other people
with `room_join` and their `user_id`. Anyone can add anyone they share
nothing with, so a public deployment can bound the top-level private rooms
one user is in at once with `--max-private-rooms` (no bound by default),
guests included, whether they created them or were added: past it, creating one or being added to one is `denied`, and
the user leaves one to make room. Threads are not counted, since only a
private room's members can be added to its threads. With a bound, the
`server` frame advertises it as `ext.settings.private_rooms` under capability
`ext:settings`, which
[apron's `ext:settings`](https://github.com/shazow/apron/blob/main/extensions/ext_settings.md)
defines; its `read_cursors` is absent, so `true`, since the server keeps
read cursors.
There is no server-wide bound, and a private room is never removed: like
every room it keeps its full history, so one everyone has left stays, which
nobody can see or be added to again.

A message cannot move to a room that some who can see its current room
cannot see (`denied`): a move snapshot is logged in and delivered to both
rooms and names both, so it would show them the other room's `room_id` and
the message. So a message moves from a public room only to a public room,
and from a private room or its threads to rooms visible to all their
members, such as its public threads or any public room. A move out to where
more people can see the message leaves out `prev_room_id`, so it does not
name the private room to them. This deviates on purpose from PROTOCOL.md §4.3.1
and §4.4, which say a move snapshot names its source room: readers of the
destination cannot walk the message's earlier snapshots, which are in a
room they cannot see anyway. Its reactions go with it, showing who in
the private room reacted. For the same reason a reply cannot quote a
message that some who see the reply cannot see (`denied`): `reply_to` would
name it.

Every membership change is a logged record in the room's log,
`{"log_id", "room_id", "members": [{"user": {user_id, name}, "joined": true|false}]}`,
returned in `history`'s `memberships` array and delivered live in
`room_update` `memberships` (§4.2.3): the joining user's connections get one
`room_update` with the room in `joined`, its `members` and `users`, and the
membership; the leaving or removed user's get `left` and the membership;
the room's other members get the membership alone. A new identity's join to
`general` is no exception: its connections get the same `room_update`
`joined`, after the `auth` result, since every notification a sign-in
causes on its connection, the departure of a guest identity it leaves
included, follows the result (§3.2).
The server logs memberships for every user, guests included: a new guest's
join to `general` at `auth` (delivered to its connection after the `auth`
result), `room_join` and `room_leave` (for oneself or another user), the
creator's join when `room_set` creates a room, a `/kick` removal, a new email
account's join to `general`, and a guest's leaves when it is retired.

- `room_list` answers with `joined` (every joined room at any depth, never
  truncated) and `not_joined` (visible unjoined rooms: top-level ones, or
  with `parent_room_id` that room's threads, at most the 200 most recently
  active), each most recently active first. `filter` (`joined`,
  `not_joined`, or `all`, the default) leaves out the other array; an array
  it asks for is present even when empty. `parent_room_id` lists that room's
  threads; `room_id` lists one room and overrides `parent_room_id`. With
  `members: true` every listed room carries its `members`, and the
  result carries `users`, each listed member's current object once; without it,
  neither. `members` is complete unless the room has more than
  `--max-listed-members` (1000) members: then it lists that many, the most
  recently active (by their latest join or new message in the room), and the
  room carries `member_count`, the number of users who have joined it. The same holds for `room_update`
  `joined`. With `members: true` and `user_id`, `members` and `users` hold only
  that user, if they are a member, also past the limit, and no `member_count`. With `latest_log_id`, only rooms whose `latest_log_id` is greater
  are listed, and a result with `joined` also carries `left` (present even
  when empty): `[{room_id}]` of the rooms among those listed the user left or
  was removed from since then. Such a room is also in `not_joined` when the
  filter asks for it. A `latest_log_id` up to the latest change to what the
  user sees, such as its [scope](#room-scopes), is ignored, as §4.2.1
  allows: rooms it sees since, or no longer sees, may be older, so the
  result is a full listing, without `left`. Unknown rooms and filters are `invalid_params`. After
  the result, the server sends the read cursors it keeps for the listed rooms
  as `activity`: every member's for a joined room, only the caller's own for
  another.
- `room_join` and `room_leave` take a `room_id` and return `{}` after the
  `room_update`s above; joining a room already joined logs nothing and
  re-sends `room_update` `joined` to the calling connection only, and
  leaving a room not joined changes nothing. Joining or leaving a room does not affect its threads, and no
  `~room` messages are posted for joins and leaves.
- With a `user_id` of another user, `room_join` adds that user and
  `room_leave` removes them, delivered as any join or leave: the target's
  connections get `joined` or `left` with the membership, the room's other
  members, the caller among them, the membership alone. Any member of a room may add someone to it, which is how
  people join a private room; only the room's creator and users with the
  `admin` or `moderator` role may remove someone (`denied` otherwise). The
  user must exist (a connected guest or an account), or it is
  `invalid_params`; adding a member or removing a non-member changes nothing.
- `room_set` without `room_id` creates a room (optional `parent_room_id`,
  `private`, `title`, `description`, `ext`) and joins only its creator,
  logging the room record and then the creator's membership; the creator's
  connections receive one `room_update` with the room in `joined` (with
  `members` and `users`, and `latest_log_id` already the membership's) and
  the membership, then the result. A new thread that is not private goes to the parent's other members
  as `room_update` `updated`, without joining them. With `room_id` it
  merges its fields into the room's client fields (§4.2.4): a field it
  leaves out keeps its value, and `""` clears it. `parent_room_id` and
  `private` are fixed at creation and kept, and `ext` merges as `me`'s does
  (§4.12). The merged `ext` is at most
  16 KiB of JSON, or the request is `too_large`. The edit goes as
  `room_update` `updated` to the room's members, to the parent's members for
  a thread that is not private, and to the editor. Both return
  `{"room_id": ...}` after the `room_update`. Any authenticated user may
  create top-level rooms or threads (nested threads are allowed) and edit
  any room they can see, such as a bot keeping a thread's `description`
  current. `title` is a string of at most 1 KiB and `description` one of
  at most 16 KiB (longer ones are `too_large`), CommonMark by convention; the server never parses it. A thread saved without a title is
  titled from the first line of its description, or `Thread`.
- Posting does not require joining a room one can see: a poster who has not
  joined gets the result but not the broadcast.

On the requesting connection, every notification a request causes comes
before its result, and every result is queued while the state it describes
is locked, so a result reflects every notification before it: a `room_list`
sent after `room_leave` never lists the room.

## Access modes

`--access.mode` says who may see what before an admin or moderator lets
them in. `public`, the default, is aprond itself, with no access policy;
`lobby` and `private` are package `aprond/lobby`'s policy
([Access policy](#access-policy)), which aproncmd builds from the flags,
and which a program embedding the server sets itself:
`Config.Access, _ = lobby.New(lobby.Config{Mode: lobby.ModeLobby, Room: "lobby"})`.

- **`public`**, the default: anyone may sign in as a guest, or sign up,
  and see every room that is not private, as the rest of this document
  describes.
- **`lobby`**: newcomers see one room, the **Lobby**, and its threads.
  They introduce themselves there, and an admin or moderator welcomes
  them in with `/welcome`. Until then the rest of the server answers as if it
  did not exist.
- **`private`**: no guests, and nobody makes an account by themselves:
  only accounts sign in. (`--disable-guests` alone is not this: it leaves
  sign-up open.)
  Before a connection signs in, its `server` frame holds only what signing
  in needs (see [Extensions](#extensions)). See [Private mode](#private-mode).

[Invitations](#invitations) work in every mode, and make members.

The policy is also an extension, named `lobby`, which the server starts
first of the extensions without its being listed: it keeps the Lobby's
state in its store, and registers `/welcome` in lobby and private mode
and `/lobby` in lobby mode, so another extension's command of either name
stops the server from starting there; in public mode both names are free.
`(*lobby.Access).Waiting` reports whether a user waits, `Welcome` lets one
in as `/welcome` does and returns once that is stored, and `Open` whether
the Lobby is open.

### The Lobby

In lobby mode the server creates the Lobby at start, `--access.lobby-room`
(`lobby` by default), titled `Public Lobby`, with a logged room record
like `general`'s, and never removes it. If a room with that `room_id`
exists, it becomes the Lobby as it is, its whole log readable by anyone who
comes in: what members said there, and records of messages moved out of it,
with their text and the `room_id` they went to; `general`, where members start, a
private room, a thread, or a `room_id` that is a user's `user_id` cannot be
one, and stops the server from starting. A link's account and remote users
in a room that becomes the Lobby leave it as the server starts, and do not
join it again by themselves in another mode. Only admins and moderators
edit its record, and its threads' (`room_set`): a room a restricted tier
sees takes the capability `manage_rooms`, which the roles `admin` and
`moderator` hold, in place of `edit_room`, so that no member rewrites what
newcomers read, the Lobby's description being the server's for them
(`denied`, "Only an admin or moderator can edit the Public Lobby"). Its
threads are otherwise rooms like any other. Members are not joined to it: they join it like any other
public room, as admins and moderators who want to see introductions do.

Guests and **waiting accounts**, the **restricted users**, see only the
Lobby and its threads. Every guest shows the role `guest` in this mode
([Identity and profiles](#identity-and-profiles)), so nobody in the Lobby
can pass as a member by the name or `user_id` beside theirs:

- Every other room, and every message, reaction, and thread in one,
  answers as one that does not exist (`invalid_params`), in every request
  that names it (`history`, `room_list`, `room_join`, `room_leave`,
  `room_set`, `message`, a move, `reply_to`, `reactions`, `command`,
  `activity`, `read_message_id`), and `room_list` never lists it. A
  request without `room_id` addresses the Lobby, and a new restricted user
  joins the Lobby in place of `general`: the Lobby is its default room
  (`OnlyRooms`). The policy's tiers limit what a restricted user sees to
  the Lobby and its threads, met with any scope of its own
  ([Room scopes](#room-scopes)), and a newcomer, who has not signed in,
  sees what a new guest's tier does (`Host.Public`). A waiting account
  that joined other rooms while the server was public leaves them, logged,
  when the server starts in lobby mode, and a waiting account that is not
  in the Lobby, as when `--access.lobby-room` changed or it left the Lobby
  while the server was public, joins it then, its tier's default room, so it is
  never in no room.
- They may post, edit and delete their own messages, react, and type in
  the Lobby and its threads, within the same limits as everyone
  (`--messages-per-minute`; this server has no limits of guests' own).
  They start no room or thread, edit no room, add nobody to a room, and
  add or remove no custom emoji (`denied`, "You may not do that until an
  admin or moderator welcomes you in from the Public Lobby", the tiers'
  `Refusal`, for whatever they are refused). What a waiting account made while the server was public, such
  as rooms or emoji, gives it nothing once it is restricted again: it sees
  none of those rooms, so it neither posts, edits, nor kicks there. A
  guest also sets no avatar, with `/avatar` or `me`, and registers no
  push; a waiting account may, and manages its sign-in like any account
  (`/invite-device`, `ext:account`). Nobody may add a restricted user to
  another room (`room_join` with its `user_id` is `denied`, "wes is
  waiting in the Public Lobby; /welcome them first", or for a guest
  "guest_7 is a guest in the Public Lobby; /welcome them, and add them
  once they sign up", and for a welcomed one "… is a welcomed guest; add
  them once they sign up"). Push wakes
  them only from the Lobby. `ext:command_list` and `/help` list them no
  form they would be refused.
- Their user objects reach only those who share a room with them, as
  anyone's do. When one joins a room that others are in, the Lobby or one
  of its threads, those others get its membership, then a `user` `new`
  with its current object, its roles included, such as
  `{"user_id": "guest_7", "name": "Ada", "roles": ["guest"], "status": "online"}`,
  in place of the bare status others get of anyone's join; the status is
  left out when it is offline or none. So they see who is a guest from its
  first message, whatever name it took. Memberships and messages' `from`
  are recorded objects, which carry no roles, so that the role of a guest
  who signs up does not come back with its records.
- The Lobby's edge is decided by the tiers, not by who is in the Lobby
  now: nothing logged in the Lobby or its threads since it became one names
  a room outside them, which restricted users cannot see, those who come later included.
  A message moves neither out of the Lobby nor into it (`denied`, "A
  message cannot move to a room that fewer people can see", or "… that
  people who cannot see its room see"): a move snapshot is logged in both
  rooms and names both. A reply in the Lobby, or `/embed-append` there,
  cannot quote a message outside it (`denied`). A reply elsewhere may
  quote a Lobby message, since every member can see the Lobby. Moves
  within the Lobby and its threads are as anywhere. The server checks
  this of every move and reply across rooms while some tier limits what
  its users see, as it does for private rooms
  ([Access policy](#access-policy)), whether the Lobby is open or closed.

Admins and moderators (`--role admin=…`, `--role moderator=…`) are
members, so a server that starts in lobby mode gets its first admin by
granting the role to an email address or identity that then signs up, or
to the `user_id` of an account made with a passkey: an account `--role`
names is a member from the start, and a waiting account that holds
either role becomes one at its next sign-in, and as the server starts
(the policy's `SignIn`), or at once when it gains
the role while signed in, as by adding an identity that `--role` names:
the server asks the policy again whenever an account's roles change. Bots, and every other user
a principal owns, are members too: an extension's bot posts where it may
in any mode, and so does a link's remote user, a person of another server
by [trusted federation](#links-remote-users-and-delegation) (ext:remote)
included, the operator having added the link: where it acts is bounded by
the link's rooms (`Link.Share`), and closing the Lobby does not let it go.
A link's users never see the Lobby or its threads, though: no link shares
a room a restricted tier sees (`Link.Share`, and `Host.Remote` with one,
are refused), its account and remote users see none (`invalid_params`
when one names it), and nobody adds them to one (`room_join` with their
`user_id` is `denied`), so that what newcomers say there goes to no other
server, and nothing another server's people say lands where newcomers
read it.

The `server` frame of a connection that is not signed in, or is signed in
as a restricted user, takes its `description`, when no `--description` or
`/server description` sets one, from the Lobby's description rather than
`general`'s; a sign-in that changes which one applies is followed by a new
`server` frame, and so is an edit of the Lobby's description. Its
`welcome`, for the sign-in screen, is `--welcome`'s, else, while no room's
description is the frame's `description`, the mode's own (the frames of
members, whose description is `general`'s, alike):

- an open Lobby: "**Welcome to the Public Lobby.** Introduce yourself
  there as a guest; an admin or moderator can welcome you in. Register to
  keep your place, or sign in if you have an account." (the last sentence
  only where there is a scheme to sign up with besides guests);
- a closed Lobby: "**The Public Lobby is closed.** Sign in, or join with
  an invite link from an admin.";
- private mode: "**This server is invite-only.** Sign in, or join with an
  invite link from an admin."

A change of it, as `/lobby` opens or closes the Lobby, sends every
connection a new `server` frame. Lobby mode adds nothing to the protocol:
no capability or `ext` key says that a user is restricted, or that the
Lobby is open. Restricted users learn where they stand from the Lobby's
description, which clients show as the server's, from the `welcome`
before it has one, and from `~private` notices; clients learn which rooms
they see from `room_list` and `room_update` as always.

### Waiting accounts

In lobby mode an account someone signs up for themselves is a waiting
account: one a passkey registration makes on a connection that is not
signed in, in the client or on the [passkey page](#the-passkey-page); one
a new email address or external identity makes; and a guest that adds a
passkey, an address, or an external identity and was not welcomed, which
becomes a waiting account in place, as any guest's sign-up makes it an
account ([Identity and profiles](#identity-and-profiles)): it keeps its
`user_id` and stays in the Lobby, and shows `waiting` in place of
`guest`, which those who share a room with it are told with `user`
`new`. Its tier is `waiting`, stored
with the account (the policy's `SignUp` says so), and every sign-in finds
it so: a passkey, a session token's resume, a device or service token,
email, external sign-in, and the passkey page's code. An invitation's
account is a member, and so is an account whose roles make it an admin or
moderator, or that `--role` or an allowlist names.

User objects carry a role the policy's tiers show of where a user stands
(`TierOptions.Roles`), which grants nothing, and which the store does not keep:
`waiting` on a waiting account, in lobby and in private mode, and
`guest` and `welcomed` on a welcomed guest; a guest that is not welcomed
shows `guest`, as in public mode. `waiting` and `welcomed` are reserved
while the policy is configured, in lobby and private mode, as `guest`
always is: no `--role`, invitation, or identity grants them
([Identity and profiles](#identity-and-profiles)), and an extension's
`User.Roles` leaves them out. Waiting accounts are never retired, like
any account.

### Welcoming

`/welcome <user_id>`, in any room, for admins and moderators, bots that
`--role` makes one included, such as `--admin-token-file`'s admin (`denied`
otherwise, "/welcome needs one of the roles admin, moderator", and not
listed in their `/help`; `/lobby` is refused alike), takes its user from, in
order: the one user in `body.mentions`, whatever the command's text says
(a client's mention text may be a display name); else a `user_id` typed as
the one word after the command, with or without a leading `@`; else the
author of the message the command replies to (`reply_to`), if the sender
can see it, so replying `/welcome` to someone's introduction welcomes them.
Several mentions, with a reply or without, or no user at all, are
`invalid_params`:

- **A connected guest** becomes welcomed, for as long as it is connected:
  its tier is `welcomed`, its connections get `user` with `you`, carrying
  `roles: ["guest", "welcomed"]`, and those who share a room with it `user` `new`
  with the role; then its connections get a `~private` notice in the
  Lobby, "@ada welcomed you. Add a passkey to finish joining; until you
  do, closing this page ends your visit." ("Add a way to sign in" on a
  server without passkeys). It is still restricted. When it adds a
  passkey, an address, or an external identity, it becomes a member
  account in place ([Identity and profiles](#identity-and-profiles)),
  keeping its `user_id` and the Lobby: the result's `you` is the account,
  without the `guest` and `welcomed` roles, which those who share a room
  with it are told with `user` `new`, and its connections get the
  `room_update`s below, the join to `general` after the result. If it
  disconnects first, the
  welcome goes with it; if it signs in to another account, that account
  is what it is.
- **A waiting account** becomes a member at once: its tier is cleared in
  the store; its connections get `user` with `you`, without the `waiting`
  role, while those who share a room with it get `user` `new`; then the
  `room_update` below, and a `~private` notice in the Lobby, "@ada
  welcomed you in." Nothing needs to reconnect.
- **A member** is left as it is.
- **An unknown user** is `invalid_params` ("Unknown user "wes"; a guest
  who has left needs an invite link instead"), and so is a guest that
  leaves while it is being welcomed ("Guest guest_6 has left; send them an
  invite link instead"). A typed `user_id` that matches none is tried
  again in lower case, as `user_id`s are, so `/welcome Wes` finds `wes`.

A welcome changes the user's tier only from the one it was planned from
(`AccessCore.SetTier` compares and sets), so two `/welcome`s at once, or
a welcome that crosses a sign-up, never leave an account in `welcomed`:
the later one finds the new tier and answers for it.

A restricted user that becomes a member joins `general`, its default room
now, and keeps the Lobby. What it sees widens as a scope's widening does
([Room scopes](#room-scopes)): its connections get `room_update`
`updated` with the threads of its rooms that it sees now, if any, and
then `room_update` `joined` for `general`, with its `members`, `users`,
and the membership, as any join. The other top-level rooms it sees now
are not announced, as a new room is not: `room_list` lists them, and a
`latest_log_id` from before its admission, the join's own included, is
ignored, so the result is a full listing (§4.2.1), without `left`. A
client that sees its user's `waiting` role go, or a join it did not ask
for, lists its rooms again. If the Lobby's description is the server's
for newcomers and differs from what members see, a new `server` frame
comes first. The welcomer gets a `~private` notice in the command's room
saying which of these happened, before the `{}` result.
`(*lobby.Access).Welcome` does the same for a program, and returns once
the change is stored.

### Closing the Lobby

`/lobby close` and `/lobby open`, in lobby mode only, for admins and
moderators (`denied` otherwise, and not listed in their `/help`), close
the Lobby to newcomers and open it again; closing a closed Lobby, or
opening an open one, says so ("The Public Lobby is closed already.") and
changes nothing. `/lobby` alone shows whether it is open; anything else
after it is `invalid_params`. There is no `/toggle`. Whether it is
closed is kept in the `lobby` extension's store across restarts. While it
is closed:

- A connection that is not signed in gets the frame private mode sends:
  no `guest` in `auth`, `signup` `["token"]`, no description taken from a room,
  as in private mode. A guest `auth` is `unsupported` ("The
  Public Lobby is closed; sign in with an account"), and nobody may make
  an account by themselves: a code is mailed to no new address, and
  neither a passkey registration ("The Public Lobby is closed. Ask for an
  invite link.") nor external sign-in makes one. An
  [invitation](#invitations) still makes an account, a member, and so does
  an address or identity the operator names, as in private mode: one
  `--role` grants a role, or an allowlist names. Accounts sign in as
  before.
- Each connected guest, welcomed or not, gets a `~private` notice in the
  Lobby, "The Public Lobby is closed", then the error about the connection
  as a whole (PROTOCOL.md §1.1), without `id`,
  `{"error": {"code": -32001, "message": "The Public Lobby is closed. Ask for an invite link."}}`
  (`denied`), so clients do not reconnect by themselves, and its
  connection closes with WebSocket status 1008 (policy violation), the
  error's message as the reason (`Host.Disconnect`).
- Waiting accounts still sign in, see the Lobby, and can be welcomed.
- Members still see the Lobby.

Each change sends every connection a new `server` frame
(`AccessCore.SignUpSchemesChanged`), then the sender a `~private` notice. Opening
the Lobby makes all of its history public again, what members posted
while it was closed included.

### Private mode

In private mode an account is made only on someone else's word:

- **Refused**: every way to sign oneself up. A passkey registration on a
  connection that is not signed in, in the client or on the
  [passkey page](#the-passkey-page), is `denied` ("This server is
  invite-only. Ask an admin for an invite link."), without an invitation. An email
  sign-in for an address no account has mails no code, and the proposal's
  answer reads the same as for an address an account has, as it does for an
  address an allowlist leaves out, so it tells nobody who has an account.
  An external sign-in for an identity no account has is refused on the
  sign-in page ("You can't sign in … with this account"), and a code for
  one is `denied` with the same message as a passkey's. Email and external
  sign-in carry no invitation, so they make no new account here.
- **Allowed**: an [invitation](#invitations) presented with the token
  scheme or a passkey registration (an admin's or moderator's
  `/invite-code`, `Server.Invite`, `Host.Invite`, or the private example's
  `/invite`); an identity the operator names, which is not
  self-directed: one an extension's allowlist (`RestrictSignIn`) names, as
  in the [private example](examples/private)'s `/allow`, and one
  `--role` (`Config.Roles`) grants a role, by address or `scheme:subject`;
  and `/welcome` of a waiting account left from lobby mode (below). With
  an allowlist, an identity must be on it as well, whatever `--role`
  grants it.
- Every existing member signs in by any scheme, a session, device, or
  service token included, and adds a passkey, an address, or an external
  identity to their own account as anywhere.

A new server gets its first admin by granting the role to an address, or
an external identity, with `--role`, which then signs in by email or
external sign-in, and invites the rest with `/invite-code`. A server with
passkeys alone has no such way, since a passkey registration needs an
invitation, which only an admin or moderator makes: start it in public or
lobby mode, register the passkey, grant its account's `user_id` the role
with `--role admin=<user_id>`, and restart in private mode. A program
embedding the server can instead make an invitation with
`Server.Invite`.

`server.signup` lists `token`, the scheme an invite link signs up with,
as apron-server-cloudflare does: `["token"]` without an allowlist, and
never `webauthn`, though an invitation's passkey registration uses it,
which stays in `server.auth`; with an allowlist, also the schemes an
allowlisted identity may sign up with, such as `email`, as on any server
whose sign-in an extension restricts, so it is absent when that is all of
`server.auth`. Its `server.welcome`, without `--welcome`, is "**This
server is invite-only.** Sign in, or join with an invite link from an
admin." ([The Lobby](#the-lobby)).

`/welcome <user_id>` exists in private mode too, for admins and
moderators, only to let in the waiting accounts an earlier lobby mode left:
it clears the tier, and from then on the account signs in as a member,
and joins `general`; it was signed out at start, so it has no connection
to tell, but a session or device token it kept signs it in again. Guests do not exist there, and nothing makes new waiting accounts.
Its target rules are lobby mode's: a member is left as it is, and an
unknown user is `invalid_params`. `Waiting` reports such an account, and
`Welcome` lets it in. An allowlist entry does not, nor does a `--role`
grant, but of `admin` or `moderator`, whose holder signs in as a member
and joins `general` (the policy's `SignIn`).

### Switching modes

The mode is read at start; the store keeps nothing of it but the waiting
tiers and whether the Lobby is closed:

- **public to lobby**: existing accounts are members, and the Lobby is
  created.
- **lobby to public**: waiting accounts sign in as members (the tier is
  kept, and ignored, since no tier `waiting` is defined then, and the
  server reads one it does not define as `member`), and see every public
  room, but stay in the Lobby alone until they join others, `general`
  included. The Lobby stays an ordinary public room. Back in lobby
  mode the tiers apply again, and those accounts leave any other rooms
  they joined.
- **lobby to private**: waiting accounts may not sign in (`denied`, "Your
  account is waiting for an admin or moderator to welcome you in", which
  their session and device tokens are answered with too), and are signed
  out at start: their service tokens, push registrations, and the apps
  they allowed are forgotten, while their session and device tokens, what
  they posted, their profiles, and their tiers stay, until `/welcome` lets
  one in, when those tokens sign it in again. An admin or moderator by `--role` is
  never waiting.
- **private to either**: nothing to migrate.
- **to a version from before access modes**: that version drops the tier of
  a waiting account that signs in, which is then a member for good, also
  back in lobby mode. To roll back without letting waiting accounts in,
  keep them out until you are on this version again.


## Messages

Message notifications and history `messages` are flat snapshots:
`{message_id, log_id, prev_log_id?, prev_room_id?, room_id, from, body?, reply_to?, deleted?, ext?}`.
`message` creates a message when `message_id` is absent and, when it is
present, replaces every client field (`room_id`, `body`, `reply_to`,
`deleted`) with the submitted state, and merges `ext` into the current
snapshot's as `me` does (§4.12), so a save that leaves `ext` out keeps it.
A creation, and a save onto a message whose current snapshot is a
tombstone, merges into an empty `ext`.
Saves apply in server order, each merging into the snapshot current then,
so concurrent saves of different `ext` keys both survive. The merged `ext`
is at most 64 KiB of JSON, or the save is `too_large` and changes nothing. Without `room_id` the message goes to
`general`; an unknown `room_id` is `invalid_params`. A new message with no
`text` and no `embeds` is `invalid_params` (§3.5.1). The broadcast reaches the sender's connection before the result when
the sender has joined the room. `body.mentions` must be an array of
non-empty strings (`invalid_params` otherwise) and lists at most 256 users
(`denied` past that).
`from` is assigned from the authenticated connection and preserved across
edits; server fields in requests are ignored, and unknown top-level keys are
dropped (extension data belongs in `ext`, whose values are kept byte for
byte).
Edits and moves require the creating identity, and so does deletion,
except by a user with role `admin` or `moderator`, who may delete any
message they can see. A missing
`body.format` means `plain`. Posting to a room does not join it.

Deletion is a save with `deleted: true` and yields a tombstone without `body`
or `ext`: such a save drops `ext` (§4.12).
The server then redacts the message: its earlier snapshots become tombstones
at their original `log_id`s, and the content of its hosted embeds is deleted.
A client that kept one of those snapshots replaces it with the tombstone at
the same `log_id` when it reads it again, since at an equal `log_id` a
tombstone wins (§2.3).

`reply_to` is a bare `{"message_id": ...}` reference on input and in
snapshots. It may name a message in any room the sender can see, including a
tombstone, but not the message itself. A thread started from a message
carries that message in its first reply's `reply_to`, by the clients'
convention; the server keeps no other link between them.

A save with a different `room_id` moves the message. The destination must
exist. The move snapshot is logged in and delivered to both rooms, so it
appears in both rooms' history, and carries `prev_room_id` naming the source
room, where earlier snapshots stay. If the message has reactions, a
`reactions` record carrying every non-empty set is then logged in the
destination room, before the result.

## Embeds, uploads, and live text

Every embed gets a server-assigned `embed_id` (`embed_<n>`). A save keeps an
embed by sending it back with its `embed_id`; its `kind` and the fields the
server owns (an upload's `url` and `og`, live text's `url`, a terminal's
`og`, a finished terminal's `output`) are restored from the server's records, while other
fields come from the save. An embed sent without `embed_id` is new, one
left out is removed and its hosted content deleted, and an unknown
`embed_id` is `invalid_params`. `og` sent by clients is dropped: the server
describes only media it hosts. A link's write in a room it mirrors, a
copy of the owner's message, is the one exception: its embeds are kept
as the owner sent them, `og` and an upload's `url` included, with
`embed_id`s of this server's and no write URL, and one still to be
written, a pending upload or live text, is `invalid_params`
([Trusted federation](#trusted-federation)).

New `upload`, `terminal`, and `append` embeds get a one-time write URL,
listed in the `message` result as `embeds: [{embed_id, kind, write_url}]`,
which follows the pending snapshot's broadcast. The sender PUTs the content
there (§4.8.3); other methods are `405`. A write URL expires after five
minutes unused, and a write that never starts or fails is finished by
publishing the message without the embed. A write to a URL that is unknown,
used, or expired, or whose embed was removed, is answered `404` at once and
its connection closed, without waiting for its body to end. The server
publishes the snapshot that finishes a write before it answers the `PUT`.
The bytes of upload bodies still arriving are bounded too, by the hosted
storage (`--upload.max-storage-mb`), which counts only finished uploads:
a write whose body would take them past it fails with `507` and
`Retry-After`. Only bytes that arrived count, so a slow writer holds no
more than it sent. A finished upload's file is synced before it is
recorded, and a failure to write it is `500`.

A write belongs to the account whose request made its URL, and lasts only
as long as that account may make it: it may sign in (an
[extension's allowlist](#extensions) names it), and it can see the room the
message is in, or will be posted in. The server checks this when the write
starts and again when an upload finishes, and a write that fails it is
`403` and finished as a failed one is. When the account loses access
before the write finishes, by being signed out (taken off the allowlist) or
leaving a private room, the server ends it at once: a write that has not
started, or an upload still arriving, fails, and live text being written
finishes with what arrived, its writer answered `403`. An extension's
[LiveWriter](#extensions) gets `ErrLiveTextEnded`. A guest that leaves, as
by reloading its page, is no such loss: what it started goes on.

Write URLs, and the `url` of an upload or live text, are bearer
capabilities: whoever holds one may use it without signing in, which lets
a shell, `curl`, or an `<img>` use them. A file or live text URL keeps
working for as long as its embed is kept, whoever its account is
afterwards, so signing an account out, or removing it from a room, does not
withdraw the URLs that others, or it, already hold; removing the embed or
its message does (an edit, a deletion). Each URL carries a random secret,
and the server never lists them apart from the messages that hold them.
A deployment that must withdraw what an account could read should treat
the URLs it was sent as disclosed.

- **Uploads** (at most 20 MiB each, and 20 MiB for one message's uploads
  together; a message has at most 32 embeds, `denied` past that). While pending the embed has no `url`. When
  the write finishes the server publishes a snapshot with `url` set to the
  hosted file and, for images and playable media, `og`: `image` (PNG, JPEG,
  GIF, and WebP with `width` and `height`; the sender's `og.image.alt` is kept,
  cut to 1 KiB),
  `video`, or `audio`, plus `title`. Files are served sandboxed
  (`Content-Security-Policy: sandbox`, `nosniff`); only images, media, and
  plain text are shown inline, and markup, script, stylesheet, and
  WebAssembly types are never served as such. An avatar must decode as the
  image type it declares.
- **Live text** (`terminal` and `append`,
  [PROTOCOL.md §4.8.3](https://github.com/shazow/apron/blob/main/PROTOCOL.md#483-writes)):
  the embed has no `url` until its write starts; then a snapshot adds it,
  `/live/<embed_id>/<secret>` (a command's message is posted then, with
  it). Readers `GET` it for the kept text from
  its start, followed by more as it arrives, until the text ends; it is
  served as `text/plain; charset=utf-8` with `X-Content-Type-Options:
  nosniff`, `Content-Security-Policy: sandbox`, and `Cache-Control:
  no-store, no-transform` and `X-Accel-Buffering: no` (a proxy in front
  that compressed or buffered it would hold the stream back until it ends;
  nginx honors the second, and other proxies need their response buffering
  turned off for `/live/`). The writer sends a streaming `PUT` body, such as `curl -T -`
  from a pipe, and one writer at a time (another is `409`). The text ends
  when the body ends (the writer gets `204`), after one hour, or once the
  writer has sent 16 MiB or an append is full (`413`); see the `--live.*`
  flags. A writer whose connection drops before its body ends ends the
  text at once (there is no grace period), and the text keeps what
  arrived. The writer cannot continue it: another `PUT` to the write URL
  is `409`, or `404` once the text has ended. Saving the
  message without the embed ends the text early, and the save is the
  snapshot (the writer gets `204`, as the text it sent was taken). Live text that had not ended when the
  server stopped fails at the next start, as other unfinished writes do:
  its message is republished without the embed.
- **Terminals**
  ([PROTOCOL.md §4.8.6](https://github.com/shazow/apron/blob/main/PROTOCOL.md#486-embedterminal)):
  the server keeps the last 64 KiB of the output, cut with §4.8.6's
  `keep_last`: from the first byte below 0x20 in it, or else from the
  first byte outside 0x80–0xBF. A new reader reads from there. A reader
  that falls so far behind that output it has not read is gone (the
  server holds at most twice what it keeps) fails, so that it reconnects
  and reads from there afresh, rather than skip what it missed. When the
  text ends, the server publishes a snapshot whose embed carries the kept
  text (invalid UTF-8 replaced with U+FFFD) as `output`, in place of
  `url`. The `url` then serves the `output`, also after a restart.
  A terminal's `og` describes it, for clients that don't render terminal
  embeds and show its card, which opens `url`: its `title` is the embed's,
  following a rename (`Terminal` without one), and its `description` is
  "Terminal output. Open it to watch.". A request for a terminal's `url`
  with `Sec-Fetch-Mode: navigate`, a browser opening it as a page, is
  redirected (`302`) to `--live.terminal-viewer`, with `stream=<url>` in the
  fragment, which never reaches the viewer's host; other requests
  (`Vary: Sec-Fetch-Mode`) get the text. So does a browser when `url` is
  `http` and the viewer `https`, since the viewer reads only `https`.
- **Appends**
  ([PROTOCOL.md §4.8.5](https://github.com/shazow/apron/blob/main/PROTOCOL.md#485-embedappend)):
  a message has at most one `append` embed (`invalid_params` otherwise,
  in a save too). The server decodes the text as it arrives (invalid
  UTF-8 replaced with U+FFFD) and applies its edits, never to
  `body.text`: a backspace (U+0008) removes the code point before it, and
  a form feed (U+000C) all the text before it. A new reader gets the
  edited text so far, then the decoded text that follows, edits included.
  A reader that falls more than about `max(keep, 4 KiB)` behind, `keep`
  being how much text the append keeps (below), is dropped (the server
  holds at most twice that of the decoded text), so that it reconnects and
  gets the edited text afresh, as a terminal's reader does.
  The server keeps the first 64 KiB of edited text, and less after a long
  opening text, or a save that lengthened `body.text` meanwhile, so that
  `body.text` stays within the 256 KiB a request may carry; at the limit
  it keeps the text up to a whole character. Text that ends partway
  through a character ends with U+FFFD for it if that fits, and otherwise
  without it, still a clean end (`204`). When the text ends, other
  than by a save, the server publishes a snapshot that adds the kept text
  to the end of `body.text` and removes the embed, whose `url` then stops
  working. The appended text
  does not change `body.mentions`. The push of a new message with an
  `append` embed waits for the text to end, so that it carries the whole
  text (see [Push](#push)).
- **Avatars** ([PROTOCOL.md §4.8.6](https://github.com/shazow/apron/blob/main/PROTOCOL.md#486-avatars)): the `/avatar` command with one `upload`
  embed returns a write URL. A PNG, JPEG, GIF, or WebP of at most 2 MiB
  becomes the sender's `avatar`, followed by a `user` notification; replacing
  or removing the avatar deletes the upload. `/avatar override @user`, for
  admins, makes it the avatar of the one user mentioned instead; the write
  is refused (`403`) if its sender is no longer an admin when it finishes.
  `/server avatar` sets the server's avatar the same way, with the same
  rules; see [Commands](#commands).
- **Custom emoji**: `/emoji add :<name>:` with one `upload` embed takes the same
  types of image as avatars, of at most 256 KiB; see
  [Custom emoji](#custom-emoji).

## Custom emoji

The server offers custom emoji as
[apron's `ext:emoji`](https://github.com/shazow/apron/blob/main/extensions/ext_emoji.md)
defines them, under capability `ext:emoji`. Every `server` frame carries
`ext.emoji.catalog_url`, before sign-in too, except on a connection whose
URLs would start with `http:` and a host other than a loopback one
(`localhost`, a name under `.localhost`, `127.0.0.0/8`, or `::1`), since
clients ignore such a catalog URL: such a connection is offered neither
`ext:emoji` nor `ext.emoji`, and gets no `server` frame when the catalog
changes. Behind a reverse proxy that speaks plain HTTP to the server, set
`--public-url` to the deployment's `https:` URL. The catalog is a JSON object
that maps each key, `:name:`, to `{url, width, height, alt?}` (package
`apron/ext/emoji`'s `Catalog`, which a Go client decodes it into). The server
serves it at `/emoji/catalog-<hash>.json`, named after a hash of its content,
with `Cache-Control: public, max-age=31536000, immutable` and
`Access-Control-Allow-Origin: *`; only the current catalog is served, and
other names are `404`. The catalog is kept in the store, and its images in
the upload directory.

- `/emoji add :<name>:` with exactly one `upload` embed returns
  `{"embeds": [{embed_id, kind, write_url}]}`, as `/avatar` does. On a
  connection not offered `ext:emoji` it is `denied` ("Custom emoji need an
  https address; set --public-url to the server's https: URL"), since the
  image's URL would be one clients refuse. A name is
  letters, digits, `_`, `+`, and `-`, and a key at most 64 bytes. The write
  takes a PNG, JPEG, GIF, or WebP of at most 256 KiB (`--emoji.max-kb`;
  `413` past it), which must decode as the type it declares (`415`
  otherwise). When it finishes, the image becomes the key's, with its size
  as `width` and `height` and the embed's `og.image.alt` as `alt`.
- Custom emoji images together take at most 250 MiB
  (`--emoji.max-storage-mb`), apart from the uploads that
  `--upload.max-storage-mb` bounds. `/emoji add` is `denied` when the
  images leave no room, counting a replaced image's as free, and a write
  that would pass the bound is refused with `413`; nothing is removed to
  make room.
- Anyone signed in may add a new key, up to 1000 keys (`denied` past that).
  Only the user who added a key, or an `admin`, may replace its image
  (`denied` otherwise); the replaced image is deleted.
- The write is checked again when it finishes, since the catalog may have
  changed after the command: if someone the writer may not replace has
  added the key meanwhile, or the catalog has filled up, the write is
  refused with `409`, if other images have taken the room, with `413`, and
  if the image's URL is one clients refuse, with `403`.
  A refused write's upload is deleted and the catalog is unchanged.
- `/emoji remove :<name>:` removes the key and deletes its image. Only an
  `admin` may remove keys (`denied` otherwise); an unknown key is
  `invalid_params`.
- Each change gives the catalog a new URL, and the server sends every
  connection offered `ext:emoji`, signed in or not, a new `server` frame:
  for a removal before the command's result, and for an addition when the
  write finishes.
- A `reactions` entry that has the shape of a key must be in the catalog,
  or in the caller's current set on that message, so that a removed key does
  not keep the caller from changing the rest of the set; other keys are
  `invalid_params`.

## Reactions

`reactions` sets the caller's complete emoji set on a message and returns `{}`
after the broadcast; the logged record is delivered as
`{log_id, message_id, room_id, reactions: [{from, emojis}]}`, with `room_id`
the message's current room. Each entry is kept fully qualified (UTS #51,
from Unicode 17.0's emoji data): the server drops every U+FE0F, then adds
one after each emoji character of text presentation, such as `❤`, unless a
skin tone follows it; `#`, `*`, and digits take one only before U+20E3. So
`❤` becomes `❤️`, and entries that differ only in U+FE0F are one. Other
entries are kept as sent, without U+FE0F. Duplicate entries collapse, `[]`
clears, and a request that leaves the set unchanged logs nothing. Unknown
messages and non-string or empty entries are `invalid_params`, an entry
over 64 bytes is `too_large`, and more than 20 distinct emoji per user is
`denied`. An entry that has the shape of a custom emoji key, such as
`:party:`, must be in the [catalog](#custom-emoji) or already in the
caller's set (`invalid_params` otherwise).

## Extension data

With capability `ext` (§4.12), the server keeps the `ext` that clients
write with `me`, `message`, and `room_set`, and merges it one level deep,
as each section above describes. Its keys are kept as written, and its
values byte for byte. The merged `ext` is at most 16 KiB of JSON on a
profile or a room, and 64 KiB on a message; past that the write is
`too_large` and changes nothing. A save with `deleted: true` drops a
message's `ext`, so a tombstone carries none, and a save onto a tombstone
merges into an empty one. One key is the server's: `remote` (the draft
`ext:remote`), which it drops from every write and sets itself, on the
remote users of extensions' links and on what a link writes (see
[Links, remote users, and delegation](#links-remote-users-and-delegation)).
A `command`'s `ext` is an argument, like the rest
of its params: it must be an object, and is not kept. The `server` frame's
`ext` carries the server's own extension data: `emoji` (see
[Custom emoji](#custom-emoji)) and, with `--max-private-rooms`, `settings`;
without either, it is absent. The server does not offer `ext:permissions`,
so clients offer what PROTOCOL.md allows and handle `denied`, as the
extension asks of them without it: every user may write, any member of a
room may add others to it with `room_join` and a `user_id`, and only a
message's author may move it.

The server offers [`ext:editors`](https://github.com/shazow/apron/blob/main/extensions/ext_editors.md):
a message whose current snapshot has `ext.editors` `{"body.text":
"mentioned"}` lets each user in its current `body.mentions` save its text.
Such a save takes only `body.text` from the request; the room, the rest of
the body, `reply_to`, and `ext` stay as they were, and the snapshot's
`ext.editors.edited_by` is the saver's `user_id`. It may not delete the
message, nor save it while it has an `append` embed (§4.8.5), nor make it
larger than a client frame (`ReadLimit`, `too_large`); either of the first two is
`denied`, as is a save by anyone else. The server removes `edited_by` from
the sender's saves, and from what any request writes. Extensions'
message filters see such a save as it will be saved: in the message's room,
with its reply and the rest of its body. A save of a message that changed
after the grant was checked is checked again on the new snapshot, and,
after a few such tries, `denied`, to be sent again. Package
`apron/ext/editors` is the extension's vocabulary for Go clients and
servers: `editors.Ext`, its grant and `edited_by`, and `WithEditedBy`;
package `aprond/ext/editors` is aprond's extension, one of its defaults
(see [Extensions](#extensions)), and the server's `Editor`.

## Commands

`command` ([PROTOCOL.md §4.1](https://github.com/shazow/apron/blob/main/PROTOCOL.md#41-command)) takes the params of a new message, in
`general` without `room_id`, and is never logged, broadcast, or saved;
`message_id` and `deleted` are `invalid_params`, as are text that does not
start with `/`, unknown commands (`Unknown command /foo; try /help`), and
`/kick`, `/users online`, `/embed-terminal`, `/embed-append`, or an
extension's command that requires `room_id` (see below) sent without `room_id` (`Send /kick
from a room: it needs room_id`), which act only on a room the client
names.
A command's name, and the word that picks a form such as `add` in `/emoji
add`, end at the first whitespace of any kind, a line break or tab too, so
`/embed-append` followed by a new line and Markdown works. They are
case-sensitive and match exactly: `/Kick` is an unknown command,
and `/emoji ADD` and `/server Title` are usage errors. Arguments are parsed
as each command says. Mentions in commands notify no one. A command's
effects and `~private` replies arrive before its result. Commands:

- `/help` sends the calling connection, and only that connection, a
  `~private` notice
  (`from: {user_id: "~private", name: "System message to you"}`, CommonMark, no `message_id`
  or `log_id`, not logged) in the command's room, listing the commands the
  sender may use there, one line for each form, such as
  ``- `/emoji add :<name>:`: with one image attached, add a custom emoji or
  replace one you added``, and returns `{}`.
- `/avatar` with exactly one `upload` embed returns
  `{"embeds": [{embed_id, kind, write_url}]}`; see Avatars above; it takes
  no other text. Admins (not bots, even with the role) may add `override @user`, mentioning exactly one known user, to set that
  user's avatar; anyone else is `denied`. People own no bots here (an
  extension's or a link's bots are theirs), so no one else may set a bot's.
- `/emoji add :<name>:` and `/emoji remove :<name>:` add and remove custom
  emoji; see [Custom emoji](#custom-emoji).
- `/embed-terminal [<title>]` and `/embed-append [<markdown>]` prepare live
  text that posts a new message when its writer starts, for programs and
  scripts that cannot send a `message` themselves; anyone may use them.
  Each takes no embeds (`invalid_params`), counts toward
  `--messages-per-minute` as a new message, and returns
  `{"embeds": [{embed_id, kind, write_url}]}`, with `kind` `terminal` or
  `append`, after a `~private` notice in the command's room that shows the
  write URL and how to use it, with the limits that apply. Nothing is
  posted yet. When a `PUT` to the write URL arrives, before any of its body,
  the server posts the message, an ordinary new one: from the command's
  sender, in the command's room, with the command's `reply_to`, if any (a
  reply that would quote a message fewer people can see is `denied`, as
  for `message`), and without mentions. For `/embed-terminal` its body is
  `{"text": "", "embeds": [{embed_id, kind: "terminal", title?, url, og}]}`,
  `title` being the first line of the rest of the command, at most 200
  characters; for `/embed-append` it is `{"text": <the rest of the
  command>, "format": "markdown", "embeds": [{embed_id, kind: "append",
  url}]}`, with a paragraph break (`"\n\n"`) after the rest of the command
  when there is one, so the streamed text starts a paragraph. From then on it is live text, as above. If no `PUT` arrives
  within five minutes, the write URL stops working (`404`) and nothing is
  posted; a `PUT` after the sender has left, or lost sight of the room, is
  `410` and posts nothing. The terminal notice reads, with the limits and
  the URL filled in:

  ````
  Stream a terminal into this room within 5 minutes (80×40; it keeps the last 64 KiB, for up to 1 hour):

  ```sh
  script -qfc 'stty cols 80 rows 40; YOUR_COMMAND' /dev/null | curl -sT - 'WRITE_URL'
  ```

  Or stream a tmux session, until you `exit` its shell:

  ```sh
  tmux new -d -s apron -x 80 -y 40 \; set -w window-size manual \; pipe-pane -o "curl -sT - 'WRITE_URL'" && tmux attach -t apron
  ```

  The message appears when the stream starts. At a limit the stream ends, and so does the command feeding it. Anyone with this URL can write to it, so keep it to yourself.
  ````

  and the append notice:

  ````
  Stream text into this room within 5 minutes; it continues your message as Markdown (up to 64 KiB, for up to 1 hour):

  ```sh
  YOUR_COMMAND | curl -sT - 'WRITE_URL'
  ```

  A backspace (`\b`) removes the character before it, and a form feed (`\f`) all the text before it. The message appears when the stream starts. At a limit the stream ends, and so does the command feeding it. Anyone with this URL can write to it, so keep it to yourself.
  ````

  A `terminal` or `append` embed in any other command is `invalid_params`.
- `/server` is for users with the `admin` role (`denied` otherwise, and
  not listed in their `/help`), following PROTOCOL.md §4.1's suggested
  convention. Alone, it sends a `~private` notice with the server frame's
  current `title`, `description`, and `avatar`, each marked as set with
  `/server` or taken from its flag (`--title`, `--description`,
  `--avatar`). `/server title <text>` sets the title, prepared as a display
  name is (see [Identity and profiles](#identity-and-profiles)): one line
  (`invalid_params` otherwise) of at most 64 characters (`too_large`).
  `/server description <text>` sets the description, CommonMark of at most
  500 bytes (`too_large`) without control characters other than line
  breaks (`invalid_params`). `/server avatar` with exactly one `upload`
  embed returns `{"embeds": [{embed_id, kind, write_url}]}`, as `/avatar`
  does; the write takes a PNG, JPEG, GIF, or WebP of at most 2 MiB, which
  becomes the avatar when it finishes. The write is checked again then: if
  its sender is no longer an admin, it is refused with `403` and its
  upload deleted. The avatar's upload is kept apart from
  `--upload.max-storage-mb`, so it is never removed to make room. On a
  connection whose URLs clients would refuse, `http:` off a loopback host,
  `/server avatar` with an embed is `denied` ("The server avatar needs an
  https address; set --public-url to the server's https: URL"). Without
  the text, `/server title` and `/server description` clear the value, and
  `/server avatar` without an embed clears the avatar and deletes its
  upload; a cleared value falls back to its flag, or is absent without
  one, except that the description then falls back to the `general`
  room's (see `--description` above). Values set with `/server` override the flags and are kept in the
  store across restarts. Each change sends every connection, signed in or
  not, a new `server` frame: before the command's result, or for a new
  avatar when its write finishes. A command that sets or clears a value
  also sends the sender a `~private` notice with the result.
- `/kick @user [<reason>]` removes the one user named in `body.mentions` from
  the room. Only the room's creator and users with the `admin` or
  `moderator` role may kick (`denied` otherwise, so only they can kick in
  `general`). The removal is a logged leave membership with the
  target as `user`: the target's connections receive `room_update` with
  `left` and the membership, and the remaining members the membership alone
  and then a logged `~room` message (`from: {user_id: "~room", name: <room title>}`),
  such as `@guest_3 was removed by @guest_1: spamming`. The reason is the first line
  of the rest of the text, at most 200 characters.
- `/users online` is for users with the `admin` role (`denied` otherwise,
  and not listed in their `/help`), requires `room_id` (`invalid_params`
  without it), and takes no more words (`invalid_params`). It sends
  `~private` notices, of at most 16 KiB each, that list the members of the
  room connected now by `user_id`, at most 500 (past them, a paragraph
  of its own says how many more), each with their name, `bot` or `guest`,
  roles, the names of their `/invite-device` tokens (`devices:`), and how
  many live webpush registrations (`push:`) and webhooks (`webhooks:`) they
  hold, and under it one line for each of their connections, oldest
  first: the `agent` of its latest `auth` request (at most 128
  characters) and its `Origin` (at most 256), each in a code span, how it signed in (the scheme, or a session, device,
  service, or webhook token, naming a device token), how long ago it
  connected and last sent a request or notification, and `idle` while
  nobody attends it (§4.5). A bot's in-process session shows `in process`.
  Names are flattened to one line and their Markdown escaped. The
  notices go out as one batch, so a long list takes one slot of the
  connection's queue.
  It reads only what the server holds in memory, shows no addresses or
  `User-Agent`, and keeps nothing beyond the open connections.
  (apron-server-cloudflare also has `/users dormant`; this server has no
  dormant accounts.)
- `/welcome [<user_id>|@user]` and `/lobby [open|close]`, for admins and
  moderators, exist only with an access mode other than public. In lobby
  mode `/welcome` lets someone in from the Lobby, and `/lobby` shows
  whether the Lobby is open, or opens or closes it to newcomers. In
  private mode only `/welcome` exists, to let in waiting accounts left
  from lobby mode. Package `aprond/lobby`'s policy registers both. See
  [Access modes](#access-modes).
- `/invite-code <uses>`, as on apron-server-cloudflare, gives whoever
  holds `admin` or `moderator`, as `/welcome` lets them in, a bot or a
  link's remote user that `--role` makes one included, such as
  `--admin-token-file`'s admin, on any of their connections, a service
  token that may not manage its account too (an invite code makes others'
  accounts, and gives nothing over their own), but not a link acting for
  a person (`/delegate`), which the code would outlast, the
  server's invite code: an [invitation](#invitations) that signs up to
  `<uses>` new accounts, at most 50, for seven days, each with the token
  scheme (PROTOCOL.md Appendix B.3) or a passkey registration, as a member
  in lobby and private mode. Making one revokes the one before, and
  `/invite-code 0` only revokes it ("The sign-up invite is revoked.").
  `<uses>` is one to three digits (`invalid_params` otherwise, "Usage:
  /invite-code <uses>, 0 to 50"), and more than 50 is `denied`. The
  sender's connection gets a `~private` notice, once the invitation is
  stored, with how many it signs up and until when, the token in a code
  block, the link that signs each of them up with any Apron app,
  `https://link.apron.chat/#server=<WebSocket URL>&token=<token>` (as
  `/invite-device`'s below), in code rather than as a live link, since
  opening it would make an account, and the `auth` request that uses it.
  Anyone else is `denied`, saying why: "/invite-code needs one of the
  roles admin, moderator", or, for a link acting for a person, "An
  extension acting as this account makes no invite codes". `Invitations`
  lists it, and `RevokeInvitation` revokes it, as any other.
- `/invite-device <name>`, as on apron-server-cloudflare, gives an account
  (a passkey or email user; a guest is `denied`) a bearer token that signs
  it in on another device. The name is 1 to 32 letters, digits, `_`, `.`
  or `-`, starting with a letter or digit (`invalid_params` otherwise). The
  sender's connection gets a `~private` notice with the token,
  `apron_device_` and 43 base64url characters, in a code block; a sign-in
  link to `https://link.apron.chat/#server=<WebSocket URL>&token=<token>`
  (PROTOCOL.md Appendix A.4), whose WebSocket URL is `/ws` under
  `--public-url`, or else under the scheme and host the connection arrived
  on; and the `auth` request that uses it.
  `auth` with `scheme: "token"` and the token signs in as the account from
  any origin, or with none, and its result has no `token`. Device tokens do
  not expire and are stored only as their SHA-256. An account holds at most
  3, one per name; a fourth name is `denied`. The same name again replaces
  its token: the old one no longer signs in, the account's other
  connections that signed in with it close with a `denied` error, and the
  push registrations made by connections signed in with it are removed.
  The asking connection stays open. A replacement undoes nothing else done
  with the old token: a passkey added with `register`, and the session
  token it returned, keep working.

The request `ext:command_list`
([apron's `ext:command_list`](https://github.com/shazow/apron/blob/main/extensions/ext_command_list.md)),
under capability `ext:command_list`, returns the commands the sender may
use on the connection in at least one room it can see, as data, in
`/help`'s order: `{"commands": [{name, group?, description?, hint?,
uses?, requires?}]}`, which a Go client decodes into package
`apron/ext/commandlist`'s `Result`. It takes no params, and ignores any. Each form of a command
is an entry of its own: `avatar` and `avatar override`, `emoji add` and `emoji remove`, and `server`,
`server title`, `server description`, and `server avatar`. `hint` is the
text after the name, absent for none, following the extension's suggested
convention (`<value>`, `[optional]`, `a|b`, `...`, `@user`). `uses` lists
the fields besides `body.text` that the form reads: `room_id` for
`/embed-terminal`, `/embed-append`, and `/kick`, which act on the room they
are sent in (the room a reply goes to does not count), `reply_to` for the
first two, `body.embeds` for `/avatar`, `/avatar override`, `/emoji add`, and `/server avatar`,
and `body.mentions` for `/kick` and `/avatar override`. `requires` lists those of them the form
fails without: `body.embeds` for `/avatar`, `/avatar override`, and `/emoji add` (`/server
avatar` without an image clears the avatar), `room_id` for
`/embed-terminal`, `/embed-append`, and `/kick`, which the server refuses
without one rather than run in `general`, and `body.mentions` for
`/kick` and `/avatar override`. It and `/help` share one check of what the connection may run:
`/invite-device` for an account (not over a restricted service token),
`/emoji add` on a connection offered `ext:emoji`, `/avatar override`, `/emoji remove`, and
`/server` for admins, `/invite-code` for admins and moderators, and
`/kick` for admins, moderators, and a room's creator, in that room for
`/help` and in any room they can see for the list. `group`, for display only, is the narrowest group that holds
everyone that check lets use the form: `all` for `/help`, `/avatar`,
`/embed-terminal`, `/embed-append`, and `/emoji add` (guests too; the
connection check is not a group), `member` for `/invite-device`, `room`
for `/kick` (a room's creator, a guest too, as well as admins and
moderators), `role` for `/invite-code` (hint `<uses>`), and `admin` for
`/avatar override`, `/users online`, `/emoji remove`, and each form of
`/server`.
In lobby mode `/welcome` and `/lobby`, and in private mode `/welcome`, are
listed only to admins and moderators, in group `role`: `/welcome` with
hint `[<user_id>|@user]`, using `reply_to` and `body.mentions` and
requiring neither, since replying to someone's message names them, and
`/lobby` with hint `[open|close]`; neither uses `room_id`, as both act the
same in every room. A user limited to the Lobby is not offered `/emoji
add`, nor a guest there `/avatar`, which they would be refused
([Access modes](#access-modes)); a waiting account welcomed in gets a
member's list the next time it asks.
The list changes as roles, rooms, and extensions' answers do;
nothing announces a change, so clients ask again. A user who can see no
room, such as a bot whose scope names none, can run no command, so the
list is empty.

## Activity

`activity` relays `typing` (seconds; `0` stops) and `read_message_id` in a
room (`general` without `room_id`) to the room's members. A read cursor must
name an existing message in that room and only moves forward; the server keeps each
user's latest cursor per room and sends it after `room_list` lists the room.
A frame that changes nothing, or is invalid, relays nothing. Typing and
read cursors go to every connection of the room's members.

## Status

The `status` capability (§4.5) implements every status value: a user
chooses `status` with `me`: `online` (the default), `""` (none), `dnd`, or
`invisible`. `server.status` lists the optional ones, `dnd` and
`invisible`. Any other string, the shown `idle` and `offline` included,
is stored as `""`; a `status` that is not a string is `invalid_params`.
The chosen status lasts until changed, across connections and restarts.
The presence is `online` while a connection of the user is attended, `idle`
while the user is connected but no connection is, and `offline` without
connections. Others see the shown status (§4.5.1):

- for `online`: the presence;
- for `""`: `""`;
- for `dnd`: `dnd` while the user has a connection, and `offline`
  without one, announced on the last disconnect and on a reconnect;
- for `invisible`: `offline`.

`you` shows the chosen status, so the user's own connections learn
of a change to it, as with any profile change, but not of changes to the
presence. Every other current user object carries the shown status,
so a listing shows it: each room's `members` and `users` in `room_list` and
`room_update` carry it, `offline` and `""` included. A `me` that changes
the status sends `user` `new` with the profile to those who share a room
with the user, and counts against the user's limit on `status` requests
(below): beyond it the `me` is `retry_after` and changes nothing. A change
of the presence that changes the shown status goes to their connections as
`user` `{new: {user_id, status}}`, with `seen` (below) when `offline`: at
once ten times, then at most once
every two seconds, the latest status winning, so a flapping connection
costs its rooms little. A change held back so is sent with the status, and
the `seen`, as they are when it goes, and until then shows nowhere: every
listing, and the snapshot after a sign-in, carries the status last sent,
with its `seen`, so those who list and those who are notified see the same
changes. A flap undone before it would be sent, such as a reconnect and
its close within those two seconds, is never sent, so it shows to nobody
and leaves `seen` as it was: nobody sees `seen` change while the status
they see stays `offline` (§4.5.2). A new member is announced to a room's
other members the same way, since a membership carries only a recorded
user, unless their status is `offline` or `""`.

`seen` (§4.5.2) is when the shown status last became `offline`, in Unix
milliseconds like a `log_id`: for a user who chose `online` or `dnd`, when
their last connection closed (a shutdown closes them too) or signed in as
another account, and for a connected user, when they chose `invisible`. It
is set only when that change is sent to others (above), to the time it
happened, so an invisible user's connections coming and going never move
it, nor does a flap that is never sent, and it is kept in the store with
the user. Every user object with a shown `offline` other than `you`
carries it when it is known, the `user` notification of the change,
`members`, and `users` alike, so a client that signs in later learns it
from a listing; `you` never does. An account not shown `offline` since
`seen` was first kept, such as one stored by an earlier version, is shown
`offline` without `seen` until its next change to `offline`. A conformance
run against a store upgraded so, rather than a fresh one, can then report
such an account under conform.py's `shown-seen` check, as a complete user
object with a shown `offline` and no `seen`; a fresh store, or one whose
accounts have each been shown `offline` again since the upgrade, has none.

A crash closes no connection, so nothing sets `seen` for the users then
connected. The store also keeps whether the shown status each user's
sharers were last sent is other than `offline`, so the next start finds
who was shown so, and gives each
such account a `seen` at that start, when it is shown `offline` again: the
store has no time of the crash, and the last time it wrote can be earlier
than when others last saw the user, while nobody could see them between
the crash and the start. Such a `seen` is late by as long as the server
was down, but never earlier than when the user was last seen. An invisible
user is always shown `offline`, so a crash leaves their `seen` as it is.

A sign-in is an `auth` that signs the connection in as a user it is not
already signed in as (§3.2). After the result of every sign-in, and after
the departure and the join it causes, the connection is sent `status` for
each of the user's mutes in effect (below), the room
mutes only of rooms the user can see, then `user` `{new: {user_id,
status}}` with the shown status of each user who shares a room with
it, one `user` per user, since its client drops the statuses it kept at
each sign-in. It leaves out users who show `offline` or `""`, so the
snapshot tells neither who is invisible nor who opted out; a `dnd` user
without a connection shows `offline` and is left out. A server may limit the
snapshot to the users it would list in `members` (§4.5), and this one does:
in a room of more than `--max-listed-members` (1000) members, only the
members that the room lists, its most recently active
([Rooms](#rooms-threads-and-membership)), count. An `auth` that adds a
passkey or an address, and one that signs the connection in again as the
user it is signed in as (a guest `auth` on a signed-in connection, or a
`token` or passkey sign-in as the same user), is not a sign-in: its result
is followed by neither.

Clients set `idle` and mutes with the `status` request, answered `{}`
once the change is applied; a mute's echo (below) reaches the sending
connection before the result. Before sign-in it is `denied`, like any
request, and nothing is kept for later. A `status` without an `id` is
ignored like any request method without one
([Requests and errors](#requests-and-errors)), and changes nothing.
Absent fields leave their state unchanged. On an error nothing changes,
the valid fields beside an invalid one included:

- `invalid_params` for a `room_id` that is not a string, `idle` that is not
  `false` or a non-negative whole number of seconds (`true` included), `mute`
  that is not `true`, `false`, or a positive whole number
  of seconds (`0` is not `false`), a `room_id` without `mute`, or a `mute`
  with a `room_id` that names a room the user cannot see, unless it is
  `false` and clears a mute the user has there, such as of a private room
  they left;
- `denied` for a mute of another room once the user has 1,000 room mutes;
- `retry_after` beyond the user's limit: a burst of 20 `status` requests,
  `idle` and mutes alike, across all of the user's connections, refilled one
  a second. `data.retry_after` is the whole seconds until the next is
  accepted. A refused or invalid request does not count.

- `room_id` scopes only `mute`, so it comes only with `mute` (§4.5).
- `idle` is the connection's, even beside a scoped `mute`: a connection
  starts attended, with nothing kept from the user's earlier or other
  connections, is attended until it sends `idle` with the seconds since
  nobody attended it (§4.5.3), and idle until it sends `idle: false`. The
  server takes the connection as idle from the report on, not from the
  time the seconds count back to, so a message that arrived in between
  woke no one. A message does not end it, and a connection that
  never sends `idle` is never taken as idle: such a client shows `online`
  while connected.
- `mute` is the user's: seconds (longer ones are shortened to a year),
  `true` until changed, or `false` for not muted, across
  connections and restarts. Without `room_id` it silences every push;
  with `room_id` it silences that room and its threads but for mentions
  of the user, as in other chat apps, whether or not the user has joined
  it, and `false` removes the room's mute. Both apply at once. A `dnd` status silences like the mute without
  `room_id`.
- Each mute that is set, changed, or cleared is sent to every connection
  of the user, the sender's included, as `status` `{mute}` or `{room_id,
  mute}`, with the seconds left or `true`, or `false`. A timed mute ends
  by itself and is sent as `false` then too. A room mute set, removed, or
  run out has the unread counts of every room taken again, the room's
  threads at any depth included ([Push](#push)).
  Mutes are never shown to others, and no room record carries one.

## Push

`server.push` offers two kinds (§4.9), each with the triggers it
supports (§4.9.2): `webpush`, with the server's VAPID public key as
`vapid_key`, and `triggers`: `mentions`, `replies`, `private`, `joined`,
and `unread`; and `webhook` ([Webhooks](#webhooks)), with the first four,
`reactions`, and `records`, and `modes`: `full` and `thin`. With
`webhook`, the server also offers `ext:push_filters`, the filters of the
trigger `reactions` ([Webhooks](#webhooks)), which a Go client writes with
package `apron/ext/pushfilters`.

`push_register` takes `{kind, url, triggers?, ext?}`, and the fields of its
kind: `push_id?` and `subscription_keys` for `webpush`, `mode?` for
`webhook`:

- `kind` must be one that `server.push` offers; any other, an `ext:` one
  included, is `invalid_params`.
- `url` must be an absolute `https` URL (`http` too with
  `--push.allow-insecure`) without credentials or whitespace, naming
  neither `localhost` nor an internal address literal, nor a host ending in
  a dot; for `webpush` it is the subscription's endpoint. It is kept, and
  matched by `push_unregister`, in one form: scheme and host lowercased,
  without a default port. That form is at most 512 bytes.
- `subscription_keys` is `{p256dh, auth}` in base64url, the subscription's
  `keys` as `PushSubscription.toJSON()` gives them: `p256dh` an
  uncompressed P-256 point on the curve, `auth` 16 bytes. `webpush`
  requires them.
- `push_id` is 1 to 64 letters, digits, `_` or `-`, kept and repeated in
  every payload to the registration.
- `triggers` is an array of names; one that is not an array of strings is
  `invalid_params`. Names past the first 16, names over 64 bytes, and
  names this server does not support for the kind, such as `records` and
  `reactions` for `webpush`, whose payload has no reaction, `unread` for
  `webhook`, and `ext:` ones, are ignored;
  `triggers` left with none, `[]` included, is `invalid_params` (§4.9.2).
  Without `triggers`, `mentions` and `replies`, and `private` too for a
  `webhook`.
- `ext.push_filters` holds the filters of the registration's triggers
  (`ext:push_filters`, [Webhooks](#webhooks)), which it depends on: one
  that the server does not apply is `invalid_params`, and the
  registration is not made. Other members of `ext`, and an `ext` that is
  not an object, are ignored.
- Other fields are ignored.

The result is the registration's `state`, with `reason` while something
is wrong, and a webhook's `endpoint_id` ([Webhooks](#webhooks)): `{"state":
"on"}` for a new `webpush` registration. `reason` is what failed,
`verification` or `delivery`, then `: ` and why, such as `delivery: HTTP
503 from the push service`, so that a program can split it at the first
`: ` (§4.9.1).

A user has one registration for each `url`, of any kind (§4.9.1):
registering a `url` again replaces the caller's registration of it, also
one of another kind, and renews it, keeping the state of one of the same
kind; another user's registration of the same `url` is their own, so a device that signs in as someone else gets
both users' pushes until the first unregisters. `push_unregister` `{url}`
removes the caller's registration, of any kind, and answers `{}` for an
unknown one. `{kind}` without `url` removes every registration of the
caller's of that kind, each as `{url}` would, so for `webhook` their
verifications and calls stop and the connections their call tokens signed
in close ([Webhooks](#webhooks)); a kind the caller has none of, or that
the server does not offer, removes nothing. With `url`, `kind` is ignored;
with neither, `push_unregister` is `invalid_params` (`push_unregister: url
or kind is required`), so that a forgotten `url` never removes everything.
Removing by `kind` is the account's: an extension acting as the person
([Links, remote users, and delegation](#links-remote-users-and-delegation))
is `denied`, and a service token that may not manage its account removes
only the registrations it made itself. A user holds at most ten, of every
kind; another replaces the one least recently registered. A `webpush` registration not registered
again for 30 days expires: an hourly sweep, wakes, and the user's next
registration forget it, and a restart drops it; a webhook never expires.
Guests may register `webpush`; their registrations end with the guest. A
service token's connection registers only a `webhook` (`denied`
otherwise): a program is not a person whom Web Push wakes.

Only logged messages are pushed: a transient notice, such as a `~private`
one, has no `message_id` and is never pushed (§4.9.2). A new message
matches these triggers of these users:

- `mentions`: the users its `body.mentions` lists, in any room they can
  see. Text is never parsed for mentions.
- `replies`: the author of the message its `reply_to` refers to, in any
  room they can see.
- `joined`: the room's members.
- `private`: in a private room or a thread of one, at any depth, the users
  who joined every private room among the room and the rooms it is a
  thread of, so the members of a private room are pushed to for its
  threads whether or not they joined the thread.

A new message with an `append` embed is selected when its text ends
([Embeds, uploads, and live text](#embeds-uploads-and-live-text)), or a
save removes the embed, as a new message with its snapshot then, so that
the push carries the whole text; one deleted before then is not pushed.
An edit matches only `mentions`, of the users it adds to
`body.mentions`. Deletions, moves, and commands match no trigger, and
reactions only `reactions`; a user's own records match none of theirs but
`records`. These are every kind's triggers; `reactions` and `records` are a
webhook's alone ([Webhooks](#webhooks)).

For `webpush`, a matched user is pushed to only when no connection of
theirs is attended ([Status](#status)). Their mute without `room_id`, a
`dnd` status, and their mute of the room, or of a room it is a thread of,
each silence every trigger, but a room's mute lets `mentions` through;
what they silence is not pushed at all (§4.9.3). Each live `webpush`
registration whose triggers the message matches gets the message payload,
once, with `Urgency: normal` when it matches only `joined` and `high`
otherwise.

`unread` selects the changes to the user's unread count, below, and to
their read cursors ([Activity](#activity)), for `webpush` alone. Its
pushes carry no `message`: `{push_id?, unread}`, and `read: {room_id,
read_message_id}` for a cursor's change, with `Urgency: normal`. They go
whether or not a connection of the user's is attended, and whatever their
mutes and `dnd` status: a read on another device comes from a user who is
there, and a count shows no notification (clients register `unread` only
for a `url` that shows none, §4.9.2). A message's own push to a
registration with `unread` carries the count too, which is then not pushed
again. The changes are coalesced per user:

- Whatever may change the count (a new message, an edit, deletion, or
  move, reading, posting, joining, leaving, a room mute), and a read
  cursor that moves, holds a look at the count for a second, and until
  10 seconds after the user's latest look. The changes of a burst go
  together, a message's own push goes first, and the count is taken again
  at most that often.
- At the look, each registration with `unread` is pushed the count unless
  it already has it, and each read cursor moved since, each in a push of
  its own with the count, oldest room first. Of a room whose cursor moved
  more than once, the latest cursor goes, which closes the notifications
  of the ones before it (§4.9.3). A look pushes the cursors of at most 6
  rooms in all to the user's registrations, or one each when there are
  more; the rooms left wait for the next look, 10 seconds on, and are
  never dropped.
- So a user who reads, or is written to, without end gets the pushes of
  one look at most every 10 seconds, with the latest count; intermediate
  counts are skipped. Once the user's pushes today
  reach 500, half the daily bound below, `unread` pushes nothing more
  until the next UTC day, when the cursors left go, and the other half
  stays for the pushes of messages. The users held back are spread over
  the day's first five minutes.
- A registration has the count once a push of it is accepted (2xx): after
  a push that fails, the next change pushes the count again, and after
  one dropped for a bound on the deliveries waiting, the next look does. A
  cursor whose push is not accepted waits for the next look again, unless
  the user's cursor in the room moved since, or the registration is gone
  (`404`, `410`): always when dropped, and up to three failures of the
  endpoint. A registration that accepted it then may get it again.

The payload is the JSON object `{push_id?, unread, message?, read?}`, at
most 2,048 bytes as UTF-8. `message` is the message without `log_id`:
`message_id`, `room_id`, `from` as recorded, `reply_to`, and `body` with
`text` cut to 1,000 characters and `mentions`; never `format`, `embeds`, or
`ext` (§4.9.3). When it would be longer, `mentions` goes first, then `text` is cut
to the longest prefix that fits, then `body` goes, `from` keeps only
`user_id`, and `reply_to` goes, in turn.

`unread` is the user's one unread count, the same in every registration's
pushes: messages by others, not deleted, that arrived in a room after the
user's read position there, in a room the user has not muted (their own
mute of it or of a room it is a thread of, unless they mention the user),
and either mention the user, or are in a joined room, or, in a room they
have not joined, reply to them. The mute without `room_id` and a `dnd`
status silence pushes but not the count. In a joined room the
read position is the latest of the user's read cursor
([Activity](#activity)), where the message it names arrived in the room
(a moved message arrives with its move), their join, and their latest
message there. A room they have not joined counts only once a message there
mentioned or replied to them, from that message, until their read cursor
reaches the room's end. The count stops at 999. The server keeps each
count per user and room while the user has registrations: a new message
adds to it, and anything else that may change it (reading, posting,
joining, leaving, a deletion or move) forgets the counts it touches, which
are counted again from the room's newest 5,000 records when next needed. A
room mute set, removed, or run out, which changes what counts in the room
and its threads, and leaving a private room, which hides its threads,
forget every count of the user.

`webpush` deliveries ([RFC 8030](https://www.rfc-editor.org/rfc/rfc8030))
carry the payload encrypted for the subscription as one `aes128gcm` record
([RFC 8291](https://www.rfc-editor.org/rfc/rfc8291): a fresh P-256 key and
salt per push, `Content-Type: application/octet-stream`), with `TTL:
86400`, the `Urgency` above, and `Authorization: vapid t=<JWT>, k=<key>`
([RFC 8292](https://www.rfc-editor.org/rfc/rfc8292): an ES256 token for
the endpoint's origin, lowercased and without a default port, valid for
12 hours, with `--push.vapid-subject` as `sub`). The server warns at start
when it has no subject to send.

Deliveries run in the background, apart from message delivery, in a lane
per push host (ignoring case): at most 8 at once to one host and 32 in all,
so a slow host delays only pushes to itself, over HTTP/2 where the host
offers it, reading up to 64 KiB of each answer so its connection is reused.
A user has at most 20 deliveries waiting or running, a host 256, and the
server 1,024; beyond them a push is dropped. A user gets at most 1,000
pushes a UTC day, counting only those an endpoint accepted (2xx); there is
no allowance per sender. Redirects are not followed.
Deliveries connect only to public addresses: never loopback, private,
link-local, shared (CGNAT, `100.64.0.0/10`), documentation, benchmarking,
reserved, discard-only, site-local, or IPv6 translation addresses. An
endpoint answering `404` or `410` loses its registration; other failures
lose that push, which is not retried, and make the registration
`failing`, with the `reason` (`delivery: HTTP <status> from the push
service`, or `delivery: no answer from the push service`), until a push
succeeds, which turns it `on`. A push dropped for a bound on the
deliveries waiting changes neither.

### Webhooks

A bot that keeps no connection open registers the kind `webhook`
(§4.9.4, and the protocol's `recipes/bot.md`), and the server calls it
with the records that match its triggers. The server's policies:

- Who: only an account with the role `bot` may register one: an
  extension's bot ([Extensions](#extensions)), over its service token or
  its own connection, or an account `--role bot=<user_id>` names. Any other
  account, and a guest, is `denied`, as "Only a bot can register a webhook
  on this server; an admin makes an account a bot with the role bot". A
  [trusted federation](#trusted-federation) link's account is a bot too,
  whose webhook has rules of its own: its `url` is `https`, or `http` on a
  loopback host, on the host and port of the link's server, compared
  with `wss` and `https` on 443 and `ws` and `http` on 80 by default
  (otherwise a link could make the server call elsewhere); the server
  calls it wherever that host is, internal addresses too, as the operator
  bound the link to it; and its calls carry no `token`, as the link signs
  in with its own. A webhook registered over a [service token](#service-accounts)
  belongs to that token: revoking it, or its expiry, removes the webhook,
  whose calls would otherwise hand out tokens past it, and a rotation
  (`Bot.RotateToken`) hands the webhook to the replacement. One registered
  over a session or device token ends with it, as other registrations do.
  The server calls a webhook whatever connections its account has open,
  such as an extension's bot's own or one signed in with a call's
  `token`, which may get the same records as broadcasts. An account that
  no longer holds the role `bot`, or that an [extension's allowlist](#extensions) no
  longer admits, keeps its webhooks, but they are neither verified nor
  called, and their call tokens do not sign in, until it does again; a
  loss of the role closes the connections they signed in.
- `mode` is `full` (the default) or `thin`; any other is `invalid_params`.
- The result is `{endpoint_id, state, reason?}`. `endpoint_id` is `wh_`
  and 16 random letters and digits. Registering the same `url` again keeps
  the `endpoint_id`, the state, and the reason, takes the new `triggers`,
  filters, and `mode`, and answers the state, so that a bot can register on each
  start and see how its webhook is doing. The server records the address
  the registering connection came through as the calls' `server`: `ws`, or
  `wss` over TLS, its `Host`, and the path it requested; a connection to
  the host of `--public-url` came through it, behind a proxy that may end
  TLS, so its address is `--public-url`'s. Registering again records the
  connection's address.
- Verification: right after the result, the server sends Standard
  Webhooks' endpoint verification: a signed POST with a new
  `webhook-challenge` and the body `{"method":"webhook","params":{server,
  you}}`. The `url` passes with a 2xx whose `webhook-challenge-response`
  matches one of the `signature_keys` and the `endpoint_id`. It is retried
  at once, after 5 seconds, and after 5 minutes; then the webhook is
  `failing`. Each attempt that fails sets the `reason`, such as
  `verification: no answer within 30s` or `verification: no
  webhook-challenge-response in the answer`. Registering again while it is
  `verifying` or `failing` starts a new verification, which replaces one
  still retrying, at once, also one waiting to retry or for a slot
  (Limits); the state stays until the `url` passes. A `url` that
  answers `410` loses its registration. Nothing calls a `url` that has not
  passed.
- `state` is `verifying` until the `url` passes, then `on`; `failing` once
  the server gave up on a verification or a call, until a verification
  passes or a call succeeds; `paused` while its owner pauses it, or once
  the server stopped its failing calls (below). `reason` says why the
  latest verification or call failed, as `verification: ` or `delivery: `
  and why, such as `delivery: HTTP 503 from the URL`; it comes only while
  the webhook is `verifying`, `failing`, or `paused` because its calls
  failed, never while it is `on` or its owner paused it (§4.9.1). What
  fails in a call's response does not set it: an error call says that
  (below). `/webhook` tells both as prose.
- Triggers: those of [Push](#push), whoever attends the account and
  whatever its mutes and `dnd` (those are for people, §4.9.3);
  `reactions`: each reaction set that another user changes, an emptied one
  included, on a message in a room the account joined and sees, as the
  `reactions` request logs it (§4.7); and `records`: every record logged
  in the rooms the account joined, its own included, and the membership
  records that list it, so that its own leave reaches it. The account's
  own reaction sets match only `records`, and so do the sets that a move
  logs again in the message's new room (§4.4), which no one changed. The membership record of its own join or leave always
  calls, with the room in `joined` (as `room_update` carries it, with its
  members) or `left`; a `full` call carries the record in `memberships`,
  once, whatever the triggers. A thread the account could see but had not
  joined, which its leave of a private room hides, has no record of its
  own: it rides in `left` with that leave.
- Calls go out at once, one at a time for each webhook: the records that
  come while one is out ride in the next, at most 100 to a call. A `full`
  call carries the records in `log_id` order, split by kind as in a
  `history` result, between `first_log_id` and `last_log_id`, as they were
  recorded, each `from` and a membership's `user` as recorded objects;
  `matches`, each message it carries with every trigger the message
  matches, of every snapshot of it in the call, also those the
  registration did not choose: `records` too in a room the account
  joined, and the account's own messages only `records`; each `reply_to`
  as the full current snapshot of the message it refers to, where the
  account can see it; `rooms`, the current record of each room the
  records refer to that the call does not carry; and `users`, the
  complete current objects of the users the call refers to but the
  account (`you`, complete too): every field the server publishes, `name`,
  `avatar`, `roles`, `status`, and `ext`, those empty as their empty
  values, `"roles": []` for a guest too (`["guest"]` in lobby mode), so a bot reads the roles from
  `users`. A call stays within 256 KiB: to fit, `reply_to` goes bare, then
  `rooms` and `users` go, then the records are split over several calls; a
  record too large for any call is left out.
  For each reaction set that `reactions` matched, a `full` call also
  carries the current snapshot of its message, in
  `messages` in `log_id` order with the rest, so that the bot sees what was
  reacted to (§4.9.4): once, and not when the call carries that snapshot
  already; an edit's or a deletion's (the tombstone) when the message
  changed after the reaction, even one newer than `last_log_id`; none
  when the account cannot see the room the message is in now. A set that
  called only by `records`, such as the account's own, brings none:
  `records` carries every message already. Such a
  snapshot did not call: `first_log_id` and `last_log_id` bound only the
  records that called, `matches` has no entry for it, and `since` does not
  move past it. It adds no frames to the answer (below), but its room is
  one the call lists, and its sender is in `users`. A call of one reaction set leaves its snapshot out only when the
  two fit in no call. A `thin` call carries
  `latest_log_id`, the newest record that called the webhook (one that
  matched, or the membership record of a join or leave of the account),
  and `rooms`, each room the account sees that has such a record, with
  only its `room_id` and its `latest_log_id`; a private room the account
  left is not listed.
- `since` is the `last_log_id` or `latest_log_id` of the previous call
  that carried one, also of a call that failed, kept in memory: a restart
  forgets it; an error call carries none, and does not move it. A call
  carries no `since` when the server did not send records that called the
  webhook after the previous call that carried one: before the `url`
  passed a verification, while the webhook was paused or stopped, when a
  limit skipped a call, when the queue of 1,000 waiting records
  overflowed, or when a record fit in no call. The bot then reads
  `history`.
- Each call carries `token`, which signs in as the account for 15 minutes
  (`token_expires`), `apron_webhook_` and a signed payload kept in no
  store, so a restart ends it. It signs in from any origin, while the
  webhook whose call carried it is registered, neither paused nor stopped,
  and its account may have one (Who); the `auth`
  result carries no `token`; and its connection may send only `message`
  (new messages and saves, by the account's own rules), `reactions`,
  `activity`, `history`, and `room_leave`, and `room_list` and `me`, and
  closes when the token expires. Anything else, another `auth` included,
  is `denied`, as `<method>: not allowed with a webhook token`. The
  first five act only in the rooms the account joined and the rooms its
  call listed: a `full` call's, the rooms of the records it carries, a
  moved message's both; a `thin` call's, its `rooms`. A thread of one of
  them is not one, until a call lists it. The rooms a request acts in are
  its `room_id` (the default room when `message` or `activity` leaves it
  out), and, for `reactions` and a save of an existing message, the room
  of the message, so a move needs both; `history` without `room_id`, which
  reads the rooms whose deliveries the connection receives, `room_list`,
  and `me` are not scoped. Elsewhere, such as in a room the account left
  since, a request is `denied`, as `<method>: a webhook token acts only in
  the bot's rooms and the rooms its call listed`. The token names the
  call's rooms itself, each as a 6-byte tag of an HMAC only the server
  can compute, at most 256 of them, so it stays stateless.
  What only such a connection gets is written for a program, as
  `<subject>: <reason>`: a token that does not sign in is `auth: the
  webhook token is not valid, or expired`, and the connection closes with
  `token: expired`, `token: the webhook was paused`, `token: the
  webhook's calls stopped`, `token: the webhook was removed`, or `token:
  the account may no longer have a webhook`.
- Signatures: `v2a` with each signing key ([Configuration](#configuration),
  `--push.webhook-key`), the `endpoint_id` as the endpoint ID;
  `webhook-id` is `msg_`, the call's first `log_id`, a number, and the
  `endpoint_id`'s letters, the same on each retry; `webhook-timestamp` is
  each attempt's.
- Answers: a call succeeds on a 2xx within 30 seconds, whatever its
  `Content-Type`. One that times out,
  cannot connect, or gets `429` or `5xx` is retried at once, after 5
  seconds, and after 5 minutes (or after its `Retry-After`, up to an hour,
  when longer), with the same `webhook-id` and `attempt` counting up. Calls
  go out one at a time, so the records that come meanwhile wait for the
  retry; a retry that waits goes out at once when the bot registers the
  webhook again, as it does when it starts, or its `url` passes a
  verification. Any other answer, or the last failure, gives up, and the
  webhook is `failing`, with the `reason`, such as `delivery: HTTP 400
  from the URL`. Redirects are not followed. A `410` removes the
  registration. `failing` alone does not stop calls; once they have failed
  for an hour without a success, the server stops calling, and the
  webhook is `paused`, with the `reason`, until the bot registers it
  again, which ends the stop and verifies the `url` again, or its owner
  resumes it. The stop is kept in the store.
- Frames: the body of a 2xx, up to 1 MiB, whatever its `Content-Type`, may
  hold up to 10 frames, and 2 more for each record in a `full` call that
  called the webhook, of any kind (messages, reaction sets, memberships,
  the account's own included, and room records), but not for a reacted
  message's snapshot, such as a reaction and an answer to each message; a
  `thin` call's answer holds 10, one a line, empty and
  whitespace lines skipped (§1), which run in order as the account, within
  what the call's token allows, on a connection of their own that signs in
  with it: it receives no broadcast and shows the account to nobody, and
  refuses any `auth` among the frames. When the token no longer signs in,
  as when the webhook was paused or removed since the call, no frame runs,
  and each request is refused, `denied` as `<method>: not run, as the
  call's token did not sign in (<why>)`.
  Requests are deduplicated as any of the account's (§1.2); their results
  go nowhere. Each request past the frames allowed is refused, `denied` as
  `<method>: past the <n> frames this response may run`; a notification
  past them does not run. A line that is not a frame (not JSON, or not an
  object with a `method`, an `id` only as a string, and `params` only as
  an object) is skipped.
- Error calls: after a response in which a request failed, was refused
  by the call's token, or was past the frames allowed, or which held a
  line that is not a frame, the server sends an error call right away: a
  `webhook` call of only `server`, `you`, and `errors`, the error replies
  (§1.1) in the order of the response's lines. A request's has its `id`,
  and the error any connection gets; a line that is not a frame's has no
  `id`, and is `parse_error` (not JSON) or `invalid_request`, as
  `response: line <n> is not a frame`, or `too_large`, as `response: line
  <n> is over 262144 bytes`. A response over 1 MiB runs nothing, and its
  error call holds one `too_large`, `response: over 1048576 bytes, so no
  frame ran`. Notifications get no error. An error call is signed as any
  call, with a `webhook-id` of its own; it carries no `since`, and does
  not move it; it is not retried, nor counted against the limits on calls,
  and its response is ignored. It holds at most 100 errors, and fewer to
  stay within 256 KiB.
- Limits: 10,000 calls a UTC day for each webhook, 100,000 for the
  server; past either, calls are skipped, and the next call counts them in
  `skipped`. At most 32 calls and verifications are out at once, and 4 of
  one account's webhooks; one that waited for a slot goes out only if it
  is still wanted once it has one: a call whose webhook is still
  registered and may be called, a verification that nothing replaced.
- Filters (`ext:push_filters`, the protocol's
  `extensions/ext_push_filters.md`): `push_register`'s
  `ext.push_filters.reactions` may hold `emojis`, one or more reaction
  entries (§4.7), at most as many as a reaction set holds, with which
  `reactions` matches only a change that adds one of them to a user's set
  or removes one from it, on any message, compared without U+FE0F, so `❤`
  and `❤️` are the same; `emojis_on_mine`, the same on the account's own
  messages only (with both, a change that either one selects matches);
  and `all_public_rooms`, with which `reactions` also matches in
  every public room the account sees but has not joined: one that is
  neither private nor a thread of a private room, within the account's
  scope ([Room scopes](#room-scopes)). A call's token acts in such a room
  as in any room the call lists; the account does not join it. Only an
  account with the role `bot` may have `all_public_rooms` (`denied`
  otherwise, "Only a bot may follow the reactions of every public room on
  this server; …"), checked when the webhook registers: an account that
  loses the role keeps the filter, but its webhooks are no longer called
  at all. `all_public_rooms` also needs `emojis` or `emojis_on_mine` in
  the same registration (`denied` otherwise, "all_public_rooms needs an
  emojis or emojis_on_mine filter on this server; …"), so that a bot follows every public room only
  for the emoji it acts on. Each filter is `invalid_params`, and the
  registration is not made, when the server does not apply it: a trigger
  other than `reactions` in `push_filters`, a filter other than these three,
  any of another type, `emojis` or `emojis_on_mine` empty or with an entry that is not an
  emoji's (`too_large` over 64 bytes), and the key `reactions` without
  that trigger among the registration's, such as with the default triggers
  or for `webpush`, even when it filters nothing, as `{"reactions":
  {"all_public_rooms": false}}` does. Registering the `url` again replaces the filters, none
  without `ext.push_filters`. The filters are kept in the store with the
  registration; a stored registration with a filter this server does not
  apply, such as one a newer server stored, is dropped at start rather
  than called without it. Reactions in a public room the bot has not
  joined are not in the `history` that a call's token reads without
  `room_id`, nor may the token read such a room until a call lists it: a
  call without `since` leaves the bot no way back to the ones it missed
  there.
- Owner controls: `/webhook [@bot]` shows a bot's webhooks, its own for a
  bot, any account's for an admin; `/webhook pause`, `/webhook resume`, and
  `/webhook remove` pause, resume, and remove them. A pause keeps the
  settings, drops what waits, and closes the connections its call tokens
  signed in; a resume also ends the server's stop of failing calls.
  Extensions have `Host.Webhooks` (each with its `State`, `Reason`,
  `Triggers`, `Mode`, and filters, `ReactionEmojis` and
  `AllPublicRooms`), `Host.PauseWebhook`, and `Host.RemoveWebhook`.
- Calls connect only to public addresses, as webpush deliveries do,
  unless `--push.allow-insecure`.

## Requests and errors

Frames must be I-JSON ([RFC 7493](https://www.rfc-editor.org/rfc/rfc7493)):
a frame repeating an object key or holding invalid UTF-8 is a parse error.
The server encodes JSON with `encoding/json/v2` and needs Go 1.27.

Clients send `activity` and `ping` as notifications, and every other method
as a request, with an `id` (§1.1). A server may ignore a request method
sent without an `id`, and may ignore the `id` of a notification method and
handle the frame as a notification (§1.1). This server does both:

- An `id` on `activity` or `ping`, of any type, is ignored: the frame is
  handled as the notification and never answered, not even with an error
  for invalid or malformed params.
- A request method sent without an `id` is ignored, whatever its params,
  before sign-in or after: it is neither executed nor answered. This
  includes guest `auth`, `me`, `message`, `room_set`, and `status`.

Request `id`s must be strings (§1) of at most 256 bytes; a longer one is
`too_large`. They deduplicate per user, across all
of that user's connections: a retry is not executed or broadcast again, and
its result reflects the current state (§1.2): a retried `me` answers with
the current profile, a retried `message` or `command` lists only the write
URLs still unused, and other results name what the request made. A
concurrent duplicate waits for the original, and reuse with a different
method or params is `invalid_params`. The latest 1,024 IDs per user are kept;
failed requests are not cached, and neither are `history` and `room_list`,
which change nothing and may be large: a duplicate of one that has finished
runs again. Unknown requests return `unsupported`.

Error codes follow §1.1: an ID that does not exist or that the user cannot
see is `invalid_params`, and so is a request that depends on a name this
server does not know, such as an auth scheme or a push kind (§1). A value
refused for its size is `too_large`: a request `id`, a merged `ext`, a room `title` or `description`,
an avatar `data:` URL, an emoji, or a push `url`. `denied` is
for a well-formed request that the user or the server does not allow, such
as an edit of another user's message, or one past a count limit the server
sets: mentions or embeds in a message, distinct emoji in a reaction set,
room mutes, or passkeys on an account. A malformed value stays
`invalid_params`. Push registrations past ten per user replace the least
recently registered rather than fail.

Errors not tied to a request omit `id`. On shutdown every connection
receives `retry_after` (`data.retry_after: 5`) before it closes; over
`--max-connections` a new connection receives the `server` frame and then
`retry_after` (`data.retry_after: 30`).

## Passkeys

In development, open the frontend at **http://localhost:5173**, or
**http://localhost:8080** with `make run`; elsewhere, open the server in any
Apron app. Use the profile panel's
**Add passkey** button to attach a discoverable, user-verified credential to your
current identity, retaining ownership of messages you already sent. **Sign in
with passkey** restores the identity selected in your browser's passkey picker.
You can add up to ten credentials to an identity. Guest chat remains available.

Use explicit settings for an HTTPS deployment (a `--webauthn.origin` is
the origin of a page that runs the ceremony: the server's own
[passkey page](#the-passkey-page) at `--public-url`, or a frontend on
another host):

```sh
aprond --public-url https://chat.example.com \
  --webauthn.rp-id chat.example.com \
  --webauthn.origin https://chat.example.com
```

`--webauthn.rp-id ''` disables passkeys. `--webauthn.origin`, repeated, lists
exact origins, including ports. The RP ID is the server's host or a domain
it is under; clients refuse any other
([PROTOCOL.md §4.10](https://github.com/shazow/apron/blob/main/PROTOCOL.md#410-webauthn-authentication)).
Changing the RP ID creates a different credential scope.
`--allow-any-origin` does not relax WebAuthn origin validation. The default
`127.0.0.1` chat URL still supports guest chat; use `localhost` for passkeys.

A native app runs the ceremony with the origin its platform writes in client
data, such as `android:apk-key-hash:<base64url>` on Android. Listed with
`--webauthn.origin`, that exact origin is also accepted as a connection's
`Origin` where `--origin` and `--client-origin` list origins, which can
only match an origin with a host.

A frontend whose host is the RP ID or under it works directly. A frontend
elsewhere, such as the shared client at `https://web.apron.chat`, works once
listed with `--webauthn.origin`: aprond serves every configured origin as
`{"origins": [...]}` at `/.well-known/webauthn`, and a browser on that
frontend fetches `https://<rp-id>/.well-known/webauthn` and lets the page use
the RP ID only if its origin is listed
([related origins](https://www.w3.org/TR/webauthn-3/#sctn-related-origins)).
Browsers read that file only at the RP ID's host, so if the RP ID is a parent
domain (`shazow.net` for a server at `apron.shazow.net`), or aprond is not
reached at the RP ID's host, serve the same JSON there yourself as
`application/json`. Browsers without related origins support refuse such a
ceremony; users there sign in another way, such as with email or a device
token from `/invite-device`. Passkeys already made with the same RP ID work
from the new frontend. For a server at `apron.shazow.net` that also takes
passkeys from the shared client:

```sh
aprond --tls.domain apron.shazow.net \
  --webauthn.rp-id apron.shazow.net \
  --webauthn.origin https://apron.shazow.net \
  --webauthn.origin https://web.apron.chat
```

The implementation uses [go-webauthn](https://github.com/go-webauthn/webauthn)
for registration and signature verification. Challenges are random, expire after
two minutes, and belong to one connection, action, RP ID, and origin. A finish
for the current challenge consumes it before verification, including failed
attempts; a new begin replaces the outstanding challenge. Authentication
requests are not cached for replay.
User presence and verification are required; login updates the credential's
signature counter and flags and rejects a clone warning.

A registration on a signed-in connection, a guest's included, adds the
passkey to its account, which a guest becomes an account by, in place
([Identity and profiles](#identity-and-profiles)). Where guests
are allowed, one on a connection that is not signed in makes a new account
as it finishes, without a guest to start from (server policy decides who
can register,
[PROTOCOL.md §4.10](https://github.com/shazow/apron/blob/main/PROTOCOL.md#410-webauthn-authentication)),
since anyone could sign in as a guest first: the begin makes nothing, and
the finish makes the account as for a new email address, with the `name`
and `user_id` the begin asked for, else the finish's (a `user_id` by the
guests' rules, or else `user_<n>`), and joins it to `general` after the
result.
Without guests, or with `--webauthn.guest-first`, such a registration is
`denied` unless it presents an [invitation](#invitations): "Sign in as a
guest, or present an invitation, before adding a passkey", or in the
access policy's words, "This server is invite-only. Ask an admin for an
invite link." in private mode, and "The Public Lobby is closed. Ask for an
invite link." while the Lobby is closed ([Access modes](#access-modes)). The
passkey page refuses its finish the same way.

Successful registration or login, like an [email sign-in](#email-sign-in),
returns an opaque bearer token for `scheme: "token"` on later connections
([PROTOCOL.md §3.2](https://github.com/shazow/apron/blob/main/PROTOCOL.md#32-authentication)).
Tokens last 30 days from their latest use, are stored hashed on the
server, and are bound to the frontend origin, which alone may resume them
(a token from a code, from the [passkey page](#the-passkey-page) or
[external sign-in](#external-sign-in), is not). A token sign-in renews the
token and answers with the same token rather than a replacement, since
several tabs may share it; clients that keep the latest token keep it.
Sign-out drops the local token and reconnects. Already authenticated
connections and disconnected clients retain their server-side token until it
expires. An expired token requires another passkey or email sign-in. An
account keeps at most 100 tokens: a sign-in past that forgets the ones
that would expire soonest, those used least recently.

Passkey users, their credentials, and unexpired tokens are kept in the store,
so they survive a restart with the default SQLite store; with `--store memory`
a restart invalidates them, including passkeys still present in your
authenticator. An account that lost every passkey recovers through
[email sign-in](#email-sign-in) if it has an address.

### The passkey page

A client that cannot use the RP ID, such as an app, a terminal, or a web
client on a domain the RP does not list, runs the passkey on aprond's own
**passkey page** at `/passkey` instead, an OAuth authorization endpoint
like [external sign-in](#external-sign-in)'s, and finishes the `webauthn`
exchange with the code it returns. aprond offers the page while its own
origin (`--public-url`, or the scheme and host a request arrives on) is one
of the `--webauthn.origin`s: by default `http://localhost:8080`, so `make
run` has it; a deployment lists its `--public-url` there, as the examples
above do. Without `--public-url`, the page's origin comes from the
request's `Host`, including its port, and must be one of the
`--webauthn.origin`s.

- **Begin.** A begin step adds `"external": {"url": "https://chat.example/passkey?action=login"}`
  to `challenge_id` and `public_key`. A registration's is
  `?action=register&name=…` (a space in the query is `%20`, not `+`), and
  one on a signed-in connection, guests included, an addition:
  `?action=register&request=<handle>`, which names that account for ten
  minutes. The handle is the account, sealed
  (AES-GCM, with a key each aprond makes as it starts), so aprond keeps
  nothing for an addition, and no number of begins can fill a table that
  holds up anyone's ceremony; a handle opens the page until it expires, or
  aprond restarts, and its code adds a passkey only on a connection signed
  in to that account. A begin whose page cannot be offered still returns
  `challenge_id` and `public_key` to a connection that can run the
  ceremony itself. A connection whose `Origin` is not a
  `--webauthn.origin` cannot, so its begin returns `external` alone;
  without the page it is `denied`, with a message that names the origins
  refused: the connection's `Origin`, and the page's.
- **The page** takes the same authorization request as `/oauth/authorize`
  (PKCE `S256`, `state`, `resource` the server's origin), checks it the same
  way, showing any problem on the page, as it does a bad `action`, and has
  one screen. A login asks before the passkey: "Sign in to chat.example on
  app.example?", "It will be able to read and send messages as you.", that
  the server has not verified the app, and to continue only if they just
  started signing in on app.example ("on an app on this device" for an
  app's scheme or loopback), with **Continue with passkey**; once the
  passkey is verified, the page returns to the app with a code at once,
  without another screen. A registration asks the same way ("wants to
  create an account for you on …, with a new passkey", **Create passkey**),
  and so does an addition, which names the account before the passkey is
  made ("wants to add a passkey to Ada (@ada)'s account on …"). Cancel
  returns `error=access_denied`. The
  page's small script asks the page for WebAuthn options before the tap:
  as the page shows, again after an attempt that fails or is dismissed,
  and every minute, half the two minutes a ceremony lasts, so the tap goes
  straight to the passkey, within its user activation, as Safari needs.
  Options held longer, as in a background tab, are asked for again on the
  tap, and the page says to tap again. The script posts the result back;
  the page requires user verification, the page's own origin
  in the client data, and no `crossOrigin` or `topOrigin`, and refuses to
  be framed.
- **A passkey no account has.** A passkey made on the page whose code is
  never redeemed (the tab closed, or the code failed or was used up) stays
  on the device, and a later login may offer it. With
  `--webauthn.signal-unknown`, when a login on the page presents a passkey
  that no account has, and no registration may yet make it one's (one
  verified on the page counts until the server finishes it, or else for
  seven minutes, its code's five and two more, even once the code is used
  or refused; one verified in the client, until the server finishes it),
  the page says "This passkey isn't for an account on chat.example. Try
  another passkey, or cancel.", stays open, and asks the
  passkey provider to hide it with
  [`PublicKeyCredential.signalUnknownCredential`](https://www.w3.org/TR/webauthn-3/#sctn-signal-methods)
  where the browser has it, with the RP ID and the ID of the passkey just
  used. Only an assertion made for the page's ceremony counts (its
  challenge, RP ID, origin, and user verification); any other failure,
  such as a known passkey's bad signature, is the usual error and
  signals nothing. A passkey removed with `account.credential_remove` is
  then one no account has, and so, after a restart with `--store memory`,
  is every earlier passkey: a login with one is signalled too.
  The signal is off by default, and then a passkey no account has gets the
  usual error, exactly as a known passkey that fails: the distinct answer
  would tell anyone who posts a made-up assertion whether a credential ID
  is registered, which is worth it only for the signal. On iOS and macOS
  26, WebKit's `signalUnknownCredential` can delete passkeys of other
  accounts on the same RP ID
  ([WebKit bug 302624](https://bugs.webkit.org/show_bug.cgi?id=302624),
  [WebKit bug 322267](https://bugs.webkit.org/show_bug.cgi?id=322267)),
  so leave it off until Apple fixes them; check again on 2027-02-16. And
  a server knows only its own accounts: turn it on only where it is the
  sole user of its RP ID, with no other service on a parent-domain RP ID
  and no other deployment on the same RP ID with storage of its own,
  whose passkeys would look unknown here.
- **Finishing.** `{"scheme": "webauthn", "action", "step": "finish", "code",
  "code_verifier", "redirect_uri", "client_id"}`, with the begin's
  `action`, on any connection: a login's code signs in to the passkey's
  account (`{you, token}`); an addition's adds the passkey to the account
  that began it, only on a connection signed in to it (`{you, token}`, as
  in the client); and a new account's registration makes the account as
  one in the client does, on any connection that is not signed in, a new
  one included: where guests are allowed, by itself, with the `name` the
  finish asks for or else the begin's; without guests, or with
  `--webauthn.guest-first`, only with an [invitation](#invitations)
  presented with the finish. A code from the page finishes only
  `webauthn` with its own action, works once, and lasts five minutes. The
  token, a token from a code, is bound to no origin: it resumes from any
  origin, or with none, unlike one from a ceremony in the client.
- **Limits.** Each client (its IP address, or IPv6 /64; with
  `--client-ip-header`, the address the proxy reports) may have the page
  verify thirty passkeys, then one every ten seconds; past that the page
  answers `429` with `Retry-After` and "Too many tries. Wait a minute, then
  try again." One page verifies at most ten, then ends: "Too many tries.
  Go back to the app and start again." Each try counts before the passkey
  is looked at, whether or not an account has it.

### Managing passkeys

With passkeys on, the `server` frame of a signed-in connection lists
capability `ext:account`, whose methods let an account manage how it signs
in (with `--delegation` it lists it too, for the grants to links, see
[Links, remote users, and delegation](#links-remote-users-and-delegation)):

- `account.credentials` lists its passkeys as `credentials: [{scheme, id,
  name?, created?, last_used?, current?}]`, `id` being the credential ID in
  base64url, and `current` marking the one this connection signed in with,
  or whose session token it resumed. `reauthenticated_until` (Unix
  milliseconds) is present while the connection may make the changes
  below that need a recent sign-in.
- `account.credential_rename` `{id, name}` names one, in at most 64 bytes.
- `account.credential_remove` `{id}` removes a lost one: it signs in no
  more, the session tokens made by signing in with it end, and the
  connections signed in with it close, this one after its result. The
  account, its messages, and its other passkeys stay.
- `account.sign_out` `{}` forgets the session token, device token, or
  service token this connection signed in with, and the push registrations
  it made, and closes it; `{others: true}` ends every other session, device,
  and service token of the account, removes the push registrations they
  made, closes its other connections, and forgets the apps it allowed on
  the external sign-in page, which then ask again
  ([remembered apps](#external-sign-in)).

Adding a backup is registering another passkey while signed in, up to ten.
Adding one to an account that has one, removing one, and signing out the
others need a passkey login as the same account on the asking connection
within the last five minutes, which a stolen session token cannot make:
otherwise they are `denied` with `data: {reauthenticate: true}`. Signing in
again as the account you are signed in as is such a login, and so is a
guest's registration of its first passkey; registering another passkey is
not, so a passkey added cannot be used to remove the others without a
login. `--webauthn.add-without-reauth`
(`Config.AddCredentialWithoutReauth`) lifts the requirement to add, as
servers did before, at the cost that a stolen session token can add a
passkey of its own and sign in with it. An account keeps one way to sign
in: removing its last passkey, when it has no email address or external
sign-in, is `denied`. These changes that revoke access are stored before
their result (see [Storage](#storage)).

Removing a passkey ends the session tokens that signing in with it made.
Session tokens made otherwise, by an email sign-in or before servers noted
the passkey, and device tokens, are not tied to a passkey: end them with
`account.sign_out` and `others`.

A program or extension does the same without the reauthentication, since
it decides who may: `Server.Credentials` and `Host.Credentials` list an
account's passkeys, `RemoveCredential` removes one (but not the last,
`ErrLastCredential`), and `SignOut` signs an account out everywhere, its
session tokens, device tokens, push registrations, and unfinished writes
included; each returns once its change is stored.

### Invitations

An invitation makes an account, or as many as its `Uses` (at most 1,000),
without a guest to start from, as a
server without guests, or whose sign-in an extension restricts, needs for
its first account and each one after, and as one with
`--webauthn.guest-first` needs for an account that does not start as a
guest. Where guests are allowed, a registration makes an account without
one ([Passkeys](#passkeys)); presenting one there still makes the account
with what the invitation gives. Admins and moderators make the server's invite code with
`/invite-code <uses>` ([Commands](#commands)); the program that embeds the
server makes any invitation with `Server.Invite`, and an extension with
`Host.Invite`; the [private example](examples/private) offers it to
admins as `/invite`. In
[private mode](#private-mode) an invitation is the only way a person
makes their own account, apart from an allowlist or a role naming them. It
returns a token, `apron_invite_<random>`, once the invitation is stored, and
the server keeps only the token's SHA-256. An invitation lasts seven days
unless its `Lifetime` says otherwise; `Invitations` lists those
outstanding, without tokens but with the uses each has left, and
`RevokeInvitation` forgets one. Invitations are kept in the store, with
the uses they have left, across restarts.

A connection that is not signed in presents the token with the token
scheme alone, with the `name` and `user_id` it asks for, if any, as a link
`https://link.apron.chat/#server=…&token=apron_invite_…` has an Apron app
do (PROTOCOL.md Appendix B.3):

```json
{"method": "auth", "id": "1", "params": {"scheme": "token", "token": "apron_invite_…", "name": "Ada"}}
```

That makes an account that no passkey, address, or external identity
proves, which the access policy admits as an invited newcomer
(`Newcomer{Scheme: "token", Invited: true}`), as it does one that
presents the invitation with a passkey: a member in lobby and private
mode, and in public mode an account as any other. The result, once the
change below is stored, carries the account's own token, a device token
named `invite` (see `/invite-device` in [Commands](#commands)) rather
than a session token: it signs the account in again from anywhere, and
does not expire, as the account has no other way in until it adds one,
such as a passkey, an address, or an external identity, as any account
may. `account.sign_out` on a connection signed in with it ends it, as it
does any token, and so does signing out everywhere (`SignOut`), so an
account that has added no other way in is then shut out. The
next use of the same invitation makes another account; a used-up,
revoked, or expired one is `denied` ("This invite is used up, expired, or
revoked; ask for a new one"), and so is one presented on a signed-in
connection, a guest's included ("An invitation makes a new account; sign
out first").

Or the connection presents the token with a passkey registration, in both
steps:

```json
{"method": "auth", "id": "1", "params": {"scheme": "webauthn", "action": "register", "step": "begin", "invitation": "apron_invite_…", "name": "Ada"}}
{"method": "auth", "id": "2", "params": {"scheme": "webauthn", "action": "register", "step": "finish", "challenge_id": "…", "invitation": "apron_invite_…", "credential": {}}}
```

`server.signup` does not list `webauthn` on a server without guests,
since only someone with an invitation can register there, and `signup` is
what any client can do; an invited client registers all the same, as
`webauthn` is in `server.auth`. With `--webauthn.guest-first` it lists
`guest` but not `webauthn`, so a client signs in as a guest before it
registers.

The begin makes nothing: no guest, and no account. The finish verifies the
passkey as any registration does, then checks the invitation again, and in
one change makes the account, with the name the request asked for or the
invitation's, and the `user_id` the invitation asks for or `user_<n>`;
gives it the roles the invitation grants and joins it to the default room,
then the invitation's rooms (a private one as a member its creator added
would be); keeps the invitation's `Data` with it; and counts a use of the
invitation, forgetting it at its last. The result, a sign-in's with a
bearer token, is sent once that change is stored (see [Storage](#storage)).
A sign-up with the token scheme makes its account the same way, in one
change, with the name and `user_id` it asked for, else the invitation's;
the accounts after the first of an invitation of several uses get
`user_<n>` if they ask for none, since a `user_id` names one account. A registration that fails, or is
abandoned, leaves the invitation for another try until it expires, and one
presented on a signed-in connection, used, revoked, or expired is `denied`.

On a server whose sign-in an extension restricts, an invitation admits the
account it made whether or not the allowlist names it (`Enrollment.Admitted`).
`Allowlist.Disallow`, naming the account by `user_id` or an identity, ends
that and signs it out, as `RevokeEnrollment` does, which also takes back the
roles the invitation granted. `Enrollment` returns what the invitation left
with the account: its ID, who made it, when, and its `Data`, which an
extension uses for policy of its own, such as which account is its owner,
without a second write that a crash could separate from the account's.

### Example WebAuthn exchange

These examples define the Go server's bearer-token policy alongside the canonical
protocol exchange ([PROTOCOL.md §4.10](https://github.com/shazow/apron/blob/main/PROTOCOL.md#410-webauthn-authentication)). All steps use `auth` requests with fresh IDs
over the same WebSocket; no HTTP authentication endpoints are needed.

| `params.action` and `params.step` | Other parameters | Result |
| --- | --- | --- |
| `action: "register", step: "begin"` | None; on a connection that is not signed in, optionally `name` and `user_id`, and an invitation without guests or with `--webauthn.guest-first` | `{challenge_id, public_key, external?}` creation options |
| `action: "register", step: "finish"` | `challenge_id`, `credential`: browser credential JSON | `{you, token}` |
| `action: "login", step: "begin"` | None | `{challenge_id, public_key, external?}` discoverable request options |
| `action: "login", step: "finish"` | `challenge_id`, `credential`: browser credential JSON | `{you, token}` |
| either action, `step: "finish"` | `code`, `code_verifier`, `redirect_uri`, `client_id` from the [passkey page](#the-passkey-page) | `{you, token}` |

Bearer resumption uses the separate `token` authentication scheme:
`{"scheme":"token","token":"..."}`. Dropping the token and reconnecting
signs out the current client; tokens remain valid for their configured lifetime
and are not revoked by disconnecting.

Every ceremony request includes `params.scheme: "webauthn"`. `external` is
the passkey page, present while the server offers it. Binary values in options and
credentials use unpadded base64url, matching the browser's
`PublicKeyCredential.parseCreationOptionsFromJSON`,
`parseRequestOptionsFromJSON`, and `toJSON` APIs. Begin responses do not
authenticate the connection. Failed verification returns `denied` and preserves
the current identity. Notifications do not start or finish ceremonies. A client
should pause chat operations while switching identities and must start a new
ceremony after a disconnect.

Embedding applications opt in through `Config.WebAuthn`, using a validated
`webauthn.WebAuthn` instance, and `Config.EmailSender` for email sign-in.
With both nil only guest authentication is enabled.

## Email sign-in

With email sign-in ([PROTOCOL.md §4.11](https://github.com/shazow/apron/blob/main/PROTOCOL.md#411-email-sign-in)),
`server.auth` and `server.signup` list `email`. An `auth` with
`scheme: "email"` and `email` **proposes**, and one with `token`
**approves**. A proposal returns `{}`, whether or not the address has an
account, and authenticates nothing, so requests behind it keep the
connection's authentication (§3.2). Addresses are compared lowercased; one
with a display name, an address literal such as `a@[10.0.0.5]`, or a
domain without a dot such as `a@localhost` is `invalid_params`, and so is a
malformed `name` or `user_id`, which leaves the proposal usable.

A proposal may carry `state`, a string of at most 256 bytes (longer is
`too_large`), which its link returns unchanged, and with which its code
works on another connection. A connection has one
pending proposal, and a new one replaces it. It lasts ten minutes, also
after its connection closes, and is consumed when approved. Five wrong
tokens cancel it: on its own connection any wrong token counts, and on any
connection a wrong token with the proposal's `state`, and a link token
whose handle (its first ten characters) names the proposal but whose
secret is wrong. It is dropped when the connection's
identity changes (a guest `auth`, a token resume, an approval). Proposals
are kept in memory only. Approval takes `email`, or `token` (§4.11.3), and
may carry the proposal's `state`: a `token` that resumes no session
approves a proposal when the connection has one pending, when its handle
names one, or when its `state` does, and wrong tokens count the same way.
When proposals on several connections carry the same `state`, it names the
latest.

A link opens `--email.link-url` (or `--public-url`) with
`#token=…&state=…&server=…` in its fragment: `state` when the proposal
carried one, and always `server`, this server's WebSocket URL, under
`--public-url`, or else under the scheme and host the proposing connection
arrived on.

Each email gives this server's WebSocket URL with the code, as in "Your
sign-in code for wss://chat.example/ws is 418092", and says to type the
code only in an app connected to it (§4.11.2). A sender of its own
(`aprond.EmailSender`) finds it in `SignInEmail.Server`, and
`SignInEmail.Text` writes both.

- **Signing in**, proposed on a connection not signed in. The email carries
  a six-digit code, which works only on the proposing connection, or with
  the proposal's `state` on another, such as the proposer's after a
  reconnect, and, when
  `--email.link-url` (or `--public-url`) is set, a link with a long token
  (130 random bits behind its handle), which works on any connection not
  signed in, such as one the link opens. Approving it signs the presenting connection in, which
  must not be signed in already: a known address to its account, an address
  new to the server to a new account, which takes a requested `user_id`
  by the guests' rules or else `user_<n>`, honors a requested `name`, and
  joins `general`, delivered after the result. The `name` and `user_id`
  requested come from the approval, else, only when the proposing
  connection approves, from the proposal (a code with `state` elsewhere
  takes them from the approval only, as a link carries the `state` too): a link opened elsewhere is the
  address's owner reading the email, whose account the proposer must not
  name. The result is `{you, token}`. Either token presented on
  a signed-in connection is `denied`, and the proposal stays.
- **Adding** the address, proposed on a connection signed in, guests
  included. The email carries the code, which works only on the proposing
  connection, or with the proposal's `state` on another connection signed in
  to the proposing account, and a link, whose token works only on a connection signed in
  to the proposing account, such as another tab of it: so someone who
  proposes adding their victim's address to their own account cannot have
  the victim approve it by clicking. Elsewhere it is `denied`, and the
  proposal stays. It is sent only when the address could be added: no account
  holds it, which is never moved, and the proposing account has no address
  yet; otherwise the proposal still answers `{}`, and its tokens, never
  sent, are `denied`. Approving adds the address to the proposing account, which a
  guest becomes an account by, keeping its `user_id`, rooms, and messages
  ([Identity and profiles](#identity-and-profiles)),
  and returns the account as `you`, with its roles; the account's other
  connections get a `user` notification when its roles change. A guest that
  added an address signs in with it later.

A sign-in's link proves only that its presenter read the mail, so a
sign-in's tokens never add an address, and an addition's never sign anyone
in.

Limits keep proposals from flooding anyone with email. Each answers
`retry_after` (`-32002`, with `data.retry_after` in seconds; PROTOCOL.md
§1.1), whether or not the address has an account:

- Per address: proposals at least 30 seconds apart, and six an hour,
  counting the additions that send nothing, so the limit reads the same
  whether or not the address has an account.
- Per client (the connection's IP address, or its IPv6 /64; with
  `--client-ip-header` behind a reverse proxy, the address the proxy
  reports): ten proposals, then one every three minutes.
- Per connection: five proposals, then one every two minutes.
- At most sixteen deliveries at once, 10,000 outstanding links, and 10,000
  outstanding proposals with a `state`.

A code can be guessed only on the connection that proposed it, or with
the proposal's unguessable `state`, five tries a proposal from any
connection, and each proposal counts against its address, so the
per-address limit bounds guessing to thirty tries an hour against a million codes; a link
token cannot be guessed, and wrong guesses at the secret behind a known
handle cancel its proposal.

The server tracks at most 10,000 addresses and 100,000 clients. A proposal
that is refused records nothing; one accepted is tracked under its
address, whether or not an email was sent, since that is what the
per-address limit counts. When a table is full, the server forgets the least
recently used entry whose limit has lapsed, an address with no email in the
last hour or a client whose budget is full again; when it finds none, a new
proposal is `retry_after`. Filling the address table takes 10,000
accepted proposals, which the per-client limits spread over hundreds of
clients in an hour.

Email accounts are kept like passkey users, and an account may have both: a
passkey registered on a signed-in connection is added to that account
(§4.10). The address is never sent to clients.

A sign-in link opens that page with the token and this server's WebSocket
URL in the fragment (§4.11's suggested convention), form-encoded, and the
URL with `:` and `/` left as they are (PROTOCOL.md Appendix A.4):
`https://chat.example/#token=Hk41x9…&server=wss://chat.example/ws`.
A client reads it to sign in, on a connection not signed in, to the server
named.
The log sender, for development, writes codes and links to the server log
instead of sending them; use `smtp` in a deployment:

```sh
aprond --public-url https://chat.example.com \
  --email.enable --email.from "Apron <chat@example.com>" \
  --email.smtp-addr smtp.example.com:587 \
  --email.smtp-user chat@example.com --email.smtp-password "$SMTP_PASSWORD"
```

The SMTP sender requires STARTTLS unless `--email.smtp-insecure` is set, for
a relay on the same host, or speaks TLS from the start to a relay on port
465, and bounds each delivery, connection included, to 30 seconds. Embedding applications provide any other delivery by
implementing `aprond.EmailSender`, such as `aprondtest.Mailbox` in tests,
which keeps the codes, or a sender of a demo's that hands them to its
own sign-ins ([`examples/federation`](examples/federation)).

A Go program signs in with `apron/client`: `Conn.AuthEmail` proposes
with `apron.AuthParams`' `Email` (and `State`, if any), calls a function
of the program's for the code or link token, and approves with it,
returning the `you` and `token`; on a connection signed in, it adds the
address instead.

An invitation's token, `apron_invite_…`, signs people up with the token
scheme as well, each use a new account
([PROTOCOL.md Appendix B.3](https://github.com/shazow/apron/blob/main/PROTOCOL.md#appendix-b--valid-scenarios-informative));
see [Invitations](#invitations).

## External sign-in

External sign-in ([PROTOCOL.md §4.12](https://github.com/shazow/apron/blob/main/PROTOCOL.md#412-external-sign-in))
is a profile of OAuth 2.1. aprond is its own authorization server, so any
app can use it without registering: it lists `external` in `server.auth`
and `server.signup` once an [extension](#extensions) offers it
(`Registrar.ExternalSignIn`, as the [sso example](examples/sso) does with
GitHub), or names [another authorization server](#another-authorization-server)
with `--external.issuer`, and it is `unsupported` otherwise.

The `server` frame then lists capability `ext:oauth` too, before signing
in as after; it carries no `server.ext` data. PROTOCOL.md's `external` is
a minimal core: a begin returns the page's `url` (and `issuer`, which
stays in the core), and the app redeems the code on a connection.
`ext:oauth` says the server also offers what generic OAuth clients and
libraries use, below: as its own authorization server, its metadata (RFC
8414) and `POST /oauth/token`, which takes the client by body or by HTTP
Basic; with `--external.issuer`, the
[issuer's features](#another-authorization-server); and in either mode,
protected resource metadata (RFC 9728) that names the authorization
server.

- **Begin.** `{"scheme": "external"}` authenticates nothing, and returns
  `{"external": {"url": "https://chat.example/oauth/authorize"}}`, on the
  connection's base URL (`--public-url`, or the scheme and host the
  WebSocket request arrived on).
- **The page.** The app opens that URL with `response_type=code`, any
  `client_id`, a `redirect_uri`, PKCE (`code_challenge`,
  `code_challenge_method=S256`), `state`, and `resource`, the server's
  origin. `redirect_uri` must be `https`, a private-use scheme with a `.`
  (`com.example.app:/signed-in`), or `http` on `127.0.0.1`, `[::1]`, or
  `localhost` with any port. An invalid request shows its problem on the
  page (`400`, naming the OAuth error, such as `invalid_target` for another
  `resource`) and goes nowhere, even with a good `redirect_uri`: any app may
  name an `https` one, so redirecting errors would make the page an open
  redirector. The page returns to the app only once the person acts, with a
  code or with `error=access_denied`. The issuer is the server's origin, as
  above; a development server on loopback `http` also takes `resource`
  spelled with `https://` and the same host, which §4.12.1 has clients send.
- **Confirmation.** The page hands the person straight to the
  extension's start function, which typically redirects to an identity
  provider; the extension's callback calls `Complete` with the identity
  (or `Cancel`, when the person declined there). The page then asks once,
  naming who is asking by the redirect's host, "An app on this device
  (com.example.app)" for a private-use scheme, or "An app on this device"
  for loopback: "Allow chat.alice.dev to use Ada (@ada)'s account?" for an
  identity with an account, or, for a new identity, "chat.alice.dev wants
  to sign in to chat.example as you. It will be able to read and send
  messages as you." (true whether the code makes an account or is added to
  the redeeming connection's), with **Continue**. Both say that the server
  has not verified the app, and to allow (or continue) only if they just
  started signing in on that host, or "on an app on this device"; "Not
  you? Sign in as someone else" starts the extension's sign-in again.
  Allow redirects with `code`, `state`, and `iss`; Cancel with
  `error=access_denied`. An identity the server may not admit gets a page
  that says so instead. The pages refuse to be framed (`frame-ancestors
  'none'`, `X-Frame-Options: DENY`) and are never cached. A person has ten
  minutes on the page.
- **Remembered apps.** When an account allows an app whose `redirect_uri`
  is `https` on a host other than this device (not `localhost`, `*.localhost`,
  or a loopback address), the account remembers that exact `redirect_uri`
  with its other data (at most 32, the oldest forgotten first). The next
  sign-in to that account with the same `redirect_uri` skips the
  confirmation and returns with a code at once; another page on the same
  host is asked again. An app's scheme or a
  loopback redirect, which any app on the device can claim, is never
  remembered, and asks every time. Signing out the other sessions
  (`account.sign_out` with `others`), `Server.SignOut`, and anything else
  that signs the account out everywhere, such as `Allowlist.Disallow`,
  forget them all. A new identity's Continue remembers nothing, as it
  has no account yet; the account asks once more.
- **Codes** are single use, last five minutes, and are bound to the
  request's `client_id`, `redirect_uri`, PKCE challenge, and `resource`;
  codes and pages are kept in memory only, at most 10,000 of each.
- **Redeeming on a connection.** `{"scheme": "external", "code",
  "code_verifier", "redirect_uri", "client_id"}` on a connection not
  signed in signs in to the identity's account, making one for a new
  identity, which takes the requested `name` and `user_id`, else the
  extension's suggestions, as email accounts do: `{you, token}`, the token
  a session token as a passkey's is, except that, as a token from a code,
  it is bound to no origin, and resumes from any origin or with none. On a
  signed-in connection, guests included, it adds the identity to the
  account and returns `{you}` (with a `token` too for a guest, which
  becomes an account by it), keeping the account's name; an identity of
  another account, or a second external identity, is `denied`. Each
  sign-in sets the roles the extension grants. A wrong, used, or expired
  code is `denied`, and any attempt uses the code up. An `external`
  request with `token` is `denied`: this server's tokens are for `scheme:
  "token"`.
- **Redeeming at the token endpoint.** `POST /oauth/token`, form-encoded
  with `grant_type=authorization_code` and the same four fields (and
  `resource`, which must match), returns `{"access_token", "token_type":
  "Bearer"}`, a session token for `scheme: "token"` like one redeemed on a
  connection: bound to no origin, whatever the request's `Origin`, so it
  resumes on a WebSocket from any origin or with none. Errors are OAuth's
  (`invalid_request`, `invalid_client`, `invalid_grant`,
  `unsupported_grant_type`, `invalid_target`).
- **Client authentication.** Every app is a public client. It names itself
  with `client_id` in the body, or by HTTP Basic with an empty password
  (RFC 6749 §2.3.1: `Authorization: Basic base64(urlencode(client_id) +
  ":")`), as OAuth libraries such as golang.org/x/oauth2 try first; the
  two are the same. Both, naming different clients, are `invalid_request`;
  another `Authorization` scheme, or a Basic password, is `invalid_client`
  (`401`, with `WWW-Authenticate`), which keeps the code, so a library
  that then retries with `client_id` in the body succeeds. A
  `client_secret` in the body is ignored. The metadata lists
  `token_endpoint_auth_methods_supported: ["none"]`, since Basic carries
  no secret here.
- **Refusals keep the code.** A request refused before the code is looked
  up does not use it up: one not form-encoded, with a parameter twice,
  another `grant_type`, the client refusals above, a `resource` that is
  not this server's (`invalid_target`), or without `code`,
  `code_verifier`, `redirect_uri`, or a `client_id`. A redemption attempt
  uses it up, right or wrong, however the app named itself.
- `/.well-known/oauth-authorization-server` is the server's metadata
  (RFC 8414). `/.well-known/oauth-protected-resource` is its protected
  resource metadata (RFC 9728): `{"resource": "https://chat.example",
  "authorization_servers": ["https://chat.example"]}`, naming the server's
  origin both as the resource and as its authorization server, the issuer
  of its metadata, so a client that starts from the resource, as MCP's
  do, finds the same issuer either way. It lists no
  `bearer_methods_supported`: a token goes in the WebSocket's `auth`
  request, not in RFC 6750's header, body, or query. The metadata
  documents and the token endpoint allow any origin (CORS `*`, and
  `Authorization` in a preflight).

An extension names an identity by a `Subject` that never changes for the
person, such as `github:583231`, never by a name; `--role` and the
allowlist name it as `external:<subject>`.

### Another authorization server

Instead of an extension's sign-in on its own page, aprond can name another
authorization server, such as an OpenID Connect provider like Pocket ID
(`Config.ExternalIssuer` in the library):

```sh
aprond --public-url https://chat.example \
  --external.issuer https://id.example --external.scope "openid profile"
```

Each app names itself to the issuer with its own `client_id`: the `https`
URL of its [client ID metadata document](https://datatracker.ietf.org/doc/draft-ietf-oauth-client-id-metadata-document/),
which lists its `client_name` and `redirect_uris`, with
`token_endpoint_auth_method` `none`. aprond puts no `client_id` in the URL,
and there is no shared client. An app
without a metadata document cannot use this mode; an extension's sign-in on
aprond's own page (above) takes any app.

- A begin returns the issuer's `authorization_endpoint`, from its metadata
  (RFC 8414's `/.well-known/oauth-authorization-server`, before any path
  of the issuer's, else OpenID Connect's `/.well-known/openid-configuration`
  after it; either alone will do), with `scope` in its query, and
  `issuer`: `{"external": {"url":
  "https://id.example/authorize?scope=openid+profile", "issuer":
  "https://id.example"}}`. The app adds its own `client_id`, and redeems
  with it.
- With `code` (PROTOCOL.md's core), aprond redeems the code at the issuer's
  `token_endpoint`, sending `resource`, its origin. With `token` (`ext:oauth`
  only; a core server answers it `denied`), it takes an access token that the
  app redeemed there itself, and that the app presents again on each
  connection, so that the issuer's revocation and policy apply.
- It accepts only an access token that is a JWT (RFC 9068: header `typ`
  `at+jwt` or `application/at+jwt`, in any case, so never an ID token)
  signed by one of the issuer's signing keys (`jwks_uri`, fetched again
  for an unknown `kid` at most once a minute; RS256/384/512 and
  PS256/384/512 with an RSA key of 2048 to 4096 bits, ES256/384, or EdDSA,
  also by the name Ed25519), whose `iss` is the issuer, whose
  `aud` includes aprond's origin, which has not expired, and which carries
  no `cnf` (a token bound to a key, as is one whose `token_type` is not
  `Bearer`). Anything else is `denied`. It does not introspect opaque
  tokens.
- The identity is the issuer and the token's `sub`, as
  `external:https://id.example#<sub>` for `--role` and the allowlist. A new
  account takes the requested `name` and `user_id`, else the token's `name`
  and `preferred_username`, else those of the issuer's `userinfo_endpoint`
  (from either metadata document), which aprond asks with the access token
  and believes only for the token's `sub`. Without an answer, the account
  is made without a name, as `user_<n>`. Signing in, adding to a signed-in
  account, account creation, and the token, bound to no origin, work as
  above.

aprond serves no `/oauth/*` routes or authorization server metadata in
this mode, and no extension may offer external sign-in beside it. It
serves its protected resource metadata (RFC 9728) at
`/.well-known/oauth-protected-resource`, naming the issuer:
`{"resource": "https://chat.example", "authorization_servers":
["https://id.example"]}`, with CORS `*`; the begin's `issuer` names it
too.

**The issuer** must accept client ID metadata documents, require PKCE,
send `iss` in its authorization responses, and issue JWT access tokens
whose audience is the `resource` an app asks for (RFC 8707) rather than the
client. For userinfo to answer, the token must be for the issuer too, as an
identity scope (`openid profile`) makes it. With
[Pocket ID](https://pocket-id.org) 2.13 or later (client ID metadata
documents and `at+jwt` access tokens came in 2.13):

1. Turn on the **APIs** and **Client ID metadata documents** features (on
   the setup screen, or under Configuration).
2. Set the **client ID metadata document URL allowlist** to the documents
   you accept, such as `https://*/**` for any `https` host on the default
   port (it does not match a URL with an explicit port; add
   `https://*:*/**` for those).
3. Create an **API** for each Apron server, whose identifier is the
   server's origin, such as `https://chat.example` (the `resource` apps
   send).
4. On that API, turn on **Allow CIMD clients**.

Never use one public client that every app shares, with `*` (or
`https://*/**`) callback URLs, instead. Pocket ID asks for consent once per
client, and names only that client: never the app, its redirect host, or
the Apron server. Once a person has consented and stays signed in, any
site that can navigate their browser gets a code with no screen at all,
with the shared `client_id` and its own `redirect_uri`, and signs in to
their Apron account with it. aprond's own page names the redirect host
for that reason, and remembers an app only per account and `redirect_uri`, after
that account allowed it there (§4.12.3). With metadata documents, an app
can use only the redirect URIs its document lists, and another document is
another client, whose consent names its host.

## Extensions

Package `aprond` is the server as a library, and `aproncmd.Main` runs it with
extensions of your own (`aprond.Extension`), as the servers in
[`examples`](examples) do. What extensions add follows the protocol as the
rest of the server does:

- An extension named `weather` may advertise capability `ext:weather`,
  with its data in `server.ext.weather`, and add request methods named
  `weather.<name>`, which only signed-in users may send; any other method
  is still `unsupported`. Its flags are `--weather.<flag>`, and its config
  file table `[weather]`. Two extensions of a name fail `Open`.
- A server runs a set of extensions (`aprond.Set`, `Config.Extensions`).
  `ext.Defaults()` (package `aprond/ext`) is the set stock aprond runs,
  each an ordinary extension in a package of its own: `ext:editors`
  (`aprond/ext/editors`), `ext:settings` (`aprond/ext/settings`), and
  trusted federation (`remote`, off until `--remote.self`).
  `ext.Minimal()` is the set of none of them. A set changes by returning
  another: `aproncmd.Main(&Weather{})` runs the defaults and one more,
  `aproncmd.New(ext.Defaults().Without("remote")).Main()` leaves
  federation out, and `ext.Defaults().Replace(&MyEditors{})` puts your
  own in the place of the extension of its name. A name added twice, or
  one the set does not have, fails `Open`, which reports each mistake of
  the set, and so does the zero set, so that a server without the
  defaults has asked for that. `ext:account` and `ext:emoji` are fused
  with the server's core: every server has them, and no extension takes
  their names. Without `ext:editors`, only a message's sender saves it,
  and nothing sets or drops `edited_by`.
- Its commands follow the server's in `/help`, which lists one where the
  extension says (`Available`) the sender may use it in the command's room,
  and in `ext:command_list`, which lists one the extension says the sender
  may use in at least one room the sender can see, asking about each in
  turn, the default room first, until one says yes; one it refuses is
  `denied`, in its `Refusal` if it has one, such as who may use it, else
  "You cannot use /name here". Each is one entry, named after the command, whose `hint` is
  its `Usage` after `/name` and whitespace, on one line (a `Usage` that
  does not start that way gives no hint, `/help` shows it as written, and
  `Open` logs a warning), whose `description`
  is its `Help` on one line (absent without one, and its `/help` line
  then has no colon), whose `uses` and `requires` are its `Uses` and
  `Requires`: `room_id`, `reply_to`, `body.mentions`, or `body.embeds`,
  each once, with `Requires` among `Uses` (a command that requires
  `room_id` is refused without one, as `/kick` is), and whose
  `group` is its `Group`: `all`, `guest`, `member`, `room`, `role`, or
  `admin`, absent when empty. Any other field or group fails `Open`.
  They run outside the server's lock, so their notices and effects precede
  their result like the server's own. A result, or a method's, that is not
  JSON is an `internal_error`, as is any error but a protocol one.
- A connection's frames are processed one at a time, in order, apart from
  its reads: while an extension's command, method, or filter runs, the
  connection keeps answering pings, and a connection that closes cancels
  the request's context. A request that comes while as many bytes wait as
  64 frames of the largest size hold is answered `retry_after`,
  unprocessed, without waiting for those frames; if what the server sends
  the client piles up meanwhile, the server reads nothing more, pings
  included, until the client reads it.
- Its message filters see each `message` a person or bot saves to a room
  they may see, except a deletion, and the opening text of `/embed-append`.
  They may change the body, which is checked again, and the extension's own
  key in `ext`, or refuse the message with any error. The server's checks
  follow, so a message a filter passed may still be refused. Live text,
  terminal titles, uploads, reactions, and room titles are not filtered.
  One extension may be the server's `Editor`, as `ext:editors` is: its
  `CanEdit` decides, before the filters, whether someone other than the
  sender may save a message's text, which changes only `body.text` and
  what filters write in `ext`. The saves of a message are made one at a
  time, so the filters and `CanEdit` run once for each, on the message as
  the save found it, and the next save of the message waits for them. Its
  profile filters (`FilterProfile`) see each `me` before it is
  applied, and may refuse it.
- Its bots are accounts with role `bot` (§3.3.4) that one extension owns,
  on connections in the server's process that send requests as clients do,
  with the same checks and limits. A bot's `user_id` follows the rules for
  requested ones, may be one granted a role with `--role`, and is never a
  person's or another extension's. A bot's live text needs `--public-url`
  for its address, except in development on a loopback host. Bot
  connections do not count toward `--max-connections`.
- A bridge to another network links to that network's address, and acts
  as more users than its bot: the
  [remote users](#links-remote-users-and-delegation) the link makes for
  the people there, and, with their consent and the operator's, the
  accounts of people here. Each is an `Actor`, as a bot is, whose
  requests go through a few connections of the extension's in the
  server's process, with the checks and limits of that user. What the
  link writes carries `ext.remote`, which only the server writes
  ([Bridging a network](#bridging-a-network)).
- An extension may offer [external sign-in](#external-sign-in): the
  server's sign-in page hands the person to it, and it completes the
  sign-in with the identity it proved, such as with an OpenID Connect
  provider.
- An extension may restrict sign-in to an allowlist of email addresses,
  external identities, and existing accounts' `user_id`s. The server then
  offers no guests, and checks the list wherever an account is made or
  signs in, a session token's resume and a device token included; a code
  is mailed only to an address that may sign in, and the result reads the
  same either way. Before a connection signs in, its `server` frame holds
  only what signing in needs (no description taken from a room, custom
  emoji, or what extensions advertise), and the whole frame follows the
  sign-in (§3.1). Taking an entry off the list closes the connections of
  the accounts it let in, and forgets their session tokens, device tokens,
  service tokens, and push registrations, and ends their writes that had
  not finished. The same frame applies to `--disable-guests`, to private
  mode ([Access modes](#access-modes)), and to a closed Lobby. An account
  an [invitation](#invitations) made is admitted until the list's
  `Disallow` names it.
- Events are the log's records in `log_id` order, as clients receive them,
  every room's, each with the address of the link whose act wrote it, if
  any (`Event.Link`). More kinds of records may come (`EventKind`), such
  as users' profiles: a follower ignores a kind it does not know, and a
  link is handed none (`Link.Outbound`) unless it declares the
  `Capabilities` bit the kind comes with. A deletion's tombstone is an
  event. The message's
  earlier records it redacts are rewritten in place, as tombstones at
  their own `log_id`s: one read again after the deletion, as `FollowBy`
  and `Follow` read the log again after a restart, and a partition behind
  as it catches up, comes as that tombstone, marked `Event.Redacted`,
  which is no deletion of its own (the deletion's event follows), and
  which `Link.Outbound` sends nowhere. `Follow` keeps one place in the
  log across restarts; `FollowBy` keeps one for each partition of the log that a
  function names, such as each remote room an event goes out to, so that
  an event the extension cannot handle yet, or waits on, holds up only
  its partition: an event goes to each partition named for it, the
  function that handles it is told which, each partition's events are
  handled in order, and at least once, and after a restart the log is
  read again from below the earliest place, each partition skipping what
  it handled. What the partitions have yet to handle is kept in memory up
  to a bound for all of them together, whatever their number; past it,
  their events are read from the log again, once for all the partitions
  behind, so that a channel down for a day holds no day of the log in
  memory, and loses none of it. A function returns
  `RetryEventAfter(d, err)` to have an event handed again after `d`,
  such as one a network asks to send later, and its partition holds no
  goroutine meanwhile. A room is public to an extension, such as for a web
  page, when a newcomer sees it (`Host.Public`): guests may sign in, and
  the room is not private, nor a thread of one, nor outside what the
  server's policy shows a new guest: in lobby mode, only the Lobby and its
  threads, while the Lobby is open.

### Links, remote users, and delegation

An extension acts as users through an `Actor`: its bot (`Registrar.Bot`,
whose `Bot` is an `Actor` with service tokens besides), and, through its
links, the remote users a link makes and the people who grant the link.
A **link** binds the extension to a remote server's or network's address
(`Host.Remote`), such as `irc://libera.chat` for an IRC network,
`https://slack.com` for Slack, or `https://hooks.example` for a network
of webhooks: it is the
trusted federation recipe's link (`recipes/trusted_federation.md`), for a
network that does not speak Apron, with the draft extension `ext:remote`'s
shapes, and the extension in the place of a link's account; or, with an
account (`Link.Account`), the recipe's link itself, which a remote Apron
server signs in as ([Trusted federation](#trusted-federation)). Three things
decide what an Actor is and does, each in one place: who manages the user
(ownership), who may act as the user (delegation and consent), and the
one path its requests take.

**Links.** `Host.Remote(address, LinkOptions{...})` returns the
extension's `*Link` to the address, normalized as `ext:remote` normalizes
addresses (`apron/ext/remote`'s `NormalizeAddress`): the scheme and the host
lowercased, the port and the path kept as written, a default port too (so
write addresses without one). The address is the network's stable identity,
not where the bridge connects: `ext.remote.server` holds it on all the
link writes, and its host ends the `user_id`s of the network's users
here, for good. By convention it names the network, without a port, such
as `irc://libera.chat`, and the server the bridge dials, such as
`irc.libera.chat:6697` with TLS, is configured apart (the IRC bridge's
`--irc-bridge.network` and `--irc-bridge.server`), so that dialing
another server or port of the network keeps its users and its index. An
extension that must change a link's address moves what the server keeps
for the old one to the new, once, at the start that first binds it:
`Host.MoveLink(ctx, from, to)` re-homes the old link's remote users (their
`ext.remote.server`, or `via` for those it relays, which goes for those
it relayed from the new address; their `user_id`s stay, and those who
see them get a `user` notification of it),
the people's grants and asks to it, and its message index entries, and
refuses when the new link has one of them already, or the old address is
bound. What was written before keeps its `ext.remote`, as history, and
its `Event.Link`: the old address is the new link's alias for good,
which the store keeps (meta `links`), so that what the link wrote under
it, and what is from its network under it, is not sent back out to the
network when a bridge reads the log again (`Link.Outbound`); an alias
that a link is bound to again is that link's while it is. It moves only
what the server keeps: what the extension keeps by the link's address
in its own store, such as `bridge.Claims`' claims and a `bridge.Outbox`'s
sends under way, stays under the old address. It is
refused for an address with user
information (`@`), a query, a fragment, or whitespace, or without a host,
for one whose host and port another link holds, this extension's or
another's, as their remote users' `user_id`s would be one, and for a room
that does not exist. An extension binds links during `Init` or later,
such as when an admin shares a room with a network; binding an address
again returns its link, with the options given then, which replace the
earlier ones. An extension may hold several. Each link is a principal of
its own, with its own pool of connections, signed in as the extension's
system identity `~ext:<name>`.

Links are not stored: an extension binds its links again at each start,
those it made at run time too, from what it keeps in its store. What the
server keeps for a link is kept by its address, and waits for it to be
bound: its remote users, the people's grants, the message index, and the
asks to delegate. A link's options are:

- `Rooms`, the rooms it acts in, a `LinkRoom` each: a room here
  (`Room`, its `room_id`), threads included but private ones, which not
  every member of the room sees, and their threads, so that nothing of
  them goes to the network; its room on the remote network (`Remote`,
  such as `#ops`), which each needs; and its `Direction`, which each
  needs too (the zero `Direction` is none, which is refused): `LinkBoth`,
  `LinkIn`, which brings the remote
  room in (the link posts, edits, deletes, reacts, types, joins, and
  leaves there as its users), or `LinkOut`, which sends the room out (the
  link reads it, as the people who granted it, records what it sent, and
  is sent its records and typing). No rooms is no room. A room that
  leaves the link's rooms, when the extension binds it again with other
  options, its remote users leave, with its threads, as they would leave
  themselves, not as removals, so their next write brings them back once
  the room is the link's again; a room above one of the link's, which they
  joined to see it, they keep. As links are not stored, the first binding
  after a start does the same for the rooms that left while the server
  was down; a link its extension does not bind again keeps their
  memberships until it does. A room here is bridged to one remote room,
  and a remote room to one room here: two `LinkRoom`s of the same `Room`,
  or of the same `Remote`, are refused. Bridging a room here to several
  remote rooms may come later, additively, as `LinkRoom`s that share a
  `Room`, which the list holds already; a remote room stays bridged into
  one room here for each link, as `Link.Find`, `Linked`, and
  `Link.Record` assume.
- `MessagesPerMinute`, a bound on the new messages of all of its users
  together, beyond each user's own; 0 for none.
- `AccountMessagesPerMinute`, a bound likewise on the new messages that
  the link's [account](#link-accounts-and-hosted-rooms) posts from the
  network as the link's remote users, together, so that a remote server
  that makes a new remote user for each message is held to it; 0 for
  none. The link's own writes in process are not counted.
- `NotRelayed`, the addresses of servers whose users the link does not
  relay, such as this server's own as other servers dial it: `Link.User`
  of a user of one, with `RemoteUserKey.Server`, is refused
  (`ErrMayNotAct`), and the account's request naming one, with
  `ext.remote.server`, is `denied`, so that a remote server cannot write
  as a user of this server's.
- `Capabilities`, what the remote network shows beyond new messages:
  `CapEdits`, `CapDeletes` (deletions, and moves out of the link's rooms),
  `CapReactions`, `CapMemberships`, and `CapTyping`, each on its own, so
  that a bridge that shows edits its own way, such as IRC's line of the
  new text, is not handed deletions it would drop. The server sends the
  link nothing else: `Link.Outbound(e)` is the remote rooms an event goes
  out to, or none for one of a
  room it does not send out, of a kind its network does not show, or that
  its own act wrote for the remote room it would go out to, which came
  from there, or that is from the link's own remote server, or came
  through it, whose `ext.remote` has the link's address as `server` or
  `via`: a message, or the users of a reactions record, that a link's act
  wrote, such as a remote Apron server's link that relays the network's
  users, so that two servers that bridge one network, and share a room,
  do not loop; and the users of a membership record, whoever wrote it.
  A message keeps its `ext.remote` through the edits and moves of anyone
  here, so the rule is for what links write alone: a person's own edit
  of what the link's Actor posted as them, or their move of it, goes
  out, as their reactions do. The server records, with each record of a link's act, the
  remote room the act was for (`Event.LinkRoom`, the `Remote` of the
  link's room it is in, as the link's rooms were when it was written),
  so that what came from one remote room is not sent back there, but
  would go to another: once a room here goes out to another remote room,
  say, what came from the first goes out to it. A bridge follows the log
  with `r.FollowBy(link.Outbound, send)`, whose `send(ctx, remoteRoom,
  e)` is handed the remote room, so each remote room is sent its events
  in order, and holds up no other. A message moved goes out to the
  remote room of the room it moved to, where it is new, and, when it left
  another of the link's rooms, with `CapDeletes`, to that room's remote
  room too, as a move away (`Link.Moved(e, remoteRoom)`), so that the
  bridge deletes its copies there, as it does a deletion's: a move
  between two of the link's rooms goes out to both. `Link.OnTyping` gets the typing of its rooms that it
  sends out, but its own, with `CapTyping`; typing that falls behind is
  dropped.

**Scope.** A link acts only in its rooms. Every request of its Actors is
checked before it is served, by the room it names and the room of the
message it names: a write needs `LinkIn`, reading history `LinkOut`, and a
request of no room, such as `room_list` or an extension's method, is
refused, but `me` and `status`, which the delegation decides. A request
in a room that the user it acts as sees, outside the link's rooms, a
private thread of one of them too, is `denied`, with the error data of
`ext:remote`, `{"ext": {"remote": "not_joined"}}`, which tells a mirror to
stop mirroring the room; one in a room it does not see, or that does not
exist, is `invalid_params` without data, as an unknown room is, so that a
hidden room's ID tells nothing (§1.1). In a room of the link's, the wrong
direction, or a room the person did not grant, is `denied` without data:
the link is in the room. A person's grant covers the link's rooms of
the time they granted it, which its consent names, and no room the link
gets later, which it asks for again. A link opens no connection as a
person (`Actor.Connect` is refused), as one would be sent what they see
in every room.

**Ownership.** A user a principal made, an extension's bot or a link's
remote user, is owned by it: the user names the principal's ID as its
owner (`User.Owner`, such as `~ext:irc-bridge`, whose forms may grow,
such as a principal of a link's own, so an extension reads nothing more
from it than this), `Bot` tells a bot, and `Remote` (a `remote.Ext`) a
remote user. People and guests have no owner. An owned user is an account, never retired; a server whose sign-in
an extension restricts admits it, as the operator let the extension in;
and no other principal acts as it.

A **remote user** stands for a user of the link's remote network, such as
an IRC account: `Link.User(ctx, RemoteUserKey{ID: id},
RemoteUserOptions{Name, Avatar, Bot})` makes it the first time, and
returns the same user, and the same Actor, at every later call with the
same key, across restarts too, ignoring the options. The key is who the
user is: `ID`, the user's exact ID on the network, and `Server`, the
network it is from, which is the link's own when it is `""` (see
**ext:remote** below for users of other servers). `id` is opaque to the
server: at most 256 bytes of UTF-8 without control characters, compared
exactly, case and all, such as an IRC account, Slack's `T0123:U0456` (a
user ID is unique only in its workspace), or a webhook network's user;
`ext.remote.user_id` holds it. A bridge names a user by an ID the network authenticates, such
as an IRC account rather than a nick, which anyone can take once its
holder leaves, so that no one becomes another here by taking their name
there, and folds an ID the network compares ignoring case itself, as the
IRC bridge folds accounts by IRC's casemapping. The server derives the
user's `user_id` from `id`, the same each time it makes the user, as
apron-server-cloudflare does: when `id` is a valid local part as it is
(letters, digits, `_`, `.`, `+`, `:`, and `-`, starting with a letter, a
digit, or `_`), `id`, `@`, and the host of the link's address with its
port, if any, such as `alice@libera.chat` (`apron/ext/remote`'s `UserID`);
otherwise `id` with each other character as `_`, truncated so that the
part before the `@` fits 256 bytes, `-`, and the first 6 characters of
the lowercase base32 (RFC 4648, without padding) of the SHA-256 of
`id`'s UTF-8 bytes, such as `foo_bar-aahtrx@libera.chat` for IRC's
`foo[bar`, which is not `foo_bar@libera.chat`, `foo_bar`'s. That is the
recipe's form, which no one else here has: this server honors no
requested `user_id` with `@`, and no two links share a host and port.
`user_id`s are told apart ignoring case, so no one passes for another: of
two valid IDs that are the same ignoring case, such as `Alice` and
`alice`, which only a bridge's network has (an Apron server's user_ids
are unique ignoring case), the one made second takes the form with the
hash, `alice-fpmans@libera.chat`: the one case in which the order users
come in counts. The same key keeps its `user_id` as long as the link has
the user, as the user keeps it, and gets it again once the link forgot
it, or a server that keeps remote users in memory alone lost it; a
remote user's `user_id` is not kept among the `user_id`s used. So what
`ext:remote` asks, that a remote user's `user_id` be no one else's,
holds as: it is no one's here but a user of its host's server, one at a
time, ignoring case; the same exact ID gets it back; and only once its
link forgot a user can another user of that server get a `user_id` the
same as its ignoring case, which only exact IDs that are the same
ignoring case, or one made up to match a hashed form, lead to. Users a
server made before this scheme keep the `user_id`s they have, such as
`foo_bar-2@libera.chat`. `Link.UserID(key)` returns the `user_id` of a remote
user the link has.
A remote user belongs to the link that made it, which alone writes as
it: another link's `User` for it is refused (`ErrRemoteUserTaken`, which
is `ErrMayNotAct`), such as an extension that binds the address after
another one made its users. Two exceptions make the direct path win, as
`ext:remote` says: no link relays a user of a server that this server
links to itself (`User` of a key with that `Server` is
`ErrRemoteUserTaken`, so a federation peer cannot take the users of a
network bridged here), and the link to a server takes over a user of it
that another link relayed before it was bound: the user keeps its
`user_id`, is the direct link's from then on, without `via` (those who
see it are told), and leaves the rooms that are not the direct link's;
the relaying link's `User` and `Actor` of it are refused after that.

A remote user is an ordinary member: it joins rooms, posts, reacts, and
is limited as anyone is. Its first write in a room of its link's, a post
or a reaction, joins it to the room, also after it left, and to the
private rooms above a thread, as `ext:remote` says, so a bridge need not
track who joined; one that another user removed from the room is not
joined again until someone adds it, and its writes there are `denied`,
with `{"ext": {"remote": "removed"}}`. A person's account is never joined
on their behalf: a post as them in a room they have not joined is posted
as theirs would be. It is not the extension's bot: it holds the roles
that `--role` grants its `user_id`, and the role `bot` only when its
network marks it as a bot (`RemoteUserOptions.Bot`, such as Slack's
`is_bot`), as the recipe lets a server give one; and it is
not a guest: it is kept until its link forgets it. No credential proves it: no scheme,
session token, device token, or service token signs in as it, and its
link may not manage it (`account.*`, `/invite-device`, `/delegate`, and
`push_register` are `denied`). It shows offline, as its link acts as it
and is not it. `Link.Forget(ctx, userID)`, with the `user_id` that
`UserID` or its Actor gives, forgets one, such as one gone from the
network: it leaves its rooms, logging each leave, its sessions close,
and the server keeps nothing more of it, its profile, its entry in the
store, its Actor, which is refused, its limits, and its requests kept
for deduplication; `Stats.RemoteUsers` stops counting it. What it wrote
stays, as every record carries a copy of its author. The remote network
is where the user is known, so the server keeps no copy of it past its
link's need: `Link.User` makes it again, with the same `user_id`, when
the link writes as it again. `Link.ForgetUsers(ctx)` forgets every
remote user of the link's at once, such as when the remote server's link
ends for good (trusted federation does at `/remote revoke`); a link that
is only disconnected keeps its users.

A link bounds the remote users it makes: `LinkOptions.MaxRemoteUsers`
is how many it has at once, 10,000 by default
(`DefaultMaxRemoteUsers`), negative for no bound, counted apart from the
accounts here; `Link.User` refuses a new user at the cap with
`ErrRemoteUserLimit` (`ErrMayNotAct`). `LinkOptions.RemoteUsersPerMinute`,
if set, is how many new ones the link's account may name a minute, from
the network, a burst of it refilled over the minute: a request of its
past that is `retry_after`, and one past the cap `denied`. The users the
extension makes itself are bound by the cap alone. Either way the
link's users that exist go on; a link's account's new message that the
link's limits on messages refuse makes no user, and a remote user's post
refused for its limits joins it to no room.

**ext:remote.** Every user object of a remote user, current and recorded
(a message's `from`, a membership's `user`, a `user` notification's
`new`, also when only its name changed, a member list's), and each of its
messages, carries `ext.remote`, `{"server": <the link's address>,
"user_id": <id>}`. `server` is where the user is from: a link may relay
users of another server than its own, which its remote server relays
from there (`RemoteUserKey.Server`), such as a remote Apron server's
users that it bridges from an IRC network, whose `user_id` ends with the
host of the server they are from, not the link's, and whose `ext.remote`
has that server, with `via`, the link's address (`{"server":
"ircs://irc.libera.chat", "via": "wss://a.example/ws", "user_id":
"alice"}`). A user is its server and its exact ID together, and belongs
to the link that made it: another link's `User` for it, such as a second
path to the same network, is refused (`ErrRemoteUserTaken`), but for the
link to its own server, which takes over a user relayed before it, and
no link relays a user of a server this server links to. What a link
writes as a person who granted it is a
copy of what they wrote on the remote network, and carries the copy's
form, `{"server", "room_id", "message_id"}`, without `user_id`: its author
is in `from`. The extension names the remote room and message with
`WithRemote(remote.Ext{RoomID, MessageID, At})`, which a remote user's
message carries beside its `user_id` too: the room and the message where
it was copied from, on `via` when it is set, else on `server`, which the
index keys by the link, the remote room, and the remote message; the
server sets `server`, `via`, and `user_id` itself, so that no extension
claims another server's messages.
`message_id` is opaque, a network's ID, such as Slack's `ts` or an IRCv3
`msgid`, never read as a time: `at` is the time the network says its
original was posted, in log_id form (§2.1, Unix milliseconds as a
decimal string, `apron.LogID`), which a client shows for a copy written
late; a link's `at` that is no log_id is left out, and the rest kept. An edit keeps the message's `remote`, the IDs it names
replacing the stored ones, and never gives one to a message that has
none: a link's edit of what a person wrote here leaves it theirs, not a
copy. A tombstone has no `ext`, `remote` neither (§4.13), as the recipe
says: where a deleted message came from is the server's to keep, in the
message index, so `Link.Find` and `Link.Remotes` still find it, and a
resend of it answers the message. The live text of a link's Actor is
marked the same way.

A room that links share, of any direction (`LinkIn`, `LinkOut`, or
`LinkBoth`), carries `ext.remote.links`, the address of each, sorted, on
every room record the server sends: `room_list`'s, `room_update`'s,
`history`'s, and a webhook's full call's, which a client shows as
"Shared with" their hosts, as the draft has it, rather than reading it
from the room's members, as a bridge's link is none. A room a link only
brings in is shared too, such as a channel a bridge copies in alone; but
not by a link that hosts it (`LinkRoom.Hosted`): a mirror room carries
its owner's `server` and `room_id`, and the links of others that share
it on. A thread carries its room's links, but a private one, which no
link acts in. The server computes it from its links as it
sends the record (Go clients read it with `remote.Of`, which reports a
room's `remote` with links alone too, as `remote.Ext.Links`), so a
room record of the log, in `history` or a webhook's call, carries the
links of now, not of when it was logged; it drops `remote` from a
client's `room_set` as ever, and announces the room again, and its
threads (`room_update` `updated`), to those who see them when a binding
changes which links share it.

A link's message pings only the members of its room (or of a room it is
a thread of): mentions of others are dropped from `body.mentions`, as a
mention reaches anyone who sees the room, and a network's user, or a
bridge's mistake, would otherwise ping anyone here. Another Apron
server's mentions stand as they are, as a user's own do: those of a link
with an account, and those of a link's acts in a room it mirrors
(`Hosted`), whose owner wrote them; a mentioned ID that is no user here
pings no one. Text is never parsed
for mentions (§3.5.5), so a network's `@everyone` is text.

**The message index.** Each link keeps which message here each message of
its network is, by the remote room and the remote message together, never
by the remote message alone, as a network's IDs may be unique only in
their channel. A link's Actor posting or saving with `WithRemote` that
names a message ID adds an entry, and so does `Link.Record(ctx, id,
aprond.RemoteMessage{Room, Message, Part, Kind})`, for a message of the
link's rooms, of either direction: one the bridge sent to the network,
or one it posted here from several of the network's. A message may have
several entries, each saying what of the message its ID is of: `Part`,
the place from 0 of a part of a message sent in parts (a bridge tells one
by a `Part` above 0), and `Kind`, `""` for the message itself,
`RemoteEdit` for the ID a network gave an edit (a save with `WithRemote`
naming a remote message that is not the message's indexes one so), or
`RemoteFile` for an attachment's. `Link.Find(room, message)` returns the
message here (`Linked{MessageID, RoomID, Author, Deleted, Part, Kind}`),
and `Link.Remotes(id)` its entries, `[]RemoteMessage`;
`Link.Message(id)` returns the current snapshot of a message in a room the
link sends out, such as the one a reply replies to, which a bridge quotes
when its network has no copy of it, or mirrors, such as a copy, with the
`embed_id`s this server gave it. The
entries are kept with their message, in its store entry, so they survive
restarts and deletions, and history retention lets go of them with it. A
post whose remote message the index has posts nothing, and answers the
message posted before (another user's is `denied`), so a network's
resend, or a bridge's after a crash, is the same message, also once the
message moved out of the link's rooms; posted in another room here while
the message is in another of the link's rooms than the one of its remote
room, such as once the link bridges that remote room to another room
here, it is a copy there, which the index maps the remote message to from
then on. A bridge edits
(`Actor.Edit`), deletes (`Actor.Delete`), and reacts (`Actor.React`) by
the message `Find` finds, as the author's rules allow, and drops one it
does not find, never posting it as new. `remote` is a key
only the server writes: it drops `remote` from what every request writes,
a network client's message, edit, `me`, and `room_set`, and an Actor's that
is no link's, and it shows no `remote` a client wrote on its profile
before this. Messages a client saved with a `remote` before this keep it,
as history. Bridges and clients read where a user or a message is from in
`ext.remote`, never in the form of a `user_id`.

The server frame lists capability `ext:remote` once the server has a
link, one bound at run time too, as the capability covers the shapes
clients see, remote users and copies, which a server that only bridges
has: a client with it shows where a user or a message is from, and one
without shows them as ordinary users and messages, as the draft says.
The recipe's link protocol, a link's account that a remote Apron server
signs in as (acting with `ext.remote.user_id`), its webhook, and the
rooms a mirror's link hosts, is under
[Link accounts and hosted rooms](#link-accounts-and-hosted-rooms), and
its invites and both roles under [Trusted federation](#trusted-federation).

**Delegation and consent.** A principal may act as the users it owns: an
extension as its bots, and a link as its remote users. A link may act as
a person's account only by a grant of theirs. One function on the server
decides, for every request an Actor sends and every session it opens, so
that a grant revoked, or an account a restricted sign-in no longer
admits, is refused from then on. A grant takes two consents:

- the operator's: `--delegation <extension>` (TOML `delegation =
  ["irc-bridge"]`, `Config.Delegation`) lists the extensions whose links
  may act as people, none by default; one that names no extension of the
  server's stops it from starting;
- the person's: a grant to the link, stored with their account, which only
  the person makes, in a request of their own that the server handles:
  `/delegate <address>`, or `account.delegate` (`{"link": <address>}`),
  one of capability `ext:account`'s methods, which the `server` frame
  lists whenever `--delegation` is set.
  It is refused to a guest, a bot, a remote user, a restricted service
  token, an account whose tier hides rooms from it (one that waits in lobby
  mode's Lobby), and any link's act as the person, and when the operator does not
  list the link's extension. The reply waits until the grant is stored,
  and `/delegate` says what it lets the link do, in the server's words:

  > Only in these rooms, and their threads: General (`general`); Ops
  > (`ops`), where it only reads. There, it can read what you read, post,
  > edit, and delete your messages, react, type, join, leave, and make
  > threads, and run commands, all as you. It cannot manage your account,
  > change your profile, avatar, or status, or register for push.

The extension can only ask: `Link.RequestDelegation(ctx, userID, roomID,
reason)` sends the person's open connections a `~private` notice in the
room, which the server words: it names the extension and the address,
quotes the reason, gives the command to run, and says what it allows, and
where. With no connection open, the ask is stored with the account, and
sent at their next sign-in, once the link is bound, and then forgotten;
one ask waits for each link and person, the latest. An ask to a person
who granted the link in all of its rooms does nothing. It is refused when
the operator does not list the extension, and for a user who is no
person's account, or who does not see the room. `Link.Delegated(userID)` reports whether the link may
act as the person now; `Link.Actor(ctx, userID)` returns the Actor of a
person who granted it, or of one of its remote users, the same one at
each call, and refuses anyone else (`ErrDelegationDisabled`,
`ErrNotDelegated`, or else `ErrMayNotAct`, which each of them is).
Outside a command and an ask, `Host.Notice(userID, roomID, text)` sends
the person's open connections a `~private` notice of the extension's own,
such as a bridge's that the network refused their token; it is neither
logged nor stored, and reports whether any connection got it, so that
the extension can keep it for later.

What an act may do follows from how it is delegated, never from what
kind of user it acts as. Acting as anyone but itself (its bot is itself),
a principal may not manage the account (`account.*`, `/invite-device`,
`/delegate`, `/undelegate`, `push_register`), keeps a deduplication scope
of its own (§1.2), so that no request of the user's own is a duplicate of
its, and does not count toward the user's presence (§4.5). By a person's
grant, it may not change their profile, avatar, or status (`me`,
`/avatar`, `status`) either: they are the person's. An owner may: a
bridge keeps a remote user's name and avatar in step with the network's
with `SetProfile`.

The person lists their grants with `/delegate` alone, or
`account.delegations` (`{"delegations": [{"link", "extension",
"allowed"}]}`, `allowed` in Unix milliseconds, `extension` absent when no
extension holds the link now), and revokes one with `/undelegate
<address>` or `account.delegation_revoke` (`{"link": <address>}`,
`invalid_params` for one they did not grant), which need no
reauthentication, as they only take access away; the extension drops one
it no longer needs with `Link.Revoke`. A revocation is stored before its
answer: the link's Actor of the account is no longer kept, and its
requests fail with `ErrNotDelegated`. `Link.OnRevoke(fn)` hears of each
grant to the link that ends, by the person or by the extension, so that a
bridge lets go of what it holds for the person, such as their token on
its network, which it revokes there too; revocations are not stored, so
one that ends as the server stops is not heard of, and a bridge that keeps
something for each person also checks `Delegated` for each at its start.
A grant names the principal that
held the link, so it lapses if another extension holds the address later.
Signing the account out everywhere (`Server.SignOut`, `account.sign_out`
with `others`, or an allowlist taking it off) leaves the grant, as
Slack's sign-out leaves the apps a person allowed: the Actor goes on,
unless the account may no longer sign in.

**The acting path.** Each principal, an extension and each of its links,
holds a pool of connections in the server's process, and every request of
its Actors (`Post`, `Edit`, `Delete`, `React`, `Typing`, `Join`,
`History`, `Call`, `SetProfile`, and the streams) takes one of them while
it runs, naming the user it acts as. The
server serves each as a request of that user's, with the checks, limits,
scope, authorship, and push of that user, once the delegation allows it.
Only a caller in the server's process names the user so (package
`apron/server`'s `Local.CallAs`, and `Local.NotifyAs` for typing, a
notification): no request from the network acts as another user. The connections are signed in as the extension's system
identity, `~ext:<name>`, under the prefix the protocol reserves for
system identities (Appendix A.3), which is no user: it has no records,
presence, or user object, is the author of nothing, and a request that
names no user is refused. They join no room and are sent none of the
frames of the users they act as, so a bridge with hundreds of remote
users in a busy room holds a few connections, which are delivered nothing,
where a connection for each would be delivered every message. A request
finds an idle connection, or opens one, up to 16 for a principal, and
gives it back once answered, idle for the next, so the pool holds as many
as its requests at once have needed. So the Actors' requests run in
parallel: one held up, such as by a slow filter, holds up no other, and
one an extension sends while another of its own is handled, such as from
its filter of its remote user's post, takes another connection. At 16 at
once, a request waits for one with its context, as does one nested more
than 16 deep. A request's deduplication (§1.2) is the acting user's in the
extension's scope, whichever connection carries it. An Actor that is to
see what its user sees opens a session of its own (`Actor.Connect`,
`Actor.Conn`), which `Stats` counts among `sessions`, and which the server
checks as it checks the Actor's requests; a bot holds one from
`Registrar.Bot` on, which shows it present. A link's Actor of a person
opens none.

What an Actor posts can carry more than text: `WithUpload(title,
contentType, r)` attaches a file, which the server writes in its process
as it writes a client's `PUT` to the upload's write URL (§4.8.4), with
the same checks and limits (`--max-upload-bytes` and the others), and
`Edit` keeps a message's embeds and may add uploads. `WithoutPush()`
posts without push notifications, such as what a bridge backfills after
an outage, which still counts as unread. `React(ctx, id, emoji, on)`
adds or takes one emoji from the user's set, which the server keeps
whole: it applies the change to the set it stores, under its lock, so
that no reaction the user makes meanwhile, on a connection of the
person's own or through another link, is lost, and `Typing(ctx, roomID, d)` shows the user typing. This is the one acting seam:
a link's account that signs in from the network, acting as its remote
users with `ext.remote.user_id`, is resolved where these requests are
([Link accounts and hosted rooms](#link-accounts-and-hosted-rooms)).

### Link accounts and hosted rooms

What a link needs for [trusted federation](#trusted-federation), on
either side, beyond a bridge's.

**Link accounts.** `Link.Account(ctx, LinkAccountOptions{UserID, Name})`
makes the link's account, once, and returns its `*Bot` (an extension's
bot, the role `bot` and all, with its service tokens), which the
server keeps by the link's address (the user's `link` in the store) for
when the extension binds the link again. Its user objects, current and
recorded, the `new` of a `user` notification too, carry `ext.remote`
with the link's `server` alone, as the draft has a link's. It joins no
room until it is added to one, public or private, by `Link.Share(ctx,
roomID)` or a member's `room_join` with its `user_id`; the rooms it has
joined are the link's rooms, both ways, besides those its options list,
each its own remote room, and nothing else: a thread it left, or never
joined, is not the link's, whatever its room. It joins each thread of a
room it joins that every member sees, at any depth, those there then and
each new one before the creator's result, and leaves a room's threads
with the room. Removing it from a room, or `Link.Unshare`, takes the
link's remote users out of the room and its threads, not as removals,
and announces the room again without the link in `ext.remote.links`.
`Link.Shared` lists the rooms it has joined.

A request of the account's connection with `ext.remote.user_id`, a
`message`, `reactions`, `me`, `room_join`, `room_leave`, or `room_set`,
acts as that remote user of the link (made if new), or, with
`ext.remote.server` too, as that user of that server,
which the link relays: served through the acting path, on the account's
own connection, so that the request's records reach it before its
result, and deduplicated as the account's requests, by their `id`s,
also after a restart here: the results of the account's latest 1024
writes as its remote users (all but `me`), each of up to 16 KiB, are kept
in the store with the changes they made, so that a resend of one, with
its `id` and params, after either end restarted, is answered with the
same result and records nothing, and the same `id` with other params is
`invalid_params` (§1.2). Its other requests act as the account. The [scope](#links-remote-users-and-delegation)
holds as for any link's act: a room the link has not joined is `denied`
with `not_joined` if the remote user sees it, else `invalid_params`; a
remote user another removed is refused with `removed`, its `room_join`
too; and a remote user's `room_join` joins a private room of the link's,
as its first write does. A link's act, any link's, makes or saves
threads alone with `room_set`: one without a `parent_room_id` or of a
top-level `room_id` is `denied`, and a new thread is one every member of
its room sees, whatever `private` says; the account's own `room_set` is
`denied`. `me`'s result carries the remote user as `you`. The account's
webhook is described under [Webhooks](#webhooks).

`ext.remote.name` in such a request is the user's display name on the
link's server now: a new user takes it, and one whose name differs is
renamed with it before the request, as `me` with `name` renames, which
everyone who shares a room with the user is sent. A name never fails the
request: one longer than a name may be is cut as `me` cuts it, one that
is no name once cleaned, or past the user's limit on changes, is passed
over, and `""`, like none, leaves the name as it is. A `me` request's
own `name` wins over it. No user object or record carries it: a user's
`ext.remote` stays `server`, `user_id`, and `via`.

**Hosted rooms.** A `LinkRoom` with `Hosted` mirrors its remote room,
which the link's server hosts and is the authority for, as a mirror room
or thread is: its records carry `ext.remote` with the link's `server`
and the remote room as `room_id` (and `links`, when links share it on),
and in it alone the link applies, as someone here, a person, a guest, or
a bot, what they sent through it, without their grant or `--delegation`
(`Link.ApplyAs`), so that the extension writes their copies, and applies
the owner's changes of them, such as a moderator's delete. Each `message`
and each `reactions` of theirs in the room that the extension takes over
(below), but a deletion, grants the link one write of the kind, there (a
message in the room, a save of the message, a set on the message), which
the server keeps in its store for seven days, at most 64 per user,
oldest first, so that a restart loses none; a request sent again with
the same `id` grants nothing new, and one the extension refuses, or
leaves to the server, grants none. An `ApplyAs` Actor posts a message,
or sets reactions, only on such a grant, which it uses up; it saves only
a message of the user's that is a copy the link's index keeps
(`ext.remote` with the link's `server`): a delete without a grant, and
any other save, an edit, a restore, a move, or a change of only `format`
or `mentions`, only on a grant of the user's save, which it uses up; and
anything else, another room, `room_leave`, a `Session`, is `denied`. `Link.Actor`, for
a user here, needs the user's grant, as for any extension. What it
writes as them is a copy: `ext.remote` with the link's `server`, and the
`room_id`, `message_id`, and `at` that `WithRemote` names. `Link.CreateRoom(ctx,
LinkRoomOptions{Parent, Title, Description, Private, Members})` makes a
room or a thread, whose record names the link (`Event.Link`), joining its
members as themselves, the first its creator; a thread every member of
its room sees is announced to them, and joins the links' accounts there.
`Link.UpdateRoom(ctx, roomID, title, description)` sets the title and
the description of one of the link's rooms that it brings in.

**Taking over writes.** `Registrar.TakeOver(fn)` has `fn` answer each
`message`, `reactions`, and `room_set` request of a person, a guest, or a
bot about rooms they see, before the server saves it: `fn` gets a
`*Write` (its method, the writer, the request's `id`, the rooms it is in,
a move's both, the author of the message it saves or reacts to, and its
params), and returns the result (`WriteResult`'s `MessageID` or
`RoomID`) with `taken` true, for a write the server then saves nothing
of; or an error, an `*Error` passed to the client as it is, such as
another server's with its `data`; or neither, which leaves the write to
the server. A link's acts are never taken over. The writer
waits for `fn`, as for any request. `Registrar.OnProfile(fn)` calls `fn`
with the `user_id` of each user whose profile may have changed, on a
goroutine of its own.

### Trusted federation

`aprond` shares rooms with other Apron servers that its admins trust, as
the protocol's trusted federation recipe has it
(`recipes/trusted_federation.md` as of apron commit 37d4040, protocol
v11, with the changes of
[shazow/apron#149](https://github.com/shazow/apron/pull/149) and the
draft extension `ext:remote`), in both of its roles: an
**owner** hosts a room, and a **mirror** shows it to its own users and
passes their writes to the owner. It is the extension `remote`, package
[`aprond/federation`](aprond/federation), which `aprond` runs, and which is
off until `--remote.self` names the server's address:

- `--remote.self <address>`, such as `wss://chat.example/ws`: this
  server's address, as other servers dial it and its invites carry it.
  A mirror checks that the link an invite signs in as is bound to it, and
  serves its webhooks on its host and port.
- `--remote.linger <duration>` (default 30s): how long a mirror's
  connection to an owner stays open with nothing to do before it closes,
  when the owner offers a webhook to wake it; 0 stays connected.
- `--remote.dial <address>=<url>` (repeat for more): where to dial a
  server whose address is not where it listens, such as behind a proxy.
- `--remote.mirror-messages <n>` (default 600): how many new messages
  each mirror of this server's rooms may post here a minute, as all its
  users together, beyond each user's own limit (a post past it is
  `retry_after`), so that a mirror that makes a new remote user for each
  message is held to it; 0 for no bound. A mirror's request as a user of
  this server's own (`ext.remote.server` this server's address) is
  `denied`.
- `--remote.remote-users <n>` (default 600): how many new remote users
  each mirror of this server's rooms may bring in here a minute, as its
  requests name them (one past it is `retry_after`); 0 for no bound. The
  users of an owner this server mirrors, which it chose to trust, are not
  held to it. Each server has at most 10,000 remote users here at once
  (`LinkOptions.MaxRemoteUsers`'s default), either way: a mirror's
  request as a new one past that is `denied`, and an owner's record of a
  new one past that is left out, and logged.

[`examples/federation`](examples/federation) runs two servers that share
a room, in one process, and says how to run two `aprond`s that do.

The server advertises `ext:remote` once it has a link. Admins share
rooms with `/remote`, which only they may run:

- `/remote invite <address>` in a room of this server's shares it with
  the server at `address`: it binds the link to that address, makes its
  account, `link-<host>` (such as `link-b.example`), if it has none,
  joins the account to the room and its threads that every member sees,
  and replies with an invite, in a `~private` notice, inside a code span:
  `https://link.apron.chat/#server=<this server>&room=<room_id>&token=<token>`,
  with a new token of the account's (a service token that lasts ten
  years; the account keeps its four newest). It is refused in a mirror
  room, and for this server's own address.
- `/remote connect <invite>`, in any room, mirrors the invite's room:
  see below.
- `/remote unshare` in a mirror room makes the link leave the owner's
  room, which stops the mirror room; in a room this server shares, every
  mirror's account leaves it. The owner's admin also stops sharing a room
  by removing the link's account from it, or from one of its threads.
- `/remote list` lists the rooms shared with each server, and whether its
  mirror is connected, asleep, with a webhook that wakes it, or not
  connected (`Link.AccountConnected`); and the rooms mirrored of each,
  with whether they still mirror, and whether this server is connected
  to the owner, connecting, asleep until the owner wakes it, stopped as
  the owner refused its token, or revoked, its token forgotten here by
  `/remote revoke`; either connects no more until a new `/remote connect`
  (`Federation.Mirroring`).
- `/remote revoke <address>` revokes the tokens of the link's account for
  that server, which then connects no more until a new invite; and, for an
  owner this server mirrors, forgets its token, until a new `/remote
  connect`, and, if the mirror is connected, has the link leave the
  owner's rooms and threads it mirrors first, as best it can, so that
  the owner, which cannot know of the revoke otherwise, ends the link's
  part in them; the mirror rooms stay, for that `/remote connect`. The server keeps no copy of the other server's users past
  their link's need: once neither role goes on, as every token of the
  link's account is revoked (or it has none) and this server mirrors
  nothing of the other's, as it has no token, the owner refuses it, or
  every mirror room stopped, it forgets the link's remote users
  (`Link.ForgetUsers`): they leave their rooms, and what they wrote stays.
  A connection that only closes forgets nothing. A new invite, or `/remote
  connect`, makes them again as they write, and a mirror room that did
  not stop takes the owner's members from its list again. The owner gets
  the mirror's members back the same way: as each connection begins, a
  mirror whose rooms have members of its own asks the owner's list with
  members, and joins each of its users that the owner's complete list
  of a room lacks, as it joins one that joins here (waiting out
  `retry_after`), those who never wrote too; so an owner that forgot
  them, once it revoked the link, or as it restarted keeping remote users
  in memory alone, has them again, while a connection that only closed
  finds every one there and sends nothing. A room the owner lists only
  some members of, past its limit, is left as it is. Each request a
  mirror sends as one of its users carries the user's name here in
  `ext.remote.name`, so that it keeps no record of the names it sent, and
  an owner that forgot the users, or made them again, has their names
  with their next request; a user who renames while a member of a mirror
  room sends a `me` with it alone, so that the rename shows before their
  next request. Once the other server's users here go, so does what the
  mirror noted of which user there is which here.

**The owner's side** is the server's own
([Link accounts and hosted rooms](#link-accounts-and-hosted-rooms)): the
mirror signs in as the link's account, reads the shared rooms with
`room_list` and `history` (without `room_id` too), and live, and writes
as its users with `ext.remote.user_id`. A remote user's `user_id` is its
exact ID, sanitized, `@`, and the mirror's host and port, such as
`bob@b.example`; one the link relays from a third server ends with that
server's host, with `via` the link's address. The owner's admins and
moderators delete any message they see, the only delete that reaches
every mirror.

**The mirror's side.** `/remote connect <invite>` signs in with the
invite's token, checks that `you.ext.remote.server` is this server's
address, reads the owner's room with its members, and makes a mirror
room with the owner room's title and description, private exactly when
the owner's room is, with the admin who ran it as its first member, and
`ext.remote` naming the owner's server and room. It joins the owner's
members to it as remote users, but links and this server's own users,
and makes a mirror thread for each thread the link has joined, with its
members; the admin then adds this server's users as to any room. The
mirror room starts at the owner room's `latest_log_id`: nothing older is
copied. The latest token is kept for the owner, and one connection to
the owner carries every room the two servers share.

A goroutine for each owner keeps the connection, signed in as the link:
on each connection it stops the mirror rooms whose rooms the link is no
longer in (`room_list`), and the mirror threads whose threads it left;
registers its webhook (below); sends what waits; and reads the owner's
log from its place, `history` without `room_id` from one past it, every
shared room as one, applying each page's records in `log_id` order
across its arrays (room records whatever their `log_id`), from the
owner's lower bound when that is past its place, which it logs as a gap;
then the records of rooms connected meanwhile, with `history` of each
from its start; then what arrives live, numbered, in order. Its place is
kept in its store, so that a restart reads on from it.

Each record is written into its mirror room through the mirror's link to
the owner, whose mirror rooms and threads are its hosted rooms:

- Messages: the owner's users' as their remote users (`carol@a.example`,
  `ext.remote.server` the owner's address, `user_id` their exact ID),
  users the owner relays from a third server as relayed users of the link
  (`via` the owner), and this server's own users', which the owner wrote
  as their remote users, as the users themselves, only what they sent
  through the link, and changes of a copy only by its author, a delete
  always, as the owner's moderation, and any other change only when the
  mirror sent it: any other record of this server's users, which a
  mistaken or compromised owner could send, is left out and logged
  (`Link.ApplyAs`). Each copy carries
  `ext.remote` with the owner's `room_id` and `message_id`, and `at`, the
  original's `message_id`; the link's index keeps the mapping (a
  tombstone has no `ext`), so a record read again posts nothing new. A
  later snapshot is an edit of the copy, a move between shared rooms a
  move, a move out of them a delete, a delete a delete, and a non-deleted
  snapshot of a deleted message a restore; one older than the latest
  applied is skipped. `mentions` and `reply_to` map through the users'
  and the copies' IDs (an unseen owner ID by its form: ending with `@`
  and this server's host is this server's user, another `@` stays as it
  is, and any other gets `@` and the owner's host). `body.text` is never
  rewritten: clients read its `@id`s, `#room`s, and links of Appendix
  A.4 relative to its author's server, the `ext.remote.server` of the
  author's user object. Each embed is carried as an embed of the copy,
  never as text, as the owner sent it: its `kind`, `title`, `url`, `og`
  with its media, and its kind's own fields, so that an upload is the
  owner's file, the one `url` of an upload here that this server does not
  host, and its `og.image` the owner's preview, which a client loads or
  not by its own media origins (§4.8.1). The server keeps such embeds of a
  link's write in a room it mirrors as given, with `embed_id`s of its
  own and no write URL (`aprond.WithEmbed`); the mirror keeps the copy's
  `embed_id` of each of the owner's, so that the owner's save keeps,
  adds, and removes the same embeds on the copy. Live text, an `append`
  or a terminal without `output`, and an upload not yet written wait for
  the snapshot that completes them: an ended append's text is in
  `body.text`, and a terminal's in `output`; a new message with nothing
  else is copied once it has.
  A copy read with `history` after an outage pushes nothing.
- Reactions: the set of each user the record carries replaces that
  user's set on the copy, leaving out only the keys this server refuses,
  such as custom emoji it does not have, and the sets of this server's
  users that they did not send.
- Memberships: copied, but those of links and of this server's own
  users, so that the owner's removal of one of them is not copied: the
  user stays, and its next write gets `removed`. The link's own leave
  stops the mirror room.
- Rooms: each record of an owner's thread sets its mirror thread's title
  and description; the mirror room keeps its own. A new thread the link
  joins gets a mirror thread, with the members its `room_update` `joined`
  lists, also after an earlier `updated` record made it. A public mirror
  room stops when the owner's room becomes private.
- `user` notifications: remote users take their new names.
- System notices are never copied.

A user's `message`, `reactions`, or `room_set` in a mirror room is
taken over (`Registrar.TakeOver`), nothing committed here first: it goes
to the owner on the link's connection with `ext.remote.user_id`, with
the request `id` `<user_id>:<id>` (a hash past 128 bytes, which a resend
repeats), and its rooms', messages', and users' IDs, in `mentions` too,
mapped to the owner's (a user the owner has not seen yet is
`<user_id>@<this server's host>`), its text as the user wrote it. Once
the owner answers, the mirror waits for the records the owner sent
before the result (`apron/client`'s `CallOrdered`), and answers its user with the
copy, or the new mirror thread, which the owner's record became, reading
on for up to ten seconds, past which it answers `retry_after`, which is
safe, as a resend is a duplicate there, also after the owner restarts;
or with the owner's error, its
`code`, `message`, and `data` (`removed`, `not_joined`, which also stops
the mirror room, or thread); the owner's `retry_after` is the user's, with
its message and delay. When the owner cannot be reached within a
few seconds, the user gets `retry_after`. A mirror room's own title and
description are saved here, and so is a delete of another's copy by an
admin or a moderator here: a hide, which is not sent, which the mirror
keeps apart from the owner's deletes, so that the owner's later
snapshots leave the copy hidden. A stopped mirror room, or thread, takes
no more writes, and keeps its copies. When the owner refuses the
mirror's token, the mirror forgets it and dials the owner no more: its
mirror rooms stop, each told so in a `~room` notice, and refuse writes,
until a `/remote connect` with a new invite, from which they go on from
where they stopped; after `/remote revoke` here they refuse writes too.
Uploads and live text are not
sent to the owner: a message with them is refused, so that its user
posts a link instead.

Joins and leaves of this server's users in a mirror room go to the owner
in the background as `room_join` and `room_leave` with
`ext.remote.user_id`, kept in the store until it answers, and sent again
on the next connection. A user's name goes as a `me` request before its
first request to the owner, and again after each change
(`Registrar.OnProfile`), on the next connection when there is none; the
result's `you` is the user's ID there. Avatars are not sent.

The mirror sends at most 10 frames a second, and 4 requests at once, on
a link's connection. With a linger, on each connection it registers a
webhook on the owner, of kind `webhook`, trigger `records`, and mode
`thin`, at `<https or http>://<its host>/remote/wake/<key>`, where it
answers the owner's verification with the owner's `signature_keys` and
the registration's `endpoint_id`, checks each call's signature, answers
204, and connects again; a URL it no longer serves answers 410, as does
the URL of an owner whose token `/remote revoke` forgot, which removes
the registration there. It registers whatever triggers the owner's
`server.push.webhook` lists, as an owner that lets only links use
`records` need not list it. It closes its connection once it has had
nothing to do for the linger, and connects again for a call, for its
users' writes, and every ten minutes, in case a call was lost. A rename
is no record, so no call wakes it for one: the owner's list with members,
which it reads as it connects, gives each remote user here whose name
differs the owner's. Without a webhook from the owner, or when the owner
refuses it, it stays connected, and reconnects after an end, waiting
from a second up to 30.
Without a linger, it removes the webhooks it registered before
(`push_unregister` by `kind`), such as at a start with one.

The mirror keeps a few store keys for each copy (the room it was copied
in, its latest snapshot and reactions record applied, a hide, and
the copy's `embed_id` of each of the owner's embeds, and none for a
message it never copied; once this server's history
retention lets go of a copy, which the link's index then forgets, its
keys go too (`Registrar.OnHistory`), and a later snapshot of the
owner's message, such as an edit, is copied anew.

What it does not do, yet: a copy's uploads, and `og` media, are the
owner's, not re-hosted or proxied here; and this server's users' uploads
and live text are not sent to the owner.

### Bridging a network

A recipe for a bridge between a room and a network that does not speak
Apron, which [`examples/irc-bridge`](examples/irc-bridge),
[`examples/webhook-bridge`](examples/webhook-bridge), and
[`examples/slack-bridge`](examples/slack-bridge) follow; the Slack bridge
is the worked case here. The server enforces what must hold whatever a
bridge does (who a link acts as, the person's consent, and `ext.remote`);
the rest is the bridge's, and package [`aprond/bridge`](aprond/bridge)
has the parts the examples share.

1. **Link to the network.** In `Init`, `Host.Remote` the network's
   address, its stable identity, without a port by convention, with the
   rooms it bridges and what the network shows: `irc://<network>` for
   IRC, such as `irc://libera.chat`, whatever server the bridge dials
   (configured apart), the network's own URL for webhooks, and
   `https://slack.com` for a Slack app, one link for the app whatever its
   workspaces, with `CapEdits | CapDeletes | CapReactions`. The address
   is what `ext.remote.server` holds on everything the bridge posts, and
   its host ends the `user_id`s of the network's users here, for good
   (`Host.MoveLink` moves them, should it change). A bridge that links
   rooms at run time binds them again at each start, from its store.
2. **Post the network's users as remote users.** For each message from
   the network, `Link.User` the sender's exact ID
   (`RemoteUserKey{ID: <id>}`, of the link's own network), one the network
   authenticates, and post as it, with `WithRemote(remote.Ext{RoomID:
   <channel>, MessageID: <the network's id, if any>, At: <its time>})`:
   its first post joins it to the room, and a message the network sends
   again is posted once. A Slack user's ID is their workspace's and
   theirs, `T0123:U0456`, as a user ID is unique only in its workspace,
   whose `user_id` here the server derives, `T0123:U0456@slack.com`. An
   IRC user is the account they are signed in to, which IRCv3's
   `account-tag` gives with each line, folded by the casemapping the
   server names in `RPL_ISUPPORT` (`rfc1459` until it does), and
   their nick is their name; one signed in to no account is a user of
   its nick, `!bob`, which no account's ID is, and which no one claims.
   Keep the remote user's name and avatar in step
   (`SetProfile`, from Slack's `users.info`), and `Link.Forget` users gone
   for good. Post what the bridge backfills `WithoutPush`. Take what the
   network pushes quickly: the Slack bridge checks each Events API
   request's signature, keeps the event in its store, and answers at
   once, then posts it in order, so that Slack, which waits three seconds,
   does not send it again; what it sends again all the same
   (`X-Slack-Retry-Num`) is the same message, by the index.
   Write the text in the IDs of its author's origin, as clients read
   text (the recipe's "Reading text"): a remote user's from the network,
   `@x` for a user of the network and `@y@h` for anyone else, this
   server's own users with this server's host; and a claimed person's
   (step 4) from here, `@ada`, and a remote user's `user_id`. Set
   `mentions` to whom it mentions, where the bridge knows. The Slack
   bridge writes Slack's `<@U0456>` as `@T0123:U0456`, or, for a Slack
   user that ada claimed, `@ada@<this server's host>`, the host of its
   redirect URL, each in `mentions`. The IRC and webhook bridges post
   the network's text as it came, and mention only whom they know: the
   nick a line addresses (`bob: ...`), of those that spoke lately and
   those the bridge relayed people here as, and the webhook network's
   users that have remote users here.
3. **Let people claim their IDs, with proof.** A person here proves that
   an ID on the network is theirs before the bridge acts as them: a code
   the bridge gives them to say there as the ID (`bridge.Claims.Start`
   and `Prove`); a sign-in to the network, whose end names the ID
   (`Claims.Begin`, whose state the sign-in carries, and `Complete`, as
   the Slack bridge does with Sign in with Slack); or the network's own
   account of the ID (NickServ's, from WHOIS 330, or IRCv3's
   `account-tag`), which the bridge confirms itself (`Confirm`). Claims
   under way are kept in the store, and expire after ten minutes. Only
   after the proof does the bridge ask (`Link.RequestDelegation`, which
   `Claims` calls), so that no grant waits on a proof that never comes.
   Claim only IDs the network authenticates: a claim posts what the ID
   says as the person from then on, so an ID anyone can take, such as an
   IRC nick of no account, is never claimed (the IRC bridge claims
   accounts, and proves one by its code said while signed in to it).
4. **Post as the person, once they grant it.** The person runs
   `/delegate <address>`, which the server's notice gives them. While
   `Link.Delegated` holds, the bridge posts what their ID says as them
   (`Link.Actor`), a copy whose `ext.remote` has the channel and the
   network's id and no `user_id`; otherwise as the ID's remote user
   (`bridge.Claims.Actor` chooses). A person who releases their last ID
   no longer needs the grant: `Link.Revoke` drops it (`Claims.Release`).
   A grant that ends, by the person too, is heard of in `Link.OnRevoke`,
   where the bridge lets go of what it holds for them: the Slack bridge
   ends the claim, so that a new grant takes a new sign-in, and revokes
   the Slack token the person connected under it (`auth.revoke`).
   Revocations are not stored: at its start, a bridge that keeps tokens
   checks `Link.Delegated` of each person it saw grant the link.
5. **Edit, delete, and react by the index.** For an edit, a deletion, or
   a reaction on the network, `Link.Find` its message, and `Edit`,
   `Delete`, or `React` it as the network's user; drop one `Find` does
   not know, rather than post it as new, and an "edit" that changes no
   text (`bridge.Unchanged`), such as Slack's `message_changed` for a
   link's preview. For a message the bridge sends to the network,
   `Link.Record` each ID the network answers with, before handling
   anything the network sends about it, so `Link.Remotes` finds them for
   its edits and deletion.
6. **Send the room's records to the network, but its own.** Follow the
   log with `r.FollowBy(link.Outbound, send)`, which hands `send` each
   event with the remote room it goes to, each remote room's in order,
   holding up no other, and skips what the link's own acts wrote for that
   remote room (`Event.Link`, `Event.LinkRoom`): those came from the
   network, whatever they carry, such as a link's edit of a person's
   message, which has no `ext.remote`. It skips too a message's record
   that a later deletion redacted (`Event.Redacted`), which `FollowBy`
   hands again after a restart, as a tombstone, before the deletion's
   own event: the deletion's event deletes the copies. Only the server sets `Event.Link` and writes
   `ext.remote`, so no one here can make the bridge take their message
   for the network's and drop it, nor make it send the network's back.
   Do not test the bridge's own key in `ext`, or the sender's `user_id`:
   anyone can write the one, and the person's copies have the other.
   Delete the copies of a message deleted, or moved out of the room,
   in the remote room the event is handed with (`Link.Moved(e,
   remoteRoom)`). Send through a `bridge.Outbox`, with
   `r.FollowBy(link.Outbound, outbox.Handle(send))`:
   - it keeps each remote room's limit (`Limit{Every, Burst}`, such as
     Slack's message a second, or an IRC server's flood limit), and sends
     again as late as a refusal's `Retry-After` says
     (`bridge.RetryAfter`), holding up the room's later sends: under
     `Handle`, the event is handed back to `FollowBy` for then
     (`aprond.RetryEventAfter`), so that a room that waits holds no
     goroutine, and its events stay in the log, not in memory; nothing
     is dropped, as a send that fails fails its event, which `FollowBy`
     hands again;
   - it sends a new message once (`Outbox.Post`): `FollowBy` hands an
     event at least once, so `Post` records each part as it is sent, and
     keeps an intent in the store before each send, which tells a
     restart that a part may have been sent before the bridge stopped,
     and is not sent again: a message lost in a crash, rather than one
     sent twice. Edits, deletions, and reactions are the same sent twice,
     and go through `Outbox.Send`;
   - `bridge.Reconnect` keeps a connection, such as IRC's, waiting longer
     after each end, and stops on a refusal of the bridge's credentials
     (`bridge.Unauthorized`), such as a revoked token.

   Show each message as its author, where the network lets the bridge
   name the sender: `bridge.Identities` names them with where they are
   from, `Ada (apron)`, or a remote user of another network's
   `alice (irc.libera.chat)`, without invisible characters (`SafeName`),
   and their avatar only by an `https:` URL (or one `Rehost` makes), read
   from `Host.User`, as a message's `from` carries none. Fit the network:
   `bridge.Split` cuts text to its length, each part recorded; a reply to
   a message the network has no copy of quotes it (`bridge.Quote`); and
   on a network without edits, an edit is sent as a new message ending
   with `bridge.EditSuffix`. Read a message's text as clients do,
   relative to its author's origin, which matters for a remote author,
   such as a federated mirror's user in a shared room:
   `apron/ext/remote`'s `Mentioned` is whom an `@id` mentions, by `mentions`,
   and `bridge.MapMentions` writes each in the network's form, such as
   `<@U0456>` on Slack, a nick on IRC, or the network's ID on the webhook
   network, and leaves the others as text.
7. **Run it.** The operator lets the bridge act as people with
   `--delegation <extension>`; without it, the network's users still post
   as remote users, and `/delegate` is not offered. A bridge that keeps
   people's tokens on its network needs `--secret-key` for
   `Host.Secrets`, and says so when someone asks to connect without it
   (`ErrNoSecretKey`).

Notes on networks:

- **Slack.** A message's `ts` is unique only in its channel, which the
  index's key holds with it. The Events API sends an event again, up to
  three times, when it is not answered within three seconds
  (`X-Slack-Retry-Num`), and signs each request with the app's signing
  secret (`v0=` HMAC-SHA256 of `v0:<timestamp>:<body>`, which a bridge
  checks, and refuses five minutes on). What the app posts comes back as
  events with its `app_id` and `bot_id`, which the bridge drops. A post
  shows another name and avatar than the app's (`username`, `icon_url`)
  only with the scope `chat:write.customize`. A thread is one level deep,
  so a reply goes in the thread of its thread's first message
  (`thread_ts`), or to the channel too with `reply_broadcast`.
  `chat.postMessage` takes about one message a second for each channel,
  and a 429 says how long to wait (`Retry-After`). A reaction is the
  app's own on Slack, one of each emoji, so the bridge shows each emoji
  that someone here has, and takes it away once no one has. Sign in with
  Slack gives a token of the scopes `openid`, `profile`, and `email`
  alone, which proves who the person is. Posting as them on Slack takes
  a user token, from OAuth v2 with `user_scope=chat:write,reactions:write`
  (`/slack connect`), whose `authed_user` names the Slack user, which the
  bridge records as the person's, as a claim; it keeps the token in
  `Host.Secrets`, posts, edits, deletes, and reacts with it, with no
  `username` or `icon_url` (not the legacy `as_user`), and revokes it
  (`auth.revoke`) on `/slack disconnect`, `/slack unclaim`, and in
  `OnRevoke`. Only the token's user may change what it posted, and only
  the app what the app did: a message posted before the person connected
  is the app's to edit. A token Slack refuses (`invalid_auth`,
  `token_revoked`, `account_inactive`) is dropped, the message sent as
  the app's, and the person told (`Host.Notice`); with token rotation
  on, `authed_user` carries a refresh token, sealed too, with which the
  bridge gets a new token before it expires or on `token_expired`. What
  the bridge posts with a person's token comes back from the Events API
  as theirs, without the app's `bot_id`, possibly before
  `chat.postMessage` answers with its `ts`: each post carries message
  `metadata` (`event_type` `apron_bridge`, with the bridge's instance and
  the message's `message_id`), which the events of the message carry,
  and the bridge drops; without it, the index (`Link.Find`) drops it,
  once the bridge recorded it, which it waits for while it posts as that
  user. Reaction events carry no metadata, so the bridge drops those it
  just sent as the person.
- **Discord** (no example). A webhook posts as any name and avatar, which
  suits the messages of people here, but cannot reply to a message, nor
  read: a bridge reads with a bot, whose message text needs the
  privileged `MESSAGE_CONTENT` intent. Names are at most 32 characters
  (`Identities.MaxName`), messages 2,000 (`Split`, each part recorded),
  and `allowed_mentions` keeps a message from pinging `@everyone`.
- **IRC.** Lines have no IDs, but IRCv3's `msgid` tag, no edits
  (`EditSuffix`), nor deletions, and a server disconnects a client that
  sends past its flood limit (`Outbox`). A line that starts with a name
  highlights everyone of that nick (`Identities.Unhighlight`), and a
  server with `draft/relaymsg` relays a line as another nick, `ada/apron`.

`ext:remote` is a draft for links between Apron servers, and a bridge
stretches it: `server` is the address of a network that does not speak
Apron (`ircs://`, `https://`), not an Apron server's `wss://`, and a
remote user's message is also a copy, with `room_id` and `message_id`
beside its `user_id`; `at` is not in the draft yet. A change to the
recipe proposes each of these, as it proposes that a bridge-only server
advertises the capability, and that a remote user its network marks as
a bot may hold the role `bot`.

### Room scopes

An account may be limited to some rooms: `Host.SetScope(ctx, userID,
RoomScope{Rooms: [...], Threads: bool})`, or `BotOptions.Scope` for a bot
from its start, and `Host.ClearScope` lifts the limit. It then sees only the rooms its scope lists, and, with
`Threads`, their threads at any depth. Seeing is the one check the server
makes of who may read or write a room, so the scope holds for every way in:
the account's connections, its bot's in-process ones, and those its
[service tokens](#service-accounts) sign in. A scoped account:

- reads no `history`, `room_list` entry, or thread card of a room outside
  it, and receives no `room_update` for one, a new thread's included;
- cannot join one, nor be added to one (`denied`), and is taken out of
  those it was in when its scope changes, which ends its writes into them;
- is sent, when its scope widens or is lifted, `room_update` `updated`
  with the threads of its rooms that it sees now, as for a new thread; a
  top-level room it sees now is not announced, as a new one is not, and
  `room_list` lists it, in full for a `latest_log_id` from before;
- cannot post, edit, react, start live text, or upload into one, and is
  never woken or counted unread by a mention there;
- makes no top-level room, and a thread only when its scope takes threads
  in.

The scope is stored with the account, and lifted with a nil scope. It
limits what the account sees, not who sees the account: its profile still
reaches the members of the rooms it is in. A tier limits its users the
same way (`OnlyRooms`, [Access policy](#access-policy)), met with any
scope of their own: in lobby mode guests and waiting accounts to the
Lobby with its threads, where they start no thread either
([Access modes](#access-modes)).

### Access policy

Who sees which rooms and may do what is data the server holds. Each user
has a **tier**, a class of users that is never sent, stored by name with
the account (`tier`, absent for the server's own `GuestTier` and
`MemberTier` when they are the default) and with a guest for as long as it
lasts. `NewTier(name, view, options)` makes one, a value that does
not change and is compared with `==`; it says which rooms its users see
and where they start, what they may do, and which roles they are shown
with:

- Its view (`View`), one of three, which a tier cannot leave out:
  - `EveryRoom(defaultRoom)`: every room.
  - `OnlyRooms(defaultRoom, others...)`: the rooms listed, the default room
    first, with their threads, as a [scope](#room-scopes) limits an
    account. `Open` fails unless, once the extensions have started, the
    default room is a room that is neither private nor a thread.
  - `JoinedRooms()`: the rooms its users are members of. They start in
    none and join none themselves (`room_join` of another room is
    `invalid_params`, as for an unknown room); the server (`Host.Join`) or
    another user adds them, and a room they leave is gone from what they
    see.

  A tier's view is met with the user's own scope, and sits on the server's
  own rules: private rooms, the allowlist, and `--disable-guests`. The
  default room, `""` for `general`, is the room its users start in, and
  that a request without `room_id` addresses (§3.5.1), and its
  description is the one the `server` frame carries for them when it
  differs from `general`'s. A user that a change of tier gives another
  default room joins it, and so, for a default room other than `general`,
  does an account not in it as the server starts. The default room of an
  `EveryRoom` view that does not exist, or that is private, is `general`:
  a tier's default room adds nobody to a private room.
- `Capabilities`: what its users may do (`Capability`: `write`,
  `create_room`, `create_thread`, `edit_room`, `add_members`, `avatar`,
  `push`, `emoji`), with what their roles add: `admin` and `moderator`
  remove others from rooms (`remove_members`), delete any message they see
  (`delete_messages`), and edit the record of a room an `OnlyRooms` view
  lists, and of its threads (`manage_rooms`, which such a room takes in
  place of `edit_room`, as lobby mode's Lobby does), `admin` sets the
  server's profile, manages custom emoji and others' webhooks, and `bot`
  has webhooks.
- `Roles`: roles its users are shown with beside those they hold
  (§3.3.4). Unlike `--role`, they are only shown and grant
  nothing, and no `--role`, invitation, or identity grants them. When a
  user that shows some joins a room, the room's other members get its
  current object with them, after the membership.
  Whatever the tiers say, the server keeps `guest` reserved, and shows it
  on no account: a guest tier that shows it marks guests, as lobby mode's
  does, and without a policy no guest shows it.
- `Refusal`: the text of the `denied` error its users get for what they
  may not do, in place of the server's own.
- `Confined`: what the `denied` error that refuses to add one of its users
  to a room its view leaves out (`room_join` with `user_id`) says after
  the user's `user_id`, in place of "is limited to other rooms".

The Go interface to all this (`Access` and what it takes and gives) is
experimental, and may change in ways that break a policy. The access modes
do not depend on that.

Without a policy there are two tiers, `GuestTier()` and `MemberTier()`:
each may do what everyone may above, and sees every room. A policy
(`Config.Access`, an `Access`) declares its own when `Open` starts it, and
they stay as they are while the server runs. The server derives each
user's view and capabilities from its tier, its scope, and its roles once,
when one of them changes, and every check reads what it keeps: with the
default tiers it keeps no view, and costs what it did without tiers. A
reply or a move across rooms, which must not show a room to who cannot see
it, asks the tiers' views while some tier limits what its users see, not
who has the tier now, so that a user who takes it later reads nothing it
may not see; the users of a `JoinedRooms` tier see the rooms they are in,
so for it the server asks about the room's members of that tier, as it
does of a private room's. A message moves neither into nor out of such
rooms.

`Bind(*AccessCore)` hands the policy its handle, as `Open` starts the
server, before it restores its state, and returns the policy's `Tiers`:
`Guest`, the tier of every guest, and of someone not signed in where the
policy lists guests (another tier from `SignUp` for a guest refuses it); `Member`, that of an account with none stored, and of every bot and
remote user; and `Others`. So a server that drops a tier keeps its users'
tiers for when it declares it again. Until then, or until the policy
places them, its accounts have no tier (`User.Tier` is the zero `Tier`),
and may neither sign in nor do anything: `SignIn` is asked of each as the
server starts, and a tier it declares places the account, while the zero
`Tier` leaves it out, as does `AccessCore.SetTier` from the zero `Tier`;
the server logs at each start how many accounts are left out. Lobby and
private mode take such accounts as waiting accounts. Without a policy,
a stored tier is a member's (lobby to public, under
[Switching modes](#switching-modes)). `Open` fails on a tier
missing its name or view, two of one name, a `Capability` the server does
not check, or no `Guest` or `Member`.

Three methods decide who comes in. `SignUp` and `SignIn` answer with a
tier the policy declared, or an error, whose text is the `denied`
refusal's unless it is an `*aprond.Error`:

- `SignUpSchemes()` lists the schemes anyone may sign up with, by their
  names in the protocol (`aprond.SchemeGuest`, `SchemeWebAuthn`,
  `SchemeEmail`, `SchemeExternal`). The `server` frame's `signup` lists
  those the server offers, and `token`, which only an invitation signs up
  with, so never anyone and not a name the list may hold, and `auth` lists
  `guest` only if it is listed.
  The server reads the list as it starts and after each
  `SignUpSchemesChanged`, not for each connection, and fails to start on
  a name of no scheme. A newcomer comes in only by a scheme listed, as
  `signup` offers it, whatever `SignUp` answers: a guest, a passkey of
  someone's own, an email address, or an external identity, a guest's
  sign-up's included (`denied`, "This server takes no sign-ups this way;
  ask an admin for an invite link", where `SignUp` does not refuse in
  words of its own; email sign-in mails no code). Only an invitation's
  account, and an address or identity an allowlist or `--role` names,
  come in by a scheme not listed, as `SignUp` decides. An empty list
  offers no sign-up, and still lets in the invited, and those an
  allowlist or `--role` names: with an allowlist, `signup` lists email
  and external sign-in for them anyway.
- `SignUp(Newcomer)` is asked of a new guest, and of a new account, with
  the scheme it came by (`guest` for a guest, `token` for an invitation's
  token alone, `SchemeToken`) and its identity, if any, whether an
  invitation made it, whether the operator let it in ahead (`Preapproved`:
  by `--role` or an allowlist), and the guest whose sign-up makes it an
  account in place (`From`), which takes the tier given. Someone who
  comes in as a guest, or with a passkey of their own, a guest's
  included, by a scheme the list leaves out is refused, in the words of
  `SignUp`'s refusal if it refuses them, as a closed Lobby says why.
- `SignIn(User)` is asked of an account that exists, by any scheme, a
  session, device, or service token's resume, a webhook's call token, and
  whether email sign-in mails it a code, and wherever else the server
  checks that it may still sign in. A new account signs in right after
  `SignUp` made it, so what `SignUp` lets in, `SignIn` must too. It is asked
  of every account at start, signing out the ones it refuses but for
  their session and device tokens, which it answers in its refusal's
  words, and which sign them in again once it lets them; and of an
  account whose roles changed, where a refusal waits for the next sign-in.
  It returns the user's own `Tier` to let it in as it is; another is
  stored. An account of a tier the policy does not declare comes with the
  zero `Tier`, which, returned, keeps it out without an error logged.

Any error refuses, whatever tier is beside it, and so do no tier and a
tier the policy did not declare, which the server logs as errors. All
three run holding the server's lock, and are the only policy code that
does: they are quick, and call nothing that takes the lock.

Through its `AccessCore` a policy changes its mind:

- `SetTier(ctx, user_id, from, to)` gives a user another declared tier, if
  its tier is still `from` (`User.Tier`), and applies it as a scope change
  is applied: a user taken out of rooms it no longer sees gets
  `room_update` `left`, then `room_list` lists in full for a
  `latest_log_id` from before, and the threads of its rooms that it sees
  now come in `room_update` `updated`. If the user's tier is another, it
  changes nothing and returns `ErrTierChanged`, so that a policy that
  decided on an old copy of the user tries again on a new one, and
  `ErrNoSuchUser` for a user that is gone. A user whose default room
  changed joins its new one.
- `SignUpSchemesChanged()` has the server read `SignUpSchemes` again, and
  sends every connection a new `server` frame if that changed what it
  offers, as `/lobby` does.

A policy that is a `Greeter` gives the `server` frame's `welcome` where
`--welcome` gives none and the newcomer's default room's description is not
the frame's (`Greeting`, asked with `SignUpSchemes`, given the schemes the
frames list in `signup`), as lobby and private mode do. A policy that is
an `Arriver` hears of each newcomer it admitted once it
is stored (`Arrived`), outside the lock, so it may make a room for it with
a bot and `Host.Join` it there; a guest's sign-up is no newcomer. Users a
principal owns, extensions' bots and links' remote users (ext:remote
federation's included), are never asked about: they are members, in
every mode, and the link's rooms bound where a remote user acts. A link's
users, its account and remote users, never see a room an `OnlyRooms` view
lists, nor its threads, and no link shares one, so that what
newcomers read leaves for no other server. An account's tier is asked of
the policy again whenever its roles change, as when it adds an identity
`--role` names. A policy that is an `Extension` starts
first of the extensions, without being listed, so it may register
commands and keep state in its store; `Host.SeedRoom` creates or adopts a
room at start, `Host.Disconnect` closes a user's connections with an
error without `id`, then WebSocket status 1008, and `Host.Schemes` lists
the sign-in schemes. `User.Tier` is the user's tier. Package
`aprond/lobby` is such a policy ([Access modes](#access-modes)): tiers for
guests, welcomed guests, and waiting accounts, limited to the Lobby, and
`SignUpSchemes`, `SignUp`, and `SignIn`.

### Service accounts

A bot's client outside the server's process, such as an agent in another
language, signs in as the bot with a service token: `Bot.IssueToken`
returns one, `apron_service_<random>`, once it is stored, and the server
keeps only its hash. A client presents it with the token scheme, from any
origin: `{"method": "auth", "params": {"scheme": "token", "token": "…"}}`.

- Its expiry is fixed when it is issued (`Lifetime`, 30 days by default),
  and use never extends it, unlike a session token's; unlike a device
  token, it expires. The connections it signed in close when it expires,
  so it bounds how long a connection lasts as well as when it may sign in.
- `Bot.RotateToken` issues a replacement, and keeps the old token signing
  in for an overlap, or ends it at once with none. `Bot.RevokeToken` ends
  one, closing its connections, before it returns. `Bot.ServiceTokens`
  lists them, without tokens. A bot holds at most ten.
- Its connections may not manage the account: `account.*`, `/invite-device`,
  and another `auth` on the same connection are `denied`, unless it was
  issued with `ManageAccount`. They register no `webpush`, which would
  outlive the token, but a `webhook`, which goes with the token and moves
  to its replacement ([Webhooks](#webhooks)).
- The bot's [scope](#room-scopes), if any, limits its connections as it
  does the bot's in-process ones, and signing the bot out, or its
  `account.sign_out` with `others`, revokes its service tokens.

### Authorization

These are the server's checks of who may read and write, and where an
embedding program's or extension's own policy must fit in:

| Path | Who may | Checked |
| --- | --- | --- |
| Sign-in, every scheme, token resume, device and service tokens | the allowlist, if any, or an invitation's admission; the access policy's `SignUp` and `SignIn`: in private mode not a waiting account, and a new account only with an invitation, or for an identity the allowlist names or a role is granted; in lobby mode no new account while the Lobby is closed | at each sign-in and resume; removal from the list signs the account out |
| `history`, `room_list`, thread cards, `room_update` | who can see the room: private membership, then scope, met with the user's tier's view (in lobby mode the Lobby, for guests and waiting accounts) | per request and per delivery |
| `message`, `reactions`, `room_join`, `room_set`, commands | who can see the room; a scope makes no rooms; the capabilities of the user's tier and roles (in lobby mode guests and waiting accounts make none) | per request |
| Upload and live text writes (HTTP `PUT`, `LiveWriter`) | the write's author, while they may sign in, see the room, and hold the capability the write needs (`write`, or `avatar`, `emoji`, `server_profile` for those uploads) | when the write starts, when an upload finishes, and at once when the author is signed out, leaves a private room, is scoped out, or changes tier |
| A live text's end by its duration limit | the server | whatever the author's access, the text written so far is kept |
| File, live text, and emoji URLs (`GET`) | whoever holds the URL | never: they are bearer capabilities (see [Embeds](#embeds-uploads-and-live-text)) |
| `account.*`, `/invite-device`, `/delegate`, `/undelegate` | the account itself, not a restricted service token, nor a link acting as it by delegation, as a remote user or a person who granted it; removal and signing out others after a reauthentication | per request |
| Extension commands, methods, filters | signed-in users; what else is the extension's (`Command.Available`, its own checks) | per request |
| Acting as a remote user | its link alone, which owns it; no sign-in, scheme, or token | per request, and at each session |
| Acting as a person's account | a link of an extension `--delegation` lists, which the person granted with `/delegate` or `account.delegate`, never the extension; not `account.*`, `/invite-device`, `/delegate`, `push_register`, `me`, `/avatar`, or `status` | per request, and at each session; a revocation closes its sessions at once |
| `ext.remote` on users and messages | the server alone: dropped from every request's write, set on remote users' objects and messages and on what a link writes | per write, and per user object |
| `Host`, `Actor`, `Bot`, and `Server` methods | the extension or program, which decides; an `Actor` gets a client's checks | — |

An extension that shows messages anywhere checks `Host.Visible`, which
applies a scope too. An extension's own policy belongs in a message filter
(`FilterMessage`) for what is posted, `Command.Available` and its methods'
own checks for what it adds, and `SetScope`, `Allowlist`, `SignOut`, and
`RemoveCredential` for access the server enforces everywhere.

