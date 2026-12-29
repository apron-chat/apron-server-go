package emoji_test

import (
	"encoding/json/v2"
	"reflect"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/emoji"
)

// The spec's server frame carries an Ext that Of reads, and that encodes
// as the frame has it; its catalog decodes into a Catalog, which encodes
// as the same JSON.
func TestSpecExample(t *testing.T) {
	const frame = `{"method":"server","params":{"apron":11,"auth":["token"],"capabilities":["reactions","ext:emoji"],"ext":{"emoji":{"catalog_url":"https://chat.example/e/catalog-7f3a9c.json"}}}}`
	var f struct {
		Params apron.ServerInfo `json:"params"`
	}
	if err := json.Unmarshal([]byte(frame), &f); err != nil {
		t.Fatal(err)
	}
	got, ok := emoji.Of(f.Params.Ext)
	if !ok || got != (emoji.Ext{CatalogURL: "https://chat.example/e/catalog-7f3a9c.json"}) || !f.Params.Has("ext:"+emoji.Key) {
		t.Fatalf("Of = %+v, %v", got, ok)
	}
	if again := (apron.Ext{}).With(emoji.Key, got); string(again[emoji.Key]) != `{"catalog_url":"https://chat.example/e/catalog-7f3a9c.json"}` {
		t.Fatalf("encoded %s", again[emoji.Key])
	}

	const catalog = `{
		":partyparrot:": {"url": "https://chat.example/e/Qm7x…", "static_url": "https://chat.example/e/Qm7x…/still", "category": "Parrots", "tags": ["party", "celebrate"]},
		":shipit:": {"url": "https://chat.example/e/Zr8T…", "width": 64, "height": 32, "alt": "Squirrel in a hat"}
	}`
	var c emoji.Catalog
	if err := json.Unmarshal([]byte(catalog), &c); err != nil {
		t.Fatal(err)
	}
	want := emoji.Catalog{
		":partyparrot:": {URL: "https://chat.example/e/Qm7x…", StaticURL: "https://chat.example/e/Qm7x…/still", Category: "Parrots", Tags: []string{"party", "celebrate"}},
		":shipit:":      {URL: "https://chat.example/e/Zr8T…", Width: 64, Height: 32, Alt: "Squirrel in a hat"},
	}
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("catalog %+v", c)
	}
	encoded, _ := apron.Marshal(c)
	var a, b any
	_ = json.Unmarshal(encoded, &a)
	_ = json.Unmarshal([]byte(catalog), &b)
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("catalog encoded as %s", encoded)
	}
	if hidden, _ := apron.Marshal(emoji.Emoji{URL: "https://chat.example/e/old", Hidden: true}); string(hidden) != `{"hidden":true,"url":"https://chat.example/e/old"}` {
		t.Fatalf("hidden encoded as %s", hidden)
	}
}

// Of reads only a catalog_url that a client loads.
func TestOf(t *testing.T) {
	for _, u := range []string{"https://chat.example/e/c.json", "http://localhost:8080/e/c.json", "http://127.0.0.1/e/c.json", "http://[::1]/c.json", "http://chat.localhost/c.json", `data:application/json,{}`, `data:application/json;base64,e30=`} {
		if got, ok := emoji.Of(apron.Ext{}.With(emoji.Key, emoji.Ext{CatalogURL: u})); !ok || got.CatalogURL != u {
			t.Errorf("Of(%s) = %+v, %v", u, got, ok)
		}
	}
	for _, ext := range []apron.Ext{
		nil,
		apron.Ext{}.With(emoji.Key, emoji.Ext{}),
		apron.Ext{}.With(emoji.Key, emoji.Ext{CatalogURL: "http://chat.example/e/c.json"}),
		apron.Ext{}.With(emoji.Key, emoji.Ext{CatalogURL: "ftp://chat.example/e/c.json"}),
		apron.Ext{}.With(emoji.Key, emoji.Ext{CatalogURL: "data:text/html,<p>"}),
		apron.Ext{}.With(emoji.Key, emoji.Ext{CatalogURL: "/e/c.json"}),
		apron.Ext{}.With(emoji.Key, "https://chat.example/e/c.json"),
	} {
		if got, ok := emoji.Of(ext); ok {
			t.Errorf("Of(%s) = %+v", ext[emoji.Key], got)
		}
	}
}

// A key is a name between colons, of the spec's characters.
func TestValidKey(t *testing.T) {
	for key, want := range map[string]bool{
		":partyparrot:": true, ":+1:": true, ":party-left:": true, ":a_B9:": true,
		"partyparrot": false, "::": false, ":party parrot:": false, ":é:": false, ":a::b:": false, "👍": false, "[Accept]": false,
	} {
		if got := emoji.ValidKey(key); got != want {
			t.Errorf("ValidKey(%q) = %v", key, got)
		}
	}
}
