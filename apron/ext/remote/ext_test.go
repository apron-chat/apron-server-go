package remote_test

import (
	"slices"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
)

// Of reads the object only a server writes, and nothing that is no Ext.
func TestOf(t *testing.T) {
	ext := apron.Ext{}.With(remote.Key, remote.Ext{Server: "ircs://irc.example", RoomID: "#ops", MessageID: "x1", At: 1700000000000})
	if got, ok := remote.Of(ext); !ok || !got.Equal(remote.Ext{Server: "ircs://irc.example", RoomID: "#ops", MessageID: "x1", At: 1700000000000}) {
		t.Fatalf("Of = %+v, %v", got, ok)
	}
	if string(ext[remote.Key]) != `{"server":"ircs://irc.example","room_id":"#ops","message_id":"x1","at":"1700000000000"}` {
		t.Fatalf("encoded %s", ext[remote.Key])
	}
	for _, ext := range []apron.Ext{nil, apron.Ext{}.With("remote", "x"), apron.Ext{}.With("remote", map[string]string{"user_id": "a"}), apron.Ext{}.With("remote", map[string]any{})} {
		if got, ok := remote.Of(ext); ok {
			t.Errorf("%v: Of = %+v", ext, got)
		}
	}
}

// A room's remote may have links alone, which Of reads, without a server,
// and Links too; a remote user relayed by a link has via.
func TestLinksAndVia(t *testing.T) {
	ext := apron.Ext{}.With(remote.Key, map[string]any{"links": []string{"https://slack.com", "irc://libera.chat"}})
	if got := remote.Links(ext); !slices.Equal(got, []string{"https://slack.com", "irc://libera.chat"}) {
		t.Fatalf("Links = %q", got)
	}
	if got, ok := remote.Of(ext); !ok || !got.Equal(remote.Ext{Links: []string{"https://slack.com", "irc://libera.chat"}}) {
		t.Fatalf("Of = %+v, %v", got, ok)
	}
	if got := remote.Links(apron.Ext{}); got != nil {
		t.Fatalf("Links of none = %q", got)
	}
	relayed := apron.Ext{}.With(remote.Key, remote.Ext{Server: "irc://libera.chat", Via: "wss://a.example/ws", UserID: "alice"})
	if string(relayed[remote.Key]) != `{"server":"irc://libera.chat","via":"wss://a.example/ws","user_id":"alice"}` {
		t.Fatalf("encoded %s", relayed[remote.Key])
	}
	if got, ok := remote.Of(relayed); !ok || got.Via != "wss://a.example/ws" {
		t.Fatalf("Of = %+v, %v", got, ok)
	}
}

// A room's Links encode as the server wrote them before Ext had the
// field, links alone or after a mirror room's server and room_id, and a
// decode and re-encode of the room's remote keeps them; Equal compares
// them, in order.
func TestRoomLinks(t *testing.T) {
	shared := apron.Ext{}.With(remote.Key, remote.Ext{Links: []string{"https://slack.com", "irc://libera.chat"}})
	if string(shared[remote.Key]) != `{"links":["https://slack.com","irc://libera.chat"]}` {
		t.Fatalf("encoded %s", shared[remote.Key])
	}
	if got := remote.Links(shared); !slices.Equal(got, []string{"https://slack.com", "irc://libera.chat"}) {
		t.Fatalf("Links = %q", got)
	}
	if got, ok := remote.Of(shared); !ok || got.Server != "" || !slices.Equal(got.Links, []string{"https://slack.com", "irc://libera.chat"}) {
		t.Fatalf("Of links alone = %+v, %v", got, ok)
	}

	const raw = `{"server":"wss://a.example/ws","room_id":"R1","links":["wss://c.example/ws"]}`
	mirror := apron.Ext{remote.Key: []byte(raw)}
	got, ok := remote.Of(mirror)
	want := remote.Ext{Server: "wss://a.example/ws", RoomID: "R1", Links: []string{"wss://c.example/ws"}}
	if !ok || !got.Equal(want) {
		t.Fatalf("Of = %+v, %v", got, ok)
	}
	if again := (apron.Ext{}).With(remote.Key, got); string(again[remote.Key]) != raw {
		t.Fatalf("re-encoded %s", again[remote.Key])
	}
	if got := remote.Links(mirror); !slices.Equal(got, want.Links) {
		t.Fatalf("Links of a mirror room = %q", got)
	}

	for _, other := range []remote.Ext{
		{Server: "wss://a.example/ws", RoomID: "R1"},
		{Server: "wss://a.example/ws", RoomID: "R1", Links: []string{"wss://d.example/ws"}},
		{Server: "wss://a.example/ws", RoomID: "R1", Links: []string{"wss://c.example/ws", "wss://d.example/ws"}},
		{Server: "wss://a.example/ws", RoomID: "R2", Links: []string{"wss://c.example/ws"}},
	} {
		if want.Equal(other) || other.Equal(want) {
			t.Errorf("%+v equals %+v", other, want)
		}
	}
	if !(remote.Ext{Links: []string{}}).Equal(remote.Ext{}) {
		t.Error("no links are not none")
	}
}

// IDHost is the host and port that a remote user_id ends with, as
// apron-web's idHost reads it: the host lowercased, the port as written,
// even the scheme's own.
func TestIDHost(t *testing.T) {
	for address, want := range map[string]string{
		"wss://b.example/ws":          "b.example",
		"WSS://B.Example:8443/ws":     "b.example:8443",
		"wss://b.example:443/ws":      "b.example:443",
		"ircs://irc.libera.chat:6697": "irc.libera.chat:6697",
		"https://slack.com":           "slack.com",
		"wss://b.example?x=1":         "b.example",
		"ws://[::1]:8080/ws":          "[::1]:8080",
		"ws://[::1]/ws":               "[::1]",
	} {
		if got := remote.IDHost(address); got != want {
			t.Errorf("IDHost(%q) = %q; want %q", address, got, want)
		}
	}
	for _, address := range []string{
		"b.example", "mailto:bob@b.example", "wss://bob@b.example/ws", "wss:///ws", "",
		"1wss://b.example", "wss://b.ex ample/ws", "wss://b.example /ws",
	} {
		if got := remote.IDHost(address); got != "" {
			t.Errorf("IDHost(%q) = %q; want none", address, got)
		}
	}
}
