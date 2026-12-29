package remote_test

import (
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
)

// Mentioned reads a remote author's text relative to its origin, and a
// local author's as written.
func TestMentioned(t *testing.T) {
	bob := apron.User{UserID: "bob@b.example", Ext: apron.Ext{}.With(remote.Key, remote.Ext{Server: "wss://b.example/ws", UserID: "bob"})}
	m := apron.Message{From: bob, Body: apron.Body{Text: "Done, @carol@a.example and @dave.", Mentions: []string{"carol", "dave@b.example"}}}
	for id, want := range map[string]string{"carol@a.example": "carol", "dave": "dave@b.example", "carol": "", "dave@b.example": "dave@b.example", "erin": ""} {
		if got, ok := remote.Mentioned(m, id); got != want || ok != (want != "") {
			t.Errorf("remote author: Mentioned(%q) = %q, %v; want %q", id, got, ok, want)
		}
	}
	// On b.example, Bob is a local author.
	m = apron.Message{From: apron.User{UserID: "bob"}, Body: apron.Body{Text: "Done, @carol@a.example and @dave.", Mentions: []string{"carol@a.example", "dave"}}}
	for id, want := range map[string]string{"carol@a.example": "carol@a.example", "dave": "dave", "carol": "", "erin": ""} {
		if got, ok := remote.Mentioned(m, id); got != want || ok != (want != "") {
			t.Errorf("local author: Mentioned(%q) = %q, %v; want %q", id, got, ok, want)
		}
	}
	// An ext.remote without a server is a local author's: no server, links
	// alone, or no object.
	for _, raw := range []string{`{"user_id":"bob"}`, `{"links":["wss://b.example/ws"]}`, `"x"`} {
		ext := apron.Ext{remote.Key: []byte(raw)}
		m := apron.Message{From: apron.User{UserID: "bob@b.example", Ext: ext}, Body: apron.Body{Mentions: []string{"dave", "dave@b.example"}}}
		if got, _ := remote.Mentioned(m, "dave"); got != "dave" {
			t.Errorf("%s: Mentioned(dave) = %q, as a remote author's", raw, got)
		}
	}
}

// The recipe's example ("Reading text"): Bob of b.example writes "Done,
// @carol@a.example and @dave." in a room a.example owns, mentioning Carol
// of a.example and Dave of b.example, and c.example mirrors it too.
func TestMentionedOrigin(t *testing.T) {
	// from is a message's author of the server at address, with mentions.
	from := func(address string, mentions ...string) apron.Message {
		ext := apron.Ext{}.With(remote.Key, remote.Ext{Server: address, UserID: "bob"})
		return apron.Message{From: apron.User{UserID: "bob@b.example", Ext: ext}, Body: apron.Body{Mentions: mentions}}
	}
	type token struct{ id, want string }
	for _, c := range []struct {
		name     string
		mentions []string
		tokens   []token
	}{
		// On a.example, the owner: @carol@a.example is its own carol, as
		// mentions lists carol and not carol@a.example; @dave is b.example's.
		{"a.example", []string{"carol", "dave@b.example"}, []token{{"carol@a.example", "carol"}, {"dave", "dave@b.example"}}},
		// On c.example, another mirror: a third server's user keeps its ID.
		{"c.example", []string{"carol@a.example", "dave@b.example"}, []token{{"carol@a.example", "carol@a.example"}, {"dave", "dave@b.example"}}},
		// y@h over y where mentions lists both.
		{"both", []string{"carol", "carol@a.example"}, []token{{"carol@a.example", "carol@a.example"}}},
		// Tokens that refer to no one mentions lists stay text.
		{"unresolved", []string{"carol", "erin"}, []token{{"erin", ""}, {"dave@b.example", ""}}},
		{"unresolved y@h", []string{"carol"}, []token{{"erin@a.example", ""}}},
	} {
		for _, tok := range c.tokens {
			got, ok := remote.Mentioned(from("wss://b.example/ws", c.mentions...), tok.id)
			if got != tok.want || ok != (tok.want != "") {
				t.Errorf("%s: Mentioned(%q) = %q, %v; want %q", c.name, tok.id, got, ok, tok.want)
			}
		}
	}
	// An origin without a host as user_ids use it: @x refers to no one.
	if got, ok := remote.Mentioned(from("b.example", "dave"), "dave"); ok || got != "" {
		t.Errorf("no origin host: %q, %v", got, ok)
	}
	// The origin's port as written.
	if got, _ := remote.Mentioned(from("wss://b.example:8443/ws", "dave@b.example:8443"), "dave"); got != "dave@b.example:8443" {
		t.Errorf("with a port: %q", got)
	}
	if got, ok := remote.Mentioned(from("wss://b.example/ws", "dave@b.example:8443"), "dave"); ok {
		t.Errorf("another port: %q", got)
	}
	if got, _ := remote.Mentioned(from("wss://b.example/ws", "carol"), "carol@a.example:8443"); got != "carol" {
		t.Errorf("this server's own host with a port: %q", got)
	}
}
