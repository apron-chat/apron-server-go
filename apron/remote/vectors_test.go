package remote_test

import (
	"encoding/json/v2"
	"os"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/remote"
)

// vectorsFile holds the trusted federation recipe's test vectors
// (shazow/apron recipes/trusted_federation.json): the cases two servers
// compute alike. This package's tests read its addresses and remote
// users' user_ids; apron/internal/core's, aprond's, and
// aprond/federation's read the other groups.
const vectorsFile = "../../testdata/apron/recipes/trusted_federation.json"

// The recipe's addresses normalize as its vectors say, and end their
// remote users' user_ids with the host they say; and a remote user's
// user_id derives from its exact ID as they say, on a server without the
// case-insensitive rule aprond adds (aprond's vectors test).
func TestTrustedFederationVectors(t *testing.T) {
	raw, err := os.ReadFile(vectorsFile)
	if err != nil {
		t.Fatalf("%v: run git submodule update --init testdata/apron", err)
	}
	var v struct {
		Addresses []struct {
			Name  string `json:"name"`
			Input string `json:"input"`
			Want  struct {
				Address string `json:"address"`
				IDHost  string `json:"id_host"`
				Refused bool   `json:"refused"`
			} `json:"want"`
		} `json:"addresses"`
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
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Addresses) == 0 || len(v.RemoteUserIDs) == 0 {
		t.Fatalf("%s: %d addresses, %d remote_user_ids", vectorsFile, len(v.Addresses), len(v.RemoteUserIDs))
	}
	for _, c := range v.Addresses {
		t.Run("addresses/"+c.Name, func(t *testing.T) {
			// Refused: no address, or one whose host cannot end a user_id.
			address, err := remote.NormalizeAddress(c.Input)
			if err == nil {
				_, err = remote.UserID("x", address)
			}
			switch {
			case c.Want.Refused && err == nil:
				t.Errorf("%q: %q, want refused", c.Input, address)
			case c.Want.Refused:
			case err != nil:
				t.Errorf("%q: %v", c.Input, err)
			case address != c.Want.Address || apron.IDHost(address) != c.Want.IDHost:
				t.Errorf("%q: %q, host %q; want %q, host %q", c.Input, address, apron.IDHost(address), c.Want.Address, c.Want.IDHost)
			}
		})
	}
	for _, c := range v.RemoteUserIDs {
		t.Run("remote_user_ids/"+c.Name, func(t *testing.T) {
			got, err := remote.DeriveUserID(c.Input.UserID, c.Input.Server)
			switch {
			case c.Want.Refused && err == nil:
				t.Errorf("%q: %q, want refused", c.Input.UserID, got)
			case !c.Want.Refused && (err != nil || got != c.Want.UserID):
				t.Errorf("%q: %q, %v; want %q", c.Input.UserID, got, err, c.Want.UserID)
			}
		})
	}
}
