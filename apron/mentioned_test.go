package apron_test

import (
	"reflect"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/internal/extremote"
	"github.com/apron-chat/apron-server-go/apron/remote"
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
	// What remote.Of reads no origin from is a local author's: no server,
	// links alone, or an object that is no remote.Ext, here with an at
	// that is no log_id.
	for _, raw := range []string{`{"user_id":"bob"}`, `{"links":["wss://b.example/ws"]}`, `{"server":"wss://b.example/ws","at":5}`, `"x"`} {
		ext := apron.Ext{remote.Key: []byte(raw)}
		if origin, ok := remote.Of(ext); ok && origin.Server != "" {
			t.Fatalf("%s: remote.Of = %+v", raw, origin)
		}
		m := apron.Message{From: apron.User{UserID: "bob@b.example", Ext: ext}, Body: apron.Body{Mentions: []string{"dave", "dave@b.example"}}}
		if got, _ := m.Mentioned("dave"); got != "dave" {
			t.Errorf("%s: Mentioned(dave) = %q, as a remote author's", raw, got)
		}
	}
}

// Mentioned decodes ext.remote as remote.Of does, under the same key, into
// a type of its own that has remote.Ext's fields, as package apron cannot
// import apron/remote: the same names, types, and tags, in the same order.
func TestRemoteObject(t *testing.T) {
	if extremote.Key != remote.Key {
		t.Errorf("Mentioned reads ext %q, remote.Of %q", extremote.Key, remote.Key)
	}
	mine, theirs := reflect.TypeFor[apron.RemoteObject](), reflect.TypeFor[remote.Ext]()
	if mine.NumField() != theirs.NumField() {
		t.Fatalf("%d fields, remote.Ext %d", mine.NumField(), theirs.NumField())
	}
	for i := range mine.NumField() {
		a, b := mine.Field(i), theirs.Field(i)
		if a.Name != b.Name || a.Type != b.Type || a.Tag != b.Tag {
			t.Errorf("field %d: %s %s %q; remote.Ext's: %s %s %q", i, a.Name, a.Type, a.Tag, b.Name, b.Type, b.Tag)
		}
	}
}
