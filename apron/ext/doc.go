// Package ext holds no code: its subpackages are Apron's optional
// extensions (§4.13), each in a package of its own, so that package apron
// keeps the core protocol alone. Each follows one convention, as an
// extension of a program's own may too, and exports:
//
//   - const Key, the extension's ext key, under which its data sits in
//     the ext of the objects it is on; its capability is "ext:" + Key,
//     which a server that offers it lists in its server frame
//     ([github.com/apron-chat/apron-server-go/apron.ServerInfo.Has]);
//   - type Ext, the object under Key;
//   - func Of(e apron.Ext) (Ext, bool), its typed reader, built on
//     [github.com/apron-chat/apron-server-go/apron.Ext.Get], which
//     reports false for no object and for one that breaks the
//     extension's rules. Writers use apron.Ext{}.With(Key, Ext{...});
//   - and anything else the extension's rules need, such as how a value
//     is normalized, or how text reads with it.
//
// An extension imports package apron, and never apron/server, so that
// clients, bridges, and gateways without the engine use it as servers do.
//
// An extension with no data under its key, such as one that adds only a
// request, has no Ext and no Of, but its Key, and the rest of its
// vocabulary, such as the request's params and result.
//
// The extensions of apron's extensions/ that this module implements or
// reads, each where a client, a bot, or a bridge reads or writes its
// vocabulary:
//
//   - [github.com/apron-chat/apron-server-go/apron/ext/commandlist],
//     ext:command_list: the request that lists the commands a user can
//     use, and its result, which apron/server/commands' Router answers;
//   - [github.com/apron-chat/apron-server-go/apron/ext/editors],
//     ext:editors: a message's grant of the editing of its text to the
//     users it mentions, and who saved a snapshot, which aprond's
//     extension (aprond/ext/editors) sets;
//   - [github.com/apron-chat/apron-server-go/apron/ext/emoji], ext:emoji:
//     the URL of the custom emoji's catalog in the server frame, the
//     catalog, and the form of a key;
//   - [github.com/apron-chat/apron-server-go/apron/ext/limits],
//     ext:limits: the category of limit of a retry_after error, and which
//     requests it counts;
//   - [github.com/apron-chat/apron-server-go/apron/ext/media], ext:media:
//     the server's media origins and file limits, which aproncli export
//     reads;
//   - [github.com/apron-chat/apron-server-go/apron/ext/pushfilters],
//     ext:push_filters: the filters of a push registration's triggers,
//     which a bot that registers a webhook writes;
//   - [github.com/apron-chat/apron-server-go/apron/ext/remote],
//     ext:remote, the trusted federation recipe's draft extension: the
//     origin of a remote user, a copy, or a mirror room;
//   - [github.com/apron-chat/apron-server-go/apron/ext/settings],
//     ext:settings: server-wide settings in the server frame, such as the
//     most private rooms a user may be in.
//
// aprond's server halves of some live in aprond/ext/<name>, of the same
// name, such as aprond/ext/editors, which package aprond/ext lists among
// aprond's defaults.
//
// examples/ext-tz is a custom extension end to end: its package tz, a
// server that offers it, and clients that set and read it.
package ext
