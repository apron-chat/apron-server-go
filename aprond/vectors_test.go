package aprond

import (
	"encoding/json/v2"
	"os"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron/ext/remote"
)

// The trusted federation recipe's vectors that aprond computes beyond
// package apron/ext/remote
// (testdata/apron/recipes/trusted_federation.json; apron/ext/remote's
// TestTrustedFederationVectors says where the other groups are read): a
// new remote user's user_id on a server with no other remote users, and
// whether the server takes a link's webhook url.
func TestTrustedFederationVectors(t *testing.T) {
	raw, err := os.ReadFile("../testdata/apron/recipes/trusted_federation.json")
	if err != nil {
		t.Fatalf("%v: run git submodule update --init testdata/apron", err)
	}
	var v struct {
		RemoteUserIDs []struct {
			Name  string `json:"name"`
			Input struct {
				UserID string `json:"user_id"`
				Server string `json:"server"`
			} `json:"input"`
			Want struct {
				UserID  string `json:"user_id"`
				Refused bool   `json:"refused"`
			} `json:"want"`
		} `json:"remote_user_ids"`
		Webhooks []struct {
			Name  string `json:"name"`
			Input struct {
				URL    string `json:"url"`
				Server string `json:"server"`
			} `json:"input"`
			Want struct {
				Accepted bool `json:"accepted"`
			} `json:"want"`
		} `json:"link_webhook_urls"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.RemoteUserIDs) == 0 || len(v.Webhooks) == 0 {
		t.Fatalf("%d remote_user_ids, %d link_webhook_urls", len(v.RemoteUserIDs), len(v.Webhooks))
	}
	s := openServer(t, Config{}, 10*time.Second)
	for _, c := range v.RemoteUserIDs {
		// As Link.User makes a new remote user.
		err := remote.CheckID(c.Input.UserID)
		var got string
		if err == nil {
			s.mu.Lock()
			got, err = s.newRemoteUserIDLocked(c.Input.UserID, c.Input.Server)
			s.mu.Unlock()
		}
		switch {
		case c.Want.Refused && err == nil:
			t.Errorf("remote_user_ids %q: %q, want refused", c.Name, got)
		case !c.Want.Refused && (err != nil || got != c.Want.UserID):
			t.Errorf("remote_user_ids %q: %q, %v; want %q", c.Name, got, err, c.Want.UserID)
		}
	}
	for _, c := range v.Webhooks {
		if _, problem := linkWebhookURL(c.Input.URL, c.Input.Server); (problem == "") != c.Want.Accepted {
			t.Errorf("link_webhook_urls %q: %q, problem %q; want accepted %v", c.Name, c.Input.URL, problem, c.Want.Accepted)
		}
	}
}
