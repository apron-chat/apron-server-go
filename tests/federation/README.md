# Federation interoperability tests

Trusted federation ([`ext:remote`](https://github.com/shazow/apron/blob/main/recipes/trusted_federation.md))
between real servers, Go and
[Cloudflare](https://github.com/apron-chat/apron-server-cloudflare) in any
mix. Three servers run on loopback: A owns the rooms, and B and C mirror
them. A relay in front of A shows the harness each link connection open and
close.

They run on demand only, not in CI: a pairing takes a few minutes, and the
Cloudflare ones need a checkout of that server. Run them when a change
touches federation on either server, or the recipe.

```sh
make test-federation                            # go-go-go
make test-federation PAIRINGS=all               # all six pairings, one at a time
make test-federation PAIRINGS="cf-go-cf go-cf-go"
```

A pairing is A-B-C: the owner, then its two mirrors. `all` is go-go-go,
cf-go-cf, go-cf-go, cf-cf-go, go-go-cf, and cf-cf-cf. Each prints PASS or FAIL
for each of its 47 steps into `out/<pairing>.txt`, and keeps each server's
state and log in `out/<pairing>/`.

## What it covers

- Invites and connects; private and public rooms; member lists, joins and
  leaves on both sides.
- Messages both ways: copies with `ext.remote`, mentions mapped while text
  stays as written, Apron links, replies, edits, reactions, deletes and
  restores, renames, and a move out of the shared room.
- Threads made on either side, a thread made and posted in at once, title
  edits, and the owner removing the link from one thread.
- Moderation: an owner's admin deletes a message and removes a mirror
  user's remote user, and a mirror admin hides a copy.
- Wake-ups and restarts: the mirror lingers and closes, and the owner wakes
  it with a records webhook; the owner goes down and comes back; the mirror
  restarts and catches up from its cursor.
- A second mirror C seeing B's messages, and B's deletes on all three.
- Embeds: uploads, a pending upload that waits for its `url`, iframes,
  saves, and live terminals.
- What a link may do: act only in its rooms, and make or save only threads.
- Removing and re-adding a link, `/remote unshare`, and a server with
  federation off having no `ext:remote`.

## Requirements

- Node.js 22 or later, and Go. `run.sh` installs `ws` here and builds
  `aprond` into `out/` (or set `APROND` to a binary).
- For a Cloudflare server: an apron-server-cloudflare checkout with
  `npm ci` run, beside this repository, or at `CF_REPO`.
- Free ports 8081–8083 (Go), 8787–8789 and 9787–9789 (Cloudflare and its
  inspector), and 8181 or 8887 (the relay).

`APROND_LOG=1` echoes the Go servers' logs; `PAIRING_TIMEOUT` (1500
seconds) bounds a pairing.
