package aprond

import (
	"testing"

	"github.com/apron-chat/apron-server-go/aprond/internal/push"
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
