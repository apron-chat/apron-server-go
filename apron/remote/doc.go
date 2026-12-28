// Package remote is the server side of the draft extension ext:remote and
// the trusted federation recipe (recipes/trusted_federation.md): the rules
// that every server linked with another applies alike, so that they
// compare addresses, and derive remote users' user_ids, the same.
//
//   - Addresses: [NormalizeAddress] normalizes a remote server's address,
//     and [DisplayHost] is its host as clients show it beside a remote
//     user's name.
//   - Remote user ids: [CheckID] refuses what is no remote user's exact ID
//     on its server, and [DeriveUserID] derives the user_id of the remote
//     user of an exact ID, the same each time: [UserID] when a user_id
//     holds the ID as it is, else [SuffixedUserID], with a hash of it.
//
// The servers use it: the engine
// ([github.com/apron-chat/apron-server-go/apron/server]), aprond, its
// federation and bridges, and examples/federation and examples/slack-bridge.
// A client needs
// none of it: it reads a user's or a message's origin from ext.remote,
// never from the form of a user_id, and a remote user's text with
// [github.com/apron-chat/apron-server-go/apron.Message.Mentioned]. The
// vocabulary of ext:remote that clients read is package apron's: the ext
// key and its object
// ([github.com/apron-chat/apron-server-go/apron.RemoteExt] and
// [github.com/apron-chat/apron-server-go/apron.Remote]), and the host
// that a server's users' user_ids end with
// ([github.com/apron-chat/apron-server-go/apron.IDHost]).
//
// It imports the standard library and package apron's internals only,
// nothing of apron/server, so that any program, client or server, imports
// it without the engine (apron's TestBoundary).
package remote
