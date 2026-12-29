package aprond

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
	"github.com/apron-chat/apron-server-go/store"
)

// remoteErrorData is the ext.remote of an error's data, such as
// not_joined, or "".
func remoteErrorData(err error) string {
	var e *Error
	if !errors.As(err, &e) {
		return ""
	}
	var data struct {
		Ext struct {
			Remote string `json:"remote"`
		} `json:"ext"`
	}
	if e.DecodeData(&data) != nil {
		return ""
	}
	return data.Ext.Remote
}

// messageNamed is the record of the message id in the room's history, as
// a reads it.
func messageNamed(t *testing.T, ctx context.Context, a *Actor, roomID string, id apron.LogID) apron.Message {
	t.Helper()
	history, err := a.History(ctx, roomID, HistoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].MessageID == id {
			return history[i]
		}
	}
	t.Fatalf("no message %s in %s", id, roomID)
	return apron.Message{}
}

// A link's index maps each remote message, by its room and its ID
// together, to the message here, both ways, with several remote IDs to a
// message; a post it has already is a resend, which posts nothing; and
// the entries survive the message's deletion and a restart.
func TestMessageIndex(t *testing.T) {
	ctx := testContext(t)
	memory := store.NewMemory()
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}}, binding{"hooks", []string{hooksAddress}})
	config.Store = memory
	app := openServer(t, config, 10*time.Second)
	irc, hooks := links[ircAddress], links[hooksAddress]
	alice, err := irc.User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	bob, err := irc.User(ctx, RemoteUserKey{ID: "bob"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	carol, err := hooks.User(ctx, RemoteUserKey{ID: "carol"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}

	id, err := alice.Post(ctx, "general", "one", WithRemote(remote.Ext{RoomID: "#a", MessageID: "1"}))
	if err != nil {
		t.Fatal(err)
	}
	if linked, ok := irc.Find("#a", "1"); !ok || linked != (Linked{MessageID: id, RoomID: "general", Author: alice.UserID()}) {
		t.Fatalf("Find: %+v, %v", linked, ok)
	}
	// The key is the room and the message, and the link's own.
	if _, ok := irc.Find("#b", "1"); ok {
		t.Fatal("found the message of another room")
	}
	if _, ok := hooks.Find("#a", "1"); ok {
		t.Fatal("another link found the message")
	}
	// A resend posts nothing, and answers the message posted before; one
	// as another user is refused.
	last := hosts["irc"].LastLogID()
	if again, err := alice.Post(ctx, "general", "one", WithRemote(remote.Ext{RoomID: "#a", MessageID: "1"})); err != nil || again != id {
		t.Fatalf("the resend: %v, %v", again, err)
	}
	if hosts["irc"].LastLogID() != last {
		t.Fatal("the resend logged a record")
	}
	if _, err := bob.Post(ctx, "general", "one", WithRemote(remote.Ext{RoomID: "#a", MessageID: "1"})); !errors.Is(err, ErrDenied) {
		t.Fatalf("another's resend: %v", err)
	}
	other, err := alice.Post(ctx, "general", "two", WithRemote(remote.Ext{RoomID: "#b", MessageID: "1"}))
	if err != nil || other == id {
		t.Fatalf("the same ID in another room: %v, %v", other, err)
	}

	// A message sent to the network, in parts, is recorded with each.
	sent, err := carol.Post(ctx, "general", "a long one")
	if err != nil {
		t.Fatal(err)
	}
	for i, part := range []string{"p1", "p2", "p2"} {
		if err := irc.Record(ctx, sent, RemoteMessage{Room: "#a", Message: part, Part: min(i, 1)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := irc.Record(ctx, sent, RemoteMessage{Room: "#a", Message: "F1", Kind: RemoteFile}); err != nil {
		t.Fatal(err)
	}
	want := []RemoteMessage{{Room: "#a", Message: "p1"}, {Room: "#a", Message: "p2", Part: 1}, {Room: "#a", Message: "F1", Kind: RemoteFile}}
	if got := irc.Remotes(sent); !slices.Equal(got, want) {
		t.Fatalf("Remotes: %+v", got)
	}
	if linked, ok := irc.Find("#a", "p2"); !ok || linked.MessageID != sent || linked.Author != carol.UserID() || linked.Part != 1 {
		t.Fatalf("Find a part: %+v", linked)
	}
	if got := hooks.Remotes(sent); got != nil {
		t.Fatalf("another link's Remotes: %+v", got)
	}
	for _, record := range []struct {
		id     apron.LogID
		remote RemoteMessage
	}{
		{sent, RemoteMessage{Room: "#a", Message: "1"}}, // another message's
		{sent, RemoteMessage{Room: "#a"}},               // no ID
		{12345, RemoteMessage{Room: "#a", Message: "x"}},
		{sent, RemoteMessage{Room: "#a", Message: "y", Part: -1}},
		{sent, RemoteMessage{Room: "#a", Message: "y", Kind: "thumbnail"}},
	} {
		if err := irc.Record(ctx, record.id, record.remote); err == nil {
			t.Errorf("Record %v %+v", record.id, record.remote)
		}
	}

	// Edits and deletions follow the author's rules: only alice saves
	// hers, and an edit may not name another message's remote ID.
	if err := bob.Edit(ctx, id, "hijacked"); !errors.Is(err, ErrDenied) {
		t.Fatalf("another's edit: %v", err)
	}
	if err := bob.Delete(ctx, id); !errors.Is(err, ErrDenied) {
		t.Fatalf("another's deletion: %v", err)
	}
	if err := alice.Edit(ctx, id, "one, again", WithRemote(remote.Ext{RoomID: "#b", MessageID: "1"})); !errors.Is(err, ErrInvalidParams) {
		t.Fatalf("an edit naming another message's ID: %v", err)
	}
	if err := alice.Edit(ctx, id, "one, edited", WithRemote(remote.Ext{MessageID: "1b"})); err != nil {
		t.Fatal(err)
	}
	if m := messageNamed(t, ctx, alice, "general", id); m.Body.Text != "one, edited" || !remoteOfExt(m.Ext).Equal(remote.Ext{Server: ircAddress, UserID: "alice", RoomID: "#a", MessageID: "1b"}) {
		t.Fatalf("the edit: %+v %s", m, m.Ext["remote"])
	}
	if linked, ok := irc.Find("#a", "1b"); !ok || linked.MessageID != id || linked.Kind != RemoteEdit {
		t.Fatalf("the edit's new ID is not indexed as the edit's: %+v", linked)
	}
	if err := alice.Delete(ctx, id); err != nil {
		t.Fatal(err)
	}
	if linked, ok := irc.Find("#a", "1"); !ok || !linked.Deleted || linked.MessageID != id {
		t.Fatalf("Find a deleted message: %+v, %v", linked, ok)
	}
	// The tombstone has no ext, remote neither (§4.13), while the index
	// keeps the message's IDs on the network: Find finds it by each.
	if m := messageNamed(t, ctx, alice, "general", id); !m.Deleted || len(m.Ext) != 0 {
		t.Fatalf("the tombstone: %+v %s", m, m.Ext)
	}
	if linked, ok := irc.Find("#a", "1b"); !ok || !linked.Deleted || linked.MessageID != id {
		t.Fatalf("Find a deleted message by its later ID: %+v, %v", linked, ok)
	}
	if got := irc.Remotes(id); len(got) != 2 || got[0].Message != "1" || got[1].Message != "1b" {
		t.Fatalf("Remotes of a deleted message: %+v", got)
	}
	if again, err := alice.Post(ctx, "general", "one", WithRemote(remote.Ext{RoomID: "#a", MessageID: "1"})); err != nil || again != id {
		t.Fatalf("a resend of a deleted message: %v, %v", again, err)
	}

	// The index survives a restart, and waits for the link to be bound.
	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if got := storedEntry(t, memory, "message", sent.String()); !strings.Contains(got, `"remotes":[{"link":"`+ircAddress+`","room":"#a","message":"p1"},{"link":"`+ircAddress+`","room":"#a","message":"p2","part":1},`) {
		t.Fatalf("stored %s", got)
	}
	// The record keeps the link that wrote it, for Event.Link.
	if got := storedEntry(t, memory, "record", other.String()); !strings.Contains(got, `"link":"`+ircAddress+`"`) {
		t.Fatalf("stored record %s", got)
	}
	hosts, links = map[string]*Host{}, map[string]*Link{}
	config = linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.Store = memory
	openServer(t, config, 10*time.Second)
	irc = links[ircAddress]
	if linked, ok := irc.Find("#a", "1"); !ok || !linked.Deleted || linked.MessageID != id {
		t.Fatalf("Find after a restart: %+v, %v", linked, ok)
	}
	if linked, ok := irc.Find("#a", "p1"); !ok || linked.MessageID != sent {
		t.Fatalf("Find a part after a restart: %+v, %v", linked, ok)
	}
}

// A link's Actors edit, delete, react, type, and upload as their users,
// with their rules; a backfilled post pushes nothing; and each record a
// link's act writes names the link.
func TestActorWrites(t *testing.T) {
	ctx := testContext(t)
	relay := newTestRelay(t)
	var events []Event
	var eventsMu sync.Mutex
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.AllowInsecurePush = true
	config.MaxUploadBytes = 64
	config.Extensions = append(config.Extensions, testExtension{"watch", func(r *Registrar) error {
		r.OnEvent(func(_ context.Context, e Event) {
			eventsMu.Lock()
			events = append(events, e)
			eventsMu.Unlock()
		})
		return nil
	}})
	app, httpServer := newTestServer(t, config)
	irc := links[ircAddress]
	guest := dialTestClient(t, httpServer)
	alice, err := irc.User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ada := addAccount(t, app, "ada")
	addPush(app, ada, pushRegistration{URL: relay.URL + "/ada", Triggers: defaultTriggers})

	// Reactions add to and take from alice's set.
	theirs := guest.reply(t, "message", map[string]any{"room_id": "general", "body": map[string]any{"text": "hi"}})["result"].(map[string]any)["message_id"].(string)
	target := logIDOf(theirs)
	for _, step := range []struct {
		emoji string
		on    bool
	}{{"👍", true}, {"❤️", true}, {"👍", true}, {"👍", false}, {"🎉", false}} {
		if err := alice.React(ctx, target, step.emoji, step.on); err != nil {
			t.Fatal(err)
		}
	}
	app.mu.RLock()
	set := slices.Clone(app.rooms.Message(theirs).Emojis(alice.UserID()))
	app.mu.RUnlock()
	if !slices.Equal(set, []string{"❤️"}) {
		t.Fatalf("alice's reactions: %v", set)
	}
	if err := alice.React(ctx, 999, "👍", true); !errors.Is(err, ErrInvalidParams) {
		t.Fatalf("a reaction to no message: %v", err)
	}

	// Typing is relayed to the room as alice's.
	guest.drain(t)
	if err := alice.Typing(ctx, "general", 3*time.Second); err != nil {
		t.Fatal(err)
	}
	typing := guest.readUntil(t, func(frame map[string]any) bool { return frame["method"] == "activity" })["params"].(map[string]any)
	if typing["from"].(map[string]any)["user_id"] != alice.UserID() || typing["typing"] != float64(3) {
		t.Fatalf("typing: %#v", typing)
	}

	// An upload is written in-process, with the server's limits.
	uploaded, err := alice.Post(ctx, "general", "", WithUpload("note.txt", "text/plain", strings.NewReader("hello")))
	if err != nil {
		t.Fatal(err)
	}
	m := messageNamed(t, ctx, alice, "general", uploaded)
	if len(m.Body.Embeds) != 1 || !strings.Contains(string(m.Body.Embeds[0]), `"url":`) || !strings.Contains(string(m.Body.Embeds[0]), `"title":"note.txt"`) {
		t.Fatalf("the upload: %s", m.Body.Embeds)
	}
	if _, err := alice.Post(ctx, "general", "big", WithUpload("", "", strings.NewReader(strings.Repeat("x", 100)))); err == nil || !strings.Contains(err.Error(), "limited to") {
		t.Fatalf("an upload over the limit: %v", err)
	}
	// An edit keeps the embeds, and may add one.
	if err := alice.Edit(ctx, uploaded, "with a note", WithUpload("", "text/plain", strings.NewReader("more"))); err != nil {
		t.Fatal(err)
	}
	if m := messageNamed(t, ctx, alice, "general", uploaded); m.Body.Text != "with a note" || len(m.Body.Embeds) != 2 {
		t.Fatalf("the edit: %+v", m.Body)
	}

	// A backfilled post pushes nothing; another pushes.
	if _, err := alice.Post(ctx, "general", "@ada old news", Mention("ada"), WithoutPush(), WithRemote(remote.Ext{RoomID: "#a", MessageID: "old", At: 1700000000000})); err != nil {
		t.Fatal(err)
	}
	if got := relay.pushes(t, app, guest); len(got) != 0 {
		t.Fatalf("a backfilled post pushed %d", len(got))
	}
	if _, err := alice.Post(ctx, "general", "@ada news", Mention("ada")); err != nil {
		t.Fatal(err)
	}
	if got := relay.pushes(t, app, guest); len(got) != 1 {
		t.Fatalf("a post pushed %d", len(got))
	}
	// at is a time in log_id form (§2.1), a string.
	linked, _ := irc.Find("#a", "old")
	if m := messageNamed(t, ctx, alice, "general", linked.MessageID); remoteOfExt(m.Ext).At != 1700000000000 || !strings.Contains(string(m.Ext["remote"]), `"at":"1700000000000"`) {
		t.Fatalf("the original time is not kept: %s", m.Ext["remote"])
	}
	// An at that is no log_id is left out, and the rest of remote kept,
	// but links, which only the server writes, on rooms.
	if _, err := alice.Call(ctx, "message", map[string]any{"room_id": "general", "body": map[string]any{"text": "a number"}, "ext": map[string]any{"remote": map[string]any{"room_id": "#a", "message_id": "number", "at": 1700000000000, "links": []string{"https://evil.example"}}}}); err != nil {
		t.Fatal(err)
	}
	if linked, ok := irc.Find("#a", "number"); !ok || !remoteOfExt(messageNamed(t, ctx, alice, "general", linked.MessageID).Ext).Equal(remote.Ext{Server: ircAddress, UserID: "alice", RoomID: "#a", MessageID: "number"}) {
		t.Fatalf("a remote with an at that is a number: %+v, %v", linked, ok)
	}

	// Each record alice's acts wrote names the link, and no other.
	if err := app.settle(ctx); err != nil {
		t.Fatal(err)
	}
	eventsMu.Lock()
	defer eventsMu.Unlock()
	kinds := map[EventKind]int{}
	for _, e := range events {
		mine := strings.Contains(string(e.Record), alice.UserID())
		switch {
		case mine && e.Link != ircAddress:
			t.Errorf("alice's %s record names link %q", e.Kind, e.Link)
		case !mine && e.Link != "":
			t.Errorf("a record of no link's names %q: %s", e.Link, e.Record)
		case mine && e.Link == ircAddress:
			kinds[e.Kind]++
		}
	}
	if kinds[EventMessage] == 0 || kinds[EventReactions] == 0 || kinds[EventMembership] == 0 {
		t.Fatalf("the link's records: %v", kinds)
	}
}

// A link acts only in its rooms, each the way its direction says, and by
// a person's grant only in those they granted. Another room it sees is
// denied with ext:remote's not_joined; one it does not see, or that does
// not exist, is invalid_params without it, as an unknown room is (§1.1);
// the wrong direction, or a room the person did not grant, is denied
// without it. Its options change at run time.
func TestLinkScope(t *testing.T) {
	ctx := testContext(t)
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.WebAuthn = testWebAuthn(t)
	config.Delegation = []string{"irc"}
	_, httpServer := newTestServer(t, config)
	irc := links[ircAddress]
	alice, err := irc.User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ada, adaID := passkeyAccount(t, httpServer)
	in, out, elsewhere := newRoomAs(t, ada, "In"), newRoomAs(t, ada, "Out"), newRoomAs(t, ada, "Elsewhere")
	options := generalLink
	options.Rooms = []LinkRoom{{Room: "general", Remote: "#general", Direction: LinkBoth}, {Room: in, Remote: "#in", Direction: LinkIn}, {Room: out, Remote: "#out", Direction: LinkOut}}
	if again, err := hosts["irc"].Remote(ircAddress, options); err != nil || again != irc {
		t.Fatalf("binding again: %v, %v", again, err)
	}
	if _, err := hosts["irc"].Remote(ircAddress, LinkOptions{Rooms: []LinkRoom{{Room: "nowhere", Remote: "#nowhere", Direction: LinkBoth}}}); err == nil {
		t.Fatal("a link to no room")
	}
	if got := irc.Options().Rooms[1]; got != (LinkRoom{Room: in, Remote: "#in", Direction: LinkIn}) {
		t.Fatalf("Options: %+v", got)
	}

	if _, err := alice.Post(ctx, in, "in"); err != nil {
		t.Fatal(err)
	}
	hidden := ada.reply(t, "room_set", map[string]any{"title": "Hidden", "private": true})["result"].(map[string]any)["room_id"].(string)
	for what, err := range map[string]error{
		"a post elsewhere": func() error { _, err := alice.Post(ctx, elsewhere, "x"); return err }(),
		"a join elsewhere": alice.Join(ctx, elsewhere),
		"typing elsewhere": alice.Typing(ctx, elsewhere, time.Second),
	} {
		if !errors.Is(err, ErrDenied) || remoteErrorData(err) != "not_joined" {
			t.Errorf("%s: %v", what, err)
		}
	}
	for what, err := range map[string]error{
		"a post in an out room": func() error { _, err := alice.Post(ctx, out, "out"); return err }(),
		"history of an in room": func() error { _, err := alice.History(ctx, in, HistoryOptions{}); return err }(),
	} {
		if !errors.Is(err, ErrDenied) || remoteErrorData(err) != "" {
			t.Errorf("%s: %v", what, err)
		}
	}
	for what, err := range map[string]error{
		"a post in no room":        func() error { _, err := alice.Post(ctx, "1700000000000", "x"); return err }(),
		"a post in a hidden room":  func() error { _, err := alice.Post(ctx, hidden, "x"); return err }(),
		"a join of a hidden room":  alice.Join(ctx, hidden),
		"history of a hidden room": func() error { _, err := alice.History(ctx, hidden, HistoryOptions{}); return err }(),
		"typing in a hidden room":  alice.Typing(ctx, hidden, time.Second),
		"history of no room":       func() error { _, err := alice.History(ctx, "nowhere", HistoryOptions{}); return err }(),
	} {
		if !errors.Is(err, ErrInvalidParams) || remoteErrorData(err) != "" {
			t.Errorf("%s: %v", what, err)
		}
	}
	if _, err := alice.History(ctx, out, HistoryOptions{}); err != nil {
		t.Fatalf("history of an out room: %v", err)
	}
	if _, err := alice.Call(ctx, "room_list", map[string]any{}); !errors.Is(err, ErrDenied) {
		t.Fatalf("room_list: %v", err)
	}
	// A message is recorded in a room of the link's, of either direction,
	// such as one posted from several of the network's, and in no other.
	native := ada.reply(t, "message", map[string]any{"room_id": in, "body": map[string]any{"text": "here"}})["result"].(map[string]any)["message_id"].(string)
	if err := irc.Record(ctx, logIDOf(native), RemoteMessage{Room: "#in", Message: "9", Part: 1}); err != nil {
		t.Fatalf("recording a message of a room the link brings in: %v", err)
	}
	outside := ada.reply(t, "message", map[string]any{"room_id": elsewhere, "body": map[string]any{"text": "here"}})["result"].(map[string]any)["message_id"].(string)
	if err := irc.Record(ctx, logIDOf(outside), RemoteMessage{Room: "#in", Message: "10"}); err == nil {
		t.Fatal("recorded a message of a room that is not the link's")
	}

	// The consent names the rooms, and the grant covers them alone.
	text := privateReply(t, ada, "/delegate "+ircAddress)
	for _, want := range []string{"General (`general`)", "In (`" + in + "`), where it only writes", "Out (`" + out + "`), where it only reads"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the consent does not name %s: %s", want, text)
		}
	}
	puppet, err := irc.Actor(ctx, adaID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := puppet.Post(ctx, in, "as ada"); err != nil {
		t.Fatal(err)
	}
	options.Rooms = append(options.Rooms, LinkRoom{Room: elsewhere, Remote: "#elsewhere", Direction: LinkBoth})
	if _, err := hosts["irc"].Remote(ircAddress, options); err != nil {
		t.Fatal(err)
	}
	if _, err := alice.Post(ctx, elsewhere, "now it may"); err != nil {
		t.Fatal(err)
	}
	if _, err := puppet.Post(ctx, elsewhere, "not as ada"); !errors.Is(err, ErrDenied) || remoteErrorData(err) != "" {
		t.Fatalf("a room ada did not grant: %v", err)
	}
	// Ada sees her private room, which is not the link's.
	if _, err := puppet.Post(ctx, hidden, "not as ada"); !errors.Is(err, ErrDenied) || remoteErrorData(err) != "not_joined" {
		t.Fatalf("a room ada sees outside the link's: %v", err)
	}
	// The link asks again for the room ada did not grant.
	if err := irc.RequestDelegation(ctx, adaID, "general", "a new room"); err != nil {
		t.Fatal(err)
	}
	asked := ada.readUntil(t, isPrivateNotice)["params"].(map[string]any)
	if text := asked["body"].(map[string]any)["text"].(string); !strings.Contains(text, "Elsewhere (`"+elsewhere+"`)") {
		t.Fatalf("the ask: %s", text)
	}
	runLine(t, ada, "/delegate "+ircAddress)
	if _, err := puppet.Post(ctx, elsewhere, "as ada"); err != nil {
		t.Fatal(err)
	}
}

// isPrivateNotice reports whether frame is a ~private notice.
func isPrivateNotice(frame map[string]any) bool {
	params, _ := frame["params"].(map[string]any)
	from, _ := params["from"].(map[string]any)
	return frame["method"] == "message" && from["user_id"] == "~private"
}

// newRoomAs makes a public room titled title as c, and returns its
// room_id.
func newRoomAs(t *testing.T, c *testClient, title string) string {
	t.Helper()
	reply := c.reply(t, "room_set", map[string]any{"title": title})
	result, ok := reply["result"].(map[string]any)
	if !ok {
		t.Fatalf("room_set: %#v", reply)
	}
	return result["room_id"].(string)
}

// Links are bound at run time too, and not stored: what the server keeps
// for one waits for it to be bound again after a restart. Its limit on
// new messages is across its users.
func TestRuntimeLinks(t *testing.T) {
	ctx := testContext(t)
	memory := store.NewMemory()
	hosts := map[string]*Host{}
	config := hostsConfig(hosts, "irc", "other")
	config.Store = memory
	app := openServer(t, config, 10*time.Second)
	irc, err := hosts["irc"].Remote(ircAddress, generalLink)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hosts["other"].Remote(ircAddress, generalLink); err == nil {
		t.Fatal("another extension bound the link")
	}
	alice, err := irc.User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	id, err := alice.Post(ctx, "general", "hi", WithRemote(remote.Ext{RoomID: "#a", MessageID: "1"}))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	hosts = map[string]*Host{}
	config = hostsConfig(hosts, "irc")
	config.Store = memory
	app = openServer(t, config, 10*time.Second)
	app.mu.RLock()
	bound := app.links[ircAddress]
	app.mu.RUnlock()
	if bound != nil {
		t.Fatal("the link was stored")
	}
	if user, ok := hosts["irc"].User(alice.UserID()); !ok || user.Remote.Server != ircAddress {
		t.Fatalf("the remote user: %+v", user)
	}
	irc, err = hosts["irc"].Remote(ircAddress, generalLink)
	if err != nil {
		t.Fatal(err)
	}
	if linked, ok := irc.Find("#a", "1"); !ok || linked.MessageID != id {
		t.Fatal("the index did not wait for the link")
	}
	alice, err = irc.User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// Its limit on new messages is the link's, across its users.
	options := generalLink
	options.MessagesPerMinute = 2
	if _, err := hosts["irc"].Remote(ircAddress, options); err != nil {
		t.Fatal(err)
	}
	bob, err := irc.User(ctx, RemoteUserKey{ID: "bob"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i, actor := range []*Actor{alice, bob, alice} {
		_, err := actor.Post(ctx, "general", "hi")
		if limited := errors.Is(err, ErrRetryAfter); limited != (i == 2) {
			t.Fatalf("post %d: %v", i, err)
		}
	}
}

// Outbound sends a link only what its network shows, of its rooms, and
// not what its own acts wrote; OnTyping only with CapTyping.
func TestLinkCapabilities(t *testing.T) {
	ctx := testContext(t)
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}}, binding{"hooks", []string{hooksAddress}})
	var events []Event
	var eventsMu sync.Mutex
	config.Extensions = append(config.Extensions, testExtension{"watch", func(r *Registrar) error {
		r.OnEvent(func(_ context.Context, e Event) {
			eventsMu.Lock()
			events = append(events, e)
			eventsMu.Unlock()
		})
		return nil
	}})
	app, httpServer := newTestServer(t, config)
	irc, hooks := links[ircAddress], links[hooksAddress]
	if _, err := hosts["irc"].Remote(ircAddress, LinkOptions{Rooms: generalLink.Rooms, Capabilities: CapEdits}); err != nil {
		t.Fatal(err)
	}
	typed := map[string]chan Typing{ircAddress: make(chan Typing, 8), hooksAddress: make(chan Typing, 8)}
	for _, l := range []*Link{irc, hooks} {
		l.OnTyping(func(_ context.Context, t Typing) { typed[l.Address()] <- t })
	}
	guest := dialTestClient(t, httpServer)
	alice, err := irc.User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	carol, err := hooks.User(ctx, RemoteUserKey{ID: "carol"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	id := guest.reply(t, "message", map[string]any{"room_id": "general", "body": map[string]any{"text": "new"}})["result"].(map[string]any)["message_id"].(string)
	guest.reply(t, "message", map[string]any{"message_id": id, "room_id": "general", "body": map[string]any{"text": "edited"}})
	guest.reply(t, "reactions", map[string]any{"message_id": id, "emojis": []any{"👍"}})
	other := newRoomAs(t, guest, "Other")
	guest.reply(t, "message", map[string]any{"room_id": other, "body": map[string]any{"text": "elsewhere"}})
	if _, err := alice.Post(ctx, "general", "from irc"); err != nil {
		t.Fatal(err)
	}
	if _, err := carol.Post(ctx, "general", "from hooks"); err != nil {
		t.Fatal(err)
	}
	if err := app.settle(ctx); err != nil {
		t.Fatal(err)
	}
	eventsMu.Lock()
	var toIRC, toHooks []string
	for _, e := range events {
		if len(irc.Outbound(e)) > 0 {
			m, _ := DecodeMessage(e)
			toIRC = append(toIRC, string(e.Kind)+" "+m.Body.Text)
		}
		if len(hooks.Outbound(e)) > 0 {
			m, _ := DecodeMessage(e)
			toHooks = append(toHooks, string(e.Kind)+" "+m.Body.Text)
		}
	}
	eventsMu.Unlock()
	if want := []string{"message new", "message edited", "message from hooks"}; !slices.Equal(toIRC, want) {
		t.Errorf("to irc, with edits alone: %q, want %q", toIRC, want)
	}
	// The guest's join, and alice's, which her post made, but not carol's.
	if want := []string{"membership ", "message new", "message edited", "reactions ", "membership ", "message from irc"}; !slices.Equal(toHooks, want) {
		t.Errorf("to hooks, with every capability: %q, want %q", toHooks, want)
	}
	// A deletion goes out only with CapDeletes, which CapEdits does not
	// imply.
	eventsMu.Lock()
	events = nil
	eventsMu.Unlock()
	guest.reply(t, "message", map[string]any{"message_id": id, "room_id": "general", "deleted": true})
	if err := app.settle(ctx); err != nil {
		t.Fatal(err)
	}
	eventsMu.Lock()
	var deletions int
	for _, e := range events {
		if m, ok := DecodeMessage(e); ok && m.Deleted {
			deletions++
			if len(irc.Outbound(e)) > 0 || !slices.Equal(hooks.Outbound(e), []string{"#general"}) {
				t.Errorf("the deletion goes out to irc %q, to hooks %q", irc.Outbound(e), hooks.Outbound(e))
			}
		}
	}
	eventsMu.Unlock()
	if deletions != 1 {
		t.Errorf("%d deletions", deletions)
	}

	// Typing goes to the links that show it, but the typist's own.
	guest.write(t, map[string]any{"method": "activity", "params": map[string]any{"room_id": "general", "typing": 5}})
	if err := carol.Typing(ctx, "general", time.Second); err != nil {
		t.Fatal(err)
	}
	if got := <-typed[hooksAddress]; got != (Typing{RoomID: "general", UserID: guest.userID, For: 5 * time.Second}) {
		t.Fatalf("hooks was sent %+v", got)
	}
	select {
	case got := <-typed[hooksAddress]:
		t.Fatalf("hooks was sent its own typing: %+v", got)
	case got := <-typed[ircAddress]:
		t.Fatalf("irc, without CapTyping, was sent %+v", got)
	case <-time.After(50 * time.Millisecond):
	}
}

// A remote user's first write in a room of its link's joins it, also
// after it left, but not after another removed it, until someone adds it
// again; a person's account is never joined on their behalf. Its
// messages ping only the room's members.
func TestRemoteUsersJoinOnWrite(t *testing.T) {
	ctx := testContext(t)
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.WebAuthn = testWebAuthn(t)
	config.Delegation = []string{"irc"}
	app, httpServer := newTestServer(t, config)
	irc := links[ircAddress]
	owner := dialTestClient(t, httpServer)
	room := newRoomAs(t, owner, "Ops")
	options := generalLink
	options.Rooms = []LinkRoom{{Room: "general", Remote: "#general", Direction: LinkBoth}, {Room: room, Remote: "#ops", Direction: LinkBoth}}
	if _, err := hosts["irc"].Remote(ircAddress, options); err != nil {
		t.Fatal(err)
	}
	alice, err := irc.User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	member := func() bool {
		app.mu.RLock()
		defer app.mu.RUnlock()
		return app.rooms.Get(room).Member(alice.UserID()) != nil
	}
	id, err := alice.Post(ctx, room, "first")
	if err != nil || !member() {
		t.Fatalf("the first post: %v, member %v", err, member())
	}
	if _, err := alice.Call(ctx, "room_leave", map[string]any{"room_id": room}); err != nil || member() {
		t.Fatalf("leave: %v", err)
	}
	if err := alice.React(ctx, id, "👍", true); err != nil || !member() {
		t.Fatalf("a reaction after leaving: %v, member %v", err, member())
	}
	// The room's creator removes alice: her writes there are refused, and
	// she joins only when someone adds her.
	if reply := owner.reply(t, "room_leave", map[string]any{"room_id": room, "user_id": alice.UserID()}); reply["result"] == nil {
		t.Fatalf("removing alice: %#v", reply)
	}
	for what, err := range map[string]error{
		"a post": func() error { _, err := alice.Post(ctx, room, "back"); return err }(),
		"a join": alice.Join(ctx, room),
	} {
		if !errors.Is(err, ErrDenied) || remoteErrorData(err) != "removed" || member() {
			t.Fatalf("%s after removal: %v", what, err)
		}
	}
	if reply := owner.reply(t, "room_join", map[string]any{"room_id": room, "user_id": alice.UserID()}); reply["result"] == nil || !member() {
		t.Fatalf("adding alice: %#v", reply)
	}
	if _, err := alice.Post(ctx, room, "back"); err != nil {
		t.Fatal(err)
	}

	// The person's account posts without joining.
	ada, adaID := passkeyAccount(t, httpServer)
	runLine(t, ada, "/delegate "+ircAddress)
	puppet, err := irc.Actor(ctx, adaID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := puppet.Post(ctx, room, "as ada"); err != nil {
		t.Fatal(err)
	}
	app.mu.RLock()
	joined := app.rooms.Get(room).Member(adaID) != nil
	app.mu.RUnlock()
	if joined {
		t.Fatal("ada was joined on her behalf")
	}

	// A link's message pings only the room's members: not ada, who sees
	// the room, and has not joined it.
	pinged, err := alice.Post(ctx, room, "@ada @owner", Mention(adaID, owner.userID))
	if err != nil {
		t.Fatal(err)
	}
	if m := messageNamed(t, ctx, alice, room, pinged); !slices.Equal(m.Body.Mentions, []string{owner.userID}) {
		t.Fatalf("mentions %v", m.Body.Mentions)
	}
}

// An ask to delegate to a person with no connection open waits, across a
// restart, for their next sign-in; one ask waits for each link; a person
// who granted the link is not asked.
func TestDelegationAsks(t *testing.T) {
	ctx := testContext(t)
	memory := store.NewMemory()
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.Store = memory
	config.WebAuthn = testWebAuthn(t)
	config.Delegation = []string{"irc"}
	app, httpServer := newTestServer(t, config)
	c, _ := dialOrigin(t, httpServer, testPasskeyOrigin)
	registered := registerTestPasskey(t, c, newTestAuthenticator(t))
	token, _ := registered["token"].(string)
	bobID := registered["you"].(map[string]any)["user_id"].(string)
	if token == "" {
		t.Fatalf("no session token: %#v", registered)
	}
	_ = c.ws.Close(websocket.StatusNormalClosure, "away")
	waitDisconnected(t, app, bobID)
	for _, reason := range []string{"first", "You said the code as bob_irc."} {
		if err := links[ircAddress].RequestDelegation(ctx, bobID, "general", reason); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if got := storedEntry(t, memory, "user", bobID); !strings.Contains(got, `"asks":{"`+ircAddress+`":{"principal":"~ext:irc","room":"general","reason":"You said the code as bob_irc."`) {
		t.Fatalf("stored %s", got)
	}

	hosts, links = map[string]*Host{}, map[string]*Link{}
	config = linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.Store = memory
	config.WebAuthn = testWebAuthn(t)
	config.Delegation = []string{"irc"}
	app, httpServer = newTestServer(t, config)
	resumed, _ := dialOrigin(t, httpServer, testPasskeyOrigin)
	resumed.result(t, "auth", "resume", map[string]any{"scheme": "token", "token": token})
	asked := resumed.readUntil(t, isPrivateNotice)["params"].(map[string]any)
	if text := asked["body"].(map[string]any)["text"].(string); !strings.Contains(text, "> You said the code as bob_irc.") || strings.Contains(text, "> first") || !strings.Contains(text, "`/delegate "+ircAddress+"`") {
		t.Fatalf("the ask: %s", text)
	}
	app.mu.RLock()
	waiting := len(app.users.Get(bobID).Asks)
	app.mu.RUnlock()
	if waiting != 0 {
		t.Fatal("the ask still waits once sent")
	}
	// Once granted, the link is not asked again.
	runLine(t, resumed, "/delegate "+ircAddress)
	resumed.drain(t)
	if err := links[ircAddress].RequestDelegation(ctx, bobID, "general", "again"); err != nil {
		t.Fatal(err)
	}
	if frames := resumed.drain(t); len(frames) != 0 {
		t.Fatalf("asked once granted: %#v", frames)
	}
}

// newRoom makes a public room titled title as the Actor's user, and
// returns its room_id.
func newRoom(t *testing.T, ctx context.Context, a *Actor, title string) string {
	t.Helper()
	result, err := callResult[apron.RoomSetResult](ctx, a.send, "room_set", map[string]any{"title": title})
	if err != nil {
		t.Fatal(err)
	}
	return result.RoomID
}

// FollowBy keeps a place for each partition: an event its function
// cannot handle yet holds up only its partition, and after a restart each
// partition gets what it had not handled, and nothing it had. An event
// goes to each of its partitions, which fn is told.
func TestFollowBy(t *testing.T) {
	ctx := testContext(t)
	memory := store.NewMemory()
	var stuck sync.Map // room_id -> true while its events fail
	handled, every := make(chan string, 64), make(chan string, 64)
	var bot *Bot
	open := func() *Server {
		config := extensionConfig(testExtension{"follower", func(r *Registrar) error {
			var err error
			bot, err = r.Bot("follower", BotOptions{})
			r.FollowBy(func(e Event) []string {
				if e.Kind != EventMessage {
					return nil
				}
				return []string{e.Rooms[0], "every", "", e.Rooms[0]}
			}, func(_ context.Context, partition string, e Event) error {
				m, _ := DecodeMessage(e)
				if partition == "every" {
					every <- m.Body.Text
					return nil
				}
				if partition != e.Rooms[0] {
					return SkipEvent(fmt.Errorf("partition %q of an event of %s", partition, e.Rooms[0]))
				}
				if _, ok := stuck.Load(e.Rooms[0]); ok {
					return errors.New("stuck")
				}
				handled <- m.Body.Text
				return nil
			})
			return err
		}})
		config.Store = memory
		return openServer(t, config, 10*time.Second)
	}
	app := open()
	room := newRoom(t, ctx, bot.Actor, "Stuck")
	stuck.Store(room, true)
	for _, post := range []struct{ room, text string }{{room, "s1"}, {"general", "g1"}, {room, "s2"}, {"general", "g2"}} {
		if _, err := bot.Post(ctx, post.room, post.text); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []string{"g1", "g2"} {
		if got := <-handled; got != want {
			t.Fatalf("handled %q, want %q", got, want)
		}
	}
	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	stuck.Delete(room)
	app = open()
	if _, err := bot.Post(ctx, "general", "g3"); err != nil {
		t.Fatal(err)
	}
	if err := app.settle(ctx); err != nil {
		t.Fatal(err)
	}
	close(handled)
	var got []string
	for text := range handled {
		got = append(got, text)
	}
	slices.Sort(got)
	if want := []string{"g3", "s1", "s2"}; !slices.Equal(got, want) {
		t.Fatalf("after the restart: %q, want %q", got, want)
	}
	close(every)
	got = nil
	for text := range every {
		got = append(got, text)
	}
	if want := []string{"s1", "g1", "s2", "g2", "g3"}; !slices.Equal(got, want) {
		t.Fatalf("the partition of every event: %q, want %q", got, want)
	}
}

// A post, and its edit, that a later deletion redacted are Redacted when
// they are read again, live or after a restart, which derives it again,
// and Link.Outbound sends them nowhere: a bridge's FollowBy that had not
// handled them is handed the deletion alone, and its partition function
// sees the earlier records as tombstones, Redacted. What was read before
// the deletion is not.
func TestRedactedEvents(t *testing.T) {
	ctx := testContext(t)
	memory := store.NewMemory()
	var stuck atomic.Bool
	type seen struct {
		logID    apron.LogID
		redacted bool
		deleted  bool
		out      int
	}
	var mu sync.Mutex
	var partitioned, handled []seen
	var bot *Bot
	var link *Link
	open := func() *Server {
		config := extensionConfig(testExtension{"bridge", func(r *Registrar) error {
			var err error
			if link, err = r.Remote(ircAddress, generalLink); err != nil {
				return err
			}
			bot, err = r.Bot("bridge", BotOptions{})
			r.FollowBy(func(e Event) []string {
				out := link.Outbound(e)
				if m, ok := DecodeMessage(e); ok && e.Kind == EventMessage {
					mu.Lock()
					partitioned = append(partitioned, seen{e.LogID, e.Redacted, m.Deleted, len(out)})
					mu.Unlock()
				}
				return out
			}, func(_ context.Context, remote string, e Event) error {
				if stuck.Load() {
					return errors.New("stuck")
				}
				m, _ := DecodeMessage(e)
				mu.Lock()
				handled = append(handled, seen{e.LogID, e.Redacted, m.Deleted, len(link.Outbound(e))})
				mu.Unlock()
				if link.Moved(e, remote) {
					return SkipEvent(errors.New("a redacted event moved a message"))
				}
				return nil
			})
			return err
		}})
		config.Store = memory
		return openServer(t, config, 10*time.Second)
	}
	// read waits for FollowBy to read n of the message's events.
	read := func(n int) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			mu.Lock()
			got := len(partitioned)
			mu.Unlock()
			if got >= n {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("FollowBy read %d events, want %d", got, n)
			}
		}
	}
	app := open()
	stuck.Store(true)
	id, err := bot.Post(ctx, "general", "soon gone")
	if err != nil {
		t.Fatal(err)
	}
	read(1)
	if err := bot.Edit(ctx, id, "soon gone, edited"); err != nil {
		t.Fatal(err)
	}
	read(2)
	if err := bot.Delete(ctx, id); err != nil {
		t.Fatal(err)
	}
	read(3)
	if err := app.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	// Live: the records before the deletion are Redacted now.
	app.mu.RLock()
	var live []seen
	for _, r := range app.log.Records() {
		if e := eventOf(r); e.Kind == EventMessage {
			m, _ := DecodeMessage(e)
			if m.MessageID == id {
				live = append(live, seen{e.LogID, e.Redacted, m.Deleted, len(link.Outbound(e))})
			}
		}
	}
	app.mu.RUnlock()
	if len(live) != 3 {
		t.Fatalf("the message's events: %+v", live)
	}
	deletion := live[2].logID
	if want := []seen{{id, true, true, 0}, {live[1].logID, true, true, 0}, {deletion, false, true, 1}}; !slices.Equal(live, want) {
		t.Fatalf("the message's events read again: %+v, want %+v", live, want)
	}
	// Read before the deletion, the post and the edit went out.
	mu.Lock()
	before := slices.Clone(partitioned)
	partitioned = nil
	mu.Unlock()
	if want := []seen{{id, false, false, 1}, {live[1].logID, false, false, 1}, {deletion, false, true, 1}}; !slices.Equal(before, want) {
		t.Fatalf("the events as FollowBy read them first: %+v, want %+v", before, want)
	}
	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	// After a restart, FollowBy reads them again, as it handled none.
	stuck.Store(false)
	app = open()
	if err := app.settle(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(partitioned, live) {
		t.Fatalf("the events FollowBy read again: %+v, want %+v", partitioned, live)
	}
	if want := []seen{{deletion, false, true, 1}}; !slices.Equal(handled, want) {
		t.Fatalf("handed %+v, want %+v", handled, want)
	}
}

// Partitions behind share one reading of the log: with every partition
// held up past the budget, the events they let go of are read again
// once for all of them, not once for each, and what they keep in memory
// together stays within the budget and their shares. Each is handled
// once, in its partition's order.
func TestFollowByBehindTogether(t *testing.T) {
	ctx := testContext(t)
	defer func(budget, backlog, refill int) { followBudget, followBacklog, followRefill = budget, backlog, refill }(followBudget, followBacklog, followRefill)
	followBudget, followBacklog, followRefill = 8, 4, 2
	release := make(chan struct{})
	var calls atomic.Int64
	var handledMu sync.Mutex
	handled := make(map[string][]string)
	var host *Host
	var bot *Bot
	var followed atomic.Pointer[[]string]
	followed.Store(&[]string{})
	config := extensionConfig(testExtension{"follower", func(r *Registrar) error {
		var err error
		host = r.Host
		bot, err = r.Bot("follower", BotOptions{})
		r.FollowBy(func(e Event) []string {
			calls.Add(1)
			if e.Kind != EventMessage || !slices.Contains(*followed.Load(), e.Rooms[0]) {
				return nil
			}
			return []string{e.Rooms[0]}
		}, func(ctx context.Context, partition string, e Event) error {
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
			m, _ := DecodeMessage(e)
			handledMu.Lock()
			handled[partition] = append(handled[partition], m.Body.Text)
			handledMu.Unlock()
			return nil
		})
		return err
	}})
	app := openServer(t, config, 10*time.Second)
	const partitions, each = 10, 12
	var rooms []string
	for i := range partitions {
		rooms = append(rooms, newRoom(t, ctx, bot.Actor, fmt.Sprintf("Room %d", i)))
	}
	if err := app.settle(ctx); err != nil {
		t.Fatal(err)
	}
	followed.Store(&rooms)
	for i := range each {
		for _, room := range rooms {
			if _, err := bot.Post(ctx, room, fmt.Sprintf("%s %02d", room, i)); err != nil {
				t.Fatal(err)
			}
		}
	}
	f := host.partitioned
	app.mu.RLock()
	last := app.log.Last()
	app.mu.RUnlock()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		f.mu.Lock()
		done := f.read == last
		queued := f.queued
		f.mu.Unlock()
		// The budget, and a least share each past it.
		if limit := followBudget + followRefill*partitions; queued > limit {
			t.Fatalf("%d events kept in memory, past %d", queued, limit)
		}
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the log was not read")
		}
	}
	read := calls.Load()
	close(release)
	if err := app.settle(ctx); err != nil {
		t.Fatal(err)
	}
	for _, room := range rooms {
		var want []string
		for i := range each {
			want = append(want, fmt.Sprintf("%s %02d", room, i))
		}
		if got := handled[room]; !slices.Equal(got, want) {
			t.Fatalf("partition %s handled %q, want %q", room, got, want)
		}
	}
	// Read once more, and a little: the shares' ends are read again.
	if again := calls.Load() - read; again > 2*partitions*each {
		t.Fatalf("the log was read again %d times for %d events behind", again, partitions*each)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.queued != 0 || f.behind != 0 || len(f.pending.places) != 0 {
		t.Fatalf("after: queued %d, behind %d, pending %d", f.queued, f.behind, len(f.pending.places))
	}
}

// RetryEventAfter hands an event again after its delay, not after a
// failure's, and a FollowBy partition that waits for it holds up no
// other, nor a goroutine.
func TestRetryEventAfter(t *testing.T) {
	ctx := testContext(t)
	type try struct {
		partition, text string
		at              time.Time
	}
	tries := make(chan try, 64)
	var bot *Bot
	var host *Host
	config := extensionConfig(testExtension{"follower", func(r *Registrar) error {
		var err error
		host = r.Host
		bot, err = r.Bot("follower", BotOptions{})
		waited := map[string]bool{}
		var mu sync.Mutex
		r.FollowBy(func(e Event) []string {
			if e.Kind != EventMessage {
				return nil
			}
			return []string{e.Rooms[0]}
		}, func(_ context.Context, partition string, e Event) error {
			m, _ := DecodeMessage(e)
			tries <- try{partition, m.Body.Text, time.Now()}
			mu.Lock()
			defer mu.Unlock()
			if strings.HasPrefix(m.Body.Text, "wait") && !waited[m.Body.Text] {
				waited[m.Body.Text] = true
				return RetryEventAfter(200*time.Millisecond, errors.New("later"))
			}
			return nil
		})
		return err
	}})
	app := openServer(t, config, 10*time.Second)
	slow := newRoom(t, ctx, bot.Actor, "Slow")
	if err := app.settle(ctx); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for _, post := range []struct{ room, text string }{{slow, "wait 1"}, {slow, "after"}, {"general", "g1"}} {
		if _, err := bot.Post(ctx, post.room, post.text); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	var retried time.Time
	for len(got) < 4 {
		tr := <-tries
		got = append(got, tr.text)
		if tr.text == "wait 1" {
			retried = tr.at
		}
		if tr.text == "g1" && !retried.IsZero() {
			// The waiting partition holds no goroutine meanwhile.
			f := host.partitioned
			f.mu.Lock()
			p := f.places[slow]
			waiting := p != nil && p.waiting && !p.running
			f.mu.Unlock()
			if !waiting && retried.Sub(start) < 150*time.Millisecond {
				t.Fatal("the partition that waits is not waiting")
			}
		}
	}
	// The partitions' calls run at once, in no order between them: g1 may
	// be handed before wait 1 is first, but not after it is again, and
	// the slow room's events stay in order.
	slowRoom := slices.DeleteFunc(slices.Clone(got), func(text string) bool { return text == "g1" })
	if want := []string{"wait 1", "wait 1", "after"}; !slices.Equal(slowRoom, want) || slices.Index(got, "g1") > 1 {
		t.Fatalf("handed %q, want g1 before wait 1 is handed again, then after", got)
	}
	if d := retried.Sub(start); d < 200*time.Millisecond || d > 900*time.Millisecond {
		t.Fatalf("handed again after %v, want its delay of 200ms", d)
	}

	// OnEventFrom, single file: the delay, not a failure's second.
	seen := make(chan time.Time, 8)
	config = extensionConfig(testExtension{"from", func(r *Registrar) error {
		var err error
		bot, err = r.Bot("from", BotOptions{})
		first := true
		r.OnEventFrom(r.LastLogID(), func(_ context.Context, e Event) error {
			if m, ok := DecodeMessage(e); !ok || m.Body.Text != "retry" {
				return nil
			}
			seen <- time.Now()
			if first {
				first = false
				return RetryEventAfter(50*time.Millisecond, errors.New("later"))
			}
			return nil
		})
		return err
	}})
	app = openServer(t, config, 10*time.Second)
	if _, err := bot.Post(ctx, "general", "retry"); err != nil {
		t.Fatal(err)
	}
	if err := app.settle(ctx); err != nil {
		t.Fatal(err)
	}
	if first, again := <-seen, <-seen; again.Sub(first) < 50*time.Millisecond || again.Sub(first) > 800*time.Millisecond {
		t.Fatalf("handed again after %v, want 50ms", again.Sub(first))
	}
}

// Actor.React changes one emoji of the user's set on the server, under
// its lock: reactions made at once by the Actors of two links that act
// as a person all stay, and so does the set the person's own connection
// set before. (The person's own reactions request replaces their whole
// set, as §4.7 says: a client sends the set it knows.)
func TestReactIsAtomic(t *testing.T) {
	ctx := testContext(t)
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}}, binding{"hooks", []string{hooksAddress}})
	config.WebAuthn = testWebAuthn(t)
	config.Delegation = []string{"irc", "hooks"}
	app, httpServer := newTestServer(t, config)
	ada, adaID := passkeyAccount(t, httpServer)
	var actors []*Actor
	for _, address := range []string{ircAddress, hooksAddress} {
		runLine(t, ada, "/delegate "+address)
		actor, err := links[address].Actor(ctx, adaID)
		if err != nil {
			t.Fatal(err)
		}
		actors = append(actors, actor)
	}
	id := ada.reply(t, "message", map[string]any{"room_id": "general", "body": map[string]any{"text": "react"}})["result"].(map[string]any)["message_id"].(string)
	set := func() []string {
		app.mu.RLock()
		defer app.mu.RUnlock()
		return slices.Sorted(slices.Values(app.rooms.Message(id).Emojis(adaID)))
	}
	emojis := []string{"😀", "😃", "😄", "😁", "😆", "😅", "🤣", "😂", "🙂", "🙃", "😉", "😊", "😇", "🥰", "😍", "🤩"}
	for round := range 3 { // within the limit on changes (actionBurst)
		ada.reply(t, "reactions", map[string]any{"message_id": id, "emojis": []any{"⭐"}})
		var wg sync.WaitGroup
		errs := make(chan error, len(emojis))
		for i, emoji := range emojis {
			wg.Go(func() { errs <- actors[i%2].React(ctx, logIDOf(id), emoji, true) })
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		got := set()
		for _, emoji := range append(emojis, "⭐") {
			if !slices.Contains(got, emoji) {
				t.Fatalf("round %d: %s was lost: %v", round, emoji, got)
			}
		}
		// Taking each away leaves Ada's own.
		for i, emoji := range emojis {
			if err := actors[i%2].React(ctx, logIDOf(id), emoji, false); err != nil {
				t.Fatal(err)
			}
		}
		if got := set(); !slices.Equal(got, []string{"⭐"}) {
			t.Fatalf("round %d: once taken away: %v", round, got)
		}
		ada.reply(t, "reactions", map[string]any{"message_id": id, "emojis": []any{}})
	}
}

// A move out of a link's rooms goes out to the remote room of the room
// the message left, as a move away (Moved), so that the bridge deletes
// its copies there; a move in goes out to the room it moved to, as new;
// and a move from one of the link's rooms to another goes out to both.
func TestOutboundMoves(t *testing.T) {
	ctx := testContext(t)
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"hooks", []string{hooksAddress}})
	var events []Event
	var eventsMu sync.Mutex
	config.Extensions = append(config.Extensions, testExtension{"watch", func(r *Registrar) error {
		r.OnEvent(func(_ context.Context, e Event) {
			eventsMu.Lock()
			events = append(events, e)
			eventsMu.Unlock()
		})
		return nil
	}})
	app, httpServer := newTestServer(t, config)
	hooks := links[hooksAddress]
	guest := dialTestClient(t, httpServer)
	other := newRoomAs(t, guest, "Other")
	shared := newRoomAs(t, guest, "Shared")
	options := generalLink
	options.Rooms = append(options.Rooms, LinkRoom{Room: shared, Remote: "#shared", Direction: LinkBoth})
	if _, err := hosts["hooks"].Remote(hooksAddress, options); err != nil {
		t.Fatal(err)
	}
	id := guest.reply(t, "message", map[string]any{"room_id": "general", "body": map[string]any{"text": "moving"}})["result"].(map[string]any)["message_id"].(string)
	guest.reply(t, "message", map[string]any{"message_id": id, "room_id": other, "body": map[string]any{"text": "moved out"}})
	guest.reply(t, "message", map[string]any{"message_id": id, "room_id": other, "body": map[string]any{"text": "edited elsewhere"}})
	guest.reply(t, "message", map[string]any{"message_id": id, "room_id": "general", "body": map[string]any{"text": "moved back"}})
	guest.reply(t, "message", map[string]any{"message_id": id, "room_id": shared, "body": map[string]any{"text": "moved across"}})
	if err := app.settle(ctx); err != nil {
		t.Fatal(err)
	}
	eventsMu.Lock()
	defer eventsMu.Unlock()
	var got []string
	for _, e := range events {
		if rooms := hooks.Outbound(e); len(rooms) > 0 && e.Kind == EventMessage {
			m, _ := DecodeMessage(e)
			for _, room := range rooms {
				got = append(got, fmt.Sprintf("%s %s %v", room, m.Body.Text, hooks.Moved(e, room)))
			}
		}
	}
	// A move from one of the link's rooms to another is new in the one,
	// and gone from the other.
	want := []string{"#general moving false", "#general moved out true", "#general moved back false", "#shared moved across false", "#general moved across true"}
	if !slices.Equal(got, want) {
		t.Fatalf("sent %q, want %q", got, want)
	}
	// Message reads a message of a room the link sends out, and no other.
	if m, ok := hooks.Message(logIDOf(id)); !ok || m.Body.Text != "moved across" || m.RoomID != shared {
		t.Fatalf("Message = %+v, %v", m, ok)
	}
	elsewhere := guest.reply(t, "message", map[string]any{"room_id": other, "body": map[string]any{"text": "not sent"}})["result"].(map[string]any)["message_id"].(string)
	if _, ok := hooks.Message(logIDOf(elsewhere)); ok {
		t.Fatal("Message of a room the link does not send out")
	}
}

// A partition that falls behind keeps at most followBacklog of its
// events in memory, and reads the rest from the log again once it
// handled those: each is handled once, in order, while the others go on.
func TestFollowByBounded(t *testing.T) {
	ctx := testContext(t)
	defer func(n int) { followBacklog = n }(followBacklog)
	followBacklog = 4
	release := make(chan struct{})
	var stuckRoom atomic.Value
	stuckRoom.Store("")
	handled := make(chan string, 256)
	var host *Host
	var bot *Bot
	config := extensionConfig(testExtension{"follower", func(r *Registrar) error {
		var err error
		host = r.Host
		bot, err = r.Bot("follower", BotOptions{})
		r.FollowBy(func(e Event) []string {
			if e.Kind != EventMessage {
				return nil
			}
			return []string{e.Rooms[0]}
		}, func(ctx context.Context, _ string, e Event) error {
			if e.Rooms[0] == stuckRoom.Load() {
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			m, _ := DecodeMessage(e)
			handled <- m.Body.Text
			return nil
		})
		return err
	}})
	app := openServer(t, config, 10*time.Second)
	room := newRoom(t, ctx, bot.Actor, "Stuck")
	stuckRoom.Store(room)
	const n = 30
	var first apron.LogID
	for i := range n {
		id, err := bot.Post(ctx, room, fmt.Sprintf("s%02d", i))
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = id
		}
		if i%3 == 0 {
			if _, err := bot.Post(ctx, "general", fmt.Sprintf("g%02d", i)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i := 0; i < n; i += 3 {
		if got, want := <-handled, fmt.Sprintf("g%02d", i); got != want {
			t.Fatalf("handled %q, want %q", got, want)
		}
	}
	// The general room is handled, and the stuck one holds up to the
	// bound, once the read goroutine has read the whole log.
	f := host.partitioned
	app.mu.RLock()
	last := app.log.Last()
	app.mu.RUnlock()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		f.mu.Lock()
		p := f.places[room]
		done := f.read == last && p != nil && p.behind
		f.mu.Unlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the stuck partition is not behind")
		}
	}
	f.mu.Lock()
	if queued := len(f.places[room].queue); queued > followBacklog {
		t.Fatalf("%d events kept in memory, past the bound %d", queued, followBacklog)
	}
	f.mu.Unlock()
	// The floor a restart reads from is below what is unhandled.
	var floor int64
	if _, err := host.Store().Get(followCursorKey, &floor); err != nil || floor >= int64(first) {
		t.Fatalf("the floor %d, the first unhandled %d: %v", floor, first, err)
	}
	close(release)
	for i := range n {
		if got, want := <-handled, fmt.Sprintf("s%02d", i); got != want {
			t.Fatalf("handled %q, want %q", got, want)
		}
	}
	if err := app.settle(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-handled:
		t.Fatalf("handled %q again", got)
	default:
	}
}

// OnRevoke hears of each grant to the link that ends, by the person or
// by the extension, and of no other link's.
func TestOnRevoke(t *testing.T) {
	ctx := testContext(t)
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}}, binding{"hooks", []string{hooksAddress}})
	config.WebAuthn = testWebAuthn(t)
	config.Delegation = []string{"irc", "hooks"}
	_, httpServer := newTestServer(t, config)
	revoked := make(chan string, 8)
	links[ircAddress].OnRevoke(func(_ context.Context, userID string) { revoked <- userID })
	ada, adaID := passkeyAccount(t, httpServer)
	expect := func(want string) {
		t.Helper()
		select {
		case got := <-revoked:
			if got != want {
				t.Fatalf("revoked %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no revocation, want %q", want)
		}
	}
	runLine(t, ada, "/delegate "+ircAddress)
	runLine(t, ada, "/delegate "+hooksAddress)
	runLine(t, ada, "/undelegate "+hooksAddress)
	runLine(t, ada, "/undelegate "+ircAddress)
	expect(adaID)
	runLine(t, ada, "/delegate "+ircAddress)
	if err := links[ircAddress].Revoke(ctx, adaID); err != nil {
		t.Fatal(err)
	}
	expect(adaID)
	// A revocation of nothing is none.
	if err := links[ircAddress].Revoke(ctx, adaID); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-revoked:
		t.Fatalf("revoked %q again", got)
	case <-time.After(50 * time.Millisecond):
	}
}

// A link's rooms leave out their private threads, which not every member
// of the room sees: the link does not act there, nor sends them out, so
// nothing of them goes to the network.
func TestLinkPrivateThreads(t *testing.T) {
	ctx := testContext(t)
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.WebAuthn = testWebAuthn(t)
	config.Delegation = []string{"irc"}
	var events []Event
	var eventsMu sync.Mutex
	config.Extensions = append(config.Extensions, testExtension{"watch", func(r *Registrar) error {
		r.OnEvent(func(_ context.Context, e Event) {
			eventsMu.Lock()
			events = append(events, e)
			eventsMu.Unlock()
		})
		return nil
	}})
	app, httpServer := newTestServer(t, config)
	irc := links[ircAddress]
	alice, err := irc.User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ada, adaID := passkeyAccount(t, httpServer)
	open := ada.reply(t, "room_set", map[string]any{"parent_room_id": "general", "title": "Open"})["result"].(map[string]any)["room_id"].(string)
	aside := ada.reply(t, "room_set", map[string]any{"parent_room_id": "general", "title": "Aside", "private": true})["result"].(map[string]any)["room_id"].(string)
	deeper := ada.reply(t, "room_set", map[string]any{"parent_room_id": aside, "title": "Deeper"})["result"].(map[string]any)["room_id"].(string)

	if _, err := alice.Post(ctx, open, "in the open thread"); err != nil {
		t.Fatalf("a post in a thread every member sees: %v", err)
	}
	for _, room := range []string{aside, deeper} {
		if _, err := alice.Post(ctx, room, "x"); !errors.Is(err, ErrInvalidParams) || remoteErrorData(err) != "" {
			t.Errorf("a post in a private thread alice does not see: %v", err)
		}
	}
	runLine(t, ada, "/delegate "+ircAddress)
	puppet, err := irc.Actor(ctx, adaID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := puppet.Post(ctx, aside, "as ada"); !errors.Is(err, ErrDenied) || remoteErrorData(err) != "not_joined" {
		t.Fatalf("a post as ada in a private thread she sees: %v", err)
	}

	native := map[string]string{}
	for _, room := range []string{open, aside, deeper} {
		native[room] = ada.reply(t, "message", map[string]any{"room_id": room, "body": map[string]any{"text": "here"}})["result"].(map[string]any)["message_id"].(string)
	}
	if err := app.settle(ctx); err != nil {
		t.Fatal(err)
	}
	eventsMu.Lock()
	sent := map[string]bool{}
	for _, e := range events {
		if e.Kind != EventMessage || len(e.Rooms) == 0 {
			continue
		}
		if m, _ := DecodeMessage(e); len(irc.Outbound(e)) > 0 {
			sent[m.RoomID] = true
		}
	}
	eventsMu.Unlock()
	if !sent[open] || sent[aside] || sent[deeper] {
		t.Fatalf("sent out of %v; open %s, aside %s, deeper %s", sent, open, aside, deeper)
	}
	if _, ok := irc.Message(logIDOf(native[aside])); ok {
		t.Fatal("Message of a private thread")
	}
	if err := irc.Record(ctx, logIDOf(native[deeper]), RemoteMessage{Room: "#general", Message: "9"}); err == nil {
		t.Fatal("recorded a message of a private thread")
	}
}

// A room that leaves a link's rooms, when the extension binds it again
// with other options, its remote users leave, with its threads, as they
// would leave themselves, not as removals: the link brings them back
// with their next write once the room is its again. A room above one of
// the link's, which they joined to see it, they keep.
func TestLinkRoomsShrink(t *testing.T) {
	ctx := testContext(t)
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.WebAuthn = testWebAuthn(t)
	app, httpServer := newTestServer(t, config)
	irc := links[ircAddress]
	alice, err := irc.User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ada, _ := passkeyAccount(t, httpServer)
	thread := ada.reply(t, "room_set", map[string]any{"parent_room_id": "general", "title": "Thread"})["result"].(map[string]any)["room_id"].(string)
	outer := ada.reply(t, "room_set", map[string]any{"title": "Outer", "private": true})["result"].(map[string]any)["room_id"].(string)
	inner := ada.reply(t, "room_set", map[string]any{"parent_room_id": outer, "title": "Inner"})["result"].(map[string]any)["room_id"].(string)
	options := generalLink
	options.Rooms = []LinkRoom{{Room: "general", Remote: "#general", Direction: LinkBoth}, {Room: inner, Remote: "#inner", Direction: LinkBoth}}
	if _, err := hosts["irc"].Remote(ircAddress, options); err != nil {
		t.Fatal(err)
	}
	for _, room := range []string{"general", thread, inner} {
		if _, err := alice.Post(ctx, room, "hi"); err != nil {
			t.Fatalf("a post in %s: %v", room, err)
		}
	}
	member := func(room string) bool {
		app.mu.RLock()
		defer app.mu.RUnlock()
		return app.rooms.Get(room).Member(alice.UserID()) != nil
	}
	for _, room := range []string{"general", thread, outer, inner} {
		if !member(room) {
			t.Fatalf("alice is not in %s", room)
		}
	}

	options.Rooms = []LinkRoom{{Room: inner, Remote: "#inner", Direction: LinkBoth}}
	if _, err := hosts["irc"].Remote(ircAddress, options); err != nil {
		t.Fatal(err)
	}
	if member("general") || member(thread) {
		t.Fatal("alice stays in a room that is no longer the link's")
	}
	if !member(outer) || !member(inner) {
		t.Fatal("alice left a room of the link's, or the room above it")
	}
	app.mu.RLock()
	removed := app.users.Get(alice.UserID()).Removed
	app.mu.RUnlock()
	if len(removed) != 0 {
		t.Fatalf("alice left as removed from %v", removed)
	}
	if _, err := alice.Post(ctx, "general", "gone"); remoteErrorData(err) != "not_joined" {
		t.Fatalf("a post in a room no longer the link's: %v", err)
	}

	// The room is the link's again: alice's next write brings her back.
	options.Rooms = append(options.Rooms, LinkRoom{Room: "general", Remote: "#general", Direction: LinkBoth})
	if _, err := hosts["irc"].Remote(ircAddress, options); err != nil {
		t.Fatal(err)
	}
	if _, err := alice.Post(ctx, thread, "back"); err != nil || !member(thread) {
		t.Fatalf("back in the thread: %v", err)
	}
}

// Link.Find is safe to call at once from several goroutines, as a bridge
// does from its network's side and its outbound side (go test -race).
func TestFindConcurrent(t *testing.T) {
	ctx := testContext(t)
	hosts, links := map[string]*Host{}, map[string]*Link{}
	openServer(t, linksConfig(hosts, links, binding{"irc", []string{ircAddress}}), 10*time.Second)
	irc := links[ircAddress]
	alice, err := irc.User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 8 {
		if _, err := alice.Post(ctx, "general", "one", WithRemote(remote.Ext{RoomID: "#a", MessageID: strconv.Itoa(i)})); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for i := range 8 {
				if _, ok := irc.Find("#a", strconv.Itoa(i)); !ok {
					t.Errorf("Find %d: not found", i)
				}
			}
		})
	}
	wg.Wait()
}

// A link's rooms map one room here to one remote room: two of the same
// room, or of the same remote room, are refused, as are rooms without a
// remote room or a direction. A record of the link's act names the remote
// room it was for (Event.LinkRoom), which Outbound does not send it back
// to: once its room here goes out to another remote room, it goes out
// there, unless it is from the link's network (ext.remote), which goes
// back to none. A resend in another room here is no resend, but a copy
// there.
func TestLinkRooms(t *testing.T) {
	ctx := testContext(t)
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	var events []Event
	var eventsMu sync.Mutex
	config.Extensions = append(config.Extensions, testExtension{"watch", func(r *Registrar) error {
		r.OnEvent(func(_ context.Context, e Event) {
			eventsMu.Lock()
			events = append(events, e)
			eventsMu.Unlock()
		})
		return nil
	}})
	app, httpServer := newTestServer(t, config)
	irc := links[ircAddress]
	ada := dialTestClient(t, httpServer)
	other := newRoomAs(t, ada, "Other")
	for _, rooms := range [][]LinkRoom{
		{{Room: "general", Remote: "#a", Direction: LinkBoth}, {Room: "general", Remote: "#b", Direction: LinkBoth}},
		{{Room: "general", Remote: "#a", Direction: LinkBoth}, {Room: other, Remote: "#a", Direction: LinkBoth}},
		{{Room: "general", Direction: LinkBoth}},
		{{Room: "general", Remote: "#a"}},
		{{Room: "general", Remote: "#a", Direction: 4}},
	} {
		if _, err := hosts["irc"].Remote(ircAddress, LinkOptions{Rooms: rooms}); err == nil {
			t.Errorf("bound %+v", rooms)
		}
	}
	if got := irc.Options().Rooms; !slices.Equal(got, generalLink.Rooms) {
		t.Fatalf("a refused binding changed the rooms: %+v", got)
	}
	options := generalLink
	options.Rooms = []LinkRoom{{Room: "general", Remote: "#a", Direction: LinkBoth}, {Room: other, Remote: "#b", Direction: LinkBoth}}
	if _, err := hosts["irc"].Remote(ircAddress, options); err != nil {
		t.Fatal(err)
	}
	alice, err := irc.User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	id, err := alice.Post(ctx, "general", "from #a", WithRemote(remote.Ext{RoomID: "#a", MessageID: "1"}))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.settle(ctx); err != nil {
		t.Fatal(err)
	}
	find := func(text string) Event {
		t.Helper()
		eventsMu.Lock()
		defer eventsMu.Unlock()
		for _, e := range events {
			if m, ok := DecodeMessage(e); ok && m.Body.Text == text {
				return e
			}
		}
		t.Fatalf("no event of %q", text)
		return Event{}
	}
	e := find("from #a")
	if e.Link != ircAddress || e.LinkRoom != "#a" || len(irc.Outbound(e)) > 0 {
		t.Fatalf("the link's post: link %q, room %q, out to %q", e.Link, e.LinkRoom, irc.Outbound(e))
	}
	// general goes out to #b now: what came from #a goes there.
	options.Rooms = []LinkRoom{{Room: "general", Remote: "#b", Direction: LinkBoth}, {Room: other, Remote: "#a", Direction: LinkBoth}}
	if _, err := hosts["irc"].Remote(ircAddress, options); err != nil {
		t.Fatal(err)
	}
	// alice's post is from the link's network (ext.remote.server), which
	// none of its rooms is sent; a record of the link's act that does not
	// say so, such as its edit of a person's message, goes to another
	// remote room than its own.
	if got := irc.Outbound(e); len(got) > 0 {
		t.Fatalf("the post from the network goes out to %q", got)
	}
	plain := Event{Kind: EventMessage, Rooms: []string{"general"}, Record: []byte(`{"room_id":"general","message_id":"1","log_id":"2","prev_log_id":"1"}`),
		Link: ircAddress, LinkRoom: "#a"}
	if got := irc.Outbound(plain); !slices.Equal(got, []string{"#b"}) {
		t.Fatalf("the edit from #a goes out to %q, once general is #b's", got)
	}
	plain.LinkRoom = "#b"
	if got := irc.Outbound(plain); len(got) > 0 {
		t.Fatalf("the edit from #b goes back out to %q", got)
	}
	// An older record of the link's, which names no remote room, is not
	// sent out.
	plain.LinkRoom = ""
	if len(irc.Outbound(plain)) > 0 {
		t.Fatal("a record of the link's of no remote room goes out")
	}

	// The same remote message, posted in another room here, is a copy
	// there, which Find finds from then on; posted again there, it is a
	// resend.
	copied, err := alice.Post(ctx, other, "from #a", WithRemote(remote.Ext{RoomID: "#a", MessageID: "1"}))
	if err != nil || copied == id {
		t.Fatalf("the copy in another room: %v, %v", copied, err)
	}
	if linked, ok := irc.Find("#a", "1"); !ok || linked.MessageID != copied || linked.RoomID != other {
		t.Fatalf("Find: %+v", linked)
	}
	if again, err := alice.Post(ctx, other, "from #a", WithRemote(remote.Ext{RoomID: "#a", MessageID: "1"})); err != nil || again != copied {
		t.Fatalf("the resend in the other room: %v, %v", again, err)
	}
}

// A link relays users of other servers than its own: such a user's
// user_id ends with its own server's host, and its ext.remote names that
// server, with via the link. It belongs to the link that made it: another
// link that relays it makes none of it. No link relays a user of a server
// that this server links to itself, and the link to its server takes
// over one relayed before it was bound: the direct path wins. A link is
// sent nothing from its own server, or that came through it.
func TestRelayedUsers(t *testing.T) {
	ctx := testContext(t)
	memory := store.NewMemory()
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", nil}, binding{"hooks", []string{hooksAddress}})
	config.Store = memory
	var events []Event
	var eventsMu sync.Mutex
	var helper *Bot
	config.Extensions = append(config.Extensions, testExtension{"watch", func(r *Registrar) error {
		r.OnEvent(func(_ context.Context, e Event) {
			eventsMu.Lock()
			events = append(events, e)
			eventsMu.Unlock()
		})
		var err error
		helper, err = r.Bot("helper", BotOptions{})
		return err
	}})
	app := openServer(t, config, 10*time.Second)
	hooks := links[hooksAddress]
	const third = "wss://c.example/ws"

	x, err := hooks.User(ctx, RemoteUserKey{Server: "WSS://C.example/ws", ID: "x"}, RemoteUserOptions{Name: "X"})
	if err != nil || x.UserID() != "x@c.example" {
		t.Fatalf("a relayed user: %v, %v", x, err)
	}
	if user, _ := hosts["hooks"].User(x.UserID()); !user.Remote.Equal(remote.Ext{Server: third, Via: hooksAddress, UserID: "x"}) || user.Owner != "~ext:hooks" {
		t.Fatalf("the relayed user %+v", user)
	}
	if userID, ok := hooks.UserID(RemoteUserKey{Server: third, ID: "x"}); !ok || userID != x.UserID() {
		t.Fatalf("UserID of the relayed user: %q, %v", userID, ok)
	}
	if _, ok := hooks.UserID(RemoteUserKey{ID: "x"}); ok {
		t.Fatal("the relayed user is a user of the link's own server")
	}
	// The link's own address is its own server, as no Server is.
	own, err := hooks.User(ctx, RemoteUserKey{Server: hooksAddress, ID: "x"}, RemoteUserOptions{})
	if err != nil || own == x {
		t.Fatalf("the link's own user x: %v, %v", own, err)
	}
	if userID, ok := hooks.UserID(RemoteUserKey{ID: "x"}); !ok || userID != own.UserID() {
		t.Fatalf("UserID of the link's own user x: %q, %v", userID, ok)
	}
	if again, err := hooks.User(ctx, RemoteUserKey{Server: third, ID: "x"}, RemoteUserOptions{}); err != nil || again != x {
		t.Fatalf("the relayed user again: %v, %v", again, err)
	}
	// A user of a server no link links to yet, relayed by hooks.
	bob, err := hooks.User(ctx, RemoteUserKey{Server: ircAddress, ID: "bob"}, RemoteUserOptions{})
	if err != nil || bob.UserID() != "bob@irc.example:6697" {
		t.Fatalf("a relayed user of a server no link links to: %v, %v", bob, err)
	}
	if err := bob.Join(ctx, "general"); err != nil {
		t.Fatal(err)
	}
	other := newRoom(t, ctx, helper.Actor, "Other")
	options := generalLink
	options.Rooms = append(options.Rooms, LinkRoom{Room: other, Remote: "#other", Direction: LinkBoth})
	if _, err := hosts["hooks"].Remote(hooksAddress, options); err != nil {
		t.Fatal(err)
	}
	if _, err := bob.Post(ctx, other, "in hooks' room alone", WithRemote(remote.Ext{RoomID: "#other", MessageID: "1"})); err != nil {
		t.Fatal(err)
	}

	// Now this server links to it.
	irc, err := hosts["irc"].Remote(ircAddress, generalLink)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hooks.User(ctx, RemoteUserKey{Server: ircAddress, ID: "carl"}, RemoteUserOptions{}); !errors.Is(err, ErrRemoteUserTaken) {
		t.Fatalf("relayed a user of a server this server links to: %v", err)
	}
	alice, err := irc.User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// Each posts, its message stamped with where it is from.
	for _, post := range []struct {
		actor *Actor
		text  string
	}{{x, "from c"}, {bob, "from irc, via hooks"}, {alice, "from irc"}} {
		if _, err := post.actor.Post(ctx, "general", post.text, WithRemote(remote.Ext{RoomID: "#general", MessageID: post.text})); err != nil {
			t.Fatal(err)
		}
	}
	m := lastMessage(t, ctx, alice, "general")
	if origin, _ := remote.Of(m.Ext); origin.Via != "" || origin.Server != ircAddress {
		t.Fatalf("alice's message %s", m.Ext["remote"])
	}
	if err := app.settle(ctx); err != nil {
		t.Fatal(err)
	}
	eventsMu.Lock()
	sent := map[string][]string{}
	for _, e := range events {
		m, ok := DecodeMessage(e)
		if !ok {
			continue
		}
		if m.Body.Text == "from c" {
			if origin, _ := remote.Of(m.Ext); !origin.Equal(remote.Ext{Server: third, Via: hooksAddress, UserID: "x", RoomID: "#general", MessageID: "from c"}) {
				t.Errorf("the relayed user's message %s", m.Ext["remote"])
			}
		}
		for _, l := range []*Link{irc, hooks} {
			if len(l.Outbound(e)) > 0 {
				sent[l.Address()] = append(sent[l.Address()], m.Body.Text)
			}
		}
	}
	eventsMu.Unlock()
	// IRC is sent c's user's message, but neither of its own network's;
	// hooks is sent alice's, but none of its own.
	if want := []string{"from c"}; !slices.Equal(sent[ircAddress], want) {
		t.Errorf("sent to irc %q, want %q", sent[ircAddress], want)
	}
	if want := []string{"from irc"}; !slices.Equal(sent[hooksAddress], want) {
		t.Errorf("sent to hooks %q, want %q", sent[hooksAddress], want)
	}

	// The link to bob's server takes him over: his user_id stays, and his
	// via goes; he leaves the room that is hooks' alone, and hooks no
	// longer acts as him.
	taken, err := irc.User(ctx, RemoteUserKey{ID: "bob"}, RemoteUserOptions{})
	if err != nil || taken.UserID() != bob.UserID() {
		t.Fatalf("the link took over the relayed user: %v, %v", taken, err)
	}
	if user, _ := hosts["irc"].User(bob.UserID()); !user.Remote.Equal(remote.Ext{Server: ircAddress, UserID: "bob"}) || user.Owner != "~ext:irc" {
		t.Fatalf("the user taken over %+v", user)
	}
	if userID, ok := irc.UserID(RemoteUserKey{ID: "bob"}); !ok || userID != bob.UserID() {
		t.Fatalf("UserID of the user taken over: %q, %v", userID, ok)
	}
	if _, ok := hooks.UserID(RemoteUserKey{Server: ircAddress, ID: "bob"}); ok {
		t.Fatal("hooks still has the user taken over")
	}
	if _, err := hooks.User(ctx, RemoteUserKey{Server: ircAddress, ID: "bob"}, RemoteUserOptions{}); !errors.Is(err, ErrRemoteUserTaken) {
		t.Fatalf("hooks relays the user taken over: %v", err)
	}
	if _, err := hooks.Actor(ctx, bob.UserID()); !errors.Is(err, ErrMayNotAct) {
		t.Fatalf("hooks acts as the user taken over: %v", err)
	}
	if _, err := bob.Post(ctx, "general", "as hooks"); !errors.Is(err, ErrMayNotAct) {
		t.Fatalf("hooks' Actor of the user taken over posts: %v", err)
	}
	if _, err := taken.Post(ctx, "general", "as irc"); err != nil {
		t.Fatal(err)
	}
	app.mu.RLock()
	_, inOther := app.users.Get(bob.UserID()).joined[other]
	_, inGeneral := app.users.Get(bob.UserID()).joined["general"]
	app.mu.RUnlock()
	if inOther || !inGeneral {
		t.Fatalf("the user taken over is in other %v, in general %v", inOther, inGeneral)
	}

	if err := hooks.Forget(ctx, x.UserID()); err != nil {
		t.Fatal(err)
	}
	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	// After a restart, without the link to irc, bob is still irc's.
	hosts, links = map[string]*Host{}, map[string]*Link{}
	config = linksConfig(hosts, links, binding{"irc", nil}, binding{"hooks", []string{hooksAddress}})
	config.Store = memory
	openServer(t, config, 10*time.Second)
	if again, err := links[hooksAddress].User(ctx, RemoteUserKey{Server: third, ID: "x"}, RemoteUserOptions{}); err != nil || again.UserID() != "x@c.example" {
		t.Fatalf("the relayed user after a restart: %v, %v", again, err)
	}
	if _, err := links[hooksAddress].User(ctx, RemoteUserKey{Server: ircAddress, ID: "bob"}, RemoteUserOptions{}); !errors.Is(err, ErrRemoteUserTaken) {
		t.Fatalf("after a restart, hooks relays the user taken over: %v", err)
	}
}

// A room that links share, either way, carries ext.remote.links, their
// addresses, in room_list, room_update, and history, and in a webhook's
// full call, which the server writes from its links: a binding that
// changes them announces the room again, and its threads. A thread
// carries its room's, but a private one, which no link shares.
func TestRoomLinks(t *testing.T) {
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}}, binding{"hooks", []string{hooksAddress}})
	app, httpServer := newTestServer(t, config)
	guest := dialTestClient(t, httpServer)
	guest.reply(t, "room_join", map[string]any{"room_id": "general"})
	linksOf := func(room any) []string {
		ext, _ := room.(map[string]any)["ext"].(map[string]any)
		remote, _ := ext["remote"].(map[string]any)
		// The server writes links alone, as it did before remote.Ext
		// had them.
		if _, ok := remote["links"]; len(remote) > 1 || len(remote) == 1 && !ok {
			t.Errorf("a room's remote %v", remote)
		}
		var links []string
		list, _ := remote["links"].([]any)
		for _, link := range list {
			links = append(links, link.(string))
		}
		return links
	}
	listed := func(roomID string) map[string]any {
		t.Helper()
		listed := guest.reply(t, "room_list", map[string]any{"room_id": roomID})["result"].(map[string]any)
		for _, key := range []string{"joined", "not_joined"} {
			if rooms, ok := listed[key]; ok && len(asMaps(rooms)) == 1 {
				return asMaps(rooms)[0]
			}
		}
		t.Fatalf("%s not listed: %#v", roomID, listed)
		return nil
	}
	historyRoom := func(roomID string) map[string]any {
		t.Helper()
		history := guest.reply(t, "history", map[string]any{"room_id": roomID, "limit": 100})["result"].(map[string]any)
		rooms := asMaps(history["rooms"])
		if len(rooms) == 0 {
			t.Fatalf("history of %s has no rooms: %#v", roomID, history)
		}
		return rooms[len(rooms)-1]
	}
	both := []string{hooksAddress, ircAddress}
	if got := linksOf(listed("general")); !slices.Equal(got, both) {
		t.Fatalf("room_list's links %q", got)
	}
	if got := linksOf(historyRoom("general")); !slices.Equal(got, both) {
		t.Fatalf("history's links %q", got)
	}

	// A room a link only brings in is a room it shares too, as a
	// federation owner's shared room is.
	options := generalLink
	options.Rooms = []LinkRoom{{Room: "general", Remote: "#general", Direction: LinkIn}}
	if _, err := hosts["irc"].Remote(ircAddress, options); err != nil {
		t.Fatal(err)
	}
	if got := linksOf(listed("general")); !slices.Equal(got, both) {
		t.Fatalf("room_list's links once irc only brings the room in: %q", got)
	}

	// A thread carries its room's links, but a private one.
	thread := guest.reply(t, "room_set", map[string]any{"parent_room_id": "general", "title": "Thread"})["result"].(map[string]any)["room_id"].(string)
	private := guest.reply(t, "room_set", map[string]any{"parent_room_id": "general", "title": "Private", "private": true})["result"].(map[string]any)["room_id"].(string)
	if got := linksOf(listed(thread)); !slices.Equal(got, both) {
		t.Fatalf("the thread's links %q", got)
	}
	if got := linksOf(historyRoom(thread)); !slices.Equal(got, both) {
		t.Fatalf("history's links of the thread %q", got)
	}
	if got := linksOf(listed(private)); len(got) > 0 {
		t.Fatalf("the private thread's links %q", got)
	}

	// A webhook's full call carries them too: on the room records it
	// carries, and on the rooms its records refer to.
	app.mu.Lock()
	u := app.users.Get(guest.userID)
	roomRecord := roomlog.New(1_000_000, roomlog.KindRoom, map[string]any{"room_id": thread, "parent_room_id": "general", "title": "Thread"})
	roomRecord.Rooms = []string{thread}
	message := roomlog.New(1_000_001, roomlog.KindMessage, map[string]any{
		"message_id": formatID(1_000_001), "log_id": formatID(1_000_001), "room_id": "general",
		"from": map[string]any{"user_id": guest.userID}, "body": map[string]any{"text": "hello"},
	})
	message.Rooms, message.Message = []string{"general"}, formatID(1_000_001)
	call := app.buildFullCallLocked(webhookParams{}, u, []webhookItem{{logID: 1_000_000, record: roomRecord}, {logID: 1_000_001, record: message}}, nil, false, false)
	app.mu.Unlock()
	if len(call.Rooms) != 2 {
		t.Fatalf("the call's rooms %s", call.Rooms)
	}
	for _, raw := range call.Rooms {
		var room map[string]any
		if err := json.Unmarshal(raw, &room); err != nil {
			t.Fatal(err)
		}
		if got := linksOf(room); !slices.Equal(got, both) {
			t.Fatalf("the call's room %s has links %q", raw, got)
		}
	}

	// irc leaves the room: it is announced again, it and its thread.
	options.Rooms = nil
	if _, err := hosts["irc"].Remote(ircAddress, options); err != nil {
		t.Fatal(err)
	}
	announced := map[string][]string{}
	for len(announced) < 2 {
		updated := guest.readUntil(t, func(frame map[string]any) bool { return frame["method"] == "room_update" })
		for _, room := range asMaps(updated["params"].(map[string]any)["updated"]) {
			announced[room["room_id"].(string)] = linksOf(room)
		}
	}
	if !slices.Equal(announced["general"], []string{hooksAddress}) || !slices.Equal(announced[thread], []string{hooksAddress}) {
		t.Fatalf("room_update's links %q", announced)
	}
	if got := linksOf(listed("general")); !slices.Equal(got, []string{hooksAddress}) {
		t.Fatalf("room_list's links once irc left the room: %q", got)
	}
	// A client's remote on the room is dropped, as ever.
	guest.reply(t, "room_set", map[string]any{"room_id": "general", "ext": map[string]any{"remote": map[string]any{"links": []string{"https://evil.example"}}}})
	if got := linksOf(listed("general")); !slices.Equal(got, []string{hooksAddress}) {
		t.Fatalf("room_list's links after a client wrote some: %q", got)
	}
}

// What a person writes here goes out, also of a message that the link's
// Actor posted as them, whose ext.remote names the link: their own edit
// of it, and a move of it out of the link's room; and so does a
// reactions record of a person's here, also when the sets left are all
// of the link's own remote users. What the link's acts wrote does not.
func TestOutboundOwnWrites(t *testing.T) {
	ctx := testContext(t)
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.WebAuthn = testWebAuthn(t)
	config.Delegation = []string{"irc"}
	var events []Event
	var eventsMu sync.Mutex
	config.Extensions = append(config.Extensions, testExtension{"watch", func(r *Registrar) error {
		r.OnEvent(func(_ context.Context, e Event) {
			eventsMu.Lock()
			events = append(events, e)
			eventsMu.Unlock()
		})
		return nil
	}})
	app, httpServer := newTestServer(t, config)
	irc := links[ircAddress]
	ada, adaID := passkeyAccount(t, httpServer)
	ada.reply(t, "room_join", map[string]any{"room_id": "general"})
	runLine(t, ada, "/delegate "+ircAddress)
	other := newRoomAs(t, ada, "Other")
	puppet, err := irc.Actor(ctx, adaID)
	if err != nil {
		t.Fatal(err)
	}
	copied, err := puppet.Post(ctx, "general", "said on irc", WithRemote(remote.Ext{RoomID: "#general", MessageID: "m1"}))
	if err != nil {
		t.Fatal(err)
	}
	ada.reply(t, "message", map[string]any{"message_id": copied.String(), "room_id": "general", "body": map[string]any{"text": "edited here"}})
	ada.reply(t, "message", map[string]any{"message_id": copied.String(), "room_id": other, "body": map[string]any{"text": "moved here"}})
	alice, err := irc.User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	id, err := alice.Post(ctx, "general", "hello", WithRemote(remote.Ext{RoomID: "#general", MessageID: "m2"}))
	if err != nil {
		t.Fatal(err)
	}
	if err := alice.React(ctx, id, "👍", true); err != nil {
		t.Fatal(err)
	}
	ada.reply(t, "reactions", map[string]any{"message_id": id.String(), "emojis": []string{"🎉"}})
	ada.reply(t, "reactions", map[string]any{"message_id": id.String(), "emojis": []string{}})
	if err := app.settle(ctx); err != nil {
		t.Fatal(err)
	}
	eventsMu.Lock()
	defer eventsMu.Unlock()
	var got []string
	for _, e := range events {
		rooms := irc.Outbound(e)
		switch m, ok := DecodeMessage(e); {
		case ok:
			got = append(got, fmt.Sprintf("%s %q %v", strings.Join(rooms, ","), m.Body.Text, irc.Moved(e, "#general")))
		case e.Kind == EventReactions:
			got = append(got, fmt.Sprintf("%s reactions %s", strings.Join(rooms, ","), e.Link))
		}
	}
	want := []string{
		` "said on irc" false`,
		`#general "edited here" false`,
		`#general "moved here" true`,
		` "hello" false`,
		` reactions ` + ircAddress,
		`#general reactions `,
		`#general reactions `,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("sent\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A post of a remote message that the index has, of a message moved out
// of the link's rooms since, is a resend, not a copy: the network sending
// it again posts nothing, and the index keeps the message.
func TestResendOfMovedMessage(t *testing.T) {
	ctx := testContext(t)
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.WebAuthn = testWebAuthn(t)
	config.Delegation = []string{"irc"}
	_, httpServer := newTestServer(t, config)
	irc := links[ircAddress]
	ada, adaID := passkeyAccount(t, httpServer)
	ada.reply(t, "room_join", map[string]any{"room_id": "general"})
	runLine(t, ada, "/delegate "+ircAddress)
	other := newRoomAs(t, ada, "Other")
	puppet, err := irc.Actor(ctx, adaID)
	if err != nil {
		t.Fatal(err)
	}
	id, err := puppet.Post(ctx, "general", "said on irc", WithRemote(remote.Ext{RoomID: "#general", MessageID: "m1"}))
	if err != nil {
		t.Fatal(err)
	}
	ada.reply(t, "message", map[string]any{"message_id": id.String(), "room_id": other, "body": map[string]any{"text": "said on irc"}})
	again, err := puppet.Post(ctx, "general", "said on irc", WithRemote(remote.Ext{RoomID: "#general", MessageID: "m1"}))
	if err != nil || again != id {
		t.Fatalf("the resend of the moved message: %v, %v; want %v", again, err, id)
	}
	if linked, ok := irc.Find("#general", "m1"); !ok || linked.MessageID != id || linked.RoomID != other {
		t.Fatalf("Find: %+v, %v", linked, ok)
	}
}
