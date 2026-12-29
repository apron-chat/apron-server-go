package aproncmd

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/client"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/ext"
	"github.com/apron-chat/apron-server-go/store"
)

// --admin-token-file makes the account admin, an admin and a bot, and
// writes a token that signs in as it at each start: ServerConfig's
// config has the AdminToken that does, as Run's does.
func TestAdminTokenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admin-token")
	options, _ := parse(t, "--admin-token-file", path, "--store", "memory")
	config, err := ServerConfig(*options)
	if err != nil {
		t.Fatal(err)
	}
	extensions := config.Extensions.Extensions()
	if !slices.Contains(config.Roles[aprond.RoleAdmin], adminTokenUser) || len(extensions) != len(ext.Defaults().Extensions())+1 {
		t.Fatalf("roles %v, extensions %v", config.Roles, extensions)
	}
	if admin, ok := extensions[len(extensions)-1].(*AdminToken); !ok || admin.File != path {
		t.Fatalf("extension %#v", extensions[len(extensions)-1])
	}
	url, _ := serveAdmin(t, config)
	token, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if you := signInAs(t, url, strings.TrimSpace(string(token))); you.UserID != adminTokenUser || !slices.Contains(you.Roles, aprond.RoleAdmin) || !slices.Contains(you.Roles, "bot") {
		t.Fatalf("signed in as %+v", you)
	}
	// It is the operator's admin, which makes invite codes too.
	conn, err := client.Dial(t.Context(), url, apron.AuthParams{Scheme: "token", Token: strings.TrimSpace(string(token))})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Command(t.Context(), apron.CommandParams{RoomID: "general", Body: apron.Body{Text: "/invite-code 1"}}); err != nil {
		t.Fatalf("the admin's /invite-code: %v", err)
	}
}

// AdminToken.AddTo makes an admin with the user_id asked for, whose
// token Token holds once the server is open, keeping the roles the config
// grants already; each start issues another, and keeps at most ten.
func TestAdminTokenAddTo(t *testing.T) {
	// A Memory keeps its entries for a server started again.
	db := store.NewMemory()
	start := func() (*AdminToken, string, func()) {
		config := aprond.DefaultConfig()
		config.Store = db
		config.Extensions = ext.Minimal()
		config.Roles = map[string][]string{aprond.RoleAdmin: {"ada"}, aprond.RoleModerator: {"mo"}}
		admin := &AdminToken{UserID: "ops"}
		admin.AddTo(&config)
		if extensions := config.Extensions.Extensions(); !slices.Equal(config.Roles[aprond.RoleAdmin], []string{"ada", "ops"}) || !slices.Equal(config.Roles[aprond.RoleModerator], []string{"mo"}) ||
			len(extensions) != 1 || extensions[0] != admin {
			t.Fatalf("roles %v, extensions %v", config.Roles, extensions)
		}
		url, stop := serveAdmin(t, config)
		return admin, url, stop
	}
	var tokens []string
	for range 12 {
		admin, url, stop := start()
		tokens = append(tokens, admin.Token)
		if you := signInAs(t, url, admin.Token); you.UserID != "ops" || !slices.Contains(you.Roles, aprond.RoleAdmin) {
			t.Fatalf("signed in as %+v", you)
		}
		stop()
	}
	_, url, _ := start()
	if you := signInAs(t, url, tokens[len(tokens)-1]); you.UserID != "ops" {
		t.Fatalf("the latest token signs in as %+v", you)
	}
	if _, err := client.Dial(t.Context(), url, apron.AuthParams{Scheme: "token", Token: tokens[0]}); err == nil {
		t.Fatal("the oldest token still signs in")
	}
}

// An AdminToken whose account Config.Roles does not make an admin fails
// to start.
func TestAdminTokenWithoutRole(t *testing.T) {
	config := aprond.DefaultConfig()
	config.Store = store.NewMemory()
	config.Extensions = ext.Minimal().Add(&AdminToken{})
	if _, err := aprond.Open(config); err == nil || !strings.Contains(err.Error(), "an admin") {
		t.Fatalf("Open = %v", err)
	}
}

// serveAdmin opens a server with config, and serves it until stop, or
// the test ends; it returns its WebSocket URL.
func serveAdmin(t *testing.T, config aprond.Config) (url string, stop func()) {
	t.Helper()
	server, err := aprond.Open(config)
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(server.Handler())
	stop = sync.OnceFunc(func() {
		httpServer.Close()
		if err := server.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(stop)
	return "ws" + strings.TrimPrefix(httpServer.URL, "http") + "/ws", stop
}

// signInAs signs in to url with token, and returns who it is.
func signInAs(t *testing.T, url, token string) apron.User {
	t.Helper()
	conn, err := client.Dial(t.Context(), url, apron.AuthParams{Scheme: "token", Token: token})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	return conn.Identity()
}
