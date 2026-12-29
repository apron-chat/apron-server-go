# apron-server-go

**The reference server for [Apron](https://github.com/shazow/apron), a small,
open chat protocol over WebSockets.**

`aprond` is a single Go binary that implements every capability of Apron
protocol v11: rooms, threads, and private rooms, full history, edits and
replies, reactions and custom emoji, file uploads, live terminal output and
text streamed into messages,
commands, presence status and mutes, Web Push notifications, webhooks that
call bots which keep no connection open, roles, and passkey,
email, and external (OAuth) sign-in. It keeps its state in SQLite, sends
browsers to [link.apron.chat](https://link.apron.chat/) to open it in the
Apron app each visitor prefers, lets web clients on any site connect, and can
fetch its own TLS certificates.

With `--remote.self <address>`, it shares rooms with other Apron servers
that its admins trust: the protocol's
[trusted federation recipe](https://github.com/shazow/apron/blob/main/recipes/trusted_federation.md),
as of apron commit 37d4040 (the recipe of protocol v11, with the draft
extension `ext:remote`) and the changes of
[shazow/apron#149](https://github.com/shazow/apron/pull/149), in both of
its roles, owner and mirror. See
[SERVER.md](SERVER.md#trusted-federation).

## Quick start

```sh
go run ./cmd/aprond
```

The server listens on `127.0.0.1:8080` with a WebSocket endpoint at `/ws`.
Opening `http://localhost:8080/` in a browser redirects to
`https://link.apron.chat/#server=ws://localhost:8080/ws`, where you pick an
Apron app to open the server in.

To develop against the [Apron web client](https://github.com/apron-chat/apron-web),
build the copy pinned in `.apron-web` and serve both together (see
[DEVELOPMENT.md](DEVELOPMENT.md)):

```sh
make install   # fetch the web client and its dependencies
make run       # build both, then serve them on http://localhost:8080
```

A public deployment with HTTPS, passkeys, and email sign-in looks like:

```sh
go install github.com/apron-chat/apron-server-go/cmd/aprond@latest
aprond --tls.domain chat.example.com \
  --public-url https://chat.example.com \
  --webauthn.rp-id chat.example.com \
  --webauthn.origin https://chat.example.com \
  --email.enable --email.from chat@example.com \
  --email.smtp-addr smtp.example.com:587 \
  --role admin=you@example.com
```

It serves no frontend: people open `https://chat.example.com/` and are sent
to link.apron.chat to pick an app (see below). Web clients on any site may
connect by default. To let one run passkey ceremonies itself, such as the
hosted client at `https://web.apron.chat`, add its origin with
`--webauthn.origin`; see [Passkeys](SERVER.md#passkeys). Clients that cannot use the RP ID at all,
such as apps on other domains and terminals, sign in with a passkey on the
server's own [passkey page](SERVER.md#the-passkey-page), which aprond offers
while its `--public-url` is one of the `--webauthn.origin`s, as above.

Email sign-in is off unless `--email.enable` is set. To try it locally, run
`go run ./cmd/aprond --email.enable --email.sender log`, which writes codes to
the server log instead of sending them.

Anyone may chat as a guest by default. `--access.mode lobby` shows
newcomers only a Public Lobby, where they introduce themselves until an
admin or moderator lets them in with `/welcome <user_id>`, and
`--access.mode private` offers no guests, and lets nobody sign
themselves up: an account comes from an invitation, an allowlist, or a
`--role` grant; see
[Access modes](SERVER.md#access-modes). In any mode an admin or moderator
invites people with `/invite-code <uses>`, which gives them a link that
signs up to that many new members with any Apron app, for a week; see
[Invitations](SERVER.md#invitations).

External sign-in, such as with GitHub or an OpenID Connect provider, is an
extension's: aprond is the OAuth authorization server apps sign in with,
and hands its page to the extension; see the [sso example](examples/sso)
and [External sign-in](SERVER.md#external-sign-in).

Don't deploy a frontend with your server. aprond sends a browser that opens
its root, or its WebSocket address, to
`https://link.apron.chat/#server=wss://chat.example.com/ws`, where
each visitor opens the server in the Apron app they prefer, such as the
hosted web client at `https://web.apron.chat`. Share that link: the
`server` stays in the fragment, so link.apron.chat never receives it.
Behind a proxy, set `--public-url` so the link names the address people
reach.

A web client connects from its own site, so aprond lets a page on any
origin open a WebSocket by default (`--client-origin '*'`). That is safe
because nothing on a connection is ambient: there are no cookies, and a
page still signs in like any other app. It also lets a page a visitor
opens reach a server only that visitor can, such as one on `localhost` or
an intranet, as a guest; list origins, or turn guests off, where that
matters. To allow only some sites, list
them with `--client-origin` (repeat it); `--origin` lists the deployment's
own sites beside them (by default `localhost`, `127.0.0.1` and `::1`), and
`--client-origin=` allows only those. Apps that aren't in a browser
send no origin and need none of these. Send visitors to another page with
`--client-url`, or answer the root with `404` with `--client-url=`.

`--static-dir` serves a built web client from the root instead, as
`make run` does to develop against the copy in `.apron-web`; a deployment
doesn't need it.

Run `aprond --help` for every flag, or `aprond --print-config > aprond.toml`
to start a config file.

## Your own server

The server is also a Go library. Package `aprond` serves the protocol, and
extensions add commands, request methods, bots, message filters, sign-in,
and HTTP routes to it without a fork. `aproncmd.Main` runs it with every
flag of `aprond`, and with aprond's default extensions (package
`aprond/ext`) beside yours:

```go
package main

import (
	"context"

	"github.com/apron-chat/apron-server-go/aproncmd"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/ext"
)

type Hello struct{}

func (Hello) Name() string { return "hello" }

func (Hello) Init(r *aprond.Registrar) error {
	r.Command(aprond.Command{
		Name: "hello", Help: "say hello",
		Run: func(_ context.Context, call *aprond.CommandCall) (map[string]any, error) {
			call.Notice("Hello, " + call.User.Name + "!")
			return nil, nil
		},
	})
	return nil
}

func main() { aproncmd.Main(append(ext.Defaults(), Hello{})...) }
```

A program that already keeps its own chat state, such as a gateway in front
of another chat system, uses package [`apron/server`](apron/server) instead:
it speaks the protocol, whose vocabulary is package [`apron`](apron), and
asks the program for every answer, as
[`examples/minimal`](examples/minimal) shows in under two hundred lines.

[`examples`](examples) has complete servers: GitHub single sign-on,
moderation, an AI assistant, an ops room with deploys, an IRC bridge, and
search with a public archive. A program that talks to any Apron server,
such as a script, a CLI, or a bot on a server it does not run, uses package
[`apron/client`](apron/client), as the client examples do: a notifier for
CI, a tail of a room, a bot over the network, and `aproncli`, a
command-line client that also exports rooms as an archive
([`apron/archive`](apron/archive)). An agent that resumes where it left
off, or waits until someone mentions it, reads
[`apron/feed`](apron/feed). See the
[package documentation](https://pkg.go.dev/github.com/apron-chat/apron-server-go/aprond)
and [SERVER.md](SERVER.md#extensions).

## Documentation

- [SERVER.md](SERVER.md): configuration, storage, and how the server behaves
  where the protocol leaves room for choice.
- [DEVELOPMENT.md](DEVELOPMENT.md): running locally, the repository layout,
  and the test suites.
- [PROTOCOL.md](https://github.com/shazow/apron/blob/main/PROTOCOL.md): the
  Apron protocol specification.
- [`cmd/apron-hammer`](cmd/apron-hammer/README.md): a load-testing tool.
- [AGENT-TOOLING.md](AGENT-TOOLING.md): the proposed API for agents and
  their tools (resumable feeds, streaming, tools for models and MCP
  servers, owned bots).

## Related projects

- [shazow/apron](https://github.com/shazow/apron): the protocol and shared
  test fixtures.
- [apron-chat/apron-web](https://github.com/apron-chat/apron-web): the web
  client.
- [apron-chat/apron-server-cloudflare](https://github.com/apron-chat/apron-server-cloudflare):
  the Cloudflare Workers backend behind the public demo.

## License

[MIT](LICENSE)
