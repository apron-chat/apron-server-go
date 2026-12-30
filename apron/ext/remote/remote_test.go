package remote_test

import (
	"strings"
	"testing"

	"github.com/apron-chat/apron-server-go/apron/ext/remote"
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
		if got, err := remote.NormalizeAddress(address); err != nil || got != want {
			t.Errorf("NormalizeAddress(%q) = %q, %v; want %q", address, got, err, want)
		}
	}
	for _, address := range []string{
		"", "b.example", "wss:b.example", "wss://", "wss:///ws", "wss://bob@b.example/ws",
		"wss://b.example/ws?x=1", "wss://b.example/ws#top", "wss://b.example/a b", "/ws",
		"wss://b.example:99999/ws", "wss://b.example:8443:1/ws", "wss://b.example:0/ws", "wss://b.example:/ws",
	} {
		if got, err := remote.NormalizeAddress(address); err == nil {
			t.Errorf("NormalizeAddress(%q) = %q", address, got)
		}
	}
}

// The host a client shows is lowercase, without the scheme's default
// port.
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
		if got := remote.DisplayHost(address); got != want {
			t.Errorf("DisplayHost(%q) = %q, want %q", address, got, want)
		}
	}
}

// A remote user's user_id is its ID, @, and the host of its server with
// the port, if any; an ID with @, or a host a mention cannot end with, is
// refused.
func TestUserID(t *testing.T) {
	for _, step := range []struct{ id, address, want string }{
		{"carol", "wss://A.Example/ws", "carol@a.example"},
		{"alice", "ircs://irc.libera.chat:6697", "alice@irc.libera.chat:6697"},
		{"42", "https://hooks.example/in", "42@hooks.example"},
		{"a.b-c+d", "https://hooks.example", "a.b-c+d@hooks.example"},
	} {
		if got, err := remote.UserID(step.id, step.address); err != nil || got != step.want {
			t.Errorf("UserID(%q, %q) = %q, %v; want %q", step.id, step.address, got, err, step.want)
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
		if got, err := remote.UserID(step.id, step.address); err == nil {
			t.Errorf("UserID(%q, %q) = %q", step.id, step.address, got)
		}
	}
}

// Every server derives a remote user's user_id from its exact ID alike:
// as UserID has it when a user_id holds the ID as it is, and else
// with each character it does not hold as _, cut to 249 bytes, - and a
// hash; an ID past 256 bytes, with a control character, or starting with
// ~, as a system identity's user_id does, is refused.
func TestDeriveUserID(t *testing.T) {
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
		if got, err := remote.DeriveUserID(step.id, "ircs://irc.example"); err != nil || got != step.want {
			t.Errorf("DeriveUserID(%q) = %q, %v; want %q", step.id, got, err, step.want)
		}
	}
	for _, id := range []string{"", long + "a", "a\nb", "\xff", "~bob", "~room"} {
		if got, err := remote.DeriveUserID(id, "ircs://irc.example"); err == nil {
			t.Errorf("DeriveUserID(%q) = %q", id, got)
		}
	}
}
