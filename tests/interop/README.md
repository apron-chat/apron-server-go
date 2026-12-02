# Browser interoperability tests

These tests exercise the SvelteKit client against the Go server through real
Chromium browser contexts. They cover cross-session broadcasts and history
recovery, edit/delete snapshot replay including a deleted-message tombstone,
thread creation and moves, safe rendering of untrusted markup, and phone viewport layout.
The desktop suite also reloads a browser while offline, restores connectivity,
verifies history replay without duplicates, and sends another message.
`reference.spec.ts` covers what the Go reference server adds: uploads hosted
with `og` previews, live text written over HTTP (a `terminal` drawn with xterm.js,
and `append` text growing the message's body while it says Writing…), `iframe`/`html`/unknown
embeds, avatar uploads through the `/avatar` command and renames shown on
earlier messages, commands run from the composer with their `~private` replies
and errors shown only to you, leaving and rejoining rooms and threads through
`room_list`, the New divider from read cursors, `@user_id` and room
mentions, the server's title, avatar, and host in the sidebar head and its
description on the connect screen, and ❤ and ❤️ from two users counted as
one reaction. It creates live text, raw embeds, and the bare ❤ with a small protocol client
connected through the Vite proxy, so the URLs the server mints load
same-origin. Rooms follow protocol v11: a new guest has joined only `general`,
and a thread's members are those who joined it, so a second browser opens
another's thread from its card, which reads it without joining it
(`openThread` in `test-helpers.ts`); only joining, or replying, makes it live.
The WebAuthn suite uses Chromium's virtual authenticator against the real Go
verifier. It covers passkey registration, login, sign-out, session resumption,
message ownership, and recovery from an invalid signature. These tests use
`localhost` to match the default RP ID; other browser tests use `127.0.0.1`.
`passkey-page.spec.ts` drives the server's passkey page alone, with the same
virtual authenticator: an app on another domain, a protocol client with no
`Origin`, adds a passkey to its guest on the page and then signs in with it
there, finishing each with the page's code. Another checks the page asks
for its WebAuthn options before the tap, again each minute, and again on a
tap once they are held too long, and that a tap calls `navigator.credentials`
before any request, as Safari's user activation needs. Another burns a passkey's
code, then signs in with it on the page, which signals it unknown
(`signalUnknownCredential`, on with `--webauthn.signal-unknown`) and stays open. Its last test drives the web client itself
from `127.0.0.1`, which cannot use the `localhost` RP ID, against the server at
`localhost:8080`: the guest creates an account on the page in a popup, and another browser
whose popups are blocked signs in on the page in its own tab and finishes on the way back to
`/signed-in/`. It skips itself with a web client that predates the passkey page (no
`/signed-in/`); run it with `APRON_WEB_DIR` pointing at one that has it.

Install and run from the repository root:

```sh
cd tests/interop
npm ci
npx playwright install chromium
npm test
```

`npm run test:fast` (`make test-interop-fast`) runs what CI runs on every
merge: the desktop project, less the tests tagged `@slow`, which check what
the web client does on its own. Every test runs nightly, on demand, and on a
pull request that changes the web client or these tests (CI (slow),
`.github/workflows/ci-slow.yml`). Tag a test `@slow` (`{ tag: '@slow' }`)
when it covers nothing of the server's that another test does not.

The config starts both services itself with `reuseExistingServer: false`:

* Go server: `127.0.0.1:8080`, started from the repository root with
  `--store memory --addr 127.0.0.1:8080 --push.allow-insecure
  --push.vapid-private-key <test key> --push.vapid-subject
  mailto:interop@example.com --title <title> --description <text> --avatar
  <data:image URL>`. The title, description, and avatar are in
  `server-look.ts`, for `reference.spec.ts`. The push flags are for `push.spec.ts` and
  change nothing for the other tests, which register no push endpoint. The
  key is the public test fixture in `push-test-vapid.ts`, never one for a real
  server; `--push.allow-insecure` lets the test's capture endpoint on
  `http://127.0.0.1` receive pushes, and aprond refuses it with `--public-url`
  or `--tls.domain`.
* Vite dev server: `127.0.0.1:5173`, started from `.apron-web`, a submodule of
  [apron-chat/apron-web](https://github.com/apron-chat/apron-web) pinned to the
  version under test, or from `APRON_WEB_DIR` when it is set. With
  `APRON_WEB_BUILD=1`, `vite preview` serves the web client's production
  build there instead, on the same port and with the same proxy of `/ws`,
  `/write/`, `/files/`, and `/live/` to the Go server (the web client's
  `vite.config.ts`). Build it first, and again after changing the web client:
  `make build-web` from the repository root, or `VITE_DEFAULT_SERVER_URL= npm
  run build` in `APRON_WEB_DIR`.

CI's per-merge jobs run `make test-interop-fast` with `APRON_WEB_BUILD=1`,
restoring the build from a cache kept for each commit of `.apron-web`: the
tests take about half as long as on the dev server, which compiles each
module the first time a page asks for it and serves it unbundled. CI (slow)
keeps the dev server, as `npm test` does.

Set `PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH` when the browser is supplied by the
environment (for example, the NixOS VM). If it is unset, Playwright uses its
normal Chromium resolution.

## Web push and status

The `push` project runs `push.spec.ts` and `seen.spec.ts`. In `push.spec.ts`,
a passkey user turns on push in Preferences, registering the wake scopes the
web client notifies about by default that the server advertises (mentions,
replies, and private rooms), goes idle, and is mentioned, replied to, and
written to in a private room by a second client;
the test receives the pushes on a local capture endpoint, checks the VAPID
token against the test key and decrypts the `aes128gcm` payload with its own
subscription keys, and checks the service worker's notification. A second test
checks `status` as other clients see it: the derived online, idle, and
offline, and dnd and invisible set through the web client with `me`; and that
mutes stay private, come back to the user's connections as `status`
notifications, also after a reload, and are applied by the web client. The web
client sends `status` as a request, each answered `{}`; the test's own room
mutes are requests on the page's connection too, whose replies the page never
sees. The web client goes idle after five minutes without input, so both
tests in `push.spec.ts` move the page's clock (Playwright's `page.clock`) past
it, in steps shorter than the 30-second ping interval so the connection stays
up; the project allows three minutes a test. Run it alone with:

```sh
npx playwright test --project=push
```

Notifications need full Chromium in its new headless mode (`channel:
'chromium'`): the headless shell reports `Notification.permission` as denied
whatever is granted. `npx playwright install chromium` installs both builds;
with `PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH`, point it at full Chromium.

The status test sets a status through a control named for do not disturb in
Preferences' Profile, shown directly or behind one named Status.

Your profile is the first section of Preferences, which the profile bar's one
button (named `Open preferences. Your profile on …`) opens: the handle, avatar,
`user_id`, Sign in for a guest (which opens the connect screen) and Sign out.
Notifications, with its switch and Pause, is a press away in its navigation.
The open section is in the page's address, so the helpers in `test-helpers.ts`
close Preferences with its close button and wait for the address to drop it.
The connect screen for another server is the server pane's Connect to another
server…, which the rooms list's head opens. It opens at choosing the server,
the Server field alone; Continue reads that server's greeting, then shows the
server as it shows itself (`connect-server`) and the ways in it offers, such as
Guest, whose button is Join (`openConnectScreen` in `test-helpers.ts`).

One window of a browser connects to a server at a time: a newer one takes it,
and the older says "Apron is open in another window" and offers Use here. A
test that needs another reader live beside a page gives it a browser context of
its own.

`seen.spec.ts` checks `seen` (§4.5.2), when a user was last shown offline, as
the web client shows it in another browser: an offline member's row in the
member list (`room-member-list`, `li[data-user]` with `data-status`) and the
profile card it opens, which says "Last seen recently" within ten minutes
(`profile-seen`, a `<time>` whose tooltip then says "Last seen within the last
10 minutes" and whose `datetime` is checked against when it happened). A
browser that watched the change happen shows the later of the server's `seen`
and when it received the change (the web client's local floor), so the
server's own is read from a browser that opens afterwards, whose `room_list`
carries it, and the watcher's must be no earlier than that. The subject is
an account, made with a passkey on Chromium's virtual authenticator, since a
guest is retired when its connection ends and so is never shown offline after
it leaves; the watchers are guests. When the account's last tab closes it shows
offline with Last seen; back in a new tab, resuming its session, it shows
online without it; choosing Invisible in its Preferences shows it offline with
a new Last seen, which stays, with the row offline, while its tab closes and
another opens; and a browser that opens after the account left learns `seen`
from its `room_list`. Run it alone with `npx playwright test --project=push seen`.

The UI contract used by the tests is an accessible textbox named `Message`, a
`Send message` button, and message containers rendered as
`article[data-message-id]`. Mutation controls are named `Edit message`,
`Save changes`, and `Delete message`; the editor textbox is named `Edit
message`. A deleted container remains visible with the exact text `Message
deleted`.

## Shared session fixtures

`npm run test:wire` runs `../../testdata/apron/tests/fixtures/wire/session` against the actual
TypeScript `ChatClient` using Node.js WebSockets. It requires Node.js 24 and
Go; no browser, Vite process, or example backend is started. The runner builds
`wire-peer.go` using the existing Go module dependencies and starts it on a
random loopback port. HTTP control endpoints deliver fixture frames and capture
client requests; protocol traffic uses a real WebSocket.

The peer is a transport utility, not a protocol implementation or test oracle.
Expected state resides exclusively in JSON fixtures. The runner normalizes
client state and asserts it without querying UI elements or private fields.
Both envelope forms run for every scenario variant. See
[`tests/fixtures/wire/README.md`](https://github.com/shazow/apron/blob/main/tests/fixtures/wire/README.md) in shazow/apron (checked out at `testdata/apron`) for the portable format.

## Rendering benchmarks

`perf.spec.ts` times user journeys against the production build, served by the
Go server on `127.0.0.1:8090` (`make test-perf` from the repository root builds
it first). It seeds two rooms of 200 messages and switches between them, then
reports the time to the first painted frame and to the whole room with the CPU
throttled 4x, and Chrome's layout and style counts. The element count is the
same on every run, so `perf-ceilings.json` holds a ceiling for it: the test
fails when a change raises it. When a change lowers it, run with
`PERF_UPDATE=1` to write the new ceiling, and commit it. Set
`PERF_PROFILE=out.cpuprofile` to save a CPU profile of the measured switches.
