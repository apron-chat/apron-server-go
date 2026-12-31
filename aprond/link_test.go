package aprond

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/aprond/internal/users"
	"github.com/apron-chat/apron-server-go/store"
)

// The addresses of the remote servers the tests link to.
const (
	ircAddress   = "ircs://irc.example:6697"
	hooksAddress = "https://hooks.example"
)

// generalLink is the options of the tests' links: the default room, both
// ways, and every capability.
var generalLink = LinkOptions{Rooms: []LinkRoom{{Room: "general", Remote: "#general", Direction: LinkBoth}}, Capabilities: CapEdits | CapDeletes | CapReactions | CapMemberships | CapTyping}

// binding is a test extension, named name, that links to addresses.
type binding struct {
	name      string
	addresses []string
}

// linksConfig is a config whose extensions keep their Hosts in hosts and
// their Links in links, by address, as they start.
func linksConfig(hosts map[string]*Host, links map[string]*Link, bindings ...binding) Config {
	config := DefaultConfig()
	for _, b := range bindings {
		config.Extensions = config.Extensions.Add(testExtension{b.name, func(r *Registrar) error {
			hosts[b.name] = r.Host
			for _, address := range b.addresses {
				l, err := r.Remote(address, generalLink)
				if err != nil {
					return err
				}
				links[l.Address()] = l
			}
			return nil
		}})
	}
	return config
}

// hostsConfig is a config whose extensions, named names, keep their Hosts
// in hosts as they start.
func hostsConfig(hosts map[string]*Host, names ...string) Config {
	bindings := make([]binding, len(names))
	for i, name := range names {
		bindings[i] = binding{name: name}
	}
	return linksConfig(hosts, map[string]*Link{}, bindings...)
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// reply sends a request and returns its reply, skipping the notifications
// before it.
func (c *testClient) reply(t *testing.T, method string, params map[string]any) map[string]any {
	t.Helper()
	id := commandID()
	c.write(t, map[string]any{"method": method, "id": id, "params": params})
	for {
		if frame := c.read(t); frame["id"] == id {
			return frame
		}
	}
}

// readUntil reads frames until one that match reports true, which it
// returns.
func (c *testClient) readUntil(t *testing.T, match func(frame map[string]any) bool) map[string]any {
	t.Helper()
	for {
		if frame := c.read(t); match(frame) {
			return frame
		}
	}
}

// runLine runs a command line in general on c and returns its reply.
func runLine(t *testing.T, c *testClient, line string) map[string]any {
	t.Helper()
	return c.reply(t, "command", map[string]any{"room_id": "general", "body": map[string]any{"text": line}})
}

// lastMessage is the room's newest message, as a reads it.
func lastMessage(t *testing.T, ctx context.Context, a *Actor, roomID string) apron.Message {
	t.Helper()
	history, err := a.History(ctx, roomID, HistoryOptions{})
	if err != nil || len(history) == 0 {
		t.Fatalf("history: %v, %v", history, err)
	}
	return history[len(history)-1]
}

// remoteOfJSON is the remote of a decoded user object or message, or
// zero.
func remoteOfJSON(object any) remote.Ext {
	ext, _ := object.(map[string]any)["ext"].(map[string]any)
	fields, _ := ext["remote"].(map[string]any)
	server, _ := fields["server"].(string)
	userID, _ := fields["user_id"].(string)
	roomID, _ := fields["room_id"].(string)
	messageID, _ := fields["message_id"].(string)
	return remote.Ext{Server: server, UserID: userID, RoomID: roomID, MessageID: messageID}
}

// A link binds an extension to a remote server's address, normalized as
// ext:remote says; one host and port is one link's, whichever extension
// asks, and an address a remote user's user_id cannot end with is
// refused.
func TestRegistrarRemote(t *testing.T) {
	results := map[string]string{}
	var mu sync.Mutex
	bind := func(name string, addresses ...string) Extension {
		return testExtension{name, func(r *Registrar) error {
			var first *Link
			for _, address := range addresses {
				l, err := r.Remote(address, LinkOptions{})
				mu.Lock()
				switch {
				case err != nil:
					results[name+" "+address] = "refused"
				case l == first:
					results[name+" "+address] = "again " + l.Address()
				default:
					results[name+" "+address] = l.Address()
				}
				mu.Unlock()
				if first == nil && err == nil {
					first = l
				}
			}
			return nil
		}}
	}
	openServer(t, extensionConfig(
		bind("a", "IRCS://IRC.Example:6697", "ircs://irc.example:6697", "irc://irc.example:6697", "https://Hooks.Example/In",
			"irc.example", "ircs://bob@irc.example", "ws://[::1]:8080/ws", "https://h.example/?q=1", ""),
		bind("b", "ircs://irc.example:6697", "ircs://irc.example", "https://hooks.example/other"),
	), 10*time.Second)
	for key, want := range map[string]string{
		"a IRCS://IRC.Example:6697":     "ircs://irc.example:6697",
		"a ircs://irc.example:6697":     "again ircs://irc.example:6697",
		"a irc://irc.example:6697":      "refused",
		"a https://Hooks.Example/In":    "https://hooks.example/In",
		"a irc.example":                 "refused",
		"a ircs://bob@irc.example":      "refused",
		"a ws://[::1]:8080/ws":          "refused",
		"a https://h.example/?q=1":      "refused",
		"a ":                            "refused",
		"b ircs://irc.example:6697":     "refused",
		"b ircs://irc.example":          "ircs://irc.example",
		"b https://hooks.example/other": "refused",
	} {
		if got := results[key]; got != want {
			t.Errorf("%s: %q, want %q", key, got, want)
		}
	}
}

// A remote user is made on first use, as <id>@<host[:port]>, id's case
// kept, which another case of id cannot take, and is the same user
// afterwards, across a restart too; it is its link's
// alone, never a guest or a bot; and every user object of it, current and
// recorded, and its messages carry ext.remote, which the server sets.
func TestRemoteUsers(t *testing.T) {
	ctx := testContext(t)
	memory := store.NewMemory()
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc-bridge", []string{ircAddress}}, binding{"other", []string{hooksAddress}})
	config.Store = memory
	app, httpServer := newTestServer(t, config)
	irc, hooks := links[ircAddress], links[hooksAddress]
	guest := dialTestClient(t, httpServer)

	alice, err := irc.User(ctx, RemoteUserKey{ID: "Alice"}, RemoteUserOptions{Name: "Alice (IRC)", Avatar: "https://example.com/alice.png"})
	if err != nil {
		t.Fatal(err)
	}
	if alice.UserID() != "Alice@irc.example:6697" {
		t.Fatalf("user_id %q", alice.UserID())
	}
	again, err := irc.User(ctx, RemoteUserKey{ID: "Alice"}, RemoteUserOptions{Name: "Someone else"})
	if err != nil || again != alice {
		t.Fatalf("again: %v, %v", again, err)
	}
	// A user is its exact ID: ALICE is another user, which the network
	// may tell apart, whose user_id is told apart from Alice's, ignoring
	// case, with its hash, as one made second; and an ID that a user_id
	// does not hold as it is, sanitized, has its hash, the same whenever it
	// is made (newRemoteUserIDLocked), so that two that sanitize to one
	// are told apart.
	for _, made := range [][2]string{
		{"ALICE", "ALICE-47oo4p"}, {"foo[bar", "foo_bar-aahtrx"}, {"foo_bar", "foo_bar"}, {"foo|bar", "foo_bar-b7d6ex"},
		{"[ada]", "_ada_-qzho7c"}, {"-x.y", "_x.y-ker4ew"}, {"T1:U2", "T1:U2"}, {"zoë", "zo_-e5jlrb"}, {strings.Repeat("x", 256), strings.Repeat("x", 256)},
		{strings.Repeat("x", 255) + "[", strings.Repeat("x", 249) + "-sct3u6"}, {strings.Repeat("x", 255) + "]", strings.Repeat("x", 249) + "-vppmrr"},
	} {
		id, want := made[0], made[1]
		a, err := irc.User(ctx, RemoteUserKey{ID: id}, RemoteUserOptions{})
		if err != nil || a.UserID() != want+"@irc.example:6697" {
			t.Errorf("User(%q): %v, %v, want %s", id, a, err, want)
			continue
		}
		if got, ok := irc.UserID(RemoteUserKey{ID: id}); !ok || got != a.UserID() {
			t.Errorf("UserID(%q) = %q, %v", id, got, ok)
		}
	}
	if _, ok := irc.UserID(RemoteUserKey{ID: "nobody"}); ok {
		t.Error("UserID of no user")
	}
	user, ok := hosts["other"].User(alice.UserID())
	if !ok || user.Owner != "~ext:irc-bridge" || user.Bot || !user.Account || len(user.Roles) != 0 || user.Name != "Alice (IRC)" ||
		!user.Remote.Equal(remote.Ext{Server: ircAddress, UserID: "Alice"}) {
		t.Fatalf("user %+v", user)
	}
	if got := app.Stats().RemoteUsers; got != 12 {
		t.Fatalf("Stats.RemoteUsers = %d", got)
	}
	// A link's address without a port gives user_ids without one;
	// ext.remote.user_id is the exact ID.
	if numbered, err := hooks.User(ctx, RemoteUserKey{ID: "T1:#1234"}, RemoteUserOptions{}); err != nil || numbered.UserID() != "T1:_1234-giu4c2@hooks.example" {
		t.Fatalf("a hooks user: %v, %v", numbered, err)
	}
	if user, _ := hosts["other"].User("T1:_1234-giu4c2@hooks.example"); !user.Remote.Equal(remote.Ext{Server: hooksAddress, UserID: "T1:#1234"}) {
		t.Fatalf("a hooks user: %+v", user)
	}
	for _, id := range []string{"", "a\nb", "a\x00", "\xff", strings.Repeat("x", 257), "~bob", "~room"} {
		if _, err := irc.User(ctx, RemoteUserKey{ID: id}, RemoteUserOptions{}); err == nil {
			t.Errorf("User(%q) made a remote user", id)
		}
	}
	if _, err := irc.User(ctx, RemoteUserKey{ID: "bob"}, RemoteUserOptions{Avatar: "http://example.com/bob.png"}); err == nil {
		t.Error("a remote user with an http avatar")
	}

	// Another link, of another extension, cannot act as it.
	if _, err := hooks.Actor(ctx, alice.UserID()); !errors.Is(err, ErrMayNotAct) {
		t.Fatalf("another link's Actor of the remote user: %v", err)
	}
	if _, err := hooks.acting.actor(alice.UserID()).Connect(SessionOptions{}); !errors.Is(err, ErrMayNotAct) {
		t.Fatalf("another link connected as the remote user: %v", err)
	}
	if a, err := irc.Actor(ctx, alice.UserID()); err != nil || a != alice {
		t.Fatalf("its link's Actor: %v, %v", a, err)
	}

	// It joins and posts as anyone; its message and its recorded from
	// carry its remote, whatever the extension named but the remote
	// server's room and message.
	if err := alice.Join(ctx, "general"); err != nil {
		t.Fatal(err)
	}
	posted, err := alice.Post(ctx, "general", "hello from irc", WithRemote(remote.Ext{Server: "wss://evil.example", UserID: "mallory", RoomID: "#chan", MessageID: "m1"}))
	if err != nil {
		t.Fatal(err)
	}
	m := lastMessage(t, ctx, alice, "general")
	if origin, _ := remote.Of(m.Ext); m.MessageID != posted || !origin.Equal(remote.Ext{Server: ircAddress, UserID: "Alice", RoomID: "#chan", MessageID: "m1"}) {
		t.Fatalf("the message %+v, ext %s", m, m.Ext["remote"])
	}
	if origin, _ := remote.Of(m.From.Ext); !origin.Equal(remote.Ext{Server: ircAddress, UserID: "Alice"}) || len(m.From.Ext) != 1 {
		t.Fatalf("from %+v", m.From)
	}
	frame := guest.readUntil(t, func(frame map[string]any) bool { return frame["method"] == "message" })
	params := frame["params"].(map[string]any)
	if !remoteOfJSON(params["from"]).Equal(remote.Ext{Server: ircAddress, UserID: "Alice"}) || remoteOfJSON(params).UserID != "Alice" {
		t.Fatalf("the guest was sent %#v", params)
	}

	// Its profile changes as anyone's, but remote stays the server's: a
	// user notification's new carries it, also when only its name changed.
	if err := alice.SetProfile(ctx, apron.MeParams{
		Name: apron.To("Alice"),
		Ext:  apron.Ext{}.With("remote", map[string]string{"server": "wss://evil.example"}).With("irc-bridge", map[string]any{"nick": "Alice"}),
	}); err != nil {
		t.Fatal(err)
	}
	isAlice := func(frame map[string]any) bool {
		params, _ := frame["params"].(map[string]any)
		changed, _ := params["new"].(map[string]any)
		return frame["method"] == "user" && changed["user_id"] == alice.UserID()
	}
	changed := guest.readUntil(t, isAlice)["params"].(map[string]any)["new"]
	if !remoteOfJSON(changed).Equal(remote.Ext{Server: ircAddress, UserID: "Alice"}) || changed.(map[string]any)["name"] != "Alice" {
		t.Fatalf("user new %#v", changed)
	}
	if err := alice.SetProfile(ctx, apron.MeParams{Name: apron.To("Alicia")}); err != nil {
		t.Fatal(err)
	}
	changed = guest.readUntil(t, isAlice)["params"].(map[string]any)["new"]
	if !remoteOfJSON(changed).Equal(remote.Ext{Server: ircAddress, UserID: "Alice"}) || changed.(map[string]any)["name"] != "Alicia" {
		t.Fatalf("user new of a rename %#v", changed)
	}
	app.mu.RLock()
	kept, current := app.users.Get(alice.UserID()).Ext, app.users.Get(alice.UserID()).profile()
	app.mu.RUnlock()
	if _, ok := kept["remote"]; ok || string(kept["irc-bridge"]) != `{"nick":"Alice"}` {
		t.Fatalf("kept ext %v", kept)
	}
	if origin, _ := remote.Of(current.Ext); !origin.Equal(remote.Ext{Server: ircAddress, UserID: "Alice"}) {
		t.Fatalf("current object %+v", current)
	}

	// Nobody signs in as it, nor manages it: not even its link, by its
	// requests or on a session of its.
	conn, err := alice.Conn()
	if err != nil {
		t.Fatal(err)
	}
	for method, params := range map[string]any{
		"auth":                map[string]any{"scheme": "guest"},
		"account.credentials": map[string]any{},
		"account.sign_out":    map[string]any{"others": true},
		"account.delegate":    map[string]any{"link": ircAddress},
		"command":             apron.CommandParams{RoomID: "general", Body: apron.Body{Text: "/invite-device phone"}},
		"push_register":       map[string]any{"kind": "webhook", "url": "https://push.example/x"},
	} {
		if _, err := conn.Call(ctx, method, params); !errors.Is(err, ErrDenied) {
			t.Errorf("%s on a remote user's session: %v", method, err)
		}
		if _, err := alice.Call(ctx, method, params); !errors.Is(err, ErrDenied) {
			t.Errorf("%s as a remote user: %v", method, err)
		}
	}
	_ = conn.Close()

	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	hosts, links = map[string]*Host{}, map[string]*Link{}
	config = linksConfig(hosts, links, binding{"irc-bridge", []string{ircAddress}}, binding{"other", []string{hooksAddress}})
	config.Store = memory
	app = openServer(t, config, 10*time.Second)
	user, ok = hosts["irc-bridge"].User(alice.UserID())
	if !ok || user.Owner != "~ext:irc-bridge" || user.Remote.UserID != "Alice" || user.Name != "Alicia" {
		t.Fatalf("after a restart: %+v, %v", user, ok)
	}
	if got := app.Stats().RemoteUsers; got != 13 {
		t.Fatalf("after a restart Stats.RemoteUsers = %d", got)
	}
	restored, err := links[ircAddress].User(ctx, RemoteUserKey{ID: "Alice"}, RemoteUserOptions{})
	if err != nil || restored.UserID() != alice.UserID() {
		t.Fatalf("after a restart: %v, %v", restored, err)
	}
	// Each exact ID keeps its user_id, whatever order they come in.
	for id, want := range map[string]string{"foo|bar": "foo_bar-b7d6ex", "foo_bar": "foo_bar", "ALICE": "ALICE-47oo4p"} {
		if a, err := links[ircAddress].User(ctx, RemoteUserKey{ID: id}, RemoteUserOptions{}); err != nil || a.UserID() != want+"@irc.example:6697" {
			t.Errorf("after a restart, User(%q): %v, %v", id, a, err)
		}
	}
	if _, err := restored.Post(ctx, "general", "still here"); err != nil {
		t.Fatal(err)
	}
	if got := app.Stats().RemoteUsers; got != 13 {
		t.Fatalf("Stats.RemoteUsers = %d once the user is found again", got)
	}
	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	// Another extension that links to the address later makes none of
	// the remote users of the first: they are its link's.
	hosts, links = map[string]*Host{}, map[string]*Link{}
	config = linksConfig(hosts, links, binding{"other", []string{ircAddress}})
	config.Store = memory
	openServer(t, config, 10*time.Second)
	if _, err := links[ircAddress].User(ctx, RemoteUserKey{ID: "Alice"}, RemoteUserOptions{}); !errors.Is(err, ErrRemoteUserTaken) || !errors.Is(err, ErrMayNotAct) {
		t.Fatalf("another extension's link made Alice: %v", err)
	}
}

// Forget retires a remote user: it leaves its rooms, its Actor is
// refused and evicted, and Stats stops counting it; its user_id stays its
// own, across a restart, and User makes it again.
func TestForgetRemoteUser(t *testing.T) {
	ctx := testContext(t)
	memory := store.NewMemory()
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.Store = memory
	app := openServer(t, config, 10*time.Second)
	irc := links[ircAddress]
	alice, err := irc.User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{Name: "Alice"})
	if err != nil {
		t.Fatal(err)
	}
	if err := alice.Join(ctx, "general"); err != nil {
		t.Fatal(err)
	}
	said, err := alice.Post(ctx, "general", "before")
	if err != nil {
		t.Fatal(err)
	}
	session, err := alice.Connect(SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := irc.Forget(ctx, alice.UserID()); err != nil {
		t.Fatal(err)
	}
	<-session.Done()
	if _, err := alice.Post(ctx, "general", "after"); !errors.Is(err, ErrMayNotAct) {
		t.Fatalf("posted once forgotten: %v", err)
	}
	if _, err := irc.Actor(ctx, alice.UserID()); !errors.Is(err, ErrMayNotAct) {
		t.Fatalf("the Actor of a forgotten user: %v", err)
	}
	irc.acting.mu.Lock()
	_, cached := irc.acting.actors[alice.UserID()]
	irc.acting.mu.Unlock()
	app.mu.RLock()
	kept := app.users.Get(alice.UserID()) != nil
	member := app.rooms.Get(defaultRoomID).Member(alice.UserID()) != nil
	app.mu.RUnlock()
	if cached || kept || member || app.Stats().RemoteUsers != 0 {
		t.Fatalf("forgotten: cached %v, kept %v, member %v, %+v", cached, kept, member, app.Stats())
	}
	if _, ok := hosts["irc"].User(alice.UserID()); ok {
		t.Fatal("a forgotten user is a user")
	}
	if _, ok := irc.UserID(RemoteUserKey{ID: "alice"}); ok {
		t.Fatal("UserID of a forgotten user")
	}
	// What it wrote stays, with its author.
	bob, err := irc.User(ctx, RemoteUserKey{ID: "bob"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := bob.Join(ctx, "general"); err != nil {
		t.Fatal(err)
	}
	messages, err := bob.History(ctx, "general", HistoryOptions{})
	i := slices.IndexFunc(messages, func(m apron.Message) bool { return m.MessageID == said })
	if err != nil || i < 0 || messages[i].From.UserID != alice.UserID() || messages[i].From.Name != "Alice" {
		t.Fatalf("its message once forgotten: %v, %+v", err, messages)
	}
	if err := irc.Forget(ctx, bob.UserID()); err != nil {
		t.Fatal(err)
	}
	// Forgetting again, or what the link has no user for, does nothing.
	if err := irc.Forget(ctx, alice.UserID()); err != nil {
		t.Fatal(err)
	}
	if err := irc.Forget(ctx, "nobody@irc.example:6697"); err != nil || app.Stats().RemoteUsers != 0 {
		t.Fatalf("Forget of nobody: %v, %+v", err, app.Stats())
	}

	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	hosts, links = map[string]*Host{}, map[string]*Link{}
	config = linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.Store = memory
	app = openServer(t, config, 10*time.Second)
	if user, ok := hosts["irc"].User(alice.UserID()); ok || app.Stats().RemoteUsers != 0 {
		t.Fatalf("after a restart: %+v, %v, %+v", user, ok, app.Stats())
	}
	// The link makes it again, with its user_id.
	back, err := links[ircAddress].User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{Name: "Alice again"})
	if err != nil || back.UserID() != alice.UserID() || app.Stats().RemoteUsers != 1 {
		t.Fatalf("made again: %v, %v, %+v", back, err, app.Stats())
	}
	if _, err := back.Post(ctx, "general", "back"); err != nil {
		t.Fatal(err)
	}
	if user, _ := hosts["irc"].User(alice.UserID()); user.Name != "Alice again" {
		t.Fatalf("made again: %+v", user)
	}
}

// ForgetUsers forgets every remote user of the link's, of its server and
// relayed by it, at once: they leave their rooms, and the server keeps
// nothing of them, as Forget does, while another link's stay; what they
// wrote stays, and the link makes them again, with their user_ids.
func TestForgetUsers(t *testing.T) {
	ctx := testContext(t)
	memory := store.NewMemory()
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress, hooksAddress}})
	config.Store = memory
	app, httpServer := newTestServer(t, config)
	irc, hooks := links[ircAddress], links[hooksAddress]
	ada := dialTestClient(t, httpServer)
	var made []*Actor
	for _, key := range []RemoteUserKey{{ID: "alice"}, {ID: "bob"}, {Server: "https://relayed.example", ID: "carol"}} {
		a, err := irc.User(ctx, key, RemoteUserOptions{Name: key.ID})
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Join(ctx, "general"); err != nil {
			t.Fatal(err)
		}
		made = append(made, a)
	}
	said, err := made[0].Post(ctx, "general", "hello")
	if err != nil {
		t.Fatal(err)
	}
	other, err := hooks.User(ctx, RemoteUserKey{ID: "dave"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Join(ctx, "general"); err != nil {
		t.Fatal(err)
	}
	ada.drain(t)
	n, err := irc.ForgetUsers(ctx)
	if err != nil || n != 3 || app.Stats().RemoteUsers != 1 {
		t.Fatalf("ForgetUsers: %d, %v, %+v", n, err, app.Stats())
	}
	left := map[string]bool{}
	for _, frame := range ada.drain(t) {
		for _, m := range asList(frame["params"].(map[string]any)["memberships"]) {
			for _, member := range asList(m.(map[string]any)["members"]) {
				member := member.(map[string]any)
				if member["joined"] == false {
					left[member["user"].(map[string]any)["user_id"].(string)] = true
				}
			}
		}
	}
	for _, a := range made {
		if !left[a.UserID()] {
			t.Errorf("%s left without a membership record: %v", a.UserID(), left)
		}
		if _, ok := hosts["irc"].User(a.UserID()); ok {
			t.Errorf("%s is kept", a.UserID())
		}
		if _, err := a.Post(ctx, "general", "after"); !errors.Is(err, ErrMayNotAct) {
			t.Errorf("%s posted once forgotten: %v", a.UserID(), err)
		}
	}
	app.mu.RLock()
	members := slices.Collect(maps.Keys(maps.Collect(app.rooms.Get(defaultRoomID).Members())))
	app.mu.RUnlock()
	if slices.Contains(members, made[0].UserID()) || !slices.Contains(members, other.UserID()) {
		t.Fatalf("members once forgotten: %v", members)
	}
	messages, err := other.History(ctx, "general", HistoryOptions{})
	i := slices.IndexFunc(messages, func(m apron.Message) bool { return m.MessageID == said })
	if err != nil || i < 0 || messages[i].From.UserID != made[0].UserID() || messages[i].From.Name != "alice" {
		t.Fatalf("its message once forgotten: %v, %+v", err, messages)
	}
	if n, err := irc.ForgetUsers(ctx); err != nil || n != 0 {
		t.Fatalf("ForgetUsers again: %d, %v", n, err)
	}
	// What the store keeps of them goes too.
	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	_ = memory.Load(context.Background(), func(e store.Entry) error {
		if e.Kind == entryUser && (strings.HasSuffix(e.ID, "@irc.example:6697") || strings.HasSuffix(e.ID, "@relayed.example")) {
			t.Errorf("stored %s %s", e.Kind, e.ID)
		}
		return nil
	})
	hosts, links = map[string]*Host{}, map[string]*Link{}
	config = linksConfig(hosts, links, binding{"irc", []string{ircAddress, hooksAddress}})
	config.Store = memory
	app = openServer(t, config, 10*time.Second)
	if app.Stats().RemoteUsers != 1 {
		t.Fatalf("after a restart: %+v", app.Stats())
	}
	for i, key := range []RemoteUserKey{{ID: "alice"}, {ID: "bob"}, {Server: "https://relayed.example", ID: "carol"}} {
		a, err := links[ircAddress].User(ctx, key, RemoteUserOptions{})
		if err != nil || a.UserID() != made[i].UserID() {
			t.Fatalf("made again: %v, %v, want %s", a, err, made[i].UserID())
		}
	}
}

// A remote user's user_id is the same whatever order users come in:
// forgotten and made again in the opposite order, each gets its own; and
// a user made before the scheme keeps the user_id it has.
func TestRemoteUserIDsAreDeterministic(t *testing.T) {
	ctx := testContext(t)
	memory := store.NewMemory()
	old := store.Entry{Kind: entryUser, ID: "foo_bar-2@irc.example:6697", Value: []byte(`{"owner":"~ext:irc","remote":{"server":"ircs://irc.example:6697","user_id":"foo]bar"}}`)}
	if err := memory.Apply(context.Background(), store.Batch{Entries: []store.Entry{old}}); err != nil {
		t.Fatal(err)
	}
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.Store = memory
	openServer(t, config, 10*time.Second)
	irc := links[ircAddress]
	ids := []string{"foo[bar", "foo_bar", "foo|bar"}
	want := map[string]string{
		"foo[bar": "foo_bar-aahtrx@irc.example:6697",
		"foo_bar": "foo_bar@irc.example:6697",
		"foo|bar": "foo_bar-b7d6ex@irc.example:6697",
		"foo]bar": old.ID,
	}
	makeAll := func(order []string) {
		t.Helper()
		for _, id := range order {
			a, err := irc.User(ctx, RemoteUserKey{ID: id}, RemoteUserOptions{})
			if err != nil || a.UserID() != want[id] {
				t.Fatalf("User(%q): %v, %v, want %s", id, a, err, want[id])
			}
		}
	}
	makeAll(append(ids, "foo]bar"))
	if n, err := irc.ForgetUsers(ctx); err != nil || n != 4 {
		t.Fatalf("ForgetUsers: %d, %v", n, err)
	}
	slices.Reverse(ids)
	makeAll(ids)
	// One forgotten made before the scheme takes its form now.
	if a, err := irc.User(ctx, RemoteUserKey{ID: "foo]bar"}, RemoteUserOptions{}); err != nil || a.UserID() != "foo_bar-gvp3gp@irc.example:6697" {
		t.Fatalf("made again: %v, %v", a, err)
	}
	// Of two IDs a user_id holds that are the same ignoring case, the
	// second takes its hash.
	if a, err := irc.User(ctx, RemoteUserKey{ID: "FOO_BAR"}, RemoteUserOptions{}); err != nil || a.UserID() != "FOO_BAR-szgxvp@irc.example:6697" {
		t.Fatalf("FOO_BAR: %v, %v", a, err)
	}
}

// What an earlier version kept of a remote user its link forgot is
// deleted as the server starts.
func TestForgottenRemoteUserDeleted(t *testing.T) {
	memory := store.NewMemory()
	stub := store.Entry{Kind: entryUser, ID: "old@irc.example:6697", Value: []byte(`{"owner":"~ext:irc","remote":{"server":"ircs://irc.example:6697","user_id":"old"},"forgotten":true}`)}
	if err := memory.Apply(context.Background(), store.Batch{Entries: []store.Entry{stub}}); err != nil {
		t.Fatal(err)
	}
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.Store = memory
	app := openServer(t, config, 10*time.Second)
	if _, ok := hosts["irc"].User(stub.ID); ok || app.Stats().RemoteUsers != 0 {
		t.Fatalf("a forgotten user restored: %+v", app.Stats())
	}
	ctx := testContext(t)
	if err := app.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	_ = memory.Load(context.Background(), func(e store.Entry) error {
		if e.Kind == entryUser && e.ID == stub.ID {
			t.Error("the forgotten user is stored still")
		}
		return nil
	})
	again, err := links[ircAddress].User(ctx, RemoteUserKey{ID: "old"}, RemoteUserOptions{})
	if err != nil || again.UserID() != stub.ID {
		t.Fatalf("made again: %v, %v", again, err)
	}
}

// remote is the server's alone: what a network client writes under it,
// on a message, an edit, or its profile, is dropped, as is what an Actor
// that is no link's writes there; and a key a client wrote before the
// server kept it is not shown.
func TestRemoteIsServerOnly(t *testing.T) {
	ctx := testContext(t)
	var bot *Bot
	config := extensionConfig(testExtension{"helper", func(r *Registrar) error {
		var err error
		bot, err = r.Bot("helper", BotOptions{})
		return err
	}})
	app, httpServer := newTestServer(t, config)
	guest := dialTestClient(t, httpServer)
	forged := map[string]any{"server": ircAddress, "room_id": "#chan"}

	sent := guest.reply(t, "message", map[string]any{"room_id": "general", "body": map[string]any{"text": "hi"}, "ext": map[string]any{"remote": forged, "x": 1}})
	messageID := sent["result"].(map[string]any)["message_id"].(string)
	m := lastMessage(t, ctx, bot.Actor, "general")
	if _, ok := m.Ext["remote"]; ok || string(m.Ext["x"]) != "1" {
		t.Fatalf("a guest's message: ext %v", m.Ext)
	}
	guest.reply(t, "message", map[string]any{"room_id": "general", "message_id": messageID, "body": map[string]any{"text": "hi again"}, "ext": map[string]any{"remote": forged}})
	if m := lastMessage(t, ctx, bot.Actor, "general"); m.MessageID.String() != messageID || m.Ext["remote"] != nil {
		t.Fatalf("a guest's edit: %+v", m)
	}
	you := guest.reply(t, "me", map[string]any{"ext": map[string]any{"remote": forged, "tz": "Europe/Oslo"}})["result"].(map[string]any)["you"]
	if ext := you.(map[string]any)["ext"].(map[string]any); ext["remote"] != nil || ext["tz"] != "Europe/Oslo" {
		t.Fatalf("a guest's me: %#v", you)
	}
	// An Actor that is no link's, a bot's, writes no remote either.
	if _, err := bot.Post(ctx, "general", "from the bot", WithRemote(remote.Ext{Server: ircAddress, RoomID: "#chan"})); err != nil {
		t.Fatal(err)
	}
	if m := lastMessage(t, ctx, bot.Actor, "general"); m.Ext != nil {
		t.Fatalf("the bot's post: ext %v", m.Ext)
	}
	// A remote a client wrote on its profile before the server kept the
	// key is not shown.
	app.mu.Lock()
	u := app.users.Get(guest.userID)
	u.Ext = u.Ext.With("remote", forged)
	current := u.profile()
	app.unlock()
	if _, ok := current.Ext["remote"]; ok || string(current.Ext["tz"]) != `"Europe/Oslo"` {
		t.Fatalf("a stale remote shows: %v", current.Ext)
	}
}

// A link acts as a person's account only when the operator lets its
// extension and the person granted the link, in a request of their own
// that the server handles; the extension only asks, in the server's
// words; revoking ends its sessions at once; what it writes as the
// person is a copy of the remote network's, with the link's server.
func TestDelegation(t *testing.T) {
	ctx := testContext(t)
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}}, binding{"other", []string{hooksAddress}})
	var bot *Bot
	config.Extensions = config.Extensions.Add(testExtension{"helper", func(r *Registrar) error {
		var err error
		bot, err = r.Bot("helper", BotOptions{})
		return err
	}})
	config.WebAuthn = testWebAuthn(t)
	config.Delegation = []string{"irc"}
	app, httpServer := newTestServer(t, config)
	irc, other := links[ircAddress], links[hooksAddress]
	ada, adaID := passkeyAccount(t, httpServer)
	guest := dialTestClient(t, httpServer)
	carol, err := irc.User(ctx, RemoteUserKey{ID: "carol"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// Neither consent yet: the operator lets irc, not other, and Ada
	// granted neither.
	if _, err := irc.Actor(ctx, adaID); !errors.Is(err, ErrNotDelegated) || irc.Delegated(adaID) {
		t.Fatalf("before Ada granted it: %v", err)
	}
	if _, err := other.Actor(ctx, adaID); !errors.Is(err, ErrDelegationDisabled) {
		t.Fatalf("a link the operator did not let: %v", err)
	}
	if reply := runLine(t, ada, "/delegate "+hooksAddress); errorCode(reply) != CodeDenied {
		t.Fatalf("/delegate to a link the operator did not let: %#v", reply)
	}
	if reply := runLine(t, ada, "/delegate wss://nowhere.example/ws"); errorCode(reply) != CodeInvalidParams {
		t.Fatalf("/delegate to no link: %#v", reply)
	}
	// Only a person grants it: not a guest, nor a bot, nor a remote user,
	// by the command or the method.
	if reply := runLine(t, guest, "/delegate "+ircAddress); errorCode(reply) != CodeDenied {
		t.Fatalf("a guest's /delegate: %#v", reply)
	}
	for _, actor := range []*Actor{bot.Actor, carol} {
		if _, err := actor.Call(ctx, "command", apron.CommandParams{RoomID: "general", Body: apron.Body{Text: "/delegate " + ircAddress}}); !errors.Is(err, ErrDenied) {
			t.Fatalf("%s's /delegate: %v", actor.UserID(), err)
		}
		if _, err := actor.Call(ctx, "account.delegate", map[string]any{"link": ircAddress}); !errors.Is(err, ErrDenied) {
			t.Fatalf("%s's account.delegate: %v", actor.UserID(), err)
		}
	}
	// Nor is anyone else's Actor a link's, whatever they granted, but its
	// own remote users'.
	for _, userID := range []string{guest.userID, "nobody", bot.UserID()} {
		if _, err := irc.Actor(ctx, userID); !errors.Is(err, ErrMayNotAct) {
			t.Fatalf("an Actor of %s: %v", userID, err)
		}
	}

	// The extension asks, in the server's words, with the command to run.
	if err := irc.RequestDelegation(ctx, adaID, "general", "You said the code as ada_irc."); err != nil {
		t.Fatal(err)
	}
	asked := ada.readUntil(t, func(frame map[string]any) bool { return frame["method"] == "message" })["params"].(map[string]any)
	text := asked["body"].(map[string]any)["text"].(string)
	if asked["from"].(map[string]any)["user_id"] != "~private" || !strings.Contains(text, "`/delegate "+ircAddress+"`") ||
		!strings.Contains(text, "> You said the code as ada_irc.") || !strings.Contains(text, "It cannot manage your account") {
		t.Fatalf("the ask: %#v", asked)
	}
	for _, step := range []struct {
		link   *Link
		userID string
		err    error
	}{
		{other, adaID, ErrDelegationDisabled},
		{irc, guest.userID, nil},
	} {
		if err := step.link.RequestDelegation(ctx, step.userID, "general", "please"); err == nil || (step.err != nil && !errors.Is(err, step.err)) {
			t.Errorf("RequestDelegation of %s: %v, want %v", step.userID, err, step.err)
		}
	}

	// Ada grants it, and is told what it lets the link do.
	ada.drain(t)
	if granted := privateReply(t, ada, "/delegate IRCS://IRC.example:6697"); !strings.HasPrefix(granted, "You let **irc** act as you for `"+ircAddress+"`. Only in these rooms, and their threads: General (`general`). There,") {
		t.Fatalf("/delegate: %q", granted)
	}
	listed := ada.reply(t, "account.delegations", map[string]any{})["result"].(map[string]any)["delegations"].([]any)
	if len(listed) != 1 || listed[0].(map[string]any)["link"] != ircAddress || listed[0].(map[string]any)["extension"] != "irc" || listed[0].(map[string]any)["allowed"] == nil {
		t.Fatalf("account.delegations: %#v", listed)
	}
	if !irc.Delegated(adaID) {
		t.Fatal("not Delegated once granted")
	}

	// What the link posts as Ada is a copy of the remote network's: its
	// remote names the link's server, whatever the extension said, and
	// the remote room and message.
	puppet, err := irc.Actor(ctx, adaID)
	if err != nil {
		t.Fatal(err)
	}
	posted, err := puppet.Post(ctx, "general", "from irc", WithRemote(remote.Ext{Server: "wss://evil.example", UserID: "mallory", RoomID: "#chan", MessageID: "x1"}))
	if err != nil {
		t.Fatal(err)
	}
	m := lastMessage(t, ctx, puppet, "general")
	if origin, _ := remote.Of(m.Ext); m.MessageID != posted || m.From.UserID != adaID || !origin.Equal(remote.Ext{Server: ircAddress, RoomID: "#chan", MessageID: "x1"}) || m.From.Ext != nil {
		t.Fatalf("the copy: %+v, ext %s", m, m.Ext["remote"])
	}
	if _, err := puppet.Post(ctx, "general", "no ids"); err != nil {
		t.Fatal(err)
	}
	if m := lastMessage(t, ctx, puppet, "general"); string(m.Ext["remote"]) != `{"server":"`+ircAddress+`"}` {
		t.Fatalf("a copy without ids: ext %s", m.Ext["remote"])
	}
	// An edit of what Ada wrote herself stays hers, not a copy, and one
	// of a copy keeps its remote, but what it names anew.
	mine := ada.reply(t, "message", map[string]any{"room_id": "general", "body": map[string]any{"text": "mine"}})["result"].(map[string]any)["message_id"].(string)
	if err := puppet.Edit(ctx, logIDOf(mine), "mine, edited", WithRemote(remote.Ext{RoomID: "#chan"})); err != nil {
		t.Fatal(err)
	}
	if m := lastMessage(t, ctx, puppet, "general"); m.MessageID.String() != mine || m.Body.Text != "mine, edited" || m.Ext["remote"] != nil {
		t.Fatalf("the edit: %+v, ext %s", m, m.Ext["remote"])
	}
	if err := puppet.Edit(ctx, posted, "from irc, edited", WithRemote(remote.Ext{At: 1700000000000})); err != nil {
		t.Fatal(err)
	}
	if m := lastMessage(t, ctx, puppet, "general"); m.MessageID != posted || !remoteOfExt(m.Ext).Equal(remote.Ext{Server: ircAddress, RoomID: "#chan", MessageID: "x1", At: 1700000000000}) {
		t.Fatalf("the copy's edit: %+v, ext %s", m, m.Ext["remote"])
	}
	// The link opens no connection as Ada, which would be sent what she
	// sees beyond the link's rooms.
	if _, err := puppet.Connect(SessionOptions{}); err == nil {
		t.Fatal("a link connected as a person")
	}

	// It may not manage the account, nor change its profile, avatar, or
	// status, nor grant or revoke, and does not show Ada present.
	if err := puppet.SetProfile(ctx, apron.MeParams{Name: apron.To("Not Ada")}); !errors.Is(err, ErrDenied) {
		t.Fatalf("SetProfile: %v", err)
	}
	for method, params := range map[string]any{
		"account.credentials":       map[string]any{},
		"account.delegations":       map[string]any{},
		"account.delegate":          map[string]any{"link": ircAddress},
		"account.delegation_revoke": map[string]any{"link": ircAddress},
		"status":                    map[string]any{"idle": 30},
		"command":                   apron.CommandParams{RoomID: "general", Body: apron.Body{Text: "/invite-device phone"}},
	} {
		if _, err := puppet.Call(ctx, method, params); !errors.Is(err, ErrDenied) {
			t.Errorf("%s as Ada by the link: %v", method, err)
		}
	}
	// Nor register push of any kind: what it registered would go on
	// waking an endpoint once the link may no longer act as Ada.
	for _, kind := range []string{"webpush", "webhook"} {
		if _, err := puppet.Call(ctx, "push_register", map[string]any{"kind": kind, "url": "https://push.example/x"}); !errors.Is(err, ErrDenied) {
			t.Errorf("push_register of %s as Ada by the link: %v", kind, err)
		}
	}
	// Nor remove every registration of a kind, which only the account
	// does (§4.9.1).
	app.mu.RLock()
	adaUser := app.users.Get(adaID)
	app.mu.RUnlock()
	addPush(app, adaUser, pushRegistration{URL: "https://push.example/ada", Triggers: defaultTriggers})
	if _, err := puppet.Call(ctx, "push_unregister", map[string]any{"kind": "webpush"}); !errors.Is(err, ErrDenied) {
		t.Errorf("push_unregister of every webpush as Ada by the link: %v", err)
	}
	app.mu.RLock()
	kept := app.pushes.Count(adaID)
	app.mu.RUnlock()
	if kept != 1 {
		t.Errorf("Ada's registrations after the link's push_unregister: %d", kept)
	}
	for _, line := range []string{"/delegate " + ircAddress, "/undelegate " + ircAddress, "/avatar"} {
		if _, err := puppet.Call(ctx, "command", apron.CommandParams{RoomID: "general", Body: apron.Body{Text: line}}); !errors.Is(err, ErrDenied) {
			t.Errorf("%s as Ada by the link: %v", line, err)
		}
	}
	app.mu.RLock()
	shown := app.users.Get(adaID).shownStatus()
	app.mu.RUnlock()
	if shown != statusOnline {
		t.Fatalf("Ada, connected, shows %q", shown)
	}

	// The extension revokes it: it acts as Ada no more, and keeps no
	// Actor of hers.
	if err := irc.Revoke(ctx, adaID); err != nil {
		t.Fatal(err)
	}
	if _, err := puppet.Post(ctx, "general", "after"); !errors.Is(err, ErrNotDelegated) {
		t.Fatalf("posted once revoked: %v", err)
	}
	irc.acting.mu.Lock()
	_, cached := irc.acting.actors[adaID]
	irc.acting.mu.Unlock()
	if cached || irc.Delegated(adaID) {
		t.Fatal("the Actor of a revoked grant stays")
	}

	// Ada grants it again with account.delegate, and revokes it herself,
	// with the method and with /undelegate.
	for _, revoke := range []func(){
		func() {
			if reply := ada.reply(t, "account.delegation_revoke", map[string]any{"link": ircAddress}); reply["result"] == nil {
				t.Fatalf("account.delegation_revoke: %#v", reply)
			}
		},
		func() {
			if text := privateReply(t, ada, "/undelegate "+ircAddress); !strings.Contains(text, "no longer acts as you") {
				t.Fatalf("/undelegate: %q", text)
			}
		},
	} {
		if reply := ada.reply(t, "account.delegate", map[string]any{"link": ircAddress}); reply["result"] == nil {
			t.Fatalf("account.delegate: %#v", reply)
		}
		puppet, err := irc.Actor(ctx, adaID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := puppet.Post(ctx, "general", "again"); err != nil {
			t.Fatal(err)
		}
		ada.drain(t)
		revoke()
		if _, err := puppet.Post(ctx, "general", "after"); err == nil {
			t.Fatal("posted once Ada revoked it")
		}
	}
	if reply := ada.reply(t, "account.delegation_revoke", map[string]any{"link": ircAddress}); errorCode(reply) != CodeInvalidParams {
		t.Fatalf("revoked twice: %#v", reply)
	}

	// Signing Ada out everywhere leaves her grant, so that it acts as her
	// again.
	if reply := runLine(t, ada, "/delegate "+ircAddress); reply["result"] == nil {
		t.Fatalf("/delegate again: %#v", reply)
	}
	puppet, err = irc.Actor(ctx, adaID)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.SignOut(ctx, adaID); err != nil {
		t.Fatal(err)
	}
	waitDisconnected(t, app, adaID)
	if _, err := puppet.Post(ctx, "general", "after a sign-out"); err != nil {
		t.Fatalf("after a sign-out: %v", err)
	}
	// With Ada away, the link's acts do not show her present.
	app.mu.RLock()
	shown = app.users.Get(adaID).shownStatus()
	app.mu.RUnlock()
	if shown != statusOffline {
		t.Fatalf("Ada, signed out, shows %q", shown)
	}
}

// remoteOfExt is ext's remote, or zero.
func remoteOfExt(ext apron.Ext) remote.Ext {
	origin, _ := remote.Of(ext)
	return origin
}

// /delegate is listed only for a person, on a server with a link the
// operator lets act as people; /undelegate only for one who granted one.
func TestDelegateCommandsListed(t *testing.T) {
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.WebAuthn = testWebAuthn(t)
	help := func(c *testClient) string { return privateReply(t, c, "/help") }
	_, plain := newTestServer(t, config)
	ada, _ := passkeyAccount(t, plain)
	if text := help(ada); strings.Contains(text, "/delegate") {
		t.Fatalf("/help without delegation: %s", text)
	}
	config = linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.WebAuthn = testWebAuthn(t)
	config.Delegation = []string{"irc"}
	_, httpServer := newTestServer(t, config)
	ada, _ = passkeyAccount(t, httpServer)
	guest := dialTestClient(t, httpServer)
	ada.drain(t)
	if text := help(guest); strings.Contains(text, "/delegate") {
		t.Fatalf("a guest's /help: %s", text)
	}
	if text := help(ada); !strings.Contains(text, "/delegate") || strings.Contains(text, "/undelegate") {
		t.Fatalf("/help: %s", text)
	}
	if text := privateReply(t, ada, "/delegate"); !strings.Contains(text, "No link acts as you") {
		t.Fatalf("/delegate: %s", text)
	}
	privateReply(t, ada, "/delegate "+ircAddress)
	if text := help(ada); !strings.Contains(text, "/undelegate") {
		t.Fatalf("/help once granted: %s", text)
	}
	if text := privateReply(t, ada, "/delegate"); !strings.Contains(text, "`"+ircAddress+"`, by irc") {
		t.Fatalf("/delegate: %s", text)
	}
}

// Live text a remote user streams is marked as its posts are.
func TestRemoteLiveTextIsMarked(t *testing.T) {
	ctx := testContext(t)
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.PublicURL = "https://chat.example"
	openServer(t, config, 10*time.Second)
	carol, err := links[ircAddress].User(ctx, RemoteUserKey{ID: "carol"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	w, err := carol.StreamAppend(ctx, "general", "Here:")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("text")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if m := lastMessage(t, ctx, carol, "general"); m.MessageID != w.MessageID() || !remoteOfExt(m.Ext).Equal(remote.Ext{Server: ircAddress, UserID: "carol"}) {
		t.Fatalf("the live text's message: %+v, ext %s", m, m.Ext["remote"])
	}
}

// A bot and a remote user are both owned by their extension's principal,
// and nothing else: an owned user is an account that the operator let in
// with its extension, and its user object names its owner; a person's
// names none.
func TestOwnedUsers(t *testing.T) {
	ctx := testContext(t)
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc-bridge", []string{ircAddress}}, binding{"other", nil})
	config.Extensions = config.Extensions.Add(testExtension{"helper", func(r *Registrar) error {
		_, err := r.Bot("helper", BotOptions{Name: "Helper"})
		return err
	}})
	app := openServer(t, config, 10*time.Second)
	aliceActor, err := links[ircAddress].User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	carol := addAccount(t, app, "carol")
	app.mu.Lock()
	// Sign-in restricted to nobody admits owned users all the same.
	app.allowlist = &allowlist{principals: map[Principal]bool{}}
	bot, alice := app.users.Get("helper"), app.users.Get(aliceActor.UserID())
	for _, check := range []struct {
		name string
		got  bool
	}{
		{"the bot is owned", bot.Owned() && bot.OwnedBy("~ext:helper") && bot.Bot && !bot.IsRemote()},
		{"the remote user is owned", alice.Owned() && alice.OwnedBy("~ext:irc-bridge") && !alice.Bot && alice.IsRemote()},
		{"nobody else owns them", !bot.OwnedBy("~ext:other") && !alice.OwnedBy("~ext:other") && !alice.OwnedBy("")},
		{"a person is not owned", !carol.Owned() && !carol.OwnedBy("") && !carol.IsRemote()},
		{"owned users are accounts", bot.Account() && alice.Account()},
		{"owned users are admitted", app.admittedLocked(bot) && app.admittedLocked(alice) && !app.admittedLocked(carol)},
	} {
		if !check.got {
			t.Errorf("%s: no", check.name)
		}
	}
	app.allowlist = nil
	app.mu.Unlock()
	for id, want := range map[string]User{
		"helper":            {Owner: "~ext:helper", Bot: true},
		aliceActor.UserID(): {Owner: "~ext:irc-bridge", Remote: remote.Ext{Server: ircAddress, UserID: "alice"}},
		carol.id:            {},
	} {
		if got, _ := hosts["other"].User(id); got.Owner != want.Owner || got.Bot != want.Bot || !got.Remote.Equal(want.Remote) || !got.Account {
			t.Errorf("%s: %+v", id, got)
		}
	}
}

// Format 2 of the store keeps owners as principal IDs, remote users with
// their remote, and grants as delegations, and reads them back.
func TestStoredLinks(t *testing.T) {
	ctx := testContext(t)
	memory := store.NewMemory()
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.Store = memory
	config.Delegation = []string{"irc"}
	app := openServer(t, config, 10*time.Second)
	if _, err := links[ircAddress].User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{Name: "Alice"}); err != nil {
		t.Fatal(err)
	}
	app.mu.Lock()
	ada := newUserState("ada", "Ada")
	ada.Identities = map[string]string{"webauthn": "ada"}
	ada.Delegations = map[string]users.Delegation{ircAddress: {Principal: "~ext:irc", At: 1700000000000}}
	app.users.Add(ada)
	app.users.Touch("ada")
	app.unlock()
	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if got := storedEntry(t, memory, users.EntryKind, "alice@irc.example:6697"); !strings.Contains(got, `"owner":"~ext:irc"`) ||
		!strings.Contains(got, `"remote":{"server":"`+ircAddress+`","user_id":"alice"}`) || strings.Contains(got, `"bot"`) {
		t.Fatalf("stored remote user %s", got)
	}
	if got := storedEntry(t, memory, users.EntryKind, "ada"); !strings.Contains(got, `"delegations":{"`+ircAddress+`":{"principal":"~ext:irc","at":1700000000000}}`) {
		t.Fatalf("stored person %s", got)
	}
	hosts, links = map[string]*Host{}, map[string]*Link{}
	config = linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.Store = memory
	config.Delegation = []string{"irc"}
	app = openServer(t, config, 10*time.Second)
	if user, _ := hosts["irc"].User("alice@irc.example:6697"); user.Owner != "~ext:irc" || user.Remote.UserID != "alice" || app.Stats().RemoteUsers != 1 {
		t.Fatalf("restored %+v", user)
	}
	if !links[ircAddress].Delegated("ada") {
		t.Fatal("the grant was not restored")
	}
}

// An extension's Actors act through its link's connections, however many
// users they act as: a bridge's remote users each post, join, and read as
// their own user, with their own limits, and the engine holds one
// connection for them all, which keeps its own identity, and acts as no
// user it does not name. Only an Actor that connects opens one more.
func TestActorsShareOneConnection(t *testing.T) {
	ctx := testContext(t)
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.MessagesPerMinute = 2
	app := openServer(t, config, 10*time.Second)
	irc := links[ircAddress]

	const remotes = 40
	actors := make([]*Actor, remotes)
	for i := range actors {
		remote, err := irc.User(ctx, RemoteUserKey{ID: fmt.Sprintf("nick%d", i)}, RemoteUserOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := remote.Join(ctx, "general"); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := remote.Post(ctx, "general", "hello from "+remote.UserID()); err != nil {
				t.Fatalf("%s: %v", remote.UserID(), err)
			}
		}
		actors[i] = remote
	}
	// Each remote user's limit is its own (MessagesPerMinute), and its
	// posts are its own.
	if _, err := actors[0].Post(ctx, "general", "a third"); !errors.Is(err, ErrRetryAfter) {
		t.Fatalf("a third post in a minute: %v", err)
	}
	history, err := actors[1].History(ctx, "general", HistoryOptions{})
	if err != nil || len(history) == 0 || history[len(history)-1].From.UserID != actors[remotes-1].UserID() {
		t.Fatalf("history of %d: %v", len(history), err)
	}
	stats := app.Stats()
	if stats.Engine.Local != 1 || stats.Sessions != 0 || stats.SignedIn != 0 || stats.RemoteUsers != remotes {
		t.Fatalf("%d remote users hold %+v", remotes, stats)
	}

	// The connection keeps its own identity, a system one, as its Actors
	// change their profiles, and acts as no user it does not name, nor as
	// one it may not act as.
	if err := actors[0].SetProfile(ctx, apron.MeParams{Name: apron.To("Nick")}); err != nil {
		t.Fatal(err)
	}
	carol := addAccount(t, app, "carol")
	err = irc.acting.with(ctx, func(p *principalConn) error {
		if got := p.conn.Identity(); got.UserID != "~ext:irc" {
			t.Errorf("the link's connection is %+v", got)
		}
		if _, err := p.conn.Call(ctx, "message", apron.MessageParams{RoomID: "general", Body: apron.Body{Text: "as nobody"}}); !errors.Is(err, ErrDenied) {
			t.Errorf("a request of no user: %v", err)
		}
		if _, err := p.conn.CallAs(ctx, carol.id, "room_join", apron.RoomJoinParams{RoomID: "general"}); !errors.Is(err, ErrDenied) {
			t.Errorf("a request as a user it may not act as: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if user, _ := hosts["irc"].User("~ext:irc"); user.ID != "" {
		t.Fatalf("the extension's identity is a user: %+v", user)
	}

	// An Actor that is to see its user's frames connects, which is the
	// one connection more; no other connection acts as another user.
	session, err := actors[0].Connect(SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if stats := app.Stats(); stats.Engine.Local != 2 || stats.Sessions != 1 {
		t.Fatalf("with a Session: %+v", stats)
	}
	if _, err := session.Conn().CallAs(ctx, actors[1].UserID(), "room_leave", apron.RoomLeaveParams{RoomID: "general"}); !errors.Is(err, ErrDenied) {
		t.Fatalf("a Session acting as another user: %v", err)
	}
	// Remote users show offline, connected or not: their link acts as
	// them.
	app.mu.RLock()
	shown := app.users.Get(actors[0].UserID()).shownStatus()
	app.mu.RUnlock()
	if shown != statusOffline {
		t.Fatalf("a remote user shows %q", shown)
	}
}

// A link's Actors' requests take connections of a pool, each its own
// while it runs: one that waits holds up no other, one that its
// extension's filter sends while it runs for another takes another, and
// the pool holds at most principalPoolSize, as many as were needed at
// once, however many remote users act.
func TestActorPool(t *testing.T) {
	ctx := testContext(t)
	var link *Link
	var gateMu sync.Mutex
	gate := make(chan struct{})
	entered := make(chan string, 2*principalPoolSize)
	var nested *Actor
	nestedErr := make(chan error, 1)
	config := extensionConfig(testExtension{"irc", func(r *Registrar) error {
		var err error
		link, err = r.Remote(ircAddress, generalLink)
		r.FilterMessage(func(ctx context.Context, d *Draft) error {
			switch d.Body.Text {
			case "block":
				gateMu.Lock()
				wait := gate
				gateMu.Unlock()
				entered <- d.From().ID
				select {
				case <-wait:
				case <-ctx.Done():
				}
			case "nest":
				_, err := nested.Post(ctx, "general", "from the filter")
				nestedErr <- err
			}
			return nil
		})
		return err
	}})
	app := openServer(t, config, 10*time.Second)
	remote := func(id string) *Actor {
		t.Helper()
		a, err := link.User(ctx, RemoteUserKey{ID: id}, RemoteUserOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Join(ctx, "general"); err != nil {
			t.Fatal(err)
		}
		return a
	}
	post := func(a *Actor, text string, done chan<- error) {
		_, err := a.Post(ctx, "general", text)
		done <- err
	}

	// A post its filter holds up holds up no other remote user's.
	slow, fast := remote("slow"), remote("fast")
	slowDone := make(chan error, 1)
	go post(slow, "block", slowDone)
	<-entered
	if _, err := fast.Post(ctx, "general", "meanwhile"); err != nil {
		t.Fatalf("a post while another waits: %v", err)
	}
	gateMu.Lock()
	close(gate)
	gate = make(chan struct{})
	gateMu.Unlock()
	if err := <-slowDone; err != nil {
		t.Fatal(err)
	}

	// The extension's filter, running for one remote user's post, posts
	// as another.
	nested = remote("nested")
	if _, err := remote("nester").Post(ctx, "general", "nest"); err != nil {
		t.Fatal(err)
	}
	if err := <-nestedErr; err != nil {
		t.Fatalf("a post from the filter: %v", err)
	}
	if got := app.Stats().Engine.Local; got != 2 {
		t.Fatalf("%d connections for two requests at once at most", got)
	}

	// At the cap, the next requests wait for a connection.
	remotes := make([]*Actor, principalPoolSize+4)
	for i := range remotes {
		remotes[i] = remote(fmt.Sprintf("many%d", i))
	}
	done := make(chan error, len(remotes))
	for _, a := range remotes {
		go post(a, "block", done)
	}
	for range principalPoolSize {
		<-entered
	}
	select {
	case id := <-entered:
		t.Fatalf("%s posted beyond the cap", id)
	case <-time.After(50 * time.Millisecond):
	}
	if got := app.Stats().Engine.Local; got != principalPoolSize {
		t.Fatalf("%d connections at the cap of %d", got, principalPoolSize)
	}
	gateMu.Lock()
	close(gate)
	gateMu.Unlock()
	for range remotes {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if got := app.Stats().Engine.Local; got != principalPoolSize {
		t.Fatalf("%d connections once done, for %d remote users", got, len(remotes))
	}
}

// The server frame lists ext:remote once the server has a link, also one
// bound at run time, and ext:account, for the grants to links, with
// --delegation, also without passkeys.
func TestServerFrameLinks(t *testing.T) {
	capabilities := func(frame map[string]any) []string {
		var names []string
		for _, name := range frame["params"].(map[string]any)["capabilities"].([]any) {
			names = append(names, name.(string))
		}
		return names
	}
	_, plain := newTestServer(t, DefaultConfig())
	_, frame := dialRaw(t, plain)
	if got := capabilities(frame); slices.Contains(got, "ext:remote") || slices.Contains(got, "ext:account") {
		t.Fatalf("a server without links, passkeys, or delegation lists %v", got)
	}

	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.Delegation = []string{"irc"}
	_, linked := newTestServer(t, config)
	_, frame = dialRaw(t, linked)
	if got := capabilities(frame); !slices.Contains(got, "ext:remote") || !slices.Contains(got, "ext:account") {
		t.Fatalf("a server with a link and delegation lists %v", got)
	}

	// A link bound at run time announces it to the connections open.
	hosts = map[string]*Host{}
	_, later := newTestServer(t, hostsConfig(hosts, "irc"))
	c := dialTestClient(t, later)
	if _, err := hosts["irc"].Remote(ircAddress, generalLink); err != nil {
		t.Fatal(err)
	}
	frame = c.readUntil(t, func(frame map[string]any) bool { return frame["method"] == "server" })
	if got := capabilities(frame); !slices.Contains(got, "ext:remote") || slices.Contains(got, "ext:account") {
		t.Fatalf("after a link is bound: %v", got)
	}
}

// A remote user its network marks as a bot holds the role bot, across a
// restart too, and is no extension's bot: its link acts as it as any
// remote user.
func TestRemoteUserBot(t *testing.T) {
	ctx := testContext(t)
	memory := store.NewMemory()
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.Store = memory
	app := openServer(t, config, 10*time.Second)
	irc := links[ircAddress]
	robot, err := irc.User(ctx, RemoteUserKey{ID: "robot"}, RemoteUserOptions{Name: "Robot", Bot: true})
	if err != nil {
		t.Fatal(err)
	}
	person, err := irc.User(ctx, RemoteUserKey{ID: "person"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string][]string{robot.UserID(): {RoleBot}, person.UserID(): nil} {
		if u, _ := hosts["irc"].User(id); !slices.Equal(u.Roles, want) || u.Bot {
			t.Fatalf("%s: %+v", id, u)
		}
	}
	if _, err := robot.Post(ctx, "general", "beep"); err != nil {
		t.Fatal(err)
	}
	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	hosts, links = map[string]*Host{}, map[string]*Link{}
	config = linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.Store = memory
	openServer(t, config, 10*time.Second)
	if u, _ := hosts["irc"].User(robot.UserID()); !slices.Equal(u.Roles, []string{RoleBot}) || u.Remote.UserID != "robot" {
		t.Fatalf("after a restart: %+v", u)
	}
}

// MoveLink re-homes a link's remote users, its grants, and its index
// entries to the address its extension binds now: the users keep their
// user_ids, and the new link acts as them, finds their messages, and
// keeps them across a restart.
func TestMoveLink(t *testing.T) {
	ctx := testContext(t)
	memory := store.NewMemory()
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.Store = memory
	app := openServer(t, config, 10*time.Second)
	alice, err := links[ircAddress].User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{Name: "Alice"})
	if err != nil {
		t.Fatal(err)
	}
	relayed, err := links[ircAddress].User(ctx, RemoteUserKey{Server: "wss://c.example/ws", ID: "x"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	id, err := alice.Post(ctx, "general", "hi", WithRemote(remote.Ext{RoomID: "#general", MessageID: "m1"}))
	if err != nil {
		t.Fatal(err)
	}
	app.mu.Lock()
	app.users.Get(alice.UserID()).Delegations = map[string]users.Delegation{ircAddress: {Principal: "~ext:irc", Rooms: []string{"general"}}}
	app.users.Touch(alice.UserID())
	app.mu.Unlock()
	if err := hosts["irc"].MoveLink(ctx, ircAddress, "irc://irc.example"); err == nil {
		t.Fatal("moved a link that is bound, to one that is not")
	}
	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	const moved = "irc://irc.example"
	for _, when := range []string{"once moved", "after a restart"} {
		hosts, links = map[string]*Host{}, map[string]*Link{}
		config = linksConfig(hosts, links, binding{"irc", []string{moved}})
		config.Store = memory
		app = openServer(t, config, 10*time.Second)
		irc := links[moved]
		if when == "once moved" {
			if err := hosts["irc"].MoveLink(ctx, ircAddress, moved); err != nil {
				t.Fatal(err)
			}
		}
		again, err := irc.User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
		if err != nil || again.UserID() != alice.UserID() {
			t.Fatalf("%s: alice is %v, %v", when, again, err)
		}
		if user, _ := hosts["irc"].User(alice.UserID()); !user.Remote.Equal(remote.Ext{Server: moved, UserID: "alice"}) {
			t.Fatalf("%s: alice's remote %+v", when, user.Remote)
		}
		if userID, ok := irc.UserID(RemoteUserKey{Server: "wss://c.example/ws", ID: "x"}); !ok || userID != relayed.UserID() {
			t.Fatalf("%s: the relayed user %q, %v", when, userID, ok)
		}
		if user, _ := hosts["irc"].User(relayed.UserID()); user.Remote.Via != moved {
			t.Fatalf("%s: the relayed user's remote %+v", when, user.Remote)
		}
		if linked, ok := irc.Find("#general", "m1"); !ok || linked.MessageID != id {
			t.Fatalf("%s: Find %+v, %v", when, linked, ok)
		}
		if got := irc.Remotes(id); len(got) != 1 || got[0].Message != "m1" {
			t.Fatalf("%s: Remotes %+v", when, got)
		}
		app.mu.RLock()
		_, grant := app.users.Get(alice.UserID()).Delegations[moved]
		app.mu.RUnlock()
		if !grant {
			t.Fatalf("%s: the grant did not move", when)
		}
		if err := app.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// MoveLink moves the index's entry of a remote message copied into two
// rooms to the later copy, which the index had, as a restart does.
func TestMoveLinkCopies(t *testing.T) {
	ctx := testContext(t)
	const moved = "irc://irc.example"
	for range 10 {
		memory := store.NewMemory()
		hosts, links := map[string]*Host{}, map[string]*Link{}
		config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
		config.Store = memory
		app, httpServer := newTestServer(t, config)
		irc := links[ircAddress]
		other := newRoomAs(t, dialTestClient(t, httpServer), "Other")
		alice, err := irc.User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := alice.Post(ctx, "general", "x", WithRemote(remote.Ext{RoomID: "#a", MessageID: "1"})); err != nil {
			t.Fatal(err)
		}
		// #a is other's now: the network's message posted there is a copy.
		options := generalLink
		options.Rooms = []LinkRoom{{Room: "general", Remote: "#b", Direction: LinkBoth}, {Room: other, Remote: "#a", Direction: LinkBoth}}
		if _, err := hosts["irc"].Remote(ircAddress, options); err != nil {
			t.Fatal(err)
		}
		copied, err := alice.Post(ctx, other, "x", WithRemote(remote.Ext{RoomID: "#a", MessageID: "1"}))
		if err != nil {
			t.Fatal(err)
		}
		if err := app.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		hosts, links = map[string]*Host{}, map[string]*Link{}
		config = linksConfig(hosts, links, binding{"irc", []string{moved}})
		config.Store = memory
		app = openServer(t, config, 10*time.Second)
		if err := hosts["irc"].MoveLink(ctx, ircAddress, moved); err != nil {
			t.Fatal(err)
		}
		if linked, ok := links[moved].Find("#a", "1"); !ok || linked.MessageID != copied {
			t.Fatalf("Find after MoveLink: %+v, %v; want %v", linked, ok, copied)
		}
		if err := app.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// The address a link moved from is the link's own for good: what the
// link wrote under it, and what is from its server under it, are not
// sent back out to the link, once moved and after a restart.
func TestMoveLinkAliases(t *testing.T) {
	ctx := testContext(t)
	const moved = "irc://irc.example"
	memory := store.NewMemory()
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.Store = memory
	app := openServer(t, config, 10*time.Second)
	alice, err := links[ircAddress].User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	id, err := alice.Post(ctx, "general", "from irc", WithRemote(remote.Ext{RoomID: "#general", MessageID: "m1"}))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	// relayed is a record of another link's act, of a user from the old
	// address.
	relayed := Event{Kind: EventMessage, Rooms: []string{"general"}, Link: hooksAddress, LinkRoom: "#hooks",
		Record: []byte(`{"room_id":"general","message_id":"1","log_id":"1","ext":{"remote":{"server":"` + ircAddress + `","via":"` + hooksAddress + `","user_id":"bob"}}}`)}
	for _, when := range []string{"once moved", "after a restart"} {
		hosts, links = map[string]*Host{}, map[string]*Link{}
		config = linksConfig(hosts, links, binding{"irc", []string{moved}})
		config.Store = memory
		app = openServer(t, config, 10*time.Second)
		irc := links[moved]
		if when == "once moved" {
			if err := hosts["irc"].MoveLink(ctx, ircAddress, moved); err != nil {
				t.Fatal(err)
			}
		}
		app.mu.RLock()
		record := app.rooms.Message(id.String()).Records()[0]
		app.mu.RUnlock()
		if e := eventOf(record); e.Link != ircAddress || len(irc.Outbound(e)) > 0 {
			t.Fatalf("%s: the link's record under the old address, of link %q, goes out to %q", when, e.Link, irc.Outbound(e))
		}
		if got := irc.Outbound(relayed); len(got) > 0 {
			t.Fatalf("%s: a record from the old address goes out to %q", when, got)
		}
		if err := app.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// MoveLink tells those who see a remote user moved of its ext.remote, and
// a user relayed from the address moved to, through the address moved
// from, is of that address without via.
func TestMoveLinkUsers(t *testing.T) {
	ctx := testContext(t)
	const moved = "irc://irc.example"
	memory := store.NewMemory()
	hosts, links := map[string]*Host{}, map[string]*Link{}
	config := linksConfig(hosts, links, binding{"irc", []string{ircAddress}})
	config.Store = memory
	app := openServer(t, config, 10*time.Second)
	alice, err := links[ircAddress].User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := alice.Join(ctx, "general"); err != nil {
		t.Fatal(err)
	}
	relayed, err := links[ircAddress].User(ctx, RemoteUserKey{Server: moved, ID: "y"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	hosts, links = map[string]*Host{}, map[string]*Link{}
	config = linksConfig(hosts, links, binding{"irc", []string{moved}})
	config.Store = memory
	_, httpServer := newTestServer(t, config)
	guest := dialTestClient(t, httpServer)
	if err := hosts["irc"].MoveLink(ctx, ircAddress, moved); err != nil {
		t.Fatal(err)
	}
	frame := guest.readUntil(t, func(frame map[string]any) bool {
		params, _ := frame["params"].(map[string]any)
		user, _ := params["new"].(map[string]any)
		return frame["method"] == "user" && user["user_id"] == alice.UserID()
	})
	if origin := remoteOfJSON(frame["params"].(map[string]any)["new"]); !origin.Equal(remote.Ext{Server: moved, UserID: "alice"}) {
		t.Fatalf("the user notification's remote %+v", origin)
	}
	if user, _ := hosts["irc"].User(relayed.UserID()); !user.Remote.Equal(remote.Ext{Server: moved, UserID: "y"}) {
		t.Fatalf("the user relayed from the address moved to: %+v", user.Remote)
	}
	if userID, ok := links[moved].UserID(RemoteUserKey{ID: "y"}); !ok || userID != relayed.UserID() {
		t.Fatalf("UserID of the user relayed from the address moved to: %q, %v", userID, ok)
	}
}

// A remote user's entry by identity that names no user of it is found
// again: UserID does not fail on it, and User makes no other user.
func TestRemoteUserStaleEntry(t *testing.T) {
	ctx := testContext(t)
	hosts, links := map[string]*Host{}, map[string]*Link{}
	app := openServer(t, linksConfig(hosts, links, binding{"irc", []string{ircAddress}}), 10*time.Second)
	irc := links[ircAddress]
	alice, err := irc.User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{})
	if err != nil {
		t.Fatal(err)
	}
	app.mu.Lock()
	app.remoteIDs[remoteKey{server: ircAddress, id: "ghost"}] = "ghost@irc.example:6697"
	app.remoteIDs[remoteKey{server: ircAddress, id: "alice"}] = "gone@irc.example:6697"
	app.mu.Unlock()
	if userID, ok := irc.UserID(RemoteUserKey{ID: "ghost"}); ok || userID != "" {
		t.Fatalf("UserID of a stale entry: %q, %v", userID, ok)
	}
	if userID, ok := irc.UserID(RemoteUserKey{ID: "alice"}); !ok || userID != alice.UserID() {
		t.Fatalf("UserID of alice: %q, %v", userID, ok)
	}
	if again, err := irc.User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{}); err != nil || again.UserID() != alice.UserID() {
		t.Fatalf("alice again: %v, %v", again, err)
	}
}

// A remote user's messages share its recorded object's ext while its
// name and remote stay, rather than keep a copy each; a new name makes
// another.
func TestRemoteUserFromShared(t *testing.T) {
	ctx := testContext(t)
	hosts, links := map[string]*Host{}, map[string]*Link{}
	app, _ := newTestServer(t, linksConfig(hosts, links, binding{"irc-bridge", []string{ircAddress}}))
	alice, err := links[ircAddress].User(ctx, RemoteUserKey{ID: "alice"}, RemoteUserOptions{Name: "Alice"})
	if err != nil {
		t.Fatal(err)
	}
	post := func(text string) uintptr {
		id, err := alice.Post(ctx, "general", text)
		if err != nil {
			t.Fatal(err)
		}
		app.mu.RLock()
		defer app.mu.RUnlock()
		from := app.rooms.Message(id.String()).From()
		if _, ok := remote.Of(from.Ext); !ok {
			t.Fatalf("from %+v", from)
		}
		return reflect.ValueOf(from.Ext).Pointer()
	}
	first, second := post("one"), post("two")
	if first != second {
		t.Fatal("two messages of one remote user keep an ext each")
	}
	if err := alice.SetProfile(ctx, apron.MeParams{Name: apron.To("Alice B")}); err != nil {
		t.Fatal(err)
	}
	if post("three") == first {
		t.Fatal("a renamed remote user's message shares the ext of its old name")
	}
}
