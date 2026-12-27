package apron_test

import (
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
)

func TestLinkURL(t *testing.T) {
	for _, c := range []struct {
		link apron.Link
		page string
		want string
	}{
		{apron.Link{Server: "wss://chat.example/ws"}, apron.LinkPage, "https://link.apron.chat/#server=wss://chat.example/ws"},
		{apron.Link{Server: "wss://chat.example/ws", Room: "general", Message: "1724803200042"}, apron.LinkPage,
			"https://link.apron.chat/#server=wss://chat.example/ws&room=general&message=1724803200042"},
		// A page's own fragment goes; values are form-encoded, but : and /.
		{apron.Link{Server: "ws://127.0.0.1:8080/ws", User: "a b&c=d"}, "https://open.example/x#old", "https://open.example/x#server=ws://127.0.0.1:8080/ws&user=a+b%26c%3Dd"},
		{apron.Link{Room: "ops"}, apron.LinkPage, "https://link.apron.chat/#room=ops"},
	} {
		if got := c.link.URL(c.page); got != c.want {
			t.Errorf("%+v.URL(%q) = %q, want %q", c.link, c.page, got, c.want)
		}
	}
}

func TestParseLink(t *testing.T) {
	invite := apron.Link{Server: "wss://a.example/ws", Room: "ops", Token: "lnk_Qm7x+/="}
	for _, text := range []string{
		invite.URL(apron.LinkPage),
		invite.Apron(),
		"`" + invite.Apron() + "`",
		" <" + invite.URL("https://open.example/x") + "> ",
	} {
		got, err := apron.ParseLink(text)
		if err != nil || got != invite {
			t.Errorf("ParseLink(%q) = %+v, %v; want %+v", text, got, err, invite)
		}
	}
	if got, want := invite.Apron(), "apron:?server=wss://a.example/ws&room=ops&token=lnk_Qm7x%2B/%3D"; got != want {
		t.Errorf("Apron() = %q, want %q", got, want)
	}
	for _, text := range []string{"", "wss://a.example/ws", "http://a.example/#server=x", "apron:?", "https://link.apron.chat/#other=1", "apron:?server=%zz"} {
		if l, err := apron.ParseLink(text); err == nil {
			t.Errorf("ParseLink(%q) = %+v, want an error", text, l)
		}
	}
}
