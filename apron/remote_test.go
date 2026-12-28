package apron_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
)

// Addresses are normalized as ext:remote says: scheme and host
// lowercased, port and path kept as written, a default port included.
func TestNormalizeAddress(t *testing.T) {
	for address, want := range map[string]string{
		"wss://B.Example/ws":            "wss://b.example/ws",
		"WSS://b.example:443/WS":        "wss://b.example:443/WS",
		"ircs://IRC.Libera.Chat:6697":   "ircs://irc.libera.chat:6697",
		"https://Hooks.Example/In/Here": "https://hooks.example/In/Here",
		"https://hooks.example/":        "https://hooks.example/",
		"ws://[::1]:8080/ws":            "ws://[::1]:8080/ws",
	} {
		if got, err := apron.NormalizeAddress(address); err != nil || got != want {
			t.Errorf("NormalizeAddress(%q) = %q, %v; want %q", address, got, err, want)
		}
	}
	for _, address := range []string{
		"", "b.example", "wss:b.example", "wss://", "wss:///ws", "wss://bob@b.example/ws",
		"wss://b.example/ws?x=1", "wss://b.example/ws#top", "wss://b.example/a b", "/ws",
		"wss://b.example:99999/ws", "wss://b.example:8443:1/ws", "wss://b.example:0/ws", "wss://b.example:/ws",
	} {
		if got, err := apron.NormalizeAddress(address); err == nil {
			t.Errorf("NormalizeAddress(%q) = %q", address, got)
		}
	}
}

// A remote user's user_id is its ID, @, and the host of its server with
// the port, if any; an ID with @, or a host a mention cannot end with, is
// refused.
func TestDisplayHost(t *testing.T) {
	for address, want := range map[string]string{
		"wss://a.example/ws":          "a.example",
		"wss://A.example:443/ws":      "a.example",
		"wss://a.example:8443/ws":     "a.example:8443",
		"ws://localhost:8401/ws":      "localhost:8401",
		"ws://localhost:80/ws":        "localhost",
		"https://a.example:80":        "a.example:80",
		"ircs://irc.libera.chat:6697": "irc.libera.chat",
		"irc://irc.libera.chat:6697":  "irc.libera.chat:6697",
		"slack://T0123":               "t0123",
		"no address":                  "",
	} {
		if got := apron.DisplayHost(address); got != want {
			t.Errorf("DisplayHost(%q) = %q, want %q", address, got, want)
		}
	}
}

func TestRemoteUserID(t *testing.T) {
	for _, step := range []struct{ id, address, want string }{
		{"carol", "wss://A.Example/ws", "carol@a.example"},
		{"alice", "ircs://irc.libera.chat:6697", "alice@irc.libera.chat:6697"},
		{"42", "https://hooks.example/in", "42@hooks.example"},
		{"a.b-c+d", "https://hooks.example", "a.b-c+d@hooks.example"},
	} {
		if got, err := apron.RemoteUserID(step.id, step.address); err != nil || got != step.want {
			t.Errorf("RemoteUserID(%q, %q) = %q, %v; want %q", step.id, step.address, got, err, step.want)
		}
	}
	for _, step := range []struct{ id, address string }{
		{"carol@b.example", "wss://a.example/ws"},
		{"", "wss://a.example/ws"},
		{"a b", "wss://a.example/ws"},
		{"-x", "wss://a.example/ws"},
		{"[ada]", "ircs://irc.example"},
		{"carol", "ws://[::1]:8080/ws"},
		{"carol", "not an address"},
	} {
		if got, err := apron.RemoteUserID(step.id, step.address); err == nil {
			t.Errorf("RemoteUserID(%q, %q) = %q", step.id, step.address, got)
		}
	}
}

// Every server derives a remote user's user_id from its exact ID alike:
// as RemoteUserID has it when a user_id holds the ID as it is, and else
// with each character it does not hold as _, cut to 249 bytes, - and a
// hash; an ID past 256 bytes, with a control character, or starting with
// ~, as a system identity's user_id does, is refused.
func TestDeriveRemoteUserID(t *testing.T) {
	long := strings.Repeat("a", 256)
	for _, step := range []struct{ id, want string }{
		{"carol", "carol@irc.example"},
		{"foo[bar", "foo_bar-aahtrx@irc.example"},
		{"a b", "a_b-zbuhuc@irc.example"},
		{"-x", "_x-uqqjmj@irc.example"},
		{"é", "_-jkmvk7@irc.example"},
		{"carol@b.example", "carol_b.example-sfuuwl@irc.example"},
		{long, long + "@irc.example"},
		{long[:255] + "[", long[:249] + "-yl5h5y@irc.example"},
	} {
		if got, err := apron.DeriveRemoteUserID(step.id, "ircs://irc.example"); err != nil || got != step.want {
			t.Errorf("DeriveRemoteUserID(%q) = %q, %v; want %q", step.id, got, err, step.want)
		}
	}
	for _, id := range []string{"", long + "a", "a\nb", "\xff", "~bob", "~room"} {
		if got, err := apron.DeriveRemoteUserID(id, "ircs://irc.example"); err == nil {
			t.Errorf("DeriveRemoteUserID(%q) = %q", id, got)
		}
	}
}

// Ext.Remote reads the object only a server writes, and nothing that is
// no Remote.
func TestExtRemote(t *testing.T) {
	ext := apron.Ext{}.With(apron.RemoteExt, apron.Remote{Server: "ircs://irc.example", RoomID: "#ops", MessageID: "x1", At: 1700000000000})
	if got, ok := ext.Remote(); !ok || !got.Equal(apron.Remote{Server: "ircs://irc.example", RoomID: "#ops", MessageID: "x1", At: 1700000000000}) {
		t.Fatalf("Remote() = %+v, %v", got, ok)
	}
	if string(ext[apron.RemoteExt]) != `{"server":"ircs://irc.example","room_id":"#ops","message_id":"x1","at":"1700000000000"}` {
		t.Fatalf("encoded %s", ext[apron.RemoteExt])
	}
	for _, ext := range []apron.Ext{nil, apron.Ext{}.With("remote", "x"), apron.Ext{}.With("remote", map[string]string{"user_id": "a"}), apron.Ext{}.With("remote", map[string]any{})} {
		if got, ok := ext.Remote(); ok {
			t.Errorf("%v: Remote() = %+v", ext, got)
		}
	}
}

// A room's remote may have links alone, which Remote reads, without a
// server, and RemoteLinks too; a remote user relayed by a link has via.
func TestRemoteLinksAndVia(t *testing.T) {
	ext := apron.Ext{}.With(apron.RemoteExt, map[string]any{"links": []string{"https://slack.com", "irc://libera.chat"}})
	if got := ext.RemoteLinks(); !slices.Equal(got, []string{"https://slack.com", "irc://libera.chat"}) {
		t.Fatalf("RemoteLinks = %q", got)
	}
	if remote, ok := ext.Remote(); !ok || !remote.Equal(apron.Remote{Links: []string{"https://slack.com", "irc://libera.chat"}}) {
		t.Fatalf("Remote = %+v, %v", remote, ok)
	}
	if got := (apron.Ext{}).RemoteLinks(); got != nil {
		t.Fatalf("RemoteLinks of none = %q", got)
	}
	relayed := apron.Ext{}.With(apron.RemoteExt, apron.Remote{Server: "irc://libera.chat", Via: "wss://a.example/ws", UserID: "alice"})
	if string(relayed[apron.RemoteExt]) != `{"server":"irc://libera.chat","via":"wss://a.example/ws","user_id":"alice"}` {
		t.Fatalf("encoded %s", relayed[apron.RemoteExt])
	}
	if remote, ok := relayed.Remote(); !ok || remote.Via != "wss://a.example/ws" {
		t.Fatalf("Remote = %+v, %v", remote, ok)
	}
}

// A room's Links encode as the server wrote them before Remote had the
// field, links alone or after a mirror room's server and room_id, and a
// decode and re-encode of the room's remote keeps them; Equal compares
// them, in order.
func TestRemoteRoomLinks(t *testing.T) {
	shared := apron.Ext{}.With(apron.RemoteExt, apron.Remote{Links: []string{"https://slack.com", "irc://libera.chat"}})
	if string(shared[apron.RemoteExt]) != `{"links":["https://slack.com","irc://libera.chat"]}` {
		t.Fatalf("encoded %s", shared[apron.RemoteExt])
	}
	if got := shared.RemoteLinks(); !slices.Equal(got, []string{"https://slack.com", "irc://libera.chat"}) {
		t.Fatalf("RemoteLinks = %q", got)
	}
	if remote, ok := shared.Remote(); !ok || remote.Server != "" || !slices.Equal(remote.Links, []string{"https://slack.com", "irc://libera.chat"}) {
		t.Fatalf("Remote of links alone = %+v, %v", remote, ok)
	}

	const raw = `{"server":"wss://a.example/ws","room_id":"R1","links":["wss://c.example/ws"]}`
	mirror := apron.Ext{apron.RemoteExt: []byte(raw)}
	remote, ok := mirror.Remote()
	want := apron.Remote{Server: "wss://a.example/ws", RoomID: "R1", Links: []string{"wss://c.example/ws"}}
	if !ok || !remote.Equal(want) {
		t.Fatalf("Remote = %+v, %v", remote, ok)
	}
	if again := (apron.Ext{}).With(apron.RemoteExt, remote); string(again[apron.RemoteExt]) != raw {
		t.Fatalf("re-encoded %s", again[apron.RemoteExt])
	}
	if got := mirror.RemoteLinks(); !slices.Equal(got, want.Links) {
		t.Fatalf("RemoteLinks of a mirror room = %q", got)
	}

	for _, other := range []apron.Remote{
		{Server: "wss://a.example/ws", RoomID: "R1"},
		{Server: "wss://a.example/ws", RoomID: "R1", Links: []string{"wss://d.example/ws"}},
		{Server: "wss://a.example/ws", RoomID: "R1", Links: []string{"wss://c.example/ws", "wss://d.example/ws"}},
		{Server: "wss://a.example/ws", RoomID: "R2", Links: []string{"wss://c.example/ws"}},
	} {
		if want.Equal(other) || other.Equal(want) {
			t.Errorf("%+v equals %+v", other, want)
		}
	}
	if !(apron.Remote{Links: []string{}}).Equal(apron.Remote{}) {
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
		if got := apron.IDHost(address); got != want {
			t.Errorf("IDHost(%q) = %q; want %q", address, got, want)
		}
	}
	for _, address := range []string{
		"b.example", "mailto:bob@b.example", "wss://bob@b.example/ws", "wss:///ws", "",
		"1wss://b.example", "wss://b.ex ample/ws", "wss://b.example /ws",
	} {
		if got := apron.IDHost(address); got != "" {
			t.Errorf("IDHost(%q) = %q; want none", address, got)
		}
	}
}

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
			got, ok := apron.OriginMention(tok.id, "b.example", c.mentions)
			if got != tok.want || ok != (tok.want != "") {
				t.Errorf("%s: OriginMention(%q) = %q, %v; want %q", c.name, tok.id, got, ok, tok.want)
			}
		}
	}
	// An origin without a host as user_ids use it: @x refers to no one.
	if got, ok := apron.OriginMention("dave", "", []string{"dave"}); ok || got != "" {
		t.Errorf("no origin: %q, %v", got, ok)
	}
	// The origin's port as written.
	if got, _ := apron.OriginMention("dave", "b.example:8443", []string{"dave@b.example:8443"}); got != "dave@b.example:8443" {
		t.Errorf("with a port: %q", got)
	}
	if got, ok := apron.OriginMention("dave", "b.example", []string{"dave@b.example:8443"}); ok {
		t.Errorf("another port: %q", got)
	}
	if got, _ := apron.OriginMention("carol@a.example:8443", "b.example", []string{"carol"}); got != "carol" {
		t.Errorf("this server's own host with a port: %q", got)
	}
}

// Message.Mentioned reads a remote author's text relative to its origin,
// and a local author's as written.
func TestMessageMentioned(t *testing.T) {
	bob := apron.User{UserID: "bob@b.example", Ext: apron.Ext{}.With(apron.RemoteExt, apron.Remote{Server: "wss://b.example/ws", UserID: "bob"})}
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
}
