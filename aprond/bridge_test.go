package aprond

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/store"
)

// hostsConfig is a config whose extensions, named names, keep their Hosts
// in hosts as they start.
func hostsConfig(hosts map[string]*Host, names ...string) Config {
	config := DefaultConfig()
	for _, name := range names {
		config.Extensions = append(config.Extensions, testExtension{name, func(r *Registrar) error {
			hosts[name] = r.Host
			return nil
		}})
	}
	return config
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// A ghost is made on first use, as <extension>:<id> lowercased, and is
// the same user afterwards, across a restart too; it is its extension's
// alone, never a guest or a bot, and its user objects say it is a ghost.
func TestGhosts(t *testing.T) {
	ctx := testContext(t)
	memory := store.NewMemory()
	hosts := map[string]*Host{}
	config := hostsConfig(hosts, "irc-bridge", "other")
	config.Store = memory
	app := openServer(t, config, 10*time.Second)
	irc := hosts["irc-bridge"]

	alice, err := irc.Ghost(ctx, "Alice", GhostOptions{Name: "Alice (IRC)", Avatar: "https://example.com/alice.png"})
	if err != nil {
		t.Fatal(err)
	}
	if alice.UserID() != "irc-bridge:alice" {
		t.Fatalf("user_id %q", alice.UserID())
	}
	again, err := irc.Ghost(ctx, "alice", GhostOptions{Name: "Someone else"})
	if err != nil || again.UserID() != alice.UserID() {
		t.Fatalf("again: %v, %v", again, err)
	}
	user, ok := irc.User(alice.UserID())
	if !ok || user.Owner != "irc-bridge" || user.Bot || !user.Account || len(user.Roles) != 0 || user.Name != "Alice (IRC)" {
		t.Fatalf("user %+v", user)
	}
	if got := app.Stats().Ghosts; got != 1 {
		t.Fatalf("Stats.Ghosts = %d", got)
	}
	// Digits may start an id, as many networks' do.
	if numbered, err := irc.Ghost(ctx, "1234", GhostOptions{}); err != nil || numbered.UserID() != "irc-bridge:1234" {
		t.Fatalf("a numbered ghost: %v, %v", numbered, err)
	}

	for _, id := range []string{"", "a:b", "a@b", "a b", "a+b", "-a", "a.", "é", strings.Repeat("a", 65)} {
		if _, err := irc.Ghost(ctx, id, GhostOptions{}); err == nil {
			t.Errorf("Ghost(%q) made a ghost", id)
		}
	}
	if _, err := irc.Ghost(ctx, "bob", GhostOptions{Avatar: "http://example.com/bob.png"}); err == nil {
		t.Error("a ghost with an http avatar")
	}

	// Another extension's ghost of the same id is its own user, and it
	// cannot act as this extension's.
	theirs, err := hosts["other"].Ghost(ctx, "alice", GhostOptions{})
	if err != nil || theirs.UserID() != "other:alice" {
		t.Fatalf("the other extension's ghost: %v, %v", theirs, err)
	}
	if _, err := hosts["other"].Actor(ctx, alice.UserID()); !errors.Is(err, ErrMayNotAct) {
		t.Fatalf("another extension's Actor of the ghost: %v", err)
	}
	if _, err := hosts["other"].actor(alice.UserID()).Connect(SessionOptions{}); !errors.Is(err, ErrMayNotAct) {
		t.Fatalf("another extension connected as the ghost: %v", err)
	}

	// It posts, joins, and changes its profile as anyone, keeping the mark
	// that it is a ghost in its ext.
	if err := alice.Join(ctx, "general"); err != nil {
		t.Fatal(err)
	}
	posted, err := alice.Post(ctx, "general", "hello from irc")
	if err != nil {
		t.Fatal(err)
	}
	history, err := alice.History(ctx, "general", HistoryOptions{})
	if err != nil || len(history) == 0 || history[len(history)-1].MessageID != posted || history[len(history)-1].From.UserID != alice.UserID() {
		t.Fatalf("history %+v, %v", history, err)
	}
	if err := alice.SetProfile(ctx, apron.MeParams{Name: apron.To("Alice"), Ext: apron.Ext{}.With("irc-bridge", map[string]any{"nick": "Alice"})}); err != nil {
		t.Fatal(err)
	}
	app.mu.RLock()
	ext, name := string(app.users.Get(alice.UserID()).Ext["irc-bridge"]), app.users.Get(alice.UserID()).Name
	app.mu.RUnlock()
	if name != "Alice" || (ext != `{"ghost":true,"nick":"Alice"}` && ext != `{"nick":"Alice","ghost":true}`) {
		t.Fatalf("after SetProfile: %q, ext %s", name, ext)
	}

	// Nobody signs in as it, nor manages it: not even its extension, by
	// its requests or on a session of its.
	conn, err := alice.Conn()
	if err != nil {
		t.Fatal(err)
	}
	for method, params := range map[string]any{
		"auth":                map[string]any{"scheme": "guest"},
		"account.credentials": map[string]any{},
		"account.sign_out":    map[string]any{"others": true},
		"command":             apron.CommandParams{RoomID: "general", Body: apron.Body{Text: "/invite-device phone"}},
		"push_register":       map[string]any{"kind": "relay", "url": "https://push.example/x"},
	} {
		if _, err := conn.Call(ctx, method, params); !errors.Is(err, ErrDenied) {
			t.Errorf("%s on a ghost's session: %v", method, err)
		}
		if _, err := alice.Call(ctx, method, params); !errors.Is(err, ErrDenied) {
			t.Errorf("%s as a ghost: %v", method, err)
		}
	}

	// Its sessions closing leaves it, as it is no guest.
	session, err := alice.Connect(SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = session.Close()
	_ = conn.Close()
	if _, ok := irc.User(alice.UserID()); !ok {
		t.Fatal("the ghost went with its sessions")
	}

	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	hosts = map[string]*Host{}
	config = hostsConfig(hosts, "irc-bridge", "other")
	config.Store = memory
	app = openServer(t, config, 10*time.Second)
	user, ok = hosts["irc-bridge"].User("irc-bridge:alice")
	if !ok || user.Owner != "irc-bridge" || user.Bot || user.Name != "Alice" {
		t.Fatalf("after a restart: %+v, %v", user, ok)
	}
	if got := app.Stats().Ghosts; got != 3 {
		t.Fatalf("after a restart Stats.Ghosts = %d", got)
	}
	restored, err := hosts["irc-bridge"].Ghost(ctx, "ALICE", GhostOptions{})
	if err != nil || restored.UserID() != "irc-bridge:alice" {
		t.Fatalf("after a restart: %v, %v", restored, err)
	}
	if _, err := restored.Post(ctx, "general", "still here"); err != nil {
		t.Fatal(err)
	}
	if got := app.Stats().Ghosts; got != 3 {
		t.Fatalf("Stats.Ghosts = %d once the ghost is found again", got)
	}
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

// An extension posts as a person's account only when the operator lets it
// and the person allowed it in a request of their own; revoking that ends
// its sessions at once; what it posts as them is marked as its.
func TestDoublePuppets(t *testing.T) {
	ctx := testContext(t)
	hosts := map[string]*Host{}
	var kept *CommandCall
	var bot *Bot
	allowing := func(name string, more func(r *Registrar) error) Extension {
		return testExtension{name, func(r *Registrar) error {
			hosts[name] = r.Host
			r.Command(Command{Name: name + "-allow", Run: func(_ context.Context, call *CommandCall) (map[string]any, error) {
				kept = call
				return nil, call.AllowDoublePuppet()
			}})
			if more != nil {
				return more(r)
			}
			return nil
		}}
	}
	config := DefaultConfig()
	config.WebAuthn = testWebAuthn(t)
	config.DoublePuppet = []string{"irc"}
	config.Extensions = []Extension{
		allowing("irc", func(r *Registrar) error {
			r.Method("irc.allow", func(_ context.Context, call *MethodCall) (any, error) {
				return nil, call.AllowDoublePuppet()
			})
			var err error
			bot, err = r.Bot("relay", BotOptions{})
			return err
		}),
		allowing("other", nil),
	}
	app, httpServer := newTestServer(t, config)
	irc, other := hosts["irc"], hosts["other"]
	ada, adaID := passkeyAccount(t, httpServer)
	guest := dialTestClient(t, httpServer)
	ghost, err := irc.Ghost(ctx, "carol", GhostOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// Neither layer of consent yet: the operator lets irc, not other, and
	// Ada allowed neither.
	if _, err := irc.Actor(ctx, adaID); !errors.Is(err, ErrDoublePuppetNotAllowed) {
		t.Fatalf("before Ada allowed it: %v", err)
	}
	if _, err := other.Actor(ctx, adaID); !errors.Is(err, ErrDoublePuppetDisabled) {
		t.Fatalf("an extension the operator did not list: %v", err)
	}
	if reply := runLine(t, ada, "/other-allow"); errorCode(reply) != CodeInternalError {
		t.Fatalf("/other-allow: %#v", reply)
	}
	// Only a person's own request allows it: not a guest's, nor an
	// extension's session as its bot or ghost.
	if reply := runLine(t, guest, "/irc-allow"); errorCode(reply) != CodeDenied {
		t.Fatalf("a guest's /irc-allow: %#v", reply)
	}
	for _, actor := range []*Actor{bot.Actor, ghost} {
		if _, err := actor.Call(ctx, "command", apron.CommandParams{RoomID: "general", Body: apron.Body{Text: "/irc-allow"}}); !errors.Is(err, ErrDenied) {
			t.Fatalf("%s's /irc-allow: %v", actor.UserID(), err)
		}
	}
	// Nor anyone but a person's account, whatever they allowed, but the
	// users the extension owns, its bot and its ghost.
	for _, userID := range []string{guest.userID, "nobody"} {
		if _, err := irc.Actor(ctx, userID); !errors.Is(err, ErrMayNotAct) {
			t.Fatalf("an Actor of %s: %v", userID, err)
		}
	}
	for _, owned := range []*Actor{bot.Actor, ghost} {
		if a, err := irc.Actor(ctx, owned.UserID()); err != nil || a != owned {
			t.Fatalf("the Actor of %s: %v, %v", owned.UserID(), a, err)
		}
		if _, err := other.Actor(ctx, owned.UserID()); !errors.Is(err, ErrMayNotAct) {
			t.Fatalf("another extension's Actor of %s: %v", owned.UserID(), err)
		}
	}

	if reply := runLine(t, ada, "/irc-allow"); reply["result"] == nil {
		t.Fatalf("Ada's /irc-allow: %#v", reply)
	}
	if err := kept.AllowDoublePuppet(); err == nil {
		t.Fatal("AllowDoublePuppet once the command returned")
	}
	listed := ada.reply(t, "account.double_puppets", map[string]any{})["result"].(map[string]any)["double_puppets"].([]any)
	if len(listed) != 1 || listed[0].(map[string]any)["extension"] != "irc" || listed[0].(map[string]any)["allowed"] == nil {
		t.Fatalf("account.double_puppets: %#v", listed)
	}

	puppet, err := irc.Actor(ctx, adaID)
	if err != nil {
		t.Fatal(err)
	}
	posted, err := puppet.Post(ctx, "general", "from irc")
	if err != nil {
		t.Fatal(err)
	}
	if m := lastMessage(t, ctx, puppet, "general"); m.MessageID != posted || m.From.UserID != adaID || string(m.Ext["irc"]) != `{"via":"irc"}` {
		t.Fatalf("the double puppet's post: %+v, ext %s", m, m.Ext["irc"])
	}
	// The extension's own value under its key stays as it wrote it.
	if _, err := puppet.Post(ctx, "general", "with ext", WithExt(map[string]any{"nick": "ada"})); err != nil {
		t.Fatal(err)
	}
	if m := lastMessage(t, ctx, puppet, "general"); string(m.Ext["irc"]) != `{"nick":"ada"}` {
		t.Fatalf("ext %s", m.Ext["irc"])
	}
	// An edit of what Ada wrote herself is marked too; a ghost's posts
	// are, and a bot's are not.
	mine := ada.reply(t, "message", map[string]any{"room_id": "general", "body": map[string]any{"text": "mine"}})["result"].(map[string]any)["message_id"].(string)
	conn, err := puppet.Conn()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Call(ctx, "message", map[string]any{"message_id": mine, "room_id": "general", "body": map[string]any{"text": "mine, edited"}}); err != nil {
		t.Fatal(err)
	}
	if m := lastMessage(t, ctx, puppet, "general"); m.MessageID.String() != mine || string(m.Ext["irc"]) != `{"via":"irc"}` {
		t.Fatalf("the edit: %+v, ext %s", m, m.Ext["irc"])
	}
	if _, err := ghost.Post(ctx, "general", "from carol"); err != nil {
		t.Fatal(err)
	}
	if m := lastMessage(t, ctx, puppet, "general"); m.From.UserID != ghost.UserID() || string(m.Ext["irc"]) != `{"via":"irc"}` {
		t.Fatalf("the ghost's post: %+v", m)
	}
	if _, err := bot.Post(ctx, "general", "from the bot"); err != nil {
		t.Fatal(err)
	}
	if m := lastMessage(t, ctx, puppet, "general"); m.From.UserID != bot.UserID() || m.Ext != nil {
		t.Fatalf("the bot's post: %+v", m)
	}
	// It may not manage the account, nor change its profile or status, and
	// does not show Ada present.
	if err := puppet.SetProfile(ctx, apron.MeParams{Name: apron.To("Not Ada")}); !errors.Is(err, ErrDenied) {
		t.Fatalf("SetProfile: %v", err)
	}
	for method, params := range map[string]any{
		"account.credentials":          map[string]any{},
		"account.double_puppet_revoke": map[string]any{"extension": "other"},
		"status":                       map[string]any{"idle": 30},
		"push_register":                map[string]any{"kind": "relay", "url": "https://push.example/x"},
		"command":                      apron.CommandParams{RoomID: "general", Body: apron.Body{Text: "/invite-device phone"}},
	} {
		if _, err := conn.Call(ctx, method, params); !errors.Is(err, ErrDenied) {
			t.Errorf("%s on a double puppet's session: %v", method, err)
		}
		if _, err := puppet.Call(ctx, method, params); !errors.Is(err, ErrDenied) {
			t.Errorf("%s as a double puppet: %v", method, err)
		}
	}
	app.mu.RLock()
	shown := app.users.Get(adaID).shownStatus()
	app.mu.RUnlock()
	if shown != statusOnline {
		t.Fatalf("Ada, connected, shows %q", shown)
	}

	// The extension revokes it: its sessions close, and it posts as Ada
	// no more.
	session, err := puppet.Connect(SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := irc.RevokeDoublePuppet(ctx, adaID); err != nil {
		t.Fatal(err)
	}
	<-session.Done()
	if !errors.Is(session.Err(), ErrDoublePuppetNotAllowed) {
		t.Fatalf("the session closed with %v", session.Err())
	}
	if _, err := puppet.Post(ctx, "general", "after"); !errors.Is(err, ErrDoublePuppetNotAllowed) {
		t.Fatalf("posted once revoked: %v", err)
	}
	if _, err := irc.Actor(ctx, adaID); !errors.Is(err, ErrDoublePuppetNotAllowed) {
		t.Fatalf("once revoked: %v", err)
	}

	// Ada allows it again, with the extension's method, and then revokes
	// it herself.
	if reply := ada.reply(t, "irc.allow", map[string]any{}); reply["result"] == nil {
		t.Fatalf("irc.allow: %#v", reply)
	}
	if _, err := puppet.Post(ctx, "general", "again"); err != nil {
		t.Fatal(err)
	}
	session, err = puppet.Connect(SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if reply := ada.reply(t, "account.double_puppet_revoke", map[string]any{"extension": "irc"}); reply["result"] == nil {
		t.Fatalf("account.double_puppet_revoke: %#v", reply)
	}
	<-session.Done()
	if reply := ada.reply(t, "account.double_puppet_revoke", map[string]any{"extension": "irc"}); errorCode(reply) != CodeInvalidParams {
		t.Fatalf("revoked twice: %#v", reply)
	}
	if _, err := puppet.Post(ctx, "general", "after"); err == nil {
		t.Fatal("posted once Ada revoked it")
	}

	// Signing Ada out everywhere closes the extension's sessions as her,
	// and leaves her grant, so that it connects again.
	if reply := runLine(t, ada, "/irc-allow"); reply["result"] == nil {
		t.Fatalf("/irc-allow again: %#v", reply)
	}
	session, err = puppet.Connect(SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.SignOut(ctx, adaID); err != nil {
		t.Fatal(err)
	}
	<-session.Done()
	waitDisconnected(t, app, adaID)
	if _, err := puppet.Post(ctx, "general", "after a sign-out"); err != nil {
		t.Fatalf("after a sign-out: %v", err)
	}
	// With Ada away, the extension's session does not show her present.
	app.mu.RLock()
	shown = app.users.Get(adaID).shownStatus()
	app.mu.RUnlock()
	if shown != statusOffline {
		t.Fatalf("Ada, signed out, shows %q", shown)
	}
}

// Live text a ghost streams is marked as its extension's, as its posts are.
func TestGhostLiveTextIsMarked(t *testing.T) {
	ctx := testContext(t)
	hosts := map[string]*Host{}
	config := hostsConfig(hosts, "irc")
	config.PublicURL = "https://chat.example"
	openServer(t, config, 10*time.Second)
	ghost, err := hosts["irc"].Ghost(ctx, "carol", GhostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	w, err := ghost.StreamAppend(ctx, "general", "Here:")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("text")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if m := lastMessage(t, ctx, ghost, "general"); m.MessageID != w.MessageID() || string(m.Ext["irc"]) != `{"via":"irc"}` {
		t.Fatalf("the live text's message: %+v, ext %s", m, m.Ext["irc"])
	}
}

// A bot and a ghost are both owned by their extension, and nothing else:
// an owned user is an account that the operator let in with its
// extension, and its user object names its owner; a person's names none.
func TestOwnedUsers(t *testing.T) {
	ctx := testContext(t)
	hosts := map[string]*Host{}
	config := hostsConfig(hosts, "irc-bridge", "other")
	config.Extensions = append(config.Extensions, testExtension{"helper", func(r *Registrar) error {
		_, err := r.Bot("helper", BotOptions{Name: "Helper"})
		return err
	}})
	app := openServer(t, config, 10*time.Second)
	ghost, err := hosts["irc-bridge"].Ghost(ctx, "alice", GhostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	carol := addAccount(t, app, "carol")
	app.mu.Lock()
	// Sign-in restricted to nobody admits owned users all the same.
	app.allowlist = &allowlist{principals: map[Principal]bool{}}
	bot, alice := app.users.Get("helper"), app.users.Get(ghost.UserID())
	for _, check := range []struct {
		name string
		got  bool
	}{
		{"the bot is owned", bot.Owned() && bot.OwnedBy("helper") && bot.Bot && !bot.Ghost()},
		{"the ghost is owned", alice.Owned() && alice.OwnedBy("irc-bridge") && !alice.Bot && alice.Ghost()},
		{"nobody else owns them", !bot.OwnedBy("other") && !alice.OwnedBy("other") && !alice.OwnedBy("")},
		{"a person is not owned", !carol.Owned() && !carol.OwnedBy("") && !carol.Ghost()},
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
		"helper":       {Owner: "helper", Bot: true},
		ghost.UserID(): {Owner: "irc-bridge"},
		carol.id:       {},
	} {
		if got, _ := hosts["other"].User(id); got.Owner != want.Owner || got.Bot != want.Bot || !got.Account {
			t.Errorf("%s: %+v", id, got)
		}
	}
}

// An extension's Actors act through its one connection, however many
// users they act as: a bridge's ghosts each post, join, and read as
// their own user, with their own limits, and the engine holds one
// connection for them all, which keeps its own identity, and acts as no
// user it does not name. Only an Actor that connects opens one more.
func TestActorsShareOneConnection(t *testing.T) {
	ctx := testContext(t)
	hosts := map[string]*Host{}
	config := hostsConfig(hosts, "irc")
	config.MessagesPerMinute = 2
	app := openServer(t, config, 10*time.Second)
	irc := hosts["irc"]

	const ghosts = 40
	actors := make([]*Actor, ghosts)
	for i := range actors {
		ghost, err := irc.Ghost(ctx, fmt.Sprintf("nick%d", i), GhostOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := ghost.Join(ctx, "general"); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := ghost.Post(ctx, "general", "hello from "+ghost.UserID()); err != nil {
				t.Fatalf("%s: %v", ghost.UserID(), err)
			}
		}
		actors[i] = ghost
	}
	// Each ghost's limit is its own (MessagesPerMinute), and its posts
	// are its own.
	if _, err := actors[0].Post(ctx, "general", "a third"); !errors.Is(err, ErrRetryAfter) {
		t.Fatalf("a third post in a minute: %v", err)
	}
	history, err := actors[1].History(ctx, "general", HistoryOptions{})
	if err != nil || len(history) == 0 || history[len(history)-1].From.UserID != actors[ghosts-1].UserID() {
		t.Fatalf("history of %d: %v", len(history), err)
	}
	stats := app.Stats()
	if stats.Engine.Local != 1 || stats.Sessions != 0 || stats.SignedIn != 0 || stats.Ghosts != ghosts {
		t.Fatalf("%d ghosts hold %+v", ghosts, stats)
	}

	// The connection keeps its own identity, a system one, as its Actors
	// change their profiles, and acts as no user it does not name, nor as
	// one it may not act as.
	if err := actors[0].SetProfile(ctx, apron.MeParams{Name: apron.To("Nick")}); err != nil {
		t.Fatal(err)
	}
	carol := addAccount(t, app, "carol")
	err = irc.withPrincipal(ctx, func(p *principalConn) error {
		if got := p.conn.Identity(); got.UserID != "~ext:irc" {
			t.Errorf("the extension's connection is %+v", got)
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
	if user, _ := irc.User("~ext:irc"); user.ID != "" {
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
	// Ghosts show offline, connected or not: their extension acts as them.
	app.mu.RLock()
	shown := app.users.Get(actors[0].UserID()).shownStatus()
	app.mu.RUnlock()
	if shown != statusOffline {
		t.Fatalf("a ghost shows %q", shown)
	}
}

// An extension's Actors' requests take connections of a pool, each its
// own while it runs: one that waits holds up no other, one that its
// extension's filter sends while it runs for another takes another, and
// the pool holds at most principalPoolSize, as many as were needed at
// once, however many ghosts act.
func TestActorPool(t *testing.T) {
	ctx := testContext(t)
	var host *Host
	var gateMu sync.Mutex
	gate := make(chan struct{})
	entered := make(chan string, 2*principalPoolSize)
	var nested *Actor
	nestedErr := make(chan error, 1)
	config := extensionConfig(testExtension{"irc", func(r *Registrar) error {
		host = r.Host
		r.FilterMessage(func(ctx context.Context, d *Draft) error {
			switch d.Body.Text {
			case "block":
				gateMu.Lock()
				wait := gate
				gateMu.Unlock()
				entered <- d.From.ID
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
		return nil
	}})
	app := openServer(t, config, 10*time.Second)
	ghost := func(id string) *Actor {
		t.Helper()
		a, err := host.Ghost(ctx, id, GhostOptions{})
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

	// A post its filter holds up holds up no other ghost's.
	slow, fast := ghost("slow"), ghost("fast")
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

	// The extension's filter, running for one ghost's post, posts as
	// another.
	nested = ghost("nested")
	if _, err := ghost("nester").Post(ctx, "general", "nest"); err != nil {
		t.Fatal(err)
	}
	if err := <-nestedErr; err != nil {
		t.Fatalf("a post from the filter: %v", err)
	}
	if got := app.Stats().Engine.Local; got != 2 {
		t.Fatalf("%d connections for two requests at once at most", got)
	}

	// At the cap, the next requests wait for a connection.
	ghosts := make([]*Actor, principalPoolSize+4)
	for i := range ghosts {
		ghosts[i] = ghost(fmt.Sprintf("many%d", i))
	}
	done := make(chan error, len(ghosts))
	for _, a := range ghosts {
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
	for range ghosts {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if got := app.Stats().Engine.Local; got != principalPoolSize {
		t.Fatalf("%d connections once done, for %d ghosts", got, len(ghosts)+4)
	}
}
