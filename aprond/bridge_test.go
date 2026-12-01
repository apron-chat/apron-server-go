package aprond

import (
	"context"
	"errors"
	"strings"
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
	if !ok || !user.Ghost || user.Bot || !user.Account || len(user.Roles) != 0 || user.Name != "Alice (IRC)" {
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
	if _, err := hosts["other"].actor(alice.UserID(), actorGhost).Connect(SessionOptions{}); err == nil {
		t.Fatal("another extension connected as the ghost")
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

	// Nobody signs in as it, nor manages it: not even its extension's
	// session.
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
	if !ok || !user.Ghost || user.Name != "Alice" {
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
