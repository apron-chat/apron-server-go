package aprond

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
)

// A hosted room mirrors one its link's server hosts: its records carry
// that server and room in ext.remote, and the link applies there what
// that server says of the writes of the people here (apply_test.go), and
// nowhere else. A room the link makes is its own: it sets its threads'
// titles.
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
	// Its links are of others that share it on, not of the link that
	// hosts it.
	if remote := remoteOfObject(room); remote["server"] != owner || remote["room_id"] != "ops" || remote["links"] != nil || room["title"] != "Ops" || room["private"] != true {
		t.Fatalf("the mirror room %#v", room)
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

// A link's copy in a room it mirrors keeps the owner's embeds as given, og
// and an upload's url included, with embed_ids of its own, and reserves
// no write; it carries no pending upload or live text. A bridge's embeds
// are a client's: og dropped, and an upload a write.
func TestCopiedEmbeds(t *testing.T) {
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
	og := map[string]any{"title": "dots.png", "image": map[string]any{"url": "https://a.example/files/1/s/thumb", "type": "image/webp"}}
	upload := map[string]any{"kind": "upload", "title": "dots.png", "url": "https://a.example/files/1/s", "og": og}
	if _, err := carol.Post(ctx, "general", "", WithEmbed(upload), WithEmbed(map[string]any{"kind": "terminal", "title": "make", "output": "ok\r\n"})); err != nil {
		t.Fatal(err)
	}
	var copied map[string]any
	for copied == nil || copied["from"].(map[string]any)["user_id"] != "carol@a.example" {
		copied = notificationParams(t, skipMemberships(t, ada), "message")
	}
	embeds := embedsOf(t, copied)
	if len(embeds) != 2 || embeds[0]["embed_id"] == nil || embeds[0]["url"] != upload["url"] || !reflect.DeepEqual(embeds[0]["og"], any(og)) || embeds[1]["output"] != "ok\r\n" {
		t.Fatalf("the copy's embeds: %#v", embeds)
	}
	for _, live := range []map[string]any{{"kind": "upload", "title": "pending"}, {"kind": "append"}, {"kind": "terminal", "title": "make"}} {
		if _, err := carol.Post(ctx, "general", "live", WithEmbed(live)); !errors.Is(err, ErrInvalidParams) {
			t.Fatalf("a copy with %v: %v", live, err)
		}
	}
	// Bridged, not hosted: a client's embeds.
	if _, err := host.Remote(owner, LinkOptions{Rooms: []LinkRoom{{Room: "general", Remote: "g", Direction: LinkIn}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := carol.Post(ctx, "general", "bridged", WithEmbed(map[string]any{"kind": "iframe", "url": "https://a.example/t", "og": og})); err != nil {
		t.Fatal(err)
	}
	copied = notificationParams(t, skipMemberships(t, ada), "message")
	if embeds := embedsOf(t, copied); len(embeds) != 1 || embeds[0]["og"] != nil || embeds[0]["url"] != "https://a.example/t" {
		t.Fatalf("a bridge's embeds: %#v", embeds)
	}
}
