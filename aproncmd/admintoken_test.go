package aproncmd

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/client"
	"github.com/apron-chat/apron-server-go/aprond"
)

// --admin-token-file makes the account admin, an admin and a bot, and
// writes a token that signs in as it at each start.
func TestAdminTokenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admin-token")
	options, _ := parse(t, "--admin-token-file", path, "--store", "memory")
	config, err := serverConfig(*options)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(config.Roles[aprond.RoleAdmin], adminTokenUser) {
		t.Fatalf("roles = %v", config.Roles)
	}
	config.Extensions = []aprond.Extension{&adminToken{path: path}}
	server, err := aprond.Open(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Shutdown(t.Context()) })
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	token, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := client.Dial(t.Context(), "ws"+strings.TrimPrefix(httpServer.URL, "http")+"/ws", apron.AuthParams{Scheme: "token", Token: strings.TrimSpace(string(token))})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if you := conn.Identity(); you.UserID != adminTokenUser || !slices.Contains(you.Roles, aprond.RoleAdmin) || !slices.Contains(you.Roles, "bot") {
		t.Fatalf("signed in as %+v", you)
	}
}
