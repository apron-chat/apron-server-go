package core

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"
	"testing"
)

// The trusted federation recipe's dedup_params vectors
// (testdata/apron/recipes/trusted_federation.json; apron/ext/remote's
// TestTrustedFederationVectors says where the other groups are read): a
// request sent again with the same id is a duplicate when its method and
// params are the same, ignoring the order of keys and ext.remote.name, so
// their fingerprints are the same.
func TestTrustedFederationDedupVectors(t *testing.T) {
	raw, err := os.ReadFile("../../../testdata/apron/recipes/trusted_federation.json")
	if err != nil {
		t.Fatalf("%v: run git submodule update --init testdata/apron", err)
	}
	type request struct {
		Method string         `json:"method"`
		Params jsontext.Value `json:"params"`
	}
	var v struct {
		Dedup []struct {
			Name  string `json:"name"`
			Input struct {
				A request `json:"a"`
				B request `json:"b"`
			} `json:"input"`
			Want struct {
				Duplicate bool `json:"duplicate"`
			} `json:"want"`
		} `json:"dedup_params"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Dedup) == 0 {
		t.Fatal("no dedup_params vectors")
	}
	for _, c := range v.Dedup {
		a, b := c.Input.A, c.Input.B
		if got := Fingerprint(a.Method, a.Params) == Fingerprint(b.Method, b.Params); got != c.Want.Duplicate {
			t.Errorf("%s: duplicate %v, want %v", c.Name, got, c.Want.Duplicate)
		}
	}
}
