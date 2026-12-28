// Package remote holds the rules that linked servers apply alike under the
// draft extension ext:remote and the trusted federation recipe
// (recipes/trusted_federation.md):
//
//   - addresses: [NormalizeAddress], and [DisplayHost] for showing one;
//   - remote user ids: [CheckID] refuses an exact ID, and [DeriveUserID]
//     gives its user_id, the same every time: [UserID] when the ID fits
//     as it is, else [SuffixedUserID].
//
// Servers use it; clients don't. What clients read of ext:remote is in
// package apron: [github.com/apron-chat/apron-server-go/apron.Remote],
// [github.com/apron-chat/apron-server-go/apron.IDHost] and
// [github.com/apron-chat/apron-server-go/apron.Message.Mentioned].
//
// It imports nothing of apron/server.
package remote
