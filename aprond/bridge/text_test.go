package bridge_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond/bridge"
)

func TestSplit(t *testing.T) {
	for _, test := range []struct {
		text string
		max  int
		want []string
	}{
		{"short", 10, []string{"short"}},
		{"", 10, []string{""}},
		{"no limit at all", 0, []string{"no limit at all"}},
		{"one two three four", 9, []string{"one two", "three", "four"}},
		{"line one\nline two is long", 12, []string{"line one", "line two is", "long"}},
		{"abcdefghij", 4, []string{"abcd", "efgh", "ij"}},
		{"héllo wörld", 3, []string{"hé", "llo", "wö", "rld"}},
		{"a\n\n\nb", 2, []string{"a", "b"}},
	} {
		got := bridge.Split(test.text, test.max)
		if !slices.Equal(got, test.want) {
			t.Errorf("Split(%q, %d) = %q, want %q", test.text, test.max, got, test.want)
		}
		for _, part := range got {
			if test.max > 0 && len(part) > test.max && len([]rune(part)) > 1 {
				t.Errorf("Split(%q, %d): %q is too long", test.text, test.max, part)
			}
		}
	}
}

func TestQuoteAndEdits(t *testing.T) {
	parent := apron.Message{Body: apron.Body{Text: "the first line\nand more"}}
	if got := bridge.Quote(parent, "Ada (chat.example)", "a reply"); got != "> Ada (chat.example): the first line…\na reply" {
		t.Errorf("Quote = %q", got)
	}
	long := apron.Message{Body: apron.Body{Text: strings.Repeat("é", 150)}}
	if got := bridge.Quote(long, "Ada", "x"); !strings.HasSuffix(got, "é…\nx") || len([]rune(got)) != len("> Ada: ")+100+3 {
		t.Errorf("Quote of a long one = %q", got)
	}
	if !bridge.Unchanged("same ", " same") || bridge.Unchanged("before", "after") {
		t.Error("Unchanged")
	}
}

func TestIdentities(t *testing.T) {
	remote := apron.Ext{}.With(apron.RemoteExt, apron.Remote{Server: "ircs://irc.example:6697", UserID: "alice"})
	ids := bridge.Identities{Local: "chat.example", MaxName: 20}
	for _, test := range []struct {
		u    apron.User
		want bridge.Identity
	}{
		{apron.User{UserID: "ada", Name: "Ada", Avatar: "https://chat.example/ada.png"}, bridge.Identity{Name: "Ada (chat.example)", Avatar: "https://chat.example/ada.png"}},
		{apron.User{UserID: "bob", Avatar: "data:image/png;base64,AAAA"}, bridge.Identity{Name: "bob (chat.example)"}},
		{apron.User{UserID: "eve", Name: "@here\u200b \u202e\tEve", Avatar: "http://insecure.example/eve.png"}, bridge.Identity{Name: "here Eve (chat.examp"}},
		{apron.User{UserID: "alice@irc.example:6697", Name: "alice", Ext: remote}, bridge.Identity{Name: "alice (irc.example)"}},
		{apron.User{UserID: "dan@b.example:8443", Name: "Dan", Ext: apron.Ext{}.With(apron.RemoteExt, apron.Remote{Server: "wss://B.example:8443/ws", UserID: "dan"})}, bridge.Identity{Name: "Dan (b.example:8443)"}},
	} {
		if got := ids.Of(test.u); got != test.want {
			t.Errorf("Of(%+v) = %+v, want %+v", test.u, got, test.want)
		}
	}
	irc := bridge.Identities{Format: func(name, label string) string { return name + "/" + label }, Local: "apron", Unhighlight: true,
		Rehost: func(avatar string) string { return "https://cdn.example/" + strings.TrimPrefix(avatar, "data:") }}
	if got := irc.Of(apron.User{UserID: "ada", Name: "ada", Avatar: "data:x"}); got != (bridge.Identity{Name: "a\u200bda/apron", Avatar: "https://cdn.example/x"}) {
		t.Errorf("IRC's = %+v", got)
	}
}

func TestMapMentions(t *testing.T) {
	mentioned := func(id string) bool { return id == "bob" || id == "carol@a.example" }
	mapUser := func(id string) string { return "<" + id + ">" }
	for _, c := range []struct {
		text     string
		markdown bool
		want     string
	}{
		{"hi @bob and @dave", false, "hi @<bob> and @dave"},
		{"@carol@a.example, @bob.", false, "@<carol@a.example>, @<bob>."},
		{"mail@bob is no mention, @&bob a role", false, "mail@bob is no mention, @&bob a role"},
		{"`@bob` and ```\n@bob\n``` then @bob", true, "`@bob` and ```\n@bob\n``` then @<bob>"},
		{"`@bob` in plain text", false, "`@<bob>` in plain text"},
		{"an open ` and @bob", true, "an open ` and @<bob>"},
	} {
		if got := bridge.MapMentions(c.text, c.markdown, mentioned, mapUser); got != c.want {
			t.Errorf("MapMentions(%q) = %q, want %q", c.text, got, c.want)
		}
	}
}

func TestWithServer(t *testing.T) {
	const server = "wss://a.example/ws"
	for _, c := range []struct {
		text     string
		markdown bool
		want     string
	}{
		{"see apron:?room=r1&message=5.", false, "see apron:?server=wss://a.example/ws&room=r1&message=5."},
		{"https://link.apron.chat/#room=r1", false, "https://link.apron.chat/#server=wss://a.example/ws&room=r1"},
		{"apron:?server=wss://b.example/ws&room=x", false, "apron:?server=wss://b.example/ws&room=x"},
		{"`apron:?room=r1` and apron:?room=r1", true, "`apron:?room=r1` and apron:?server=wss://a.example/ws&room=r1"},
	} {
		if got := bridge.WithServer(c.text, c.markdown, server); got != c.want {
			t.Errorf("WithServer(%q) = %q, want %q", c.text, got, c.want)
		}
	}
}
