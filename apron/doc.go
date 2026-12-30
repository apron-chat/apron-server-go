// Package apron is the vocabulary of the Apron protocol (PROTOCOL.md):
// what travels over a connection, which a server and a client both use. It
// opens no connections and runs no goroutines. Its module, which depends
// only on the standard library and the WebSocket package, has these
// packages:
//
//   - apron, this one: the frames, params, results, and errors;
//   - [github.com/apron-chat/apron-server-go/apron/server]: the engine
//     that serves the protocol for a backend, the program that decides who
//     everyone is, which rooms exist, and what was said;
//   - [github.com/apron-chat/apron-server-go/apron/server/commands]: the
//     command capability (§4.1) for any backend of apron/server, and its
//     listing, ext:command_list;
//   - [github.com/apron-chat/apron-server-go/apron/bot]: bots and agents,
//     on any connection a [Dialer] opens, such as an in-process one of
//     apron/server, which pick up what they missed;
//   - [github.com/apron-chat/apron-server-go/apron/feed]: the log of every
//     room a user joined, read from where its reader left off, across
//     reconnects and runs, such as for an agent;
//   - [github.com/apron-chat/apron-server-go/apron/client]: a network
//     client of any Apron server, on which a bot runs over the network too;
//   - [github.com/apron-chat/apron-server-go/apron/archive]: archives, a
//     chat saved as one file of the results of room_list and history;
//   - [github.com/apron-chat/apron-server-go/apron/ext]: the optional
//     extensions, a package each, which follow its convention (Key, Ext,
//     and Of), and which its documentation lists, such as
//     [github.com/apron-chat/apron-server-go/apron/ext/remote], the draft
//     extension ext:remote of the trusted federation recipe, what clients
//     read of ext.remote, and the rules that linked servers apply alike to
//     remote servers' addresses and remote users' user_ids;
//   - [github.com/apron-chat/apron-server-go/apron/aprontest]: tests of a
//     backend of apron/server, a handler at a time or a whole server as a
//     client sees it;
//   - [github.com/apron-chat/apron-server-go/apron/conformance]: the
//     protocol's core conformance checks, as Go tests against any server.
//
// Packages apron, archive, bot, client, feed, and the extensions import
// nothing of apron/server, so that a client imports them without the
// engine.
//
// # The vocabulary
//
//   - typed frames ([User], [Message], [Room] and [RoomView], [ServerInfo],
//     ...), which keep the members they have no field for (Unknown), with
//     ext as raw JSON ([Ext], whose extensions' values [Ext.With] sets and
//     [Ext.Get] reads, merged with [MergeExt]), and a message [Body]
//     that encodes as it was decoded, each field it left out left out and
//     each it sent empty sent empty (§3.5.1);
//   - the params and results of the methods, such as [MessageParams] and
//     [MessageResult], and [OK], the result {}; the params a client sends
//     encode as it sends them;
//   - typed notifications ([Notification]: [Message], [UserUpdate],
//     [StatusUpdate], [RoomUpdate], [Reactions], [Activity], [ServerInfo]),
//     encoded as a [Frame] with [Encode]; the system identities
//     ([PrivateIdentity], [RoomIdentity], [ServerIdentity]), which send notices
//     ([Notice]);
//   - user objects that carry what they clear ([CurrentUser]), and the
//     patch of a change of a user ([User.Patch], [User.Complete], §3.3.1);
//   - log_ids and message_ids as [LogID], below 2^53 ([MaxLogID],
//     [ParseLogID], §2.1);
//   - the error reply, [Error], with its codes and constructors ([Denied],
//     [InvalidParams], [Missing], [Unsupported], [TooLarge], [RetryAfter]),
//     [CodeOf], the code a client is told for any error, [RetryDelay],
//     the wait a retry_after asks for, and [ErrorExt], what extensions
//     add to an error, such as ext:limits' category; and
//     [ErrClosed], a call on a connection that has ended, on either side;
//   - the checks of what the protocol defines of a value: [ParseBody],
//     [ValidID], room_list's filters ([RoomFilter]), what a server frame
//     offers ([ServerInfo.Has], [ServerInfo.Offers]);
//   - a client's connection ([Conn]), network or in-process, which a
//     [Dialer] opens, for code that works on either, as packages bot and
//     feed do;
//   - the reading of a log: the continuation of a history page
//     ([HistoryParams.Next], §4.3.2), the effective lower bound
//     ([HistoryResult.LowerBound], §4.3.3), and [Replay], the state that
//     records leave whatever their order (§2.3).
//
// [Marshal] encodes a value as every frame is encoded: deterministically,
// so that a program that keeps or compares what it sends has the frames'
// bytes.
//
// # Values, not pointers
//
// The types of this package and its servers hold values. A field a frame
// may leave out is the zero of its type when it does: the zero [Body] is
// no body, the zero [MessageRef] replies to nothing, a 0 [LogID] is no
// message.
//
// Where a value and its absence are both valid and different, the type
// says so rather than a pointer. A closed set of choices is an enum whose
// zero means "left out" ([Privacy], [Attention], [MuteState]). An open
// value that may be left out is a small struct with a Set field: [Change]
// for a string a request changes, [Bound] for a log_id, [Typing]. Their
// methods ([Change.Or], [Change.Apply], [Bound.Or]) fold the absent case
// in, so a handler rarely branches on it.
//
// A pointer to a basic type (*bool, *int, *string, *LogID) is never part
// of the API. A pointer to a struct is, only where nil and the zero struct
// are both valid and mean different things, for a union ([Record]), for a
// handle with identity (*server.Conn), or where the standard library's
// idiom is a pointer (*http.Request, *slog.Logger, *url.URL, *[Error]). A
// slice or map is nil when it is left out; where the protocol tells an
// absent array from an empty one, the type has a field that says which
// ([RoomListResult.Since]), or the server sets it (room_list's members).
// A method encoding/json/v2 calls, such as IsZero, has a pointer receiver,
// so that it is called without a copy of the value: with a value receiver,
// encoding/json/v2 boxes each field it calls it on, which made a typed page
// of 100 messages take 217 allocations rather than 17. Such a method is
// called on a variable, or a field of one, rather than on what a call
// returns: ref := m.Ref(); ref.IsZero(). A test of these packages, and one
// of aprond's, fails on a pointer of the API that is not on its list of
// those allowed.
package apron
