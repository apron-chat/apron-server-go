package aprond

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/store"
)

// Secrets are sealed in the store, bound to their extension and key,
// and resealed with the first key once it is rotated.
func TestSecrets(t *testing.T) {
	ctx := testContext(t)
	const (
		oldKey   = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="
		newKey   = "ICEiIyQlJicoKSorLC0uLzAxMjM0NTY3ODk6Ozw9Pj8"
		otherKey = "QEFCQ0RFRkdISUpLTE1OT1BRUlNUVVZXWFlaW1xdXl8="
	)
	memory := store.NewMemory()
	var hosts map[string]*Host
	open := func(keys ...string) *Server {
		hosts = map[string]*Host{}
		config := hostsConfig(hosts, "bridge", "other")
		config.Store = memory
		config.SecretKeys = keys
		return openServer(t, config, 10*time.Second)
	}
	stored := func(name, key string) string {
		t.Helper()
		var raw string
		if _, err := hosts[name].Store().Get(secretPrefix+key, &raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}

	app := open()
	if err := hosts["bridge"].Secrets().Set("token ada", "xoxp-1"); !errors.Is(err, ErrNoSecretKey) {
		t.Fatalf("without a key: %v", err)
	}
	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	config := DefaultConfig()
	config.SecretKeys = []string{"short"}
	if _, err := Open(config); err == nil || !strings.Contains(err.Error(), "32 bytes") {
		t.Fatalf("a short key: %v", err)
	}

	app = open(oldKey)
	secrets := hosts["bridge"].Secrets()
	for _, key := range []string{"token ada", "token bob"} {
		if err := secrets.Set(key, "xoxp-"+key); err != nil {
			t.Fatal(err)
		}
	}
	if err := secrets.Set("apron:x", "v"); err == nil {
		t.Fatal("a reserved key")
	}
	if value, ok, err := secrets.Get("token ada"); value != "xoxp-token ada" || !ok || err != nil {
		t.Fatalf("Get = %q, %v, %v", value, ok, err)
	}
	if _, ok, err := secrets.Get("token carol"); ok || err != nil {
		t.Fatalf("Get of none = %v, %v", ok, err)
	}
	if raw := stored("bridge", "token ada"); strings.Contains(raw, "xoxp") || raw == "" {
		t.Fatalf("stored %q", raw)
	}
	if keys := secrets.Keys("token "); len(keys) != 2 || keys[0] != "token ada" {
		t.Fatalf("Keys = %q", keys)
	}
	if keys := hosts["bridge"].Store().Keys(""); len(keys) != 0 {
		t.Fatalf("the KV lists %q", keys)
	}
	// Another extension's value, or another key's, does not open.
	if err := hosts["other"].Store().put(secretPrefix+"token ada", stored("bridge", "token ada")); err != nil {
		t.Fatal(err)
	}
	if err := hosts["bridge"].Store().put(secretPrefix+"token moved", stored("bridge", "token ada")); err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string]string{"other": "token ada", "bridge": "token moved"} {
		if _, _, err := hosts[name].Secrets().Get(key); err == nil {
			t.Fatalf("%s's %s opened", name, key)
		}
	}
	if err := secrets.Delete("token moved"); err != nil {
		t.Fatal(err)
	}
	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	// Rotated: the old key opens, and the first use reseals with the new.
	app = open(newKey, oldKey)
	before := stored("bridge", "token bob")
	if value, _, err := hosts["bridge"].Secrets().Get("token bob"); value != "xoxp-token bob" || err != nil {
		t.Fatalf("after the rotation: %q, %v", value, err)
	}
	if stored("bridge", "token bob") == before {
		t.Fatal("not resealed")
	}
	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	app = open(newKey)
	if value, _, err := hosts["bridge"].Secrets().Get("token ada"); value != "xoxp-token ada" || err != nil {
		t.Fatalf("the old key gone: %q, %v", value, err)
	}
	if err := app.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	open(otherKey)
	if _, _, err := hosts["bridge"].Secrets().Get("token ada"); err == nil || !strings.Contains(err.Error(), "no longer has") {
		t.Fatalf("with another key: %v", err)
	}
}
