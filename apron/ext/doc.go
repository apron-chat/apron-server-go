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
// [github.com/apron-chat/apron-server-go/apron/ext/remote] is ext:remote,
// the trusted federation recipe's draft extension. examples/ext-pronouns
// is a custom extension end to end: its package pronouns, a server that
// offers it, and clients that set and read it.
package ext
