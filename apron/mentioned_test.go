package apron_test

import (
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/apron/internal/extremote"
)

// Message.Mentioned reads a remote author's text relative to its origin,
// and a local author's as written.
func TestMessageMentioned(t *testing.T) {
	bob := apron.User{UserID: "bob@b.example", Ext: apron.Ext{}.With(remote.Key, remote.Ext{Server: "wss://b.example/ws", UserID: "bob"})}
	m := apron.Message{From: bob, Body: apron.Body{Text: "Done, @carol@a.example and @dave.", Mentions: []string{"carol", "dave@b.example"}}}
	for id, want := range map[string]string{"carol@a.example": "carol", "dave": "dave@b.example", "carol": "", "dave@b.example": "dave@b.example", "erin": ""} {
		if got, ok := m.Mentioned(id); got != want || ok != (want != "") {
			t.Errorf("remote author: Mentioned(%q) = %q, %v; want %q", id, got, ok, want)
		}
	}
	// On b.example, Bob is a local author.
	m = apron.Message{From: apron.User{UserID: "bob"}, Body: apron.Body{Text: "Done, @carol@a.example and @dave.", Mentions: []string{"carol@a.example", "dave"}}}
	for id, want := range map[string]string{"carol@a.example": "carol@a.example", "dave": "dave", "carol": "", "erin": ""} {
		if got, ok := m.Mentioned(id); got != want || ok != (want != "") {
			t.Errorf("local author: Mentioned(%q) = %q, %v; want %q", id, got, ok, want)
		}
	}
	// An ext.remote without a server is a local author's: no server, links
	// alone, or no object.
	for _, raw := range []string{`{"user_id":"bob"}`, `{"links":["wss://b.example/ws"]}`, `"x"`} {
		ext := apron.Ext{remote.Key: []byte(raw)}
		m := apron.Message{From: apron.User{UserID: "bob@b.example", Ext: ext}, Body: apron.Body{Mentions: []string{"dave", "dave@b.example"}}}
		if got, _ := m.Mentioned("dave"); got != "dave" {
			t.Errorf("%s: Mentioned(dave) = %q, as a remote author's", raw, got)
		}
	}
}

// Mentioned reads ext.remote under the same key as package remote.
func TestRemoteKey(t *testing.T) {
	if extremote.Key != remote.Key {
		t.Errorf("Mentioned reads ext %q, remote.Of %q", extremote.Key, remote.Key)
	}
}
