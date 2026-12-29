// Package aprond is a server for the Apron chat protocol, as a library: the
// reference implementation of every capability that
// https://github.com/shazow/apron/blob/main/PROTOCOL.md defines, which a
// program can embed and extend without forking it. Section references in the
// documentation, such as §4.1, are to that document.
//
// The module's packages each have one role:
//
//   - aprond, this package, serves the protocol: rooms, history, sign-in,
//     uploads, push, and the extension API. It is not a program: it parses no
//     flags, opens no listener, and handles no signals.
//   - [github.com/apron-chat/apron-server-go/store] keeps a server's state
//     across restarts, in SQLite or in memory ([Config].Store).
//   - [github.com/apron-chat/apron-server-go/aprond/aprondtest] tests
//     extensions: it serves a server with them in a test, and signs in to
//     it as people do, with guests, accounts, members with roles, and apps
//     that sign in externally, which post and run commands; and it waits
//     for the extensions' followers of the log.
//   - [github.com/apron-chat/apron-server-go/aproncmd] is the aprond command as
//     a library: flags, a config file, TLS, email delivery, and signals around
//     this package. Its Main runs a server with extensions added.
//   - [github.com/apron-chat/apron-server-go/aprond/ext] lists aprond's
//     default extensions, each in a package of its own beside it, such as
//     aprond/ext/editors.
//   - cmd/aprond is the aprond binary, which calls aproncmd.Main with them.
//   - [github.com/apron-chat/apron-server-go/apron] is the protocol itself,
//     what travels over a connection, and
//     [github.com/apron-chat/apron-server-go/apron/server] the engine that
//     serves it: connections, frames, sign-in order, and deduplication, with
//     a Backend that answers. This package is a Backend of it; so is a
//     program that keeps its own chat state, such as a gateway in front of
//     another chat system.
//
// # Serving
//
// [Open] starts a [Server] from a [Config], [Server.Handler] serves its
// WebSocket endpoint (/ws) and HTTP routes on any listener or mux, and
// [Server.Shutdown] stops it, as the example for Open shows.
//
// # Extensions
//
// An [Extension] adds features to a server. Put it in [Config].Extensions,
// and its Init registers what it adds with its [Registrar], which works only
// during Init:
//
//   - commands ([Registrar.Command]), of one form or more, such as
//     /slowmode <seconds> and /slowmode off, and request methods
//     ([Registrar.Method]);
//   - HTTP routes ([Registrar.Handle]);
//   - filters that change or refuse messages before they are saved
//     ([Registrar.FilterMessage]), hooks that let others save a message's
//     text ([Registrar.PrepareSave]), and filters of profile changes
//     ([Registrar.FilterProfile]);
//   - bots ([Registrar.Bot]): accounts the extension speaks through, whose
//     requests get the same checks as a client's, and which can stream live
//     text ([Actor.StreamAppend]);
//   - for a bridge to another network, links ([Host.Remote]) to its
//     address, its stable identity, such as irc://libera.chat, in the
//     rooms it bridges ([LinkOptions]), during Init or later, which make
//     remote users ([Link.User]) that stand for the people there, each
//     known by its server and exact ID there ([RemoteUserKey]), such as
//     alice@libera.chat, and act as the people here who grant
//     the link (/delegate), which the operator allows too
//     ([Config].Delegation): the extension only asks
//     ([Link.RequestDelegation]); a bot, a remote user, and a person a
//     link acts as are each an [Actor] ([Link.Actor]), whose requests go
//     through a few connections of the extension's, and what a link
//     writes carries ext.remote, which only the server sets (the draft
//     ext:remote of the trusted federation recipe), and is indexed by
//     its remote IDs ([Link.Find]), so that the network's resends,
//     edits, and deletions find it;
//   - followers of the log ([Registrar.OnEvent], [Registrar.OnEventFrom],
//     [Registrar.Follow], which keeps its place across restarts, and
//     [Registrar.FollowBy], which keeps one for each partition, such as
//     each remote room a link sends out to, [Link.Outbound]), with
//     [DecodeMessage] to read messages; a follower handed an event again
//     may find it rewritten since, as a message's earlier records are by
//     its deletion ([Event].Redacted);
//   - external sign-in, such as OAuth or OpenID Connect, on the server's own
//     OAuth authorization page ([Registrar.ExternalSignIn]);
//   - an allowlist of who may sign in, with no guests, which signs out
//     whoever is taken off it ([Registrar.RestrictSignIn]).
//
// A scope ([Host.SetScope], [BotOptions].Scope) limits an account, such as
// a bot, to some rooms, on every path the server checks who sees a room;
// a bot's service tokens ([Bot.IssueToken]) sign in its clients outside
// the process, expire on time, and are revoked at once.
//
// Each user has a tier ([Tier]), a class of users such as guests and
// members, that says which rooms it sees and what it may do: [GuestTier]
// and [MemberTier], unless [Config].Access, the access policy ([Access]),
// declares others. The policy decides who comes in, and with which tier,
// and changes who is in which through its [AccessCore]; this interface is
// experimental, and may change. Package lobby's
// is the lobby and private access modes: in lobby mode guests and accounts
// that sign themselves up see only one room, the Lobby, until an admin or
// moderator lets them in with /welcome; private mode has no guests and no
// sign-up.
//
// Invitations ([Host.Invite], [Server.Invite]) each let one person, or as
// many as their uses, make an account, with a passkey or with the token
// alone (PROTOCOL.md Appendix B.3), without a guest to start from: the
// account is made, admitted, and given what the invitation grants in one
// stored change, and [Host.Enrollment] returns the invitation's data with
// it.
//
// The Registrar's [Host] is the extension's handle on the server for as long
// as it runs: its capability in the server frame ([Host.Advertise]), values
// kept in the store ([Host.Store]), goroutines that run until Shutdown
// ([Host.Go]), and copies of users and rooms ([User], [Room]).
//
// Extension code never runs while the server holds its lock, so it may call
// any Host, Actor, Bot, or Session method. Values it hands the server, such as
// results, advertised data, and ext, are encoded when they are handed over,
// so one that is not JSON is the extension's error and never reaches a
// client. [Host.Visible] says whether a user may see a room, and
// [Host.Public] whether anyone may: an extension that shows messages checks
// them, so that it never shows a private room's.
//
// # Durability
//
// The server answers most requests once their changes are made in memory,
// and writes them to [Config].Store in the background, in order. [Server.Sync]
// and [Host.Sync] wait until every earlier change is stored; answers that
// must mean a change is stored, such as a new account's from an
// invitation, wait the same way. A store that fails stays failed:
// [Config].OnStoreError is told, nothing more is written, and Sync returns
// an error wrapping [ErrStoreFailed].
//
// An extension's tests serve it with aprontest.Serve, and use it as
// clients do: the examples directory of the module holds complete servers
// built with extensions, each with such a test.
package aprond
