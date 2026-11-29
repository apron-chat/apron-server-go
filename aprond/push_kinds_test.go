package aprond

import (
	"encoding/json/jsontext"
	"slices"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/aprond/internal/push"
	"github.com/apron-chat/apron-server-go/aprond/internal/users"
	"github.com/apron-chat/apron-server-go/store"
)

// pushKinds describes each kind that package push implements, in its
// order, with the same scopes, so that the registrations and the server
// agree on what a kind supports.
func TestPushKinds(t *testing.T) {
	if len(pushKinds) != len(push.Kinds) {
		t.Fatalf("%d kinds, package push has %d", len(pushKinds), len(push.Kinds))
	}
	for i, kind := range pushKinds {
		if kind.Kind != push.Kinds[i] || kind.register == nil || kind.config == nil || kind.deliver == nil {
			t.Errorf("kind %d: %+v, package push has %+v", i, kind.Kind, push.Kinds[i])
		}
	}
}

// A stored registration of a kind the server does not implement, such as
// one a newer server stored, is not loaded, and stays in the store for a
// server that implements it again.
func TestStoredRegistrationOfUnknownKind(t *testing.T) {
	memory := store.NewMemory()
	if err := memory.Apply([]store.Entry{
		{Kind: entryUser, ID: "erin", Value: encodeJSON(users.Stored{Name: "Erin", Passkey: jsontext.Value(`{"handle":"aA=="}`)})},
	}); err != nil {
		t.Fatal(err)
	}
	if err := memory.Apply(pushEntries(
		&pushRegistration{User: "erin", Kind: "relay", URL: "https://relay.example/erin", Renewed: time.Now()},
		&pushRegistration{User: "erin", Kind: "retired", URL: "https://retired.example/erin", Renewed: time.Now()},
	)); err != nil {
		t.Fatal(err)
	}
	app, _, stop := startWith(t, memory, t.TempDir(), func(*Config) {})
	app.mu.RLock()
	loaded := app.pushes.Len()
	app.mu.RUnlock()
	if loaded != 1 {
		t.Fatalf("%d registrations loaded", loaded)
	}
	stop()
	var stored []string
	if err := memory.Load(func(e store.Entry) error {
		if e.Kind == entryPush {
			stored = append(stored, e.ID)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(stored) != 2 || !slices.Contains(stored, push.Key("erin", "https://retired.example/erin")) {
		t.Fatalf("stored registrations: %v", stored)
	}
}
