// Package remote is the draft extension ext:remote, which the trusted
// federation recipe defines (recipes/trusted_federation.md), for clients
// and servers alike:
//
//   - its vocabulary: [Ext], the object under ext.remote ([Key]) of a
//     remote user, a copy of a message, or a mirror room, which [Of] and
//     [Links] read; and [IDHost], the host that a remote server's users'
//     user_ids end with;
//   - the rules that linked servers apply alike: addresses,
//     [NormalizeAddress], and [DisplayHost] for showing one; and remote
//     user ids, [CheckID] refuses an exact ID, and [DeriveUserID] gives its
//     user_id, the same every time: [UserID] when the ID fits as it is,
//     else [SuffixedUserID];
//   - the reading of text: [Mentioned], who an @id in a message's text
//     mentions, a remote author's read as their origin wrote it, and
//     anyone else's as body.mentions says, so that any client uses it;
//   - an owner's links: [Tokens], the mirrors a server links, by the
//     token each signs in with, for apron/server's Config.Links.
//
// It imports nothing of apron/server, so that a client, a bridge, or a
// gateway without the engine imports it too.
package remote
