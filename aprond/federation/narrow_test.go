package federation

import (
	"slices"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/client"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
)

// linkConn signs in to the owner as the mirror's link, with the latest
// invite's token, as a compromised owner's own code, or a misbehaving
// mirror, would.
func (w *world) linkConn() *client.Conn {
	w.t.Helper()
	_, _, token, _ := parseInvite(w.invite)
	conn, err := client.Dial(testContext(w.t), w.a.WebSocketURL(), apron.AuthParams{Scheme: "token", Token: token})
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// reactionSets are the latest reactions set of each user on the message
// of the room, as c reads them.
func reactionSets(t *testing.T, c interface {
	Call(string, any, any) error
}, roomID string, messageID apron.LogID) map[string][]string {
	t.Helper()
	var page apron.HistoryResult
	if err := c.Call("history", apron.HistoryParams{RoomID: roomID, Limit: 500}, &page); err != nil {
		t.Fatal(err)
	}
	sets := make(map[string][]string)
	for _, r := range page.Reactions {
		if r.MessageID != messageID {
			continue
		}
		for _, set := range r.Reactions {
			sets[set.From.UserID] = set.Emojis
		}
	}
	return sets
}

// The owner's records of the mirror's own users change the mirror room
// only when the mirror sent the request that made them, or when they
// delete a copy of that user's message: a compromised owner cannot post
// or react as Dave, B's admin, nor edit or delete another's copy as him,
// nor edit, restore, move, or reformat Bob's copy as Bob, while Bob's own
// writes, once each, and the owner's moderator's deletion, go on.
func TestOwnerCannotWriteAsMirrorUsers(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	ctx := testContext(t)
	hers, err := w.carol.Post(w.ownerRoom, "carol's")
	if err != nil {
		t.Fatal(err)
	}
	hersCopy := find(t, w.bob, w.mirrorRoom, withText("carol's"))
	bobs, err := w.bob.Post(w.mirrorRoom, "bob's")
	if err != nil {
		t.Fatal(err)
	}
	bobsOnA := find(t, w.carol, w.ownerRoom, withText("bob's"))

	// The owner writes as dave@b.example, whom B never sent anything for:
	// a message, and a reactions set on Carol's message.
	conn := w.linkConn()
	asDave := map[string]any{remote.Key: map[string]string{"user_id": "dave"}}
	if _, err := conn.CallID(ctx, "forged:1", "message", map[string]any{"room_id": w.ownerRoom, "body": map[string]string{"text": "forged as dave"}, "ext": asDave}); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.CallID(ctx, "forged:2", "reactions", map[string]any{"message_id": hers, "emojis": []string{"💀"}, "ext": asDave}); err != nil {
		t.Fatal(err)
	}
	// And records that no owner sends, as a compromised one would: Dave's
	// edit of Carol's copy, and his deletion of Bob's; Carol's edit of
	// Bob's.
	m := w.mirror()
	dave := apron.User{UserID: "dave@b.example", Ext: apron.Ext{}.With(remote.Key, remote.Ext{Server: addressB, UserID: "dave"})}
	carol := apron.User{UserID: "carol"}
	forged := []apron.Message{
		{MessageID: hers, LogID: hers + 1, RoomID: w.ownerRoom, From: dave, Body: apron.Body{Text: "hijacked by dave"}},
		{MessageID: bobsOnA.MessageID, LogID: bobsOnA.LogID + 1, RoomID: w.ownerRoom, From: dave, Deleted: true},
		{MessageID: bobsOnA.MessageID, LogID: bobsOnA.LogID + 2, RoomID: w.ownerRoom, From: carol, Body: apron.Body{Text: "hijacked by carol"}},
		{MessageID: bobsOnA.MessageID, LogID: bobsOnA.LogID + 3, RoomID: w.ownerRoom, From: bobsOnA.From, Body: apron.Body{Text: "hijacked as bob"}},
	}
	for i := range forged {
		if err := m.apply(ctx, record{logID: forged[i].LogID, message: &forged[i]}, live); err != nil {
			t.Fatal(err)
		}
	}

	// Bob's later writes, which B sent, land; the owner's records before
	// them are applied by then.
	if err := w.bob.Call("reactions", map[string]any{"message_id": hersCopy.MessageID, "emojis": []string{"👍"}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := w.bob.Post(w.mirrorRoom, "bob's later"); err != nil {
		t.Fatal(err)
	}
	for _, msg := range messages(t, w.dave, w.mirrorRoom) {
		switch {
		case msg.Body.Text == "forged as dave":
			t.Errorf("the owner's message as Dave landed: %+v", msg)
		case msg.MessageID == hersCopy.MessageID && msg.Body.Text != "carol's":
			t.Errorf("Carol's copy changed: %+v", msg)
		case msg.MessageID == bobs && (msg.Deleted || msg.Body.Text != "bob's"):
			t.Errorf("Bob's copy changed: %+v", msg)
		}
	}
	onB := reactionSets(t, w.dave, w.mirrorRoom, hersCopy.MessageID)
	if _, ok := onB["dave"]; ok || !slices.Equal(onB["bob"], []string{"👍"}) {
		t.Errorf("the reactions on Carol's copy: %v", onB)
	}
	onA := reactionSets(t, w.carol, w.ownerRoom, hers)
	if !slices.Equal(onA["bob@b.example"], []string{"👍"}) || !slices.Equal(onA["dave@b.example"], []string{"💀"}) {
		t.Errorf("the reactions on A: %v", onA)
	}

	// The owner's changes of Bob's message still reach its copy: Bob's
	// edit, which B sent, and a moderator's deletion, which it did not.
	if err := w.bob.Edit(w.mirrorRoom, bobs, "bob's, edited"); err != nil {
		t.Fatal(err)
	}
	if err := w.carol.Delete(w.ownerRoom, bobsOnA.MessageID); err != nil {
		t.Fatal(err)
	}
	find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool { return m.MessageID == bobs && m.Deleted })
	deleted := find(t, w.carol, w.ownerRoom, func(m apron.Message) bool { return m.MessageID == bobsOnA.MessageID && m.Deleted })

	// A restore as Bob that B did not send, and the edit B sent once
	// already, are left out.
	unsent := []apron.Message{
		{MessageID: bobsOnA.MessageID, LogID: deleted.LogID + 1, RoomID: w.ownerRoom, From: bobsOnA.From, Body: apron.Body{Text: "bob's, edited"}},
	}
	for i := range unsent {
		if err := m.apply(ctx, record{logID: unsent[i].LogID, message: &unsent[i]}, live); err != nil {
			t.Fatal(err)
		}
	}
	if copied := find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool { return m.MessageID == bobs }); !copied.Deleted {
		t.Fatalf("an unsent restore of Bob's copy landed: %+v", copied)
	}

	// Bob's restore, which B sent, lands; then a move and a change of
	// only the format as Bob, which B did not send, are left out.
	if err := w.bob.Edit(w.mirrorRoom, bobs, "bob's, restored"); err != nil {
		t.Fatal(err)
	}
	find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool {
		return m.MessageID == bobs && !m.Deleted && m.Body.Text == "bob's, restored"
	})
	restored := find(t, w.carol, w.ownerRoom, func(m apron.Message) bool { return m.MessageID == bobsOnA.MessageID && !m.Deleted })
	var thread apron.RoomSetResult
	if err := w.carol.Call("room_set", map[string]any{"parent_room_id": w.ownerRoom, "title": "Elsewhere", "private": false}, &thread); err != nil {
		t.Fatal(err)
	}
	w.mirrorThread(thread.RoomID)
	elsewhere, _ := m.share(thread.RoomID)
	unsent = []apron.Message{
		{MessageID: bobsOnA.MessageID, LogID: restored.LogID + 1, RoomID: w.ownerRoom, From: bobsOnA.From, Body: apron.Body{Text: "bob's, restored", Format: apron.Markdown}},
		{MessageID: bobsOnA.MessageID, LogID: elsewhere.Start + 1, RoomID: thread.RoomID, PrevRoomID: w.ownerRoom, From: bobsOnA.From, Body: apron.Body{Text: "bob's, restored"}},
	}
	for i := range unsent {
		if err := m.apply(ctx, record{logID: unsent[i].LogID, message: &unsent[i]}, live); err != nil {
			t.Fatal(err)
		}
	}
	if copied := find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool { return m.MessageID == bobs }); copied.Deleted || copied.Body.Format != "" || copied.Body.Text != "bob's, restored" {
		t.Fatalf("an unsent save of Bob's copy landed: %+v", copied)
	}
}
