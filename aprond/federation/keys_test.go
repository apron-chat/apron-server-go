package federation

import "testing"

// The store keys are what earlier versions stored, so that a server
// finds what it kept before an upgrade; and a membership's key and
// request id each tell rooms, users, and log_ids apart.
func TestKeyFormats(t *testing.T) {
	m := &mirror{p: &peer{address: "wss://owner.example"}}
	join := pending{User: "ann", Room: "lobby", Joined: true, LogID: 42}
	for _, k := range [][2]string{
		{linkKey("wss://mirror.example"), "link wss://mirror.example"},
		{mirrorKey("wss://owner.example"), "mirror wss://owner.example"},
		{hideKey(7), "hide 7"},
		{m.cursorKey(), "cursor wss://owner.example"},
		{m.lookKey(), "look wss://owner.example"},
		{m.ownerUserKey("bob"), "user wss://owner.example bob"},
		{m.localUserKey("ann"), "local wss://owner.example ann"},
		{m.dirtyKey("ann"), "dirty wss://owner.example ann"},
		{m.removedKey("ann", "lobby"), "removed wss://owner.example ann lobby"},
		{m.pendingKey(join), "pending wss://owner.example 00000000000000000042 ann lobby"},
		{m.seenKey(9), "seen wss://owner.example 9"},
		{m.reactionsKey(9), "reactions wss://owner.example 9"},
		{m.copyKey(9), "copy wss://owner.example 9"},
		{m.prefix(kindOwn), "own wss://owner.example "},
		{join.requestID(), "ann:room_join:lobby:42"},
	} {
		if got, want := k[0], k[1]; got != want {
			t.Errorf("key %q, want %q", got, want)
		}
	}
	if user := m.pendingUser(m.pendingKey(join)); user != "ann" {
		t.Errorf("pendingUser of %q: %q", m.pendingKey(join), user)
	}
	other := join
	other.Room = "attic"
	if m.pendingKey(other) == m.pendingKey(join) || other.requestID() == join.requestID() {
		t.Errorf("the joins of two rooms share a key or a request id: %q, %q", m.pendingKey(other), other.requestID())
	}
}
