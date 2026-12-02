package aprond

import (
	"slices"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
)

// A hosted room mirrors one its link's server hosts: its records carry
// that server and room in ext.remote, and the link acts in it as anyone
// who writes there, without a grant, and nowhere else. A room the link
// makes is its own: it sets its threads' titles.
func TestHostedRooms(t *testing.T) {
	const owner = "wss://a.example/ws"
	var link *Link
	var host *Host
	config := extensionConfig(testExtension{"mirror", func(r *Registrar) error {
		host = r.Host
		var err error
		link, err = r.Remote(owner, LinkOptions{})
		return err
	}})
	app, httpServer := newTestServer(t, config)
	_ = app
	ctx := testContext(t)
	bob, _ := dialRaw(t, httpServer)
	bob.result(t, "auth", "auth", map[string]any{"scheme": "guest", "user_id": "bob", "name": "Bob"})
	bob.drain(t)
	mirror, err := link.CreateRoom(ctx, LinkRoomOptions{Title: "Ops", Description: "on a.example", Private: true, Members: []string{"bob"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := host.Remote(owner, LinkOptions{Rooms: []LinkRoom{{Room: mirror, Remote: "ops", Direction: LinkIn, Hosted: true}}}); err != nil {
		t.Fatal(err)
	}
	bob.drain(t)
	room := listRooms(t, bob, map[string]any{"room_id": mirror})["joined"].([]any)[0].(map[string]any)
	if remote := remoteOfObject(room); remote["server"] != owner || remote["room_id"] != "ops" || room["title"] != "Ops" || room["private"] != true {
		t.Fatalf("the mirror room %#v", room)
	}
	// The link posts a copy as Bob, a guest who granted it nothing.
	actor, err := link.Actor(ctx, "bob")
	if err != nil {
		t.Fatal(err)
	}
	id, err := actor.Post(ctx, mirror, "the deploy is done", WithRemote(apron.Remote{RoomID: "ops", MessageID: "7", At: 7}))
	if err != nil {
		t.Fatal(err)
	}
	copied := notificationParams(t, bob.read(t), "message")
	if remote := remoteOfObject(copied); copied["message_id"] != id.String() || remote["server"] != owner || remote["message_id"] != "7" || remote["user_id"] != nil {
		t.Fatalf("the copy %#v", copied)
	}
	if found, ok := link.Find("ops", "7"); !ok || found.MessageID != id || found.Author != "bob" {
		t.Fatalf("the index: %+v %v", found, ok)
	}
	if _, err := actor.Post(ctx, "general", "elsewhere"); err == nil {
		t.Fatal("the link acted as bob outside the rooms it mirrors")
	}
	// A thread it makes, whose title follows the owner's.
	thread, err := link.CreateRoom(ctx, LinkRoomOptions{Parent: mirror, Title: "Deploys", Members: []string{"bob"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := host.Remote(owner, LinkOptions{Rooms: []LinkRoom{
		{Room: mirror, Remote: "ops", Direction: LinkIn, Hosted: true},
		{Room: thread, Remote: "deploys", Direction: LinkIn, Hosted: true},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := link.UpdateRoom(ctx, thread, apron.To("Deploys v2"), apron.Change[string]{}); err != nil {
		t.Fatal(err)
	}
	bob.drain(t)
	listed := listRooms(t, bob, map[string]any{"room_id": thread})["joined"].([]any)[0].(map[string]any)
	if remote := remoteOfObject(listed); listed["title"] != "Deploys v2" || remote["room_id"] != "deploys" || listed["parent_room_id"] != mirror {
		t.Fatalf("the mirror thread %#v", listed)
	}
	if err := link.UpdateRoom(ctx, "general", apron.To("Taken"), apron.Change[string]{}); err == nil {
		t.Fatal("the link renamed a room that is not its own")
	}
}

// Another Apron server's mentions stand: a mirror's copy, and an owner's
// remote user's message, mention whom they mention, members or not, where
// a bridge's mentions of non-members are dropped.
func TestFederatedMentionsStand(t *testing.T) {
	const owner = "wss://a.example/ws"
	var link *Link
	var host *Host
	config := extensionConfig(testExtension{"mirror", func(r *Registrar) error {
		host = r.Host
		var err error
		link, err = r.Remote(owner, LinkOptions{Rooms: []LinkRoom{{Room: "general", Remote: "g", Direction: LinkIn, Hosted: true}}})
		return err
	}})
	_, httpServer := newTestServer(t, config)
	ctx := testContext(t)
	ada := dialTestClient(t, httpServer)
	carol, err := link.User(ctx, RemoteUserKey{ID: "carol"}, RemoteUserOptions{Name: "Carol"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := carol.Post(ctx, "general", "@zed@c.example @nobody", Mention("zed@c.example", "nobody")); err != nil {
		t.Fatal(err)
	}
	var copied map[string]any
	for copied == nil || copied["from"].(map[string]any)["user_id"] != "carol@a.example" {
		copied = notificationParams(t, skipMemberships(t, ada), "message")
	}
	if mentions := copied["body"].(map[string]any)["mentions"]; !slices.Equal(asList(mentions), []any{"zed@c.example", "nobody"}) {
		t.Fatalf("mentions %#v", copied["body"])
	}
	// Bridged, not hosted: dropped.
	if _, err := host.Remote(owner, LinkOptions{Rooms: []LinkRoom{{Room: "general", Remote: "g", Direction: LinkIn}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := carol.Post(ctx, "general", "@nobody", Mention("nobody")); err != nil {
		t.Fatal(err)
	}
	copied = notificationParams(t, skipMemberships(t, ada), "message")
	if mentions, ok := copied["body"].(map[string]any)["mentions"]; ok {
		t.Fatalf("a bridge's mentions of non-members: %#v", mentions)
	}
}

// skipMemberships reads c's next frame that is no room_update.
func skipMemberships(t *testing.T, c *testClient) map[string]any {
	t.Helper()
	for {
		if frame := c.read(t); frame["method"] != "room_update" {
			return frame
		}
	}
}
