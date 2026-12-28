package extremote

import "testing"

// The recipe's example ("Reading text"): Bob of b.example writes "Done,
// @carol@a.example and @dave." in a room a.example owns, mentioning Carol
// of a.example and Dave of b.example, and c.example mirrors it too.
func TestOriginMention(t *testing.T) {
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
			got, ok := originMention(tok.id, "b.example", c.mentions)
			if got != tok.want || ok != (tok.want != "") {
				t.Errorf("%s: originMention(%q) = %q, %v; want %q", c.name, tok.id, got, ok, tok.want)
			}
		}
	}
	// An origin without a host as user_ids use it: @x refers to no one.
	if got, ok := originMention("dave", "", []string{"dave"}); ok || got != "" {
		t.Errorf("no origin: %q, %v", got, ok)
	}
	// The origin's port as written.
	if got, _ := originMention("dave", "b.example:8443", []string{"dave@b.example:8443"}); got != "dave@b.example:8443" {
		t.Errorf("with a port: %q", got)
	}
	if got, ok := originMention("dave", "b.example", []string{"dave@b.example:8443"}); ok {
		t.Errorf("another port: %q", got)
	}
	if got, _ := originMention("carol@a.example:8443", "b.example", []string{"carol"}); got != "carol" {
		t.Errorf("this server's own host with a port: %q", got)
	}
}
