package federation

import (
	"encoding/json/v2"
	"os"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
)

// The trusted federation recipe's vectors that a mirror computes
// (testdata/apron/recipes/trusted_federation.json; apron/ext/remote's
// TestTrustedFederationVectors says where the other groups are read):
// the request id it sends for its user's request, what it makes of the
// owner's reply to its sign-in, and how it reads an invite.
func TestTrustedFederationVectors(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/apron/recipes/trusted_federation.json")
	if err != nil {
		t.Fatalf("%v: run git submodule update --init testdata/apron", err)
	}
	var v struct {
		RequestIDs []struct {
			Name  string `json:"name"`
			Input struct {
				UserID string `json:"user_id"`
				ID     string `json:"id"`
			} `json:"input"`
			Want struct {
				ID     string `json:"id"`
				Hashed bool   `json:"hashed"`
			} `json:"want"`
		} `json:"request_ids"`
		SignIn []struct {
			Name  string `json:"name"`
			Input struct {
				Self  string `json:"self"`
				Reply struct {
					Result *struct {
						You apron.User `json:"you"`
					} `json:"result"`
					Error *apron.Error `json:"error"`
				} `json:"reply"`
			} `json:"input"`
			Want struct {
				Outcome signInOutcome `json:"outcome"`
			} `json:"want"`
		} `json:"sign_in"`
		Invites []struct {
			Name  string `json:"name"`
			Input string `json:"input"`
			Want  struct {
				Server  string `json:"server"`
				Room    string `json:"room"`
				Token   string `json:"token"`
				Refused bool   `json:"refused"`
			} `json:"want"`
		} `json:"invites"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.RequestIDs) == 0 || len(v.SignIn) == 0 || len(v.Invites) == 0 {
		t.Fatalf("%d request_ids, %d sign_in, %d invites", len(v.RequestIDs), len(v.SignIn), len(v.Invites))
	}
	for _, c := range v.RequestIDs {
		got := requestID(c.Input.UserID, c.Input.ID)
		switch {
		case c.Want.Hashed:
			// The hash is the server's own: at most 128 bytes, not the
			// plain form, and the same each time.
			if len(got) > maxRequestID || got == c.Input.UserID+":"+c.Input.ID || got != requestID(c.Input.UserID, c.Input.ID) {
				t.Errorf("request_ids %q: %q, want a hash", c.Name, got)
			}
		case got != c.Want.ID:
			t.Errorf("request_ids %q: %q, want %q", c.Name, got, c.Want.ID)
		}
	}
	for _, c := range v.SignIn {
		var you apron.User
		var err error
		if c.Input.Reply.Error != nil {
			err = c.Input.Reply.Error
		} else if c.Input.Reply.Result != nil {
			you = c.Input.Reply.Result.You
		}
		if got := signIn(c.Input.Self, you, err); got != c.Want.Outcome {
			t.Errorf("sign_in %q: %s, want %s", c.Name, got, c.Want.Outcome)
		}
	}
	for _, c := range v.Invites {
		server, room, token, ok := parseInvite(c.Input)
		switch {
		case c.Want.Refused && ok:
			t.Errorf("invites %q: %q %q %q, want refused", c.Name, server, room, token)
		case !c.Want.Refused && (!ok || server != c.Want.Server || room != c.Want.Room || token != c.Want.Token):
			t.Errorf("invites %q: %q %q %q, %v; want %q %q %q", c.Name, server, room, token, ok, c.Want.Server, c.Want.Room, c.Want.Token)
		}
	}
}
